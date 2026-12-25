package session

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/github"
	"github.com/brizzai/fleet/internal/sqliteutil"
	_ "modernc.org/sqlite"
)

// PRCacheRow is the persisted form of a repo's PR-refresh state. It carries
// just enough metadata to reconstitute the in-memory cache without re-firing
// `gh` on restart: the PR data itself, the branch the PR was fetched against
// (so a branch switch invalidates the cache), the origin key (so the sidebar
// paints with the right grouping on frame 0), and the two timestamps that
// drive the TTL + rate-limit back-off gates.
type PRCacheRow struct {
	RepoPath        string
	Branch          string
	OriginKey       string
	PR              *github.PR // nil when there is no PR for this branch
	LastPRRefresh   time.Time
	PRRateLimitedAt time.Time // zero = clean (not rate-limited)
}

// StateDB wraps a SQLite database for session persistence.
type StateDB struct {
	db *sql.DB
}

// SessionRow represents a session row in the database.
type SessionRow struct {
	ID              string
	Title           string
	ProjectPath     string
	Agent           string
	Account         string
	Status          string
	TmuxSession     string
	CreatedAt       time.Time
	LastAccessed    time.Time
	Acknowledged    bool
	ClaudeSessionID string
	WorkspaceName   string
	ManuallyRenamed bool
	FirstPrompt     string
	TitleGenerated  bool
	PromptCount     int
	// SnoozedUntil is the deadline past which the session rejoins the
	// attention surfaces. Zero = not snoozed.
	SnoozedUntil time.Time
	// GroupID names the session group (session_groups.id) this session belongs
	// to; "" = ungrouped. Written at insert and by SetSessionGroup only.
	GroupID string
	// NoAutoGroup records that the user took this session out of a group
	// (Ungroup, "Remove from Group"): a session it starts is then never
	// grouped with it automatically again. Written by SetSessionGroup,
	// DeleteGroup and CreateGroupFor only; carried here so SaveSession's
	// INSERT OR REPLACE doesn't reset it.
	NoAutoGroup bool
}

// ShellRow is the persisted form of a drawer shell (a plain non-agent
// terminal). Lives in the session package alongside SessionRow so the shell
// package can depend on it without an import cycle (session never imports shell).
type ShellRow struct {
	ID        string
	Name      string
	RepoPath  string
	Command   string
	TmuxName  string
	CreatedAt time.Time
}

// DefaultDBPath returns the default database path.
func DefaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "fleet", "state.db")
}

// stateDBMaxConns caps the connection pool. Matches stats.db.
const stateDBMaxConns = 4

// stateDBDSN builds the driver DSN for state.db. The pragmas ride the DSN so
// every pooled connection gets them (see sqliteutil.DSN for why that matters:
// measured, 1359 of 1600 concurrent upserts failed with SQLITE_BUSY when they
// were set by Exec, and the slot_bindings ON DELETE CASCADE went unenforced on
// most connections).
//
// _txlock=immediate makes Begin take the write lock up front. A deferred
// transaction that reads and then tries to write can hit SQLITE_BUSY without
// the busy handler ever being consulted (the lock-upgrade deadlock rule);
// starting immediate turns that into an ordinary wait under busy_timeout.
func stateDBDSN(path string) string {
	return sqliteutil.DSN(path, []string{"busy_timeout(5000)", "journal_mode(WAL)", "foreign_keys(1)"}, "immediate")
}

// Open opens or creates the SQLite database with WAL mode.
func Open(dbPath string) (*StateDB, error) {
	debuglog.Logger.Info("opening database", "path", dbPath)

	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		debuglog.Logger.Error("failed to create db directory", "path", dbPath, "error", err)
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	db, err := sql.Open("sqlite", stateDBDSN(dbPath))
	if err != nil {
		debuglog.Logger.Error("failed to open database", "path", dbPath, "error", err)
		return nil, fmt.Errorf("open database: %w", err)
	}
	// Bounded like stats.db. The TUI writes from several goroutines at once
	// (the git worker fans out 4-wide), and each extra connection is one more
	// writer contending for WAL's single write lock.
	db.SetMaxOpenConns(stateDBMaxConns)

	// Ping forces the first connection open, so a bad path or a pragma the
	// driver rejects fails here rather than on the first query.
	if err := db.Ping(); err != nil {
		debuglog.Logger.Error("failed to open database", "path", dbPath, "error", err)
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}

	s := &StateDB{db: db}
	if err := s.migrate(); err != nil {
		debuglog.Logger.Error("database migration failed", "error", err)
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	debuglog.Logger.Info("database opened successfully", "path", dbPath)
	return s, nil
}

// Close checkpoints the WAL and closes the database.
func (s *StateDB) Close() error {
	_, _ = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

func (s *StateDB) migrate() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS sessions (
			id            TEXT PRIMARY KEY,
			title         TEXT NOT NULL,
			project_path  TEXT NOT NULL,
			status        TEXT NOT NULL DEFAULT 'idle',
			tmux_session  TEXT NOT NULL DEFAULT '',
			created_at    INTEGER NOT NULL,
			last_accessed INTEGER NOT NULL DEFAULT 0,
			acknowledged  INTEGER NOT NULL DEFAULT 0
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create sessions table", "error", err)
		return err
	}

	// Add claude_session_id column if missing.
	if !s.hasColumn("sessions", "claude_session_id") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN claude_session_id TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add claude_session_id column", "error", err)
			return err
		}
	}

	// Add workspace_name column if missing.
	if !s.hasColumn("sessions", "workspace_name") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN workspace_name TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add workspace_name column", "error", err)
			return err
		}
	}

	// Add auto-naming columns if missing.
	if !s.hasColumn("sessions", "manually_renamed") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN manually_renamed INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add manually_renamed column", "error", err)
			return err
		}
	}
	if !s.hasColumn("sessions", "first_prompt") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN first_prompt TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add first_prompt column", "error", err)
			return err
		}
	}
	if !s.hasColumn("sessions", "title_generated") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN title_generated INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add title_generated column", "error", err)
			return err
		}
	}
	if !s.hasColumn("sessions", "prompt_count") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN prompt_count INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add prompt_count column", "error", err)
			return err
		}
	}
	// Snooze deadline (unix seconds, 0 = not snoozed). Orthogonal to status:
	// a snoozed session keeps running and keeps its real status, it is just
	// muted from the attention surfaces until the deadline passes.
	if !s.hasColumn("sessions", "snoozed_until") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN snoozed_until INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add snoozed_until column", "error", err)
			return err
		}
	}
	// Add agent column if missing (which coding agent the session runs).
	if !s.hasColumn("sessions", "agent") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN agent TEXT NOT NULL DEFAULT 'claude'`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add agent column", "error", err)
			return err
		}
	}
	// Claude account (email) the session authenticates as. Defaults to empty,
	// which means the ambient /login account — so every pre-existing row keeps
	// behaving exactly as it did before multi-account support.
	if !s.hasColumn("sessions", "account") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN account TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add account column", "error", err)
			return err
		}
	}

	// Session group membership (see session_groups). Empty = ungrouped, so
	// every pre-existing row keeps rendering under its origin.
	if !s.hasColumn("sessions", "group_id") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN group_id TEXT NOT NULL DEFAULT ''`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add group_id column", "error", err)
			return err
		}
	}
	// Set when the user takes a session out of a group, so auto-grouping never
	// pulls it back in (see SessionRow.NoAutoGroup).
	if !s.hasColumn("sessions", "no_auto_group") {
		_, err = s.db.Exec(`ALTER TABLE sessions ADD COLUMN no_auto_group INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add no_auto_group column", "error", err)
			return err
		}
	}

	// Session groups: a cross-repo section of the sidebar holding the sessions
	// working on one thing (a ticket, an investigation). name "" means "label
	// me from the lead session's live title"; lead_session_id is the session
	// that spawned the group's first child.
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS session_groups (
			id              TEXT PRIMARY KEY,
			name            TEXT NOT NULL DEFAULT '',
			lead_session_id TEXT NOT NULL DEFAULT '',
			created_at      INTEGER NOT NULL
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create session_groups table", "error", err)
		return err
	}

	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS slot_bindings (
			slot_number INTEGER PRIMARY KEY CHECK (slot_number BETWEEN 0 AND 9),
			session_id  TEXT NOT NULL UNIQUE,
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create slot_bindings table", "error", err)
		return err
	}

	// Pinned repos table for sticky repo headers.
	_, err = s.db.Exec(`CREATE TABLE IF NOT EXISTS pinned_repos (repo_path TEXT PRIMARY KEY)`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create pinned_repos table", "error", err)
		return err
	}

	// Collapsed sidebar groups: presence of a row means that header (origin or
	// checkout) is collapsed. Absence = expanded, preserving the default.
	_, err = s.db.Exec(`CREATE TABLE IF NOT EXISTS collapsed_groups (group_key TEXT PRIMARY KEY)`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create collapsed_groups table", "error", err)
		return err
	}

	// Snoozed sidebar groups: an umbrella mute over a whole origin or checkout.
	// Same keyspace as collapsed_groups ("origin:<key>" for origin headers, the
	// repo path for checkout headers). Absence = not snoozed; a row whose
	// deadline has passed is dropped by the wake sweep.
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS snoozed_groups (
			group_key     TEXT PRIMARY KEY,
			snoozed_until INTEGER NOT NULL
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create snoozed_groups table", "error", err)
		return err
	}
	// When the group was snoozed (unix seconds, 0 = unknown). An "until I wake
	// it" group suspends only the sessions that were already in it, untouched,
	// at that moment — a session created or opened since is the user working
	// there on purpose.
	if !s.hasColumn("snoozed_groups", "snoozed_at") {
		_, err = s.db.Exec(`ALTER TABLE snoozed_groups ADD COLUMN snoozed_at INTEGER NOT NULL DEFAULT 0`)
		if err != nil {
			debuglog.Logger.Error("migration failed: add snoozed_at column", "error", err)
			return err
		}
	}

	// Per-repo PR cache: survives fleet restarts so we don't re-fire `gh` for
	// every repo on launch. The worker carries pr_json forward (subject to a
	// branch-match check) until the TTL gate decides to refresh.
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS repo_pr_cache (
			repo_path          TEXT PRIMARY KEY,
			branch             TEXT NOT NULL,
			origin_key         TEXT NOT NULL,
			pr_json            TEXT NOT NULL,
			last_pr_refresh    INTEGER NOT NULL,
			pr_rate_limited_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create repo_pr_cache table", "error", err)
		return err
	}

	// Shells: plain non-agent terminals (dev servers, logs, scratch shells)
	// shown in the bottom drawer, scoped to a repo/worktree checkout. Wholly
	// independent of sessions — no FK, no hooks, no auto-naming.
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS shells (
			id         TEXT PRIMARY KEY,
			name       TEXT NOT NULL,
			repo_path  TEXT NOT NULL,
			command    TEXT NOT NULL DEFAULT '',
			tmux_name  TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create shells table", "error", err)
		return err
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_shells_repo ON shells(repo_path)`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create idx_shells_repo", "error", err)
		return err
	}

	// Recently closed sessions, so the last few can be reopened (--resume) after
	// the undo window. Holds a JSON snapshot of the row: it is only ever read
	// back whole, and the live sessions schema stays untouched.
	_, err = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS closed_sessions (
			id        TEXT PRIMARY KEY,
			closed_at INTEGER NOT NULL,
			row_json  TEXT NOT NULL
		)
	`)
	if err != nil {
		debuglog.Logger.Error("migration failed: create closed_sessions table", "error", err)
		return err
	}

	return nil
}

func (s *StateDB) hasColumn(table, column string) bool {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dfltValue *string
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			continue
		}
		if name == column {
			return true
		}
	}
	return false
}

// SaveSession inserts or replaces a session row.
func (s *StateDB) SaveSession(row *SessionRow) error {
	_, err := s.db.Exec(`
		INSERT OR REPLACE INTO sessions (id, title, project_path, agent, account, status, tmux_session, created_at, last_accessed, acknowledged, claude_session_id, workspace_name, manually_renamed, first_prompt, title_generated, prompt_count, snoozed_until, group_id, no_auto_group)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		row.ID, row.Title, row.ProjectPath, string(agent.Parse(row.Agent)), row.Account, row.Status, row.TmuxSession,
		row.CreatedAt.Unix(), row.LastAccessed.Unix(), boolToInt(row.Acknowledged),
		row.ClaudeSessionID, row.WorkspaceName,
		boolToInt(row.ManuallyRenamed), row.FirstPrompt, boolToInt(row.TitleGenerated),
		row.PromptCount, snoozeToUnix(row.SnoozedUntil), row.GroupID, boolToInt(row.NoAutoGroup),
	)
	if err != nil {
		debuglog.Logger.Error("failed to save session", "id", row.ID, "error", err)
	}
	return err
}

// LoadSessions returns all sessions ordered by creation time.
func (s *StateDB) LoadSessions() ([]*SessionRow, error) {
	rows, err := s.db.Query(`
		SELECT id, title, project_path, agent, account, status, tmux_session, created_at, last_accessed, acknowledged, claude_session_id, workspace_name, manually_renamed, first_prompt, title_generated, prompt_count, snoozed_until, group_id, no_auto_group
		FROM sessions ORDER BY created_at
	`)
	if err != nil {
		debuglog.Logger.Error("failed to query sessions", "error", err)
		return nil, err
	}
	defer rows.Close()

	var sessions []*SessionRow
	for rows.Next() {
		var r SessionRow
		var createdAt, lastAccessed, snoozedUntil int64
		var ack, manuallyRenamed, titleGenerated, noAutoGroup int
		if err := rows.Scan(&r.ID, &r.Title, &r.ProjectPath, &r.Agent, &r.Account, &r.Status, &r.TmuxSession, &createdAt, &lastAccessed, &ack, &r.ClaudeSessionID, &r.WorkspaceName, &manuallyRenamed, &r.FirstPrompt, &titleGenerated, &r.PromptCount, &snoozedUntil, &r.GroupID, &noAutoGroup); err != nil {
			debuglog.Logger.Error("failed to scan session row", "error", err)
			return nil, err
		}
		r.CreatedAt = time.Unix(createdAt, 0)
		r.LastAccessed = time.Unix(lastAccessed, 0)
		r.SnoozedUntil = unixToSnooze(snoozedUntil)
		r.Acknowledged = ack != 0
		r.NoAutoGroup = noAutoGroup != 0
		r.ManuallyRenamed = manuallyRenamed != 0
		r.TitleGenerated = titleGenerated != 0
		sessions = append(sessions, &r)
	}
	if err := rows.Err(); err != nil {
		debuglog.Logger.Error("error iterating session rows", "error", err)
		return sessions, err
	}
	debuglog.Logger.Debug("loaded sessions from database", "count", len(sessions))
	return sessions, nil
}

// LoadSessionLaunch reads the three columns a relaunch from another process
// changes — status, tmux session, conversation id — for one session. ok is
// false when the row is gone. One indexed lookup, for the TUI's worker to check
// a row before it overwrites it.
func (s *StateDB) LoadSessionLaunch(id string) (row *SessionRow, ok bool, err error) {
	r := &SessionRow{ID: id}
	err = s.db.QueryRow(`SELECT status, tmux_session, claude_session_id FROM sessions WHERE id = ?`, id).
		Scan(&r.Status, &r.TmuxSession, &r.ClaudeSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return r, true, nil
}

// LoadSessionSnooze reads one session's snooze deadline and last access from
// its row. ok is false when the row is gone. The park sweep calls it before
// suspending, since another fleet process may have changed either since this
// one loaded the session.
func (s *StateDB) LoadSessionSnooze(id string) (until, lastAccessed time.Time, ok bool, err error) {
	var u, la int64
	err = s.db.QueryRow(`SELECT snoozed_until, last_accessed FROM sessions WHERE id = ?`, id).Scan(&u, &la)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	return unixToSnooze(u), unixToTime(la), true, nil
}

// DeleteSession removes a session by ID.
func (s *StateDB) DeleteSession(id string) error {
	debuglog.Logger.Info("deleting session from storage", "id", id)
	_, err := s.db.Exec("DELETE FROM sessions WHERE id = ?", id)
	if err != nil {
		debuglog.Logger.Error("failed to delete session", "id", id, "error", err)
	}
	return err
}

// --- Shells (drawer terminals) ---

// SaveShell inserts or replaces a shell row.
func (s *StateDB) SaveShell(row *ShellRow) error {
	_, err := s.db.Exec(`
		INSERT OR REPLACE INTO shells (id, name, repo_path, command, tmux_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, row.ID, row.Name, row.RepoPath, row.Command, row.TmuxName, row.CreatedAt.Unix())
	if err != nil {
		debuglog.Logger.Error("failed to save shell", "id", row.ID, "error", err)
	}
	return err
}

// LoadShells returns all shells ordered by creation time.
func (s *StateDB) LoadShells() ([]*ShellRow, error) {
	rows, err := s.db.Query(`
		SELECT id, name, repo_path, command, tmux_name, created_at
		FROM shells ORDER BY created_at
	`)
	if err != nil {
		debuglog.Logger.Error("failed to query shells", "error", err)
		return nil, err
	}
	defer rows.Close()

	var shells []*ShellRow
	for rows.Next() {
		var r ShellRow
		var createdAt int64
		if err := rows.Scan(&r.ID, &r.Name, &r.RepoPath, &r.Command, &r.TmuxName, &createdAt); err != nil {
			debuglog.Logger.Error("failed to scan shell row", "error", err)
			return nil, err
		}
		r.CreatedAt = time.Unix(createdAt, 0)
		shells = append(shells, &r)
	}
	if err := rows.Err(); err != nil {
		return shells, err
	}
	return shells, nil
}

// DeleteShell removes a shell by ID.
func (s *StateDB) DeleteShell(id string) error {
	_, err := s.db.Exec("DELETE FROM shells WHERE id = ?", id)
	if err != nil {
		debuglog.Logger.Error("failed to delete shell", "id", id, "error", err)
	}
	return err
}

// UpdateShellTmuxName updates a shell's tmux session name (after a restart).
func (s *StateDB) UpdateShellTmuxName(id, tmuxName string) error {
	_, err := s.db.Exec("UPDATE shells SET tmux_name = ? WHERE id = ?", tmuxName, id)
	return err
}

// UpdateStatus updates the status field and auto-clears acknowledged on "running".
func (s *StateDB) UpdateStatus(id, status string) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET status = ?,
			acknowledged = CASE WHEN ? = 'running' THEN 0 ELSE acknowledged END
		WHERE id = ?
	`, status, status, id)
	if err != nil {
		debuglog.Logger.Error("failed to update session status", "id", id, "status", status, "error", err)
	}
	return err
}

// SetSessionSnooze records (or clears, on the zero time) a session's snooze
// deadline. Deliberately does not touch status — snooze is orthogonal to it.
func (s *StateDB) SetSessionSnooze(id string, until time.Time) error {
	_, err := s.db.Exec("UPDATE sessions SET snoozed_until = ? WHERE id = ?", snoozeToUnix(until), id)
	if err != nil {
		debuglog.Logger.Error("failed to set session snooze", "id", id, "until", until, "error", err)
	}
	return err
}

// ClearIndefiniteSessionSnooze ends a session's "until I wake it" snooze, and
// only that: the write is conditional on the row still holding it, so a timed
// snooze another process set in the meantime keeps its deadline.
func (s *StateDB) ClearIndefiniteSessionSnooze(id string) error {
	_, err := s.db.Exec("UPDATE sessions SET snoozed_until = 0 WHERE id = ? AND snoozed_until = ?", id, snoozeForeverUnix)
	if err != nil {
		debuglog.Logger.Error("failed to clear indefinite session snooze", "id", id, "error", err)
	}
	return err
}

// SetAcknowledged updates the acknowledged flag.
func (s *StateDB) SetAcknowledged(id string, ack bool) error {
	_, err := s.db.Exec("UPDATE sessions SET acknowledged = ? WHERE id = ?", boolToInt(ack), id)
	return err
}

// UpdateLastAccessed updates the last_accessed timestamp.
func (s *StateDB) UpdateLastAccessed(id string) error {
	_, err := s.db.Exec("UPDATE sessions SET last_accessed = ? WHERE id = ?", time.Now().Unix(), id)
	return err
}

// UpdateTmuxSession updates the tmux session name (used after restart).
func (s *StateDB) UpdateTmuxSession(id, tmuxSession string) error {
	_, err := s.db.Exec("UPDATE sessions SET tmux_session = ? WHERE id = ?", tmuxSession, id)
	return err
}

// UpdateClaudeSessionID updates the Claude conversation session ID.
func (s *StateDB) UpdateClaudeSessionID(id, claudeSessionID string) error {
	_, err := s.db.Exec("UPDATE sessions SET claude_session_id = ? WHERE id = ?", claudeSessionID, id)
	if err != nil {
		debuglog.Logger.Error("failed to update claude session ID", "id", id, "claude_session_id", claudeSessionID, "error", err)
	}
	return err
}

// UpdateAccount changes which Claude account a session authenticates as.
//
// Unlike agent, which is fixed at creation, account is mutable: a session whose
// account runs out of quota can be moved to another one and resumed.
func (s *StateDB) UpdateAccount(id, account string) error {
	_, err := s.db.Exec("UPDATE sessions SET account = ? WHERE id = ?", account, id)
	if err != nil {
		debuglog.Logger.Error("failed to update session account", "id", id, "error", err)
	}
	return err
}

// UpdateTitle updates the session title.
func (s *StateDB) UpdateTitle(id, title string) error {
	_, err := s.db.Exec("UPDATE sessions SET title = ? WHERE id = ?", title, id)
	if err != nil {
		debuglog.Logger.Error("failed to update session title", "id", id, "title", title, "error", err)
	}
	return err
}

// UpdateWorkspaceName updates the workspace name for a session.
func (s *StateDB) UpdateWorkspaceName(id, name string) error {
	_, err := s.db.Exec("UPDATE sessions SET workspace_name = ? WHERE id = ?", name, id)
	return err
}

// MarkManuallyRenamed marks a session as manually renamed (prevents auto-rename).
func (s *StateDB) MarkManuallyRenamed(id string) error {
	_, err := s.db.Exec("UPDATE sessions SET manually_renamed = 1 WHERE id = ?", id)
	return err
}

// UpdateFirstPrompt stores the first user prompt for a session.
func (s *StateDB) UpdateFirstPrompt(id, prompt string) error {
	_, err := s.db.Exec("UPDATE sessions SET first_prompt = ? WHERE id = ?", prompt, id)
	return err
}

// MarkTitleGenerated marks a session's title as generated (prevents re-generation).
func (s *StateDB) MarkTitleGenerated(id string) error {
	_, err := s.db.Exec("UPDATE sessions SET title_generated = 1 WHERE id = ?", id)
	return err
}

// UpdatePromptCount updates the prompt count for a session.
func (s *StateDB) UpdatePromptCount(id string, count int) error {
	_, err := s.db.Exec("UPDATE sessions SET prompt_count = ? WHERE id = ?", count, id)
	return err
}

// BindSlot assigns a session to a slot. The slot and session are both unique:
// any existing binding for the slot or the session is removed first, so a
// session holds at most one slot at a time.
func (s *StateDB) BindSlot(slot int, sessionID string) error {
	if slot < 0 || slot > 9 {
		return fmt.Errorf("slot %d out of range 0-9", slot)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM slot_bindings WHERE slot_number = ? OR session_id = ?`, slot, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO slot_bindings (slot_number, session_id) VALUES (?, ?)`, slot, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// UnbindSlot removes the binding for a slot, if any.
func (s *StateDB) UnbindSlot(slot int) error {
	_, err := s.db.Exec(`DELETE FROM slot_bindings WHERE slot_number = ?`, slot)
	return err
}

// LoadSlotBindings returns the slot → session_id map.
func (s *StateDB) LoadSlotBindings() (map[int]string, error) {
	rows, err := s.db.Query(`SELECT slot_number, session_id FROM slot_bindings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]string)
	for rows.Next() {
		var slot int
		var id string
		if err := rows.Scan(&slot, &id); err != nil {
			return nil, err
		}
		out[slot] = id
	}
	return out, rows.Err()
}

// DeleteSlotBindingForSession clears any slot pointing at the given session.
// FK cascade handles this when a session row is deleted, but callers that
// remove bindings without deleting the session use this directly.
func (s *StateDB) DeleteSlotBindingForSession(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM slot_bindings WHERE session_id = ?`, sessionID)
	return err
}

// PinRepo adds a repo to the pinned set (idempotent).
func (s *StateDB) PinRepo(repoPath string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO pinned_repos (repo_path) VALUES (?)", repoPath)
	if err != nil {
		debuglog.Logger.Error("failed to pin repo", "repo", repoPath, "error", err)
	}
	return err
}

// UnpinRepo removes a repo from the pinned set.
func (s *StateDB) UnpinRepo(repoPath string) error {
	_, err := s.db.Exec("DELETE FROM pinned_repos WHERE repo_path = ?", repoPath)
	if err != nil {
		debuglog.Logger.Error("failed to unpin repo", "repo", repoPath, "error", err)
	}
	return err
}

// LoadPinnedRepos returns all pinned repo paths.
func (s *StateDB) LoadPinnedRepos() ([]string, error) {
	rows, err := s.db.Query("SELECT repo_path FROM pinned_repos ORDER BY repo_path")
	if err != nil {
		debuglog.Logger.Error("failed to load pinned repos", "error", err)
		return nil, err
	}
	defer rows.Close()

	var repos []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			debuglog.Logger.Error("failed to scan pinned repo row", "error", err)
			return nil, err
		}
		repos = append(repos, path)
	}
	return repos, rows.Err()
}

// SetGroupCollapsed records (or clears) the collapsed state for a sidebar group
// key. The key is the same one the UI uses in repoExpanded: "origin:<key>" for
// origin headers, the repo path for checkout headers. Collapsed inserts a row;
// expanded deletes it (absence = expanded).
func (s *StateDB) SetGroupCollapsed(groupKey string, collapsed bool) error {
	var err error
	if collapsed {
		_, err = s.db.Exec("INSERT OR IGNORE INTO collapsed_groups (group_key) VALUES (?)", groupKey)
	} else {
		_, err = s.db.Exec("DELETE FROM collapsed_groups WHERE group_key = ?", groupKey)
	}
	if err != nil {
		debuglog.Logger.Error("failed to set group collapsed", "key", groupKey, "collapsed", collapsed, "error", err)
	}
	return err
}

// LoadCollapsedGroups returns the keys of all collapsed sidebar groups.
func (s *StateDB) LoadCollapsedGroups() ([]string, error) {
	rows, err := s.db.Query("SELECT group_key FROM collapsed_groups")
	if err != nil {
		debuglog.Logger.Error("failed to load collapsed groups", "error", err)
		return nil, err
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			debuglog.Logger.Error("failed to scan collapsed group row", "error", err)
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// SetGroupSnooze records (or clears, on the zero time) an umbrella snooze over
// a sidebar group, stamped as snoozed now. Key space matches SetGroupCollapsed:
// "origin:<key>" for origin headers, the repo path for checkout headers.
func (s *StateDB) SetGroupSnooze(groupKey string, until time.Time) error {
	return s.SetGroupSnoozeAt(groupKey, until, time.Now())
}

// SetGroupSnoozeAt is SetGroupSnooze with the snoozed_at stamp supplied, so a
// caller that keeps the same fact in memory holds the value the row holds.
// snoozed_at is whole seconds, like every timestamp it is compared against
// after a reload (see parkIntent).
func (s *StateDB) SetGroupSnoozeAt(groupKey string, until, at time.Time) error {
	var err error
	if until.IsZero() {
		_, err = s.db.Exec("DELETE FROM snoozed_groups WHERE group_key = ?", groupKey)
	} else {
		_, err = s.db.Exec(
			"INSERT OR REPLACE INTO snoozed_groups (group_key, snoozed_until, snoozed_at) VALUES (?, ?, ?)",
			groupKey, snoozeToUnix(until), at.Unix())
	}
	if err != nil {
		debuglog.Logger.Error("failed to set group snooze", "key", groupKey, "until", until, "error", err)
	}
	return err
}

// LoadSnoozedGroups returns every group's snooze deadline, keyed by group key.
func (s *StateDB) LoadSnoozedGroups() (map[string]time.Time, error) {
	until, _, err := s.LoadSnoozedGroupsAt()
	return until, err
}

// LoadSnoozedGroupsAt returns every group's snooze deadline and when it was
// snoozed, both keyed by group key. A row written before snoozed_at existed
// reads as the zero time.
func (s *StateDB) LoadSnoozedGroupsAt() (until, at map[string]time.Time, err error) {
	rows, err := s.db.Query("SELECT group_key, snoozed_until, snoozed_at FROM snoozed_groups")
	if err != nil {
		debuglog.Logger.Error("failed to load snoozed groups", "error", err)
		return nil, nil, err
	}
	defer rows.Close()

	until = make(map[string]time.Time)
	at = make(map[string]time.Time)
	for rows.Next() {
		var key string
		var u, a int64
		if err := rows.Scan(&key, &u, &a); err != nil {
			debuglog.Logger.Error("failed to scan snoozed group row", "error", err)
			return nil, nil, err
		}
		until[key] = unixToSnooze(u)
		at[key] = unixToTime(a)
	}
	return until, at, rows.Err()
}

// LoadGroupSnooze reads one group's snooze; ok is false when the group has
// none. The park sweep reads it before suspending, since another fleet
// process may have woken the group.
func (s *StateDB) LoadGroupSnooze(groupKey string) (until, at time.Time, ok bool, err error) {
	var u, a int64
	err = s.db.QueryRow("SELECT snoozed_until, snoozed_at FROM snoozed_groups WHERE group_key = ?", groupKey).Scan(&u, &a)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	return unixToSnooze(u), unixToTime(a), true, nil
}

// SavePRCacheRow upserts a single repo's PR-refresh state. Called per-repo
// after each successful refresh in the worker. JSON-encodes the PR; on
// nil PR we persist an empty string (distinct from row absence, which
// means "we've never refreshed this repo").
func (s *StateDB) SavePRCacheRow(row *PRCacheRow) error {
	if row == nil || row.RepoPath == "" {
		return nil
	}
	var prJSON string
	if row.PR != nil {
		b, err := json.Marshal(row.PR)
		if err != nil {
			debuglog.Logger.Error("failed to marshal PR for cache", "repo", row.RepoPath, "error", err)
			return err
		}
		prJSON = string(b)
	}
	_, err := s.db.Exec(`
		INSERT INTO repo_pr_cache (repo_path, branch, origin_key, pr_json, last_pr_refresh, pr_rate_limited_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_path) DO UPDATE SET
			branch             = excluded.branch,
			origin_key         = excluded.origin_key,
			pr_json            = excluded.pr_json,
			last_pr_refresh    = excluded.last_pr_refresh,
			pr_rate_limited_at = excluded.pr_rate_limited_at
	`,
		row.RepoPath,
		row.Branch,
		row.OriginKey,
		prJSON,
		row.LastPRRefresh.UnixNano(),
		row.PRRateLimitedAt.UnixNano(),
	)
	if err != nil {
		debuglog.Logger.Error("failed to save PR cache row", "repo", row.RepoPath, "error", err)
	}
	return err
}

// LoadPRCache returns all persisted PR-refresh rows keyed by repo_path.
// Callers apply their own freshness filters (e.g. drop rows older than 24h)
// — this method itself returns everything that's in the table.
func (s *StateDB) LoadPRCache() (map[string]*PRCacheRow, error) {
	rows, err := s.db.Query(`
		SELECT repo_path, branch, origin_key, pr_json, last_pr_refresh, pr_rate_limited_at
		FROM repo_pr_cache
	`)
	if err != nil {
		debuglog.Logger.Error("failed to load PR cache", "error", err)
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]*PRCacheRow)
	for rows.Next() {
		var (
			repoPath      string
			branch        string
			originKey     string
			prJSON        string
			lastRefreshNS int64
			rateLimitedNS int64
		)
		if err := rows.Scan(&repoPath, &branch, &originKey, &prJSON, &lastRefreshNS, &rateLimitedNS); err != nil {
			debuglog.Logger.Error("failed to scan PR cache row", "error", err)
			return nil, err
		}
		row := &PRCacheRow{
			RepoPath:      repoPath,
			Branch:        branch,
			OriginKey:     originKey,
			LastPRRefresh: time.Unix(0, lastRefreshNS),
		}
		if rateLimitedNS != 0 {
			row.PRRateLimitedAt = time.Unix(0, rateLimitedNS)
		}
		if prJSON != "" {
			var pr github.PR
			if err := json.Unmarshal([]byte(prJSON), &pr); err != nil {
				// Corrupt row: skip, log, keep going. Re-fetching on next
				// cycle is harmless.
				debuglog.Logger.Warn("PR cache row JSON parse failed; skipping", "repo", repoPath, "error", err)
				continue
			}
			row.PR = &pr
		}
		out[repoPath] = row
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// timeToUnix stores an optional deadline as unix seconds, mapping the zero
// time to 0 so "unset" round-trips through a NOT NULL DEFAULT 0 column.
func timeToUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// snoozeForeverUnix is how an "until I wake it" snooze is stored. Negative on
// purpose: an older fleet reads it through unixToTime as the zero time, i.e.
// not snoozed, where a far-future timestamp would render a seven-digit
// countdown after a downgrade. An older fleet deletes such a group row on
// load. A session row usually keeps its -1, so upgrading again brings that
// session's snooze back, until the older fleet rewrites the row whole
// (SaveSession, e.g. on a rename), which stores 0.
const snoozeForeverUnix = -1

// snoozeToUnix encodes a snooze deadline, mapping SnoozeForever to -1.
func snoozeToUnix(t time.Time) int64 {
	if IsSnoozeForever(t) {
		return snoozeForeverUnix
	}
	return timeToUnix(t)
}

// unixToSnooze decodes a snooze deadline, mapping -1 back to SnoozeForever.
func unixToSnooze(sec int64) time.Time {
	if sec == snoozeForeverUnix {
		return SnoozeForever
	}
	return unixToTime(sec)
}

// unixToTime is timeToUnix's inverse: 0 (and anything non-positive) reads back
// as the zero time rather than 1970.
func unixToTime(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}
