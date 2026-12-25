package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/analytics"
	"github.com/brizzai/fleet/internal/claudeaccount"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/hooks"
	"github.com/brizzai/fleet/internal/tmux"
	"github.com/google/uuid"
)

// PaneCapturer abstracts the tmux session view used by status detection, for testing.
type PaneCapturer interface {
	CapturePane() (string, error)
	// Exists is whether the tmux session is there at all — a different question
	// from IsPaneDead, which is whether the process inside a live session exited.
	// IsAlive used to answer this with !IsPaneDead(), which collapsed the two and
	// left "tmux up, pane dead" — the only state that yields an exit code —
	// unreachable from any test.
	Exists() bool
	IsPaneDead() bool
	GetActivity() (int64, bool) // window_activity unix ts; ok=false when unknown
	// PaneDeadInfo is how the pane died: tmux's exit status and signal, with
	// ok=false when the tmux session is gone and there is nothing to ask.
	PaneDeadInfo() (dead bool, exitStatus, exitSignal string, ok bool)
}

// Status represents the current state of a session.
type Status string

const (
	StatusRunning  Status = "running"
	StatusWaiting  Status = "waiting"
	StatusFinished Status = "finished"
	StatusIdle     Status = "idle"
	StatusError    Status = "error"
	StatusStarting Status = "starting"
	// StatusSuspended is a hibernated session: its agent process and tmux session
	// have been intentionally torn down to free memory, but the conversation is
	// preserved (ClaudeSessionID) and resumes on attach via Restart(). It is a
	// resting state with no live process, so the status pipeline must not touch it.
	StatusSuspended Status = "suspended"
)

// Session represents a managed Claude Code session.
type Session struct {
	ID                   string
	Title                string
	ProjectPath          string
	Agent                agent.Type // which coding agent runs in this session (claude/codex)
	Account              string     // Claude account (email) this session authenticates as; "" = ambient /login
	Status               Status
	TmuxSessionName      string
	CreatedAt            time.Time
	LastAccessedAt       time.Time
	Acknowledged         bool
	ClaudeSessionID      string
	AgentSessionName     string    // Transient: the agent's own title (Claude JSONL / Codex state DB), not persisted to SQLite.
	AgentNameLastChecked time.Time // Transient: last time we read the agent's title.
	WorkspaceName        string
	ManuallyRenamed      bool
	FirstPrompt          string
	TitleGenerated       bool
	PromptCount          int
	ForkFromID           string // Transient: if set, start with --resume <id> --fork-session (cleared after start)

	// InitialPrompt is the first message to hand the agent, sent as the agent's
	// own prompt argument so it opens already working on it. Transient and
	// one-shot: every launch path clears it on success via
	// consumeLaunchOverridesLocked, so a later restart, respawn or idle-suspend
	// wake can't re-submit a prompt the user asked for once. Never persisted — a
	// prompt that outlived its launch would replay on every app restart. The
	// text reaches the pane through agent.PromptEnvVar, never the command
	// string; see sessionEnv.
	InitialPrompt string

	// Model and Effort override the agent's own defaults for this launch —
	// `--model opus`, `--effort xhigh`. Transient and one-shot on exactly the
	// same terms as InitialPrompt, and cleared by the same call.
	//
	// Not persisted, and that is a decision rather than an omission: the agents
	// treat these as session-scoped (Claude's --effort is documented as
	// non-persistent; Codex's /model popup writes its own config), and every one
	// of them lets the user change model mid-session. A value fleet stored would
	// be re-imposed on the next restart, silently undoing that choice.
	//
	// Unlike InitialPrompt these ride *in* the command string, so their shape is
	// validated before they ever get here — see agent.ValidateLaunchValue.
	Model  string
	Effort string

	// snoozedUntil mutes this session from the attention surfaces (Space jump,
	// status pills) until the deadline passes. Deliberately NOT a Status: a
	// snoozed session keeps running and keeps its real status — snooze is a
	// lens over the attention surfaces, not a state of the session itself.
	// Guarded by mu (written by the worker's wake sweep, read while rendering).
	snoozedUntil time.Time

	// groupID is the session group this session belongs to ("" = ungrouped).
	// SQLite is authoritative: another fleet process (a child spawned through
	// `fleet wt`) can move this session into a group, and the UI's sync sweep
	// mirrors that here. Guarded by mu.
	groupID string
	// noAutoGroup mirrors SessionRow.NoAutoGroup, so ToRow keeps it.
	noAutoGroup bool

	hookStatus       string
	hookReason       string // SessionEnd's reason for the hook above, "" on every other event
	hookUpdatedAt    time.Time
	hookOverriddenAt time.Time // timestamp of hook that was overridden by pane; prevents re-evaluation of same stale hook
	ownerSessionID   string    // Claude session_id that owns this fleet session; hooks from other (nested) Claudes are ignored
	ownerPID         int       // agent process behind ownerSessionID (0 = unknown: pre-AgentPID status file)
	retiredPID       int       // agent process a relaunch killed; its late hooks (a SessionEnd death rattle) are dropped
	retiredAt        time.Time // when retiredPID was set; it is only honoured for retiredHookWindow
	relaunching      int       // Restart/RespawnClaude calls in flight (they can overlap); UpdateStatus leaves the row alone
	relaunchQuietTo  time.Time // until then, with no hook accepted since a relaunch, a Copilot SessionEnd is the killed process's (set for every agent, read for Copilot only)
	suspendedPID     int       // agent a Suspend just killed; only the next Restart waits on it (see resumeWaitPID). Not retiredPID: RespawnClaude signals that one
	suspendedAt      time.Time
	// teardownMu makes SuspendMarked's "still parked?" check and its kill one
	// step as far as a relaunch is concerned: Restart takes it before starting,
	// so a resume that lands between the check and the kill waits for the kill
	// instead of having its new agent killed by it.
	teardownMu sync.Mutex
	// statusObserved is set once this process has run UpdateStatus on the
	// session, i.e. its status is no longer only what the row said at load. A
	// session loaded as idle may be running a turn a CLI started while fleet
	// was closed, so anything that kills on "at rest" checks this first.
	statusObserved atomic.Bool
	forkParentID   string // parent's claude session id while this fork hasn't diverged yet; lets us adopt the fork's own id deterministically (cleared on divergence)

	// Negative cache for the rotation check, keyed by the FOREIGN session id that
	// was rejected. A persistent foreign id (a nested agent) would otherwise rescan
	// transcripts every worker cycle; once rejected we short-circuit until the owner
	// changes.
	//
	// Keyed rather than a single (owner, foreign) slot: an eval harness spawning
	// sub-agents produces a stream of foreign ids, and one slot meant each new id
	// evicted the last. Two ids alternating then paid a full sessionRotationVerdict
	// — two transcript walks — on every ~500ms cycle, the exact cost this cache
	// exists to avoid, and the recovery clock below was reset by every eviction so
	// it never accumulated.
	rotRejects map[string]*rotReject

	// Bounded retry tracking for an undecidable (owner, foreign) pair — one
	// sessionRotationVerdict can't yet classify because a transcript hasn't flushed a
	// timestamp. The transient /clear-flush race clears in a cycle or two, but a
	// permanently unreadable/missing owner transcript would stay undecidable forever
	// and rescan transcripts every worker pass. After rotationUndecidedRetryCap
	// consecutive undecided cycles we fall back to the neg-cache.
	rotUndecidedOwner   string
	rotUndecidedForeign string
	rotUndecidedCount   int

	lastContentHash     string
	lastContentChangeAt time.Time

	// waitingPaneConfirmed records that we've structurally observed the permission
	// prompt on screen (detectStatus returned StatusWaiting) for the current waiting
	// hook. Until that happens, a pane that reads "running" is the prompt's own render
	// spinner, not Claude resuming — so we don't trust it to flip waiting→running.
	// Reset whenever a new hook arrives (see UpdateHookStatus).
	waitingPaneConfirmed bool

	// paneFinishedFrames counts consecutive pane captures that read finished while
	// a running session has no hook data, and paneFinishedFirstAt stamps the first
	// of them. A running session is only demoted once the count reaches
	// paneFinishedConfirmFrames AND paneFinishedConfirmDelay has elapsed — see
	// updateStatusFromPane. Both are cleared by any reading that does not agree,
	// including an unclassified one and a failed capture, so "consecutive" holds.
	paneFinishedFrames  int
	paneFinishedFirstAt time.Time

	// inputDraft: the pane's input box holds text the user typed and has not
	// sent. Refreshed by UpdateStatus from the same pane capture status uses.
	inputDraft bool

	deathRecorded bool // crash dump already written for the current life of this session; reset by Restart
	// loadedDead marks a session read from state.db already in StatusError: its
	// death belongs to an earlier fleet process, which wrote that dump (or had
	// its chance to). deathRecorded is in-memory and starts false on every
	// launch, so without this each launch re-detected the same dead tmux and
	// wrote another dump — 29 for one session, 615 in all. Cleared by the
	// relaunch paths together with deathRecorded. Deliberately separate from
	// deathRecorded rather than seeding it: a stale non-dead hook file read at
	// startup re-arms deathRecorded, which would bring the repeat dump back.
	// Cleared once the session is seen alive after the load (clearLoadedDead*):
	// a persisted error is not always a death — OpenCode reports a recoverable
	// session.error with its pane still up — and a session revived in its own
	// pane is a new life whose death must still be dumped.
	loadedDead bool
	// loadedAt is when FromRow built the session. A hook stamped after it is
	// proof of a life since the load; one from before it is a stale file.
	loadedAt time.Time

	// launchResumed records whether the latest launch continued an existing
	// conversation (a resume or fork id) rather than starting fresh, for
	// session_errored. Captured at launch because ClaudeSessionID fills in from
	// hooks afterwards — read at failure time, every session would look resumed.
	launchResumed bool

	// Transcript tiebreaker cache. conversationActivePastHook runs on the ~500ms fast
	// pass for a session held running through a long turn, and lastLeadTranscriptTimestamp
	// is a full JSONL scan of a growing file. Skip the scan when the transcript is
	// unchanged since the last read (path+size+mtime match). Guarded by s.mu.
	convTranscriptPath  string
	convTranscriptSize  int64
	convTranscriptMtime time.Time
	convLeadTimestamp   time.Time

	tmuxSession  *tmux.Session
	paneCapturer PaneCapturer // optional override for testing; if nil, uses tmuxSession
	convActiveFn func() bool  // optional override for testing; if nil, reads the real transcript
	// claudeWaitingFn overrides claudeWaitingFor in tests; nil reads Claude's
	// real per-process status file.
	claudeWaitingFn func() string
	// claudeWaiting is the reason Claude's status file gave on the last status
	// pass ("" when it doesn't say waiting); claudeBumpedFrom is the status that
	// reading overrode to waiting, handed back once the file stops saying so.
	// Without it a status a latch was only preserving (an ambiguous frame on an
	// overridden running hook) would stay waiting after the question is gone.
	claudeWaiting    string
	claudeBumpedFrom Status
	// Copilot test seams; nil reads tmux's pane-command cache / the real events.jsonl.
	paneCmdFn        func() string
	copilotAbortedFn func() bool
	ownerAliveFn     func() bool
	mu               sync.RWMutex
}

// rotReject is one rejected foreign session id: which owner it was rejected
// against, and the two clocks that keep the rejection from going silent (logging)
// or permanent (recovery). Per foreign id, so one noisy nested agent can neither
// evict another id's rejection nor reset its clocks.
type rotReject struct {
	owner      string
	foreignPID int       // process that reported the rejected id, so ResolveLaunchID can ask conversationSucceeds too
	loggedAt   time.Time // last "still rejected" line; a dropped hook must never be silent
	checkedAt  time.Time // last recovery check; throttles the fallback's transcript I/O
}

// NewSession creates a new session for the given project path.
func NewSession(title, projectPath string) *Session {
	id := generateID()
	ts := tmux.NewSession(title, projectPath)

	return &Session{
		ID:              id,
		Title:           title,
		ProjectPath:     projectPath,
		Status:          StatusIdle,
		TmuxSessionName: ts.Name,
		CreatedAt:       time.Now(),
		tmuxSession:     ts,
	}
}

// buildAgentCmd returns the launch command for this session's agent, with
// optional resume/fork details. ClaudeSessionID stores the agent's own
// conversation id, captured from hooks (or minted by fleet, for Copilot).
func (s *Session) buildAgentCmd() string {
	return agent.Parse(string(s.Agent)).BuildLaunchCmd(agent.LaunchOpts{
		ResumeID: s.ClaudeSessionID,
		ForkID:   s.ForkFromID,
		Prompt:   s.InitialPrompt,
		Model:    s.Model,
		Effort:   s.Effort,
	})
}

// initialRunStatus is the status to show right after launching the agent.
// Codex, OpenCode, Copilot and Antigravity fire no event until their first turn, so
// they start idle (sitting at their prompt) rather than flashing running.
func (s *Session) initialRunStatus() Status {
	if s.Agent == agent.Codex || s.Agent == agent.OpenCode || s.Agent == agent.Copilot || s.Agent == agent.Antigravity {
		return StatusIdle
	}
	return StatusRunning
}

// accountConfigDirFn resolves a Claude account email to its config directory —
// a Claude Code home holding that account's own login. Set once at startup from
// the accounts store.
//
// A package-level resolver rather than a field on Session because sessionEnv is
// reached from Start, Restart and RespawnClaude — including for sessions rebuilt
// by FromRow, which has no store to consult — and because re-logging an account
// in must take effect on the next relaunch without touching every live Session.
var (
	accountDirMu sync.RWMutex
	accountDirFn func(string) string
)

// SetAccountConfigDirFunc installs the account resolver. Passing nil disables
// per-account auth, which is the state fleet runs in when no accounts are
// configured.
func SetAccountConfigDirFunc(fn func(string) string) {
	accountDirMu.Lock()
	defer accountDirMu.Unlock()
	accountDirFn = fn
}

// accountResolverInstalled reports whether any binary wired up the store. Used
// only to tell a wiring bug apart from a removed account when a lookup misses.
func accountResolverInstalled() bool {
	accountDirMu.RLock()
	defer accountDirMu.RUnlock()
	return accountDirFn != nil
}

func accountConfigDir(email string) string {
	if email == "" {
		return ""
	}
	accountDirMu.RLock()
	fn := accountDirFn
	accountDirMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn(email)
}

// InstanceIDEnvVar names the variable every session pane exports with its own
// fleet session id. Hooks read it to know which session fired; `fleet wt` /
// `fleet add` read it to know which session launched them (group inheritance).
const InstanceIDEnvVar = "FLEET_INSTANCE_ID"

// sessionEnv returns the env vars to set on the tmux session for this fleet session.
func (s *Session) sessionEnv() []string {
	env := []string{
		InstanceIDEnvVar + "=" + s.ID,
		"ZSH_DOTENV_PROMPT=false", // Auto-source .env without prompting (oh-my-zsh dotenv plugin).
	}
	// Per-account auth. Claude only: this points at a claude.ai login the
	// other agents neither read nor need.
	//
	// CLAUDE_CONFIG_DIR gives the session a complete Claude Code home of its
	// own, whose Keychain item holds that account's login. Nothing is layered
	// over anything, so the session authenticates exactly as a plain `claude`
	// in a terminal does — which is why connectors and Remote Control survive
	// here and did not under the ANTHROPIC_AUTH_TOKEN implementation this
	// replaced.
	//
	// An unresolvable account (removed from the store while sessions still
	// reference it) yields no var at all, so the session falls back to the
	// ambient /login rather than failing to launch.
	//
	// Every branch logs: "which account did this session actually launch as" is
	// the question every multi-account bug report starts with, and the answer is
	// invisible once tmux has the env.
	ag := agent.Parse(string(s.Agent))
	switch {
	case ag != agent.Claude:
		if s.Account != "" {
			debuglog.Logger.Info("session env: account ignored for non-claude agent",
				"id", s.ID, "agent", ag, "account", s.Account)
		}
	case s.Account == "":
		debuglog.Logger.Info("session env: no account, using ambient claude login", "id", s.ID)
	default:
		dir := accountConfigDir(s.Account)
		if dir == "" {
			// Two very different causes, so they are logged very differently.
			//
			// No resolver at all is a wiring bug in whichever binary is running:
			// this session names an account, so accounts exist, so somebody forgot
			// SetAccountConfigDirFunc. It is silent by nature — the session
			// launches on the ambient login, persists a healthy-looking row, and
			// keeps claiming the pinned account everywhere in the UI while billing
			// another subscription. `fleet send` shipped that way. Error level so
			// the next entry point to forget shows up in a log rather than an
			// invoice.
			if !accountResolverInstalled() {
				debuglog.Logger.Error("session env: no account resolver installed; session will run on the ambient login",
					"id", s.ID, "account", s.Account,
					"fix", "call session.SetAccountConfigDirFunc during startup")
				break
			}
			// The store simply no longer knows this account — the user removed it.
			// Falls back rather than failing to launch.
			debuglog.Logger.Warn("session env: account has no config dir, falling back to ambient login",
				"id", s.ID, "account", s.Account)
			break
		}
		// Provisioned on every launch, not just at add time: the user's real
		// ~/.claude keeps moving, and an account dir that captured its state
		// once would drift into a subtly different environment.
		if err := claudeaccount.Provision(dir); err != nil {
			debuglog.Logger.Error("session env: could not provision account config dir",
				"id", s.ID, "account", s.Account, "dir", dir, "err", err)
		}
		// Warned here rather than only at the creation sites, because every
		// launch path funnels through sessionEnv — create, restart, respawn and
		// the idle-suspend wake. A conflicting credential can appear in the
		// shell long after a session was created cleanly, and a config dir's
		// login sits at the *bottom* of the precedence order, so one ambient key
		// silently redirects the entire fleet. TmuxEnv blanks the two env vars;
		// apiKeyHelper it cannot touch, which is exactly why this must be said.
		if conflict := claudeaccount.GuardConflictingAuth(); !conflict.Empty() {
			debuglog.Logger.Warn("session env: an ambient credential outranks this account's login",
				"id", s.ID, "account", s.Account, "conflict", conflict.Name,
				"effect", "the session will authenticate as that credential, not the chosen account")
		}
		// TmuxEnv, not a bare CLAUDE_CONFIG_DIR: it also blanks any credential
		// the tmux server inherited, which would otherwise outrank this dir's
		// login and quietly run the session on someone else's billing.
		env = append(env, claudeaccount.TmuxEnv(dir)...)
		debuglog.Logger.Info("session env: launching as claude account",
			"id", s.ID, "account", s.Account, "var", claudeaccount.ConfigDirEnvVar, "dir", dir)
	}

	// tmux passes -e values through as-is (no shell parses them), so this is the
	// only place an arbitrary prompt can cross into the pane intact: the launch
	// command expands "$FLEET_INITIAL_PROMPT" into one argv element regardless of
	// the quotes, newlines or $(...) it contains.
	if s.InitialPrompt != "" {
		env = append(env, fmt.Sprintf("%s=%s", agent.PromptEnvVar, s.InitialPrompt))
	}
	// Every Antigravity launch reads this (its command always passes
	// --settings), so it is set unconditionally: an unset variable would hand
	// agy an empty --settings value.
	if ag == agent.Antigravity {
		env = append(env, fmt.Sprintf("%s=%s", agent.AntigravitySettingsEnvVar, agent.AntigravitySettings(resolvedProjectPath(s.ProjectPath))))
	}
	return env
}

// Start launches the Claude Code session in tmux.
func (s *Session) Start() error {
	debuglog.Logger.Info("session start", "id", s.ID, "title", s.Title, "path", s.ProjectPath)
	s.mu.Lock()
	s.Status = StatusStarting
	s.launchResumed = s.launchWillResumeLocked()
	s.mu.Unlock()

	cmd := s.buildAgentCmd()
	if err := s.tmuxSession.Start(cmd, s.sessionEnv()...); err != nil {
		s.mu.Lock()
		s.Status = StatusError
		s.mu.Unlock()
		s.reportErrored("start_failed", nil)
		debuglog.Logger.Error("session start failed", "id", s.ID, "title", s.Title, "err", err)
		return err
	}

	s.mu.Lock()
	s.Status = s.initialRunStatus()
	// Remember the fork parent: a `claude --resume <parent> --fork-session` reports
	// the PARENT's id at SessionStart and only switches to its own id once it
	// diverges (first prompt). Keeping the parent id lets UpdateHookStatus adopt the
	// fork's own id deterministically when it appears, instead of relying on the
	// transcript heuristic (which can't see a fork). Cleared on divergence.
	s.forkParentID = s.ForkFromID
	s.ForkFromID = "" // Clear after first start so restarts use session's own ClaudeSessionID.
	s.consumeLaunchOverridesLocked()
	s.mu.Unlock()
	debuglog.Logger.Info("session started", "id", s.ID, "title", s.Title)
	return nil
}

// launchWillResumeLocked mints a Copilot session's conversation id on its first
// launch and reports whether this launch continues an existing conversation.
// A freshly minted id is not a resume, though it reaches argv the same way.
// Caller holds mu.
func (s *Session) launchWillResumeLocked() bool {
	if agent.Parse(string(s.Agent)).PreMintsSessionID() && s.ClaudeSessionID == "" {
		s.ClaudeSessionID = uuid.NewString()
		return false
	}
	return s.ClaudeSessionID != "" || s.ForkFromID != ""
}

// consumeLaunchOverridesLocked clears the one-shot launch overrides — the
// initial prompt, and the model/effort chosen for this launch. Caller holds mu.
//
// Every path that hands the agent a command line has to call this, because each
// of them would otherwise re-submit the prompt: Start, Restart (the `r` key, and
// the wake from idle-suspend) and RespawnClaude all build the command from
// buildAgentCmd and the env from sessionEnv. Missing one means a user who
// restarts a finished session silently gets the original task asked again.
//
// Model and effort are cleared alongside it, on the same one-shot rule: they
// shape the launch the user asked for and nothing after it, so a session the
// user has since re-pointed with /model keeps that choice across a restart.
//
// Called only after a launch has succeeded, so a failed one can be retried with
// the prompt intact.
func (s *Session) consumeLaunchOverridesLocked() {
	s.InitialPrompt = ""
	s.Model = ""
	s.Effort = ""
}

// trackEvent is analytics.Track, swappable so tests can see what a status change
// reports.
var trackEvent = analytics.Track

// reportErrored sends session_errored for this session's move into StatusError.
// reason is a short enum, never error text. Call it for the move, not the status:
// a status pass has to check newFailure first.
//
// detail carries what the death itself knows and reason cannot: exit_reason for a
// hook death, exit_code/exit_signal for a dead pane. Values are enums and small
// integers tmux and Claude Code choose, never fleet text and never user text; an
// empty one is dropped rather than sent, so a caller with nothing to add passes
// nil and the event is exactly what it was before.
func (s *Session) reportErrored(reason string, detail map[string]string) {
	s.mu.RLock()
	props := map[string]interface{}{
		"agent":                string(s.Agent),
		"reason":               reason,
		"seconds_since_create": int(time.Since(s.CreatedAt).Seconds()),
		"resumed":              s.launchResumed,
	}
	s.mu.RUnlock()
	for k, v := range detail {
		if v != "" {
			props[k] = v
		}
	}
	trackEvent(analytics.EventSessionErrored, props)
}

// exitProps is how the pane's process died, as session_errored's exit_code and
// exit_signal — tmux's own #{pane_dead_status} / #{pane_dead_signal}, which is
// what separates a clean `/exit` from a SIGKILL the machine ran out of memory
// for.
//
// For the pane_dead branch only: it needs a live tmux session to ask, and the
// tmux_gone branch by definition hasn't got one. Nil when tmux won't answer
// anyway — the session can still go while we are asking.
//
// One uncached tmux shell-out, so call it only on the transition into error
// (behind newFailure), never on every pass that finds the session still dead.
func (s *Session) exitProps() map[string]string {
	dead, exitStatus, exitSignal, ok := s.getCapturer().PaneDeadInfo()
	if !ok || !dead {
		return nil
	}
	return map[string]string{"exit_code": exitStatus, "exit_signal": exitSignal}
}

// newFailure reports whether a status pass that has just put a session into
// StatusError, having found it in old, is a failure worth reporting. Not when it
// was already in error: one failure is one event, however many passes find it
// there. Not when it was Starting either: a launch is in flight, a liveness check
// landing before its tmux exists reads a session that hasn't started yet, and the
// launch reports its own failure (start_failed and friends).
func newFailure(old Status) bool {
	return old != StatusError && old != StatusStarting
}

// Kill terminates the tmux session.
func (s *Session) Kill() error {
	debuglog.Logger.Info("session kill", "id", s.ID, "title", s.Title)
	err := s.tmuxSession.Kill()
	s.mu.Lock()
	s.Status = StatusError
	s.mu.Unlock()
	return err
}

// GetStatus returns the current status (thread-safe).
func (s *Session) GetStatus() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Status
}

// SetStatus sets the status (thread-safe). Clears Acknowledged on active states.
func (s *Session) SetStatus(status Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = status
	if status == StatusRunning || status == StatusWaiting {
		s.Acknowledged = false
	}
}

// SnoozedUntil returns this session's own snooze deadline (thread-safe). The
// zero time means not snoozed. Note this is the session's *own* snooze — a
// session may also be muted by an umbrella snooze on its repo group, which
// lives in the UI layer since it isn't a property of the session.
func (s *Session) SnoozedUntil() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snoozedUntil
}

// SetSnoozedUntil sets (or, on the zero time, clears) the snooze deadline.
// Status is untouched by design.
func (s *Session) SetSnoozedUntil(until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snoozedUntil = until
}

// GroupID returns the session group this session belongs to ("" = ungrouped).
func (s *Session) GroupID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.groupID
}

// SetGroupID moves the session into a group ("" = out of every group). Memory
// only — callers persist through StateDB.SetSessionGroup.
func (s *Session) SetGroupID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groupID = id
}

// SetNoAutoGroup mirrors in memory what StateDB.SetSessionGroup, DeleteGroup
// and CreateGroupFor wrote: whether the user took this session out of a group.
func (s *Session) SetNoAutoGroup(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noAutoGroup = v
}

// SnoozeForever is the in-memory deadline of an "until I wake it" snooze. A
// far-future time rather than a flag, so every existing `until.After(now)`
// check — the precedence rule, the expiry sweep, the startup reconciliation —
// keeps treating it as live and never lapses it, without knowing it exists.
// Storage writes it as -1 (see snoozeToUnix), never as this timestamp.
var SnoozeForever = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// IsSnoozeForever reports whether a snooze deadline is the "until I wake it"
// sentinel rather than a real wake time.
func IsSnoozeForever(t time.Time) bool { return !t.Before(SnoozeForever) }

// LastAccessed returns when the user last attached to, resumed, restarted or
// otherwise acted on this session (thread-safe).
func (s *Session) LastAccessed() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.LastAccessedAt
}

// AdoptLastAccessed moves LastAccessedAt forward to t, never back. Used when
// another fleet process recorded a newer access in the row.
func (s *Session) AdoptLastAccessed(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.After(s.LastAccessedAt) {
		s.LastAccessedAt = t
	}
}

// IsSnoozed reports whether the session's own snooze is still in effect at now.
func (s *Session) IsSnoozed(now time.Time) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.snoozedUntil.IsZero() && s.snoozedUntil.After(now)
}

// GetHookStatus returns the raw hook status string (thread-safe).
func (s *Session) GetHookStatus() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hookStatus
}

// getCapturer returns the pane capturer (test override or real tmux session).
func (s *Session) getCapturer() PaneCapturer {
	if s.paneCapturer != nil {
		return s.paneCapturer
	}
	return s.tmuxSession
}

// conversationActivePastHook reports whether the Claude conversation transcript
// shows lead-turn activity that resumed after the current waiting hook — the
// out-of-pane tiebreaker for the between-bursts frame where the pane is
// indistinguishable from a finished idle prompt. Claude only; Codex has no Claude
// transcript. MUST NOT be called while holding s.mu — it does disk I/O.
func (s *Session) conversationActivePastHook() bool {
	if s.convActiveFn != nil {
		return s.convActiveFn()
	}
	s.mu.RLock()
	agentType := s.Agent
	claudeID := s.ClaudeSessionID
	projectPath := s.ProjectPath
	hookUpdatedAt := s.hookUpdatedAt
	cachePath := s.convTranscriptPath
	cacheSize := s.convTranscriptSize
	cacheMtime := s.convTranscriptMtime
	cacheTS := s.convLeadTimestamp
	s.mu.RUnlock()

	if agent.Parse(string(agentType)) != agent.Claude || claudeID == "" {
		return false
	}

	path := ClaudeTranscriptPath(claudeID, projectPath)
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}

	// Skip the full JSONL scan when the transcript is unchanged since the last read.
	// os.Stat is a cheap syscall; the scan only runs when the file actually grew.
	var last time.Time
	if path == cachePath && fi.Size() == cacheSize && fi.ModTime().Equal(cacheMtime) {
		last = cacheTS
	} else {
		var turnEnded bool
		last, turnEnded = lastLeadTranscriptTimestamp(path)
		if turnEnded {
			last = time.Time{} // the lead is parked: nothing it wrote is activity
		}
		s.mu.Lock()
		s.convTranscriptPath = path
		s.convTranscriptSize = fi.Size()
		s.convTranscriptMtime = fi.ModTime()
		s.convLeadTimestamp = last
		s.mu.Unlock()
	}
	if last.IsZero() {
		return false
	}
	// Advanced past the hook (the agent did something after the prompt fired) AND
	// still fresh (recently appending → mid-turn, not a finished-with-dropped-Stop).
	return last.After(hookUpdatedAt.Add(conversationActiveSkew)) &&
		time.Since(last) < conversationActiveWindow
}

// IsAlive checks if the tmux session exists.
func (s *Session) IsAlive() bool {
	if s.paneCapturer != nil {
		return s.paneCapturer.Exists()
	}
	return s.tmuxSession.Exists()
}

// IsAliveCached is IsAlive without the tmux shell-out: known is false when the
// session cache can't answer. Callers running on the Bubble Tea Update
// goroutine must use this — IsAlive forks `tmux has-session` on a cache miss,
// and the cache goes stale exactly when the status worker is blocked, so the
// per-tick guards were freezing the UI for half a second at a time.
func (s *Session) IsAliveCached() (alive, known bool) {
	if s.paneCapturer != nil {
		return s.paneCapturer.Exists(), true
	}
	return s.tmuxSession.ExistsCached()
}

// GetTmuxSession returns the underlying tmux session handle.
func (s *Session) GetTmuxSession() *tmux.Session {
	return s.tmuxSession
}

// MarkAccessed updates the last accessed timestamp.
func (s *Session) MarkAccessed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastAccessedAt = time.Now()
}

// Acknowledge marks the session as seen by the user.
// SetAccount repoints a live session at another Claude account. Under s.mu
// because the status worker reads Account to find Claude's status file
// (claudeWaitingFor); takes effect for the process on its next launch.
func (s *Session) SetAccount(email string) {
	s.mu.Lock()
	s.Account = email
	s.mu.Unlock()
}

func (s *Session) Acknowledge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Acknowledged = true
	if s.Status == StatusFinished {
		s.Status = StatusIdle
	}
}

// MarkUnread flags a session as needing attention again (Idle → Finished),
// the inverse of Acknowledge. Only meaningful for a session at rest.
func (s *Session) MarkUnread() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Acknowledged = false
	if s.Status == StatusIdle {
		s.Status = StatusFinished
	}
}

// IdleFor reports how long the session has shown no sign of life — the time since
// the most recent of: last hook event (agent), last pane-content change (output),
// last user access, or creation. Used to pick the most-idle sessions for
// memory-pressure hibernation. Cheap: reads in-memory timestamps only, no I/O.
func (s *Session) IdleFor() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	last := s.CreatedAt // floor: a session can't be more idle than its age
	for _, t := range []time.Time{s.hookUpdatedAt, s.lastContentChangeAt, s.LastAccessedAt} {
		if t.After(last) {
			last = t
		}
	}
	if last.IsZero() {
		return 0
	}
	return time.Since(last)
}

// HookStatus holds decoded status from a hook status file.
// Defined here to avoid import cycle with hooks package.
type HookStatus struct {
	Status      string
	SessionID   string // Claude conversation session ID
	UpdatedAt   time.Time
	UserPrompt  string
	PromptCount int
	// AgentPID is the agent process that fired the hook, or 0 when unknown (a
	// status file written before the field existed). Ownership uses it to ask
	// whether the conversation currently owning this session is still running.
	AgentPID int
	// Reason is SessionEnd's own reason ("clear", "logout", "prompt_input_exit",
	// "other"), empty on every other event. It is what separates a conversation
	// rotation from a death in session_errored; nothing here acts on it.
	Reason string
	// PromptSessionID is the conversation the user last typed into (see
	// hooks.StatusFile.PromptSessionID); Copilot ownership follows it.
	PromptSessionID string
}

// UpdateHookStatus updates the session's hook-based status.
// Returns true if the hook meaningfully changed (new status or new timestamp),
// so callers can prioritize an immediate status recomputation.
//
// resolveRotation gates the transcript I/O in sessionRotationVerdict. The worker
// passes true (it runs off the Bubble Tea Update() loop); the UI paths
// (hookChangedMsg/statusUpdateMsg) pass false so a foreign id can't block the
// render loop on disk reads — they simply defer it to the next worker cycle
// (~500ms), which adopts it.
func (s *Session) UpdateHookStatus(hs *HookStatus, resolveRotation bool) bool {
	if hs == nil {
		return false
	}

	// Ignore hooks while suspended. Killing the agent to hibernate fires a
	// SessionEnd ("dead") a beat after clearHookState(); storing it would leave a
	// stale dead hook that resurfaces the moment we resume. Resume goes through
	// Restart() (→ StatusStarting), so genuine post-resume hooks are accepted again.
	if s.GetStatus() == StatusSuspended {
		return false
	}

	// A relaunch kills the old agent, which can still fire a SessionEnd after the
	// hook state was cleared. It carries the same conversation id as the new
	// process, so only its pid tells it apart.
	// Time-bound: the rattle lands within ~2s of the kill, and an unbounded
	// pid would silence every hook from a later agent the OS hands that pid to.
	s.mu.RLock()
	retired := s.retiredPID
	recent := time.Since(s.retiredAt) < retiredHookWindow
	s.mu.RUnlock()
	if hs.AgentPID > 0 && hs.AgentPID == retired && recent {
		return false
	}

	if s.Agent == agent.Copilot && !s.copilotHookAccepted(hs) {
		return false
	}
	if s.Agent == agent.Antigravity && !s.antigravityHookAccepted(hs) {
		return false
	}

	// A Copilot that never fired a hook has no pid to retire, yet still sends a
	// SessionEnd (it carries a reason) when the relaunch kills it. Copilot fires
	// nothing at startup, so a SessionEnd before any other hook is that one.
	s.mu.RLock()
	quiet := time.Now().Before(s.relaunchQuietTo)
	s.mu.RUnlock()
	if s.Agent == agent.Copilot && quiet && hs.Reason != "" {
		return false
	}

	// Resolve ownership for a non-owner session_id BEFORE taking s.mu — the
	// rotation check reads Claude transcripts and must not run under the lock.
	// Rare path: only fires when an id we don't already own reports.
	//
	// A different Claude session_id means one of two things:
	//   - Claude rotated its session id (/clear, continue, resume, fork). A
	//     legitimate handoff: we MUST adopt the new id, or the in-memory hook
	//     freezes at the old session's last event (e.g. a stale "waiting") and
	//     the resume id / auto-name go stale.
	//   - A nested child `claude` (an eval harness spawning sub-Claudes)
	//     inherited FLEET_INSTANCE_ID. Adopting it would clobber our status and
	//     resume id, so it must be ignored.
	// sessionRotationVerdict distinguishes them from the transcripts; a persistent
	// rejection is cached so a nested child doesn't rescan them every cycle. When
	// that verdict is wrong, conversationSucceeds is what unsticks it — see the
	// negCached branch.
	var owner string
	if hs.SessionID != "" {
		s.mu.RLock()
		owner = s.ownerSessionID
		ownerPID := s.ownerPID
		forkParent := s.forkParentID
		projectPath := s.ProjectPath
		negCached := owner != "" && s.rotRejects[hs.SessionID] != nil && s.rotRejects[hs.SessionID].owner == owner
		frozenHook, frozenHookAt := s.hookStatus, s.hookUpdatedAt
		s.mu.RUnlock()
		// Copilot's and Antigravity's ownership was settled above.
		if owner != "" && hs.SessionID != owner && s.Agent != agent.Copilot && s.Agent != agent.Antigravity {
			switch {
			case forkParent != "" && owner == forkParent:
				// This session was forked (`claude --resume <parent> --fork-session`).
				// Its SessionStart hook reports the PARENT's id; the fork's own id only
				// appears once it diverges (first prompt). That first id different from
				// the parent IS this fork's own session, so adopt it directly. We can't
				// use sessionRotationVerdict here: fork transcripts carry no logicalParentUuid,
				// and they copy the parent's history verbatim (with the parent's original
				// timestamps), so the timestamp-handoff check measures the parent's whole
				// conversation length, not a handoff gap, and misses for any parent older
				// than ~10s — leaving the fork pinned to the parent id (so forking it
				// re-forks the parent). The window where we own the parent id is before
				// the fork's first turn; clearHookState() clears forkParentID so a restart
				// can't re-open it. The residual gap — a nested child `claude` that fires a
				// hook inside that sub-second pre-divergence window — is narrow enough that
				// we don't pay transcript I/O here to verify descent.
				debuglog.Logger.Info("adopting forked claude session",
					"id", s.ID, "parent", owner, "new", hs.SessionID)
			case negCached:
				// Normally this id stays rejected for the session's whole life — right
				// for a nested agent, wrong for a rotation we simply could not prove.
				// Nothing else releases the owner (an in-process rotation fires no
				// SessionEnd for the id it abandons), so ask the question the transcripts
				// cannot answer: which PROCESS is reporting? See conversationSucceeds.
				if resolveRotation && s.dueForDeadOwnerRecheck(hs.SessionID) {
					if verdict, known := conversationSucceeds(ownerPID, hs.AgentPID); known && verdict {
						debuglog.Logger.Info("adopting claude session: process says rotation",
							"id", s.ID, "old", owner, "ownerPID", ownerPID,
							"new", hs.SessionID, "newPID", hs.AgentPID,
							"frozenHookAge", time.Since(frozenHookAt).Truncate(time.Second))
						break // recovered — fall through to the adoption block below
					} else if !known && ownerConversationAbandoned(projectPath, owner, hs.SessionID) {
						// No pid on one side (a status file from an older handler). Fall back
						// to transcript silence, which cannot separate a dead owner from one
						// blocked on this very child — accepted only because the alternative
						// is staying frozen forever, and because it self-clears: the next
						// hook from the current handler records a pid.
						debuglog.Logger.Info("adopting claude session: owner transcript abandoned",
							"id", s.ID, "old", owner, "new", hs.SessionID,
							"frozenHookAge", time.Since(frozenHookAt).Truncate(time.Second))
						break // recovered — fall through to the adoption block below
					}
				}
				// Re-announce the rejection on a throttle: this branch is the steady
				// state of a session whose hook layer has gone dead, and dropping every
				// hook in silence is what made that state cost a full pipeline trace to
				// identify.
				// Check and stamp under ONE lock: the worker and the UI path both reach
				// here (app.go calls syncHookStatuses from each), so a snapshot-then-write
				// split lets both pass the interval check and log the same drop twice.
				now := time.Now()
				shouldLog := false
				s.mu.Lock()
				if r := s.rotRejects[hs.SessionID]; r != nil && now.Sub(r.loggedAt) >= rotRejectLogInterval {
					r.loggedAt = now
					shouldLog = true
				}
				s.mu.Unlock()
				if shouldLog {
					// frozenHookAge is the diagnostic: it is the age of the hook we are
					// KEEPING, not of the one we just dropped. A large value next to a
					// fresh dropped status is the signature of this failure.
					debuglog.Logger.Info("hook dropped: claude session id still rejected",
						"id", s.ID, "owner", owner, "foreign", hs.SessionID,
						"dropped", hs.Status, "frozenHook", frozenHook,
						"frozenHookAge", time.Since(frozenHookAt).Truncate(time.Second))
				}
				return false
			case !resolveRotation:
				// UI path: the rotation check reads transcripts off disk, which must not
				// block the render loop. Defer to the next worker cycle (~500ms), which
				// re-evaluates with resolveRotation=true.
				return false
			default:
				// Only a confirmed rotation (rotationYes) may proceed to the adoption
				// block below — every other verdict returns here. Keep this an explicit
				// guard, not a fall-through-by-not-returning: a stray statement after this
				// block or a reordered case must not be able to silently route an adopted
				// rotation to a no-op (the hook would stay frozen on the dead owner id).
				if v := sessionRotationVerdict(projectPath, owner, hs.SessionID); v != rotationYes {
					if v == rotationUnknown && s.bumpUndecidedRotation(owner, hs.SessionID) {
						// The rotated transcript hasn't flushed a timestamped entry yet (its
						// SessionStart hook beat the first user turn to disk). Reject WITHOUT
						// neg-caching so the next cycle re-evaluates once it flushes — neg-caching
						// here would freeze the hook on the dead owner session forever (issue #23).
						debuglog.Logger.Info("deferring undecided claude session",
							"id", s.ID, "owner", owner, "foreign", hs.SessionID)
						return false
					}
					// rotationNo (a genuine nested-child eval harness), or a pair that has
					// stayed undecidable past the retry cap (e.g. a permanently unreadable
					// owner transcript). Neg-cache so a persistent foreign id doesn't rescan
					// transcripts every cycle.
					s.negCacheRotation(owner, hs.SessionID, hs.AgentPID)
					debuglog.Logger.Info("ignoring foreign claude session",
						"id", s.ID, "owner", owner, "foreign", hs.SessionID)
					return false
				}
				debuglog.Logger.Info("adopting rotated claude session",
					"id", s.ID, "old", owner, "new", hs.SessionID)
				// proceed to the adoption block below
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Claim ownership (first hook after launch), adopt a verified rotation, or
	// no-op for the current owner. Re-validate under the write lock: the worker
	// runs syncHookStatuses WITHOUT workerMu (app.go), so it races the UI path —
	// ownership may have changed since the snapshot above. If it changed to a
	// different non-empty id, drop rather than clobber it; the next cycle
	// re-evaluates. (This re-check is load-bearing, not just defensive.)
	if hs.SessionID != "" {
		if cur := s.ownerSessionID; cur != "" && cur != owner && cur != hs.SessionID {
			debuglog.Logger.Debug("owner changed under lock; dropping hook",
				"id", s.ID, "snapshot", owner, "current", cur, "hook", hs.SessionID)
			return false
		}
		s.ownerSessionID = hs.SessionID
		s.relaunchQuietTo = time.Time{}
		// Track the process behind the owning conversation. Every hook re-stamps it,
		// so a resume that reuses the same session id under a new process is followed
		// too. 0 (a status file older than the field) is recorded as-is: "unknown"
		// must not read as "dead", and it self-clears on the next hook.
		s.ownerPID = hs.AgentPID
		// A newly owned id is no longer a rejected one. Without this, an id adopted
		// through the recovery path above would still be in the reject map, so the
		// negCached branch would fire against the wrong owner if it ever came back.
		delete(s.rotRejects, hs.SessionID)
		// Once we own an id other than the fork parent, the fork has diverged to its
		// own session — drop the parent link so it can't influence later hooks.
		if s.forkParentID != "" && hs.SessionID != s.forkParentID {
			s.forkParentID = ""
		}
	}

	changed := s.hookStatus != hs.Status || s.hookUpdatedAt != hs.UpdatedAt
	// Reset tracking when hook genuinely changes (new event or new status).
	if changed {
		s.lastContentHash = ""
		s.lastContentChangeAt = time.Time{}
		s.hookOverriddenAt = time.Time{} // allow fresh evaluation of new hook
		s.waitingPaneConfirmed = false   // re-observe the prompt before trusting a pane spinner
		s.paneFinishedFrames = 0         // a fresh hook supersedes any half-confirmed pane demotion
		s.paneFinishedFirstAt = time.Time{}
		// A non-dead hook means Claude is alive again. Re-arm the crash-dump
		// trigger so the NEXT real death gets a dump even if a prior false
		// transition (e.g. brief stale-hook flash before this fresh hook
		// landed) already consumed the once-per-life dump quota. A SessionEnd
		// (it carries a reason) is never life: Copilot reports its own as
		// "finished", since it sends the same one for /clear.
		if hs.Status != "" && hs.Status != "dead" && hs.Reason == "" {
			s.deathRecorded = false
			// Only a hook written after the load proves a new life; the
			// stale file read at startup must not lift the latch.
			if hs.UpdatedAt.After(s.loadedAt) {
				s.loadedDead = false
			}
		}
	}
	s.hookStatus = hs.Status
	// Unconditional, like hookStatus: the reason must describe the hook we are
	// holding, so a later non-SessionEnd hook clears it rather than leaving the
	// last death's reason to be attached to the next one.
	s.hookReason = hs.Reason
	s.hookUpdatedAt = hs.UpdatedAt
	if hs.SessionID != "" {
		s.ClaudeSessionID = hs.SessionID
	}
	// Owner ended — release ownership so the next Claude (resume, /clear, or an
	// in-pane relaunch) can claim it.
	if hs.Status == "dead" && hs.SessionID == s.ownerSessionID {
		s.ownerSessionID = ""
	}
	// Track user prompts for auto-naming (always update to latest).
	if hs.PromptCount > s.PromptCount {
		s.PromptCount = hs.PromptCount
		if hs.UserPrompt != "" {
			s.FirstPrompt = hs.UserPrompt
		}
	} else if hs.UserPrompt != "" && s.FirstPrompt == "" {
		s.FirstPrompt = hs.UserPrompt
	}
	return changed
}

// rotationUndecidedRetryCap bounds how many consecutive worker cycles a single
// (owner, foreign) pair may stay undecidable in sessionRotationVerdict before we give
// up and neg-cache it. The transient /clear-flush race clears in a cycle or two, so the
// happy path never approaches the cap; it only catches a pair that can never decide
// (e.g. a permanently unreadable owner transcript) and would otherwise rescan
// transcripts on every pass forever.
const rotationUndecidedRetryCap = 10

// rotRejectLogInterval throttles the "hook dropped" line for an already-rejected
// (owner, foreign) pair. The worker re-offers the same hook every fast cycle
// (~500ms), so this must not log per attempt — but the state can persist for a
// session's whole life, so it must not log only once either: debug.log rotates,
// and the one line explaining a dead hook layer is exactly the line that gets lost.
const rotRejectLogInterval = time.Minute

// bumpUndecidedRotation records that the (owner, foreign) pair was undecidable this
// cycle and reports whether to keep deferring. It returns false once the pair has been
// undecidable for rotationUndecidedRetryCap consecutive cycles, signalling the caller to
// neg-cache instead. A change of pair resets the counter.
func (s *Session) bumpUndecidedRotation(owner, foreign string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rotUndecidedOwner != owner || s.rotUndecidedForeign != foreign {
		s.rotUndecidedOwner = owner
		s.rotUndecidedForeign = foreign
		s.rotUndecidedCount = 0
	}
	s.rotUndecidedCount++
	return s.rotUndecidedCount <= rotationUndecidedRetryCap
}

// deadOwnerRecheckInterval throttles the recovery check for a rejected foreign id.
// The liveness half is a signal 0 and could run every cycle, but the fallback half
// walks two transcripts — and the state being recovered from has already lasted
// minutes by the time it is reachable at all, so a one-minute clock costs nothing
// and keeps the expensive path off the ~500ms pass.
const deadOwnerRecheckInterval = time.Minute

// dueForDeadOwnerRecheck reports whether enough time has passed to re-examine the
// rejection of foreign, stamping its clock when it does. Check and stamp under ONE
// lock: the worker calls this on every fast cycle, and a snapshot-then-write split
// would let two cycles both pass and pay the scan twice.
func (s *Session) dueForDeadOwnerRecheck(foreign string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rotRejects[foreign]
	if r == nil || now.Sub(r.checkedAt) < deadOwnerRecheckInterval {
		return false
	}
	r.checkedAt = now
	return true
}

// negCacheRotation records foreign as a confirmed non-rotation against owner, so
// future hooks for it short-circuit without rescanning transcripts, and clears any
// undecided-retry tracking for it.
func (s *Session) negCacheRotation(owner, foreign string, foreignPID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rotRejects == nil {
		s.rotRejects = make(map[string]*rotReject, 1)
	}
	now := time.Now()
	// Stamp both clocks for the NEW entry. The caller logs "ignoring foreign claude
	// session" on this same cycle, so the first negCached hit that follows would only
	// repeat it; starting the interval here makes the throttled line a pure
	// still-happening heartbeat. Per entry rather than per session, so an id rejected
	// moments after another can't inherit the previous one's spent interval — that
	// silence would land squarely in the window where a user hits `!` and files a
	// report. The recovery clock starts here for the same reason plus one of its own:
	// an id rejected this instant cannot yet show an abandoned owner.
	s.rotRejects[foreign] = &rotReject{owner: owner, foreignPID: foreignPID, loggedAt: now, checkedAt: now}
	s.rotUndecidedOwner = ""
	s.rotUndecidedForeign = ""
	s.rotUndecidedCount = 0
}

// Restart kills and recreates the tmux session with the same config.
func (s *Session) Restart() error {
	debuglog.Logger.Info("session restart", "id", s.ID, "title", s.Title)
	// Register under teardownMu: it waits out a suspend that is mid-kill, and a
	// suspend that takes the mutex after us sees the relaunch and skips its kill
	// (SuspendMarked). Registering after releasing it would leave a gap where a
	// marked suspend kills the tmux session this restart just started.
	s.teardownMu.Lock()
	s.beginRelaunch()
	s.teardownMu.Unlock()
	defer s.endRelaunch()
	// Resolve the id to resume BEFORE clearHookState() wipes the rejection state it
	// is derived from. Otherwise a session frozen on a dead conversation restarts
	// straight back into it (issue #226).
	s.adoptResolvedLaunchID("restart")
	oldAgentPID := s.resumeWaitPID()
	// Before the kill: the killed agent's SessionEnd can land the moment it dies.
	s.markRelaunchQuiet()
	// Kill old tmux session if it still exists.
	if s.tmuxSession.Exists() {
		_ = s.tmuxSession.Kill()
	}

	// Drop the previous Claude's hook state. Without this, fleet's status worker
	// can read the old file's status=dead before the new Claude has fired any
	// hook event, which flips the freshly-restarted session straight back to
	// error and triggers a misleading crash dump.
	s.clearHookState()
	s.awaitRetiredAgent(oldAgentPID, false)

	// Recreate tmux session with same config. Mutate s.tmuxSession under
	// s.mu so concurrent triggerCrashDump readers see a consistent pointer.
	newTmux := tmux.NewSession(s.Title, s.ProjectPath)
	s.mu.Lock()
	s.tmuxSession = newTmux
	s.TmuxSessionName = newTmux.Name
	s.Status = StatusStarting
	s.deathRecorded = false
	s.loadedDead = false
	s.launchResumed = s.launchWillResumeLocked()
	s.mu.Unlock()

	cmd := s.buildAgentCmd()
	if err := newTmux.Start(cmd, s.sessionEnv()...); err != nil {
		s.mu.Lock()
		s.relaunchQuietTo = time.Time{}
		s.Status = StatusError
		s.mu.Unlock()
		s.reportErrored("restart_failed", nil)
		debuglog.Logger.Error("session restart failed", "id", s.ID, "title", s.Title, "err", err)
		return err
	}

	s.mu.Lock()
	s.Status = s.initialRunStatus()
	s.consumeLaunchOverridesLocked()
	s.mu.Unlock()
	debuglog.Logger.Info("session restarted", "id", s.ID, "title", s.Title)
	return nil
}

// Relaunching reports whether a Restart or RespawnClaude is in flight. Mid
// relaunch the session already names its new tmux session, which does not
// exist yet, so anything reading liveness must leave it alone — UpdateStatus
// does, and so must code adopting another process's relaunch or suspend.
func (s *Session) Relaunching() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.relaunching > 0
}

// beginRelaunch marks the session starting and keeps UpdateStatus off it until
// endRelaunch. Between the kill and the new launch the old tmux is gone (or the
// pane is at a shell) — for up to retiredExitTimeout while a Copilot or Antigravity exits — and
// the liveness gates would read that as a crash, with a crash dump to match.
func (s *Session) beginRelaunch() {
	s.mu.Lock()
	s.relaunching++
	s.Status = StatusStarting
	s.mu.Unlock()
}

func (s *Session) markRelaunchQuiet() {
	s.mu.Lock()
	// Bounded: the killed process's SessionEnd lands within ~2s (44ms idle,
	// ~1.8s busy, measured), while a real /exit before the first prompt must
	// still read as an exit.
	s.relaunchQuietTo = time.Now().Add(retiredExitTimeout)
	s.mu.Unlock()
}

func (s *Session) endRelaunch() {
	s.mu.Lock()
	s.relaunching--
	s.mu.Unlock()
}

// adoptResolvedLaunchID promotes a healed conversation id onto ClaudeSessionID so
// the relaunch resumes it, logging when it changes anything. Must run before
// clearHookState(), which drops the rejection state ResolveLaunchID reads.
func (s *Session) adoptResolvedLaunchID(why string) {
	launchID, stale := s.ResolveLaunchID()
	if stale == "" {
		return
	}
	s.mu.Lock()
	s.ClaudeSessionID = launchID
	s.mu.Unlock()
	debuglog.Logger.Info("healed stale conversation id before relaunch",
		"id", s.ID, "title", s.Title, "why", why, "stale", stale, "resuming", launchID)
}

// RespawnClaude restarts the claude process in an existing tmux session.
func (s *Session) RespawnClaude() error {
	resuming := s.ClaudeSessionID != ""
	debuglog.Logger.Info("session respawn", "id", s.ID, "title", s.Title, "resuming", resuming)
	s.beginRelaunch()
	defer s.endRelaunch()
	// Same ordering constraint as Restart: resolve before the state is cleared.
	s.adoptResolvedLaunchID("respawn")
	oldAgentPID := s.ownerAgentPID()
	s.clearHookState()
	s.markRelaunchQuiet()
	// respawn-pane kills and relaunches in one step, leaving no gap to wait in,
	// so a Copilot or Antigravity is stopped first.
	s.awaitRetiredAgent(oldAgentPID, true)
	s.mu.Lock()
	s.Status = StatusStarting
	s.deathRecorded = false
	s.loadedDead = false
	s.launchResumed = s.launchWillResumeLocked()
	s.mu.Unlock()

	cmd := s.buildAgentCmd()
	if err := s.tmuxSession.RespawnPane(cmd, s.sessionEnv()...); err != nil {
		s.mu.Lock()
		s.retiredPID = 0 // nothing replaced the old agent; its hooks are live
		s.relaunchQuietTo = time.Time{}
		s.Status = StatusError
		s.mu.Unlock()
		s.reportErrored("respawn_failed", nil)
		debuglog.Logger.Error("session respawn failed", "id", s.ID, "title", s.Title, "err", err)
		return err
	}

	// Reset to a baseline status bar; the UI worker will re-apply with
	// active fleet theme + live state on the next tick.
	s.tmuxSession.ApplyStatusBar(tmux.StatusBarOpts{})

	s.mu.Lock()
	s.Status = s.initialRunStatus()
	s.consumeLaunchOverridesLocked()
	s.mu.Unlock()
	debuglog.Logger.Info("session respawned", "id", s.ID, "title", s.Title)
	return nil
}

// Suspend hibernates the session to free memory: it tears down the agent process
// and the whole tmux session (freeing the tmux server's pane buffers too), and
// marks the session StatusSuspended. The conversation survives — ClaudeSessionID
// is persisted, so a later Restart() resumes it via `--resume <id>`. This is the
// teardown half of Restart() with no recreate. Idempotent for an already-dead pane.
func (s *Session) Suspend() error {
	s.teardownMu.Lock()
	defer s.teardownMu.Unlock()
	// Mark suspended BEFORE tearing down tmux. The status pipeline short-circuits
	// on StatusSuspended, so a concurrent UpdateStatus can't flip the row to error
	// via its liveness gates, and UpdateHookStatus won't store the killed agent's
	// "dead" death-rattle, during teardown.
	oldStatus := s.GetStatus()
	s.SetStatus(StatusSuspended)
	return s.teardownLocked(oldStatus)
}

// MarkSuspendedIfAtRest marks the session suspended, in one step under its
// lock, if it can be suspended without losing anything: at rest (idle or
// finished), resumable (it has a conversation id), and not mid-relaunch. It
// returns the status it replaced and whether it marked. The marking is the
// half of a suspend the caller can do on the UI thread; SuspendMarked does the
// kill later.
func (s *Session) MarkSuspendedIfAtRest() (prior Status, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior = s.Status
	if !s.suspendableLocked() {
		return prior, false
	}
	s.Status = StatusSuspended
	return prior, true
}

// StatusObserved reports whether this process has checked the session's
// status itself since loading it (see statusObserved).
func (s *Session) StatusObserved() bool { return s.statusObserved.Load() }

// MarkStatusObserved records a status check this process made. UpdateStatus
// calls it; tests that seed a status directly call it to stand in for one.
func (s *Session) MarkStatusObserved() { s.statusObserved.Store(true) }

// CanSuspend reports, without acting, what MarkSuspendedIfAtRest would decide.
func (s *Session) CanSuspend() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.suspendableLocked()
}

// suspendableLocked is the one rule for "can be suspended without losing
// anything". Caller holds mu.
func (s *Session) suspendableLocked() bool {
	if s.Status != StatusIdle && s.Status != StatusFinished {
		return false
	}
	return s.ClaudeSessionID != "" && s.relaunching == 0
}

// SuspendMarked tears down a session MarkSuspendedIfAtRest marked, unless it
// has been picked back up since (a resume moves it off StatusSuspended before
// relaunching). It reports whether it suspended. prior is the status the mark
// replaced, restored if the kill fails, since the agent is then still alive.
func (s *Session) SuspendMarked(prior Status) (bool, error) {
	s.teardownMu.Lock()
	defer s.teardownMu.Unlock()
	s.mu.RLock()
	still := s.Status == StatusSuspended && s.relaunching == 0
	s.mu.RUnlock()
	if !still {
		return false, nil
	}
	return true, s.teardownLocked(prior)
}

// teardownLocked is the kill half of a suspend, for a session already marked
// StatusSuspended. Caller holds teardownMu. Restores restoreTo if the kill
// fails, since the session is still alive and must not read as suspended.
func (s *Session) teardownLocked(restoreTo Status) error {
	debuglog.Logger.Info("session suspend", "id", s.ID, "title", s.Title)
	s.mu.Lock()
	s.suspendedPID, s.suspendedAt = s.ownerPID, time.Now()
	s.mu.Unlock()
	s.clearHookState()
	if s.tmuxSession.Exists() {
		if err := s.tmuxSession.Kill(); err != nil {
			// The agent lives on: its hooks must not be dropped as a death rattle.
			s.mu.Lock()
			s.retiredPID = 0
			s.mu.Unlock()
			s.SetStatus(restoreTo)
			debuglog.Logger.Error("session suspend: kill failed", "id", s.ID, "title", s.Title, "err", err)
			return err
		}
	}
	return nil
}

// GetClaudeSessionID returns the captured resume id (thread-safe). Empty until the
// agent's first SessionStart hook records it.
func (s *Session) GetClaudeSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ClaudeSessionID
}

// ResolveLaunchID returns the conversation id this session should resume — for a
// fork, a restart, or a resume — plus the stale id it replaced when one was healed
// ("" when nothing was wrong). Read-only: the session itself heals through
// UpdateHookStatus.
//
// Normally the answer is just ClaudeSessionID. It is not when a foreign id is
// rejected against the current owner: the pane may be in that other conversation
// while ClaudeSessionID still names the one we froze on, and relaunching a dead id
// silently reopens a conversation the user stopped working in an hour ago (issue
// #226).
//
// This duplicates the rule in UpdateHookStatus's negCached branch on purpose, and
// not for the reason it might look like — the worker does re-evaluate on its own,
// since syncHookStatuses re-offers the last cached hook every cycle whether or not
// a new one fired. What it buys is the gap: the recovery runs on a one-minute clock,
// and a key pressed inside that window would otherwise launch the stale id. Restart
// has a second reason — clearHookState() wipes the rejection state, so by the time
// buildAgentCmd runs the evidence is gone. Both callers must resolve BEFORE that.
//
// May do transcript I/O (the no-pid fallback). Call it off the Bubble Tea Update loop.
func (s *Session) ResolveLaunchID() (launchID, healedFrom string) {
	s.mu.RLock()
	stored, owner, ownerPID := s.ClaudeSessionID, s.ownerSessionID, s.ownerPID
	projectPath := s.ProjectPath
	// Pick the rejection standing against the current owner. Several can, when an
	// eval harness has been spawning sub-agents, so prefer one reported by the
	// owner's own process — that is a rotation by identity, where the others are
	// merely other processes. Map order is random, so without this tie-break the
	// launch id would vary run to run.
	var rejected string
	var rejectedPID int
	for foreign, r := range s.rotRejects {
		if r.owner != owner {
			continue
		}
		if rejected == "" || (r.foreignPID == ownerPID && ownerPID > 0) {
			rejected, rejectedPID = foreign, r.foreignPID
		}
	}
	s.mu.RUnlock()

	// Only a rejection standing against the id we are about to launch says anything.
	// (`stored != owner` also covers owner == "": a rejection implies a non-empty
	// owner, and negCacheRotation is only ever reached with foreign != owner, so
	// `rejected == stored` cannot happen here.)
	if rejected == "" || stored != owner {
		return stored, ""
	}
	if succeeds, known := conversationSucceeds(ownerPID, rejectedPID); known {
		if !succeeds {
			return stored, "" // another live process — a nested agent, not our successor
		}
		return rejected, stored
	}
	if !ownerConversationAbandoned(projectPath, owner, rejected) {
		return stored, ""
	}
	return rejected, stored
}

// clearHookState drops the previous Claude process's hook state — both the
// in-memory cache and the on-disk status file at
// ~/.config/fleet/hooks/<id>.json. Called before relaunching Claude so the
// worker doesn't trust the dead Claude's last hook ("dead", "waiting", etc.)
// during the gap between tmux respawn and the new Claude's first hook event.
func (s *Session) clearHookState() {
	s.mu.Lock()
	s.resetHookStateLocked()
	s.mu.Unlock()
	hookFile := filepath.Join(hooks.GetHooksDir(), s.ID+".json")
	if err := os.Remove(hookFile); err != nil && !os.IsNotExist(err) {
		debuglog.Logger.Warn("session: clear hook file failed", "id", s.ID, "path", hookFile, "err", err)
	}
}

// resetHookStateLocked is clearHookState's in-memory half. Caller holds s.mu.
func (s *Session) resetHookStateLocked() {
	s.hookStatus = ""
	s.hookReason = ""
	s.hookUpdatedAt = time.Time{}
	s.hookOverriddenAt = time.Time{}
	s.claudeWaiting = ""
	s.claudeBumpedFrom = ""
	s.ownerSessionID = ""
	if s.ownerPID > 0 {
		s.retiredPID, s.retiredAt = s.ownerPID, time.Now()
	}
	s.ownerPID = 0
	// Drop the rejections along with the owner they were judged against — and with
	// them both clocks, so a restart re-arms the "hook dropped" line instead of
	// inheriting a spent interval. Callers that need the rejection state must read it
	// BEFORE calling this (see Restart/RespawnClaude → ResolveLaunchID).
	s.rotRejects = nil
	// Clear the fork parent link too. Restart()/RespawnClaude() call this without
	// going through Start() (the only place forkParentID is set), so without this an
	// un-diverged fork that resumes the parent id would re-claim owner==forkParent on
	// its next SessionStart and re-arm the unconditional fork-adoption branch — the
	// next foreign hook (incl. a nested child) would then be force-adopted.
	s.forkParentID = ""
}

// SeedStableContent primes the stale-running-hook check for an observer that
// sees the pane once — a one-shot CLI process — rather than across ticks.
//
// The TUI's worker concludes a "running" hook is stale once the pane has looked
// the same for >10s with no tmux activity (applyHookRunning). It learns "looked
// the same" by watching; a one-shot process never watches, so an interrupted
// turn (Esc fires no Stop hook) would read running forever. since is tmux's own
// window_activity — the last time the pane produced output — which is the same
// fact recorded by tmux, and the rule already defers to it.
//
// Only for a "running" hook. In the waiting path the same clock means "content
// changed recently", and seeding it there would flip a fresh prompt to running.
func (s *Session) SeedStableContent(rawPane string, since time.Time) {
	if rawPane == "" || since.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hookStatus != "running" {
		return
	}
	s.lastContentHash = hashContent(normalizeForHash(rawPane))
	s.lastContentChangeAt = since
}

// AdoptExternalRelaunch points the session at a tmux session another fleet
// process launched for it — `fleet restart` or `fleet resume` from the CLI —
// so this process stops reading the dead one and calling it an error (and a
// user pressing r here doesn't start a second agent on the same conversation).
//
// The old agent's hook state is dropped from memory, as a relaunch here would.
// Unlike clearHookState the status file is left alone: the relaunching process
// already removed the old one, and by now the file may be the new agent's.
//
// The status restarts at starting, as after a relaunch here; the next pass
// reads the new pane. The row's own status is no guide — this process's worker
// may already have written "error" into it.
func (s *Session) AdoptExternalRelaunch(tmuxName, claudeSessionID string) {
	ts := tmux.ReconnectSession(tmuxName, s.Title, s.ProjectPath)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tmuxSession = ts
	s.TmuxSessionName = tmuxName
	s.Status = StatusStarting
	s.deathRecorded = false
	s.loadedDead = false
	if claudeSessionID != "" {
		s.ClaudeSessionID = claudeSessionID
	}
	s.resetHookStateLocked()
}

// AdoptExternalSuspend records that another fleet process suspended the
// session (`fleet suspend`): its tmux is gone on purpose, so the status
// pipeline must leave it alone rather than report a crash.
func (s *Session) AdoptExternalSuspend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = StatusSuspended
	s.resetHookStateLocked()
}

// UpdateStatus detects the session status from pane content.
func (s *Session) UpdateStatus() {
	log := debuglog.Logger.With("session", s.ID, "title", s.Title)
	oldStatus := s.GetStatus()

	// Suspended is a terminal resting state we entered on purpose (tmux killed to
	// free memory). Its tmux is gone, so the liveness gates below would flip it to
	// error and write a spurious crash dump every cycle. Leave it untouched until a
	// resume (Restart) moves it to StatusStarting.
	if oldStatus == StatusSuspended {
		return
	}
	s.mu.RLock()
	relaunching := s.relaunching > 0
	s.mu.RUnlock()
	if relaunching {
		return
	}
	defer s.MarkStatusObserved()

	if !s.IsAlive() {
		s.SetStatus(StatusError)
		log.Debug("status: not alive", "old", oldStatus, "new", StatusError)
		s.triggerCrashDump("tmux_gone")
		if newFailure(oldStatus) {
			// No exitProps here. We are on this branch because the tmux session is
			// gone, so PaneDeadInfo would shell out to a server that cannot answer
			// for it and return ok=false every time — a guaranteed-nil result bought
			// with an uncached, 2s-capped `list-panes`. That is affordable per
			// session and ruinous in the case this whole feature exists to explain:
			// the shared tmux server being OOM-killed takes every session down at
			// once, so one heavy pass would pay it dozens of times over, against a
			// 90s workerStallThreshold — freezing every status at the moment the
			// user most wants to read them.
			s.reportErrored("tmux_gone", nil)
		}
		return
	}

	// Check if the pane's process has died (tmux alive but process crashed).
	if s.getCapturer().IsPaneDead() {
		s.SetStatus(StatusError)
		log.Debug("status: pane dead", "old", oldStatus, "new", StatusError)
		s.triggerCrashDump("pane_dead")
		if newFailure(oldStatus) {
			s.reportErrored("pane_dead", s.exitProps())
		}
		return
	}
	s.clearLoadedDeadIfPaneOnlyDeath()
	s.refreshInputDraft()

	// Hook fast path: hooks are authoritative as long as the session is alive.
	// No time-based expiry — IsAlive/IsPaneDead above handle stale scenarios.
	s.mu.RLock()
	hookStatus := s.hookStatus
	// Snapshotted with the status, not re-read later: hookStatus is what selects
	// the death branch below, and between this read and that branch the hook path
	// runs CapturePane and (rarely) a transcript walk. UpdateHookStatus writes
	// from the UI goroutine as well as the worker, so a hook landing in that
	// window would otherwise pair a stale "dead" with a newer hook's reason — and
	// /clear fires SessionEnd then SessionStart back to back, so the reading that
	// would be lost is exactly the rotation exit_reason exists to name.
	hookReason := s.hookReason
	hookAge := time.Since(s.hookUpdatedAt)
	hasHook := hookStatus != "" && !s.hookUpdatedAt.IsZero()
	s.mu.RUnlock()

	// Codex status is hook-driven, but we do NOT run Claude's pane heuristics on
	// it. Codex's pane is authoritative when it shows a definite state: its hooks
	// are incomplete (a wait/approval prompt and a permission approval both fire
	// no hook), so the latest hook can be stale. A working footer (paneRunning)
	// or a wait prompt (paneWaiting) overrides the hook; only an at-rest pane
	// lets the hook decide running/finished/idle. With no hook at all, an at-rest
	// pane settles to idle.
	//
	// OpenCode is purely plugin-driven: its status plugin reports running/waiting/
	// finished authoritatively for the root session (sub-agents are filtered out),
	// including the waiting→running transition after a permission reply, so the
	// hook is always trusted and no pane scraping is needed. Before the first
	// event there is no hook — the session sits idle at its prompt.
	if s.Agent == agent.OpenCode {
		if !hasHook {
			if oldStatus != StatusIdle {
				s.SetStatus(StatusIdle)
				log.Info("status changed (opencode no-hook)", "old", oldStatus, "new", StatusIdle)
			}
			return
		}
		s.applyHookStatus(oldStatus, hookStatus, hookReason, log)
		return
	}

	if s.Agent == agent.Copilot {
		s.updateCopilotStatus(oldStatus, hasHook, hookStatus, hookReason, log)
		return
	}

	if s.Agent == agent.Antigravity {
		s.updateAntigravityStatus(oldStatus, hasHook, hookStatus, log)
		return
	}

	if s.Agent == agent.Codex {
		s.updatePaneLedStatus("codex", oldStatus, hasHook, hookStatus, hookReason, codexPaneWaiting, codexPaneRunning, nil, log)
		return
	}

	if hasHook {
		s.updateStatusFromHook(oldStatus, hookStatus, hookReason, hookAge, log)
		return
	}

	s.updateStatusFromPane(oldStatus, log)
}

// applyHookStatus maps an authoritative hook/plugin status string
// (running/waiting/finished/dead) onto the session, honoring the acknowledged
// flag (finished→idle once acknowledged) and triggering a crash dump on dead.
// Used by Codex, Copilot and Antigravity (when the pane is at rest, the hook
// decides; Copilot and Antigravity also for "dead" once the pane is back at a
// shell) and OpenCode (which is purely plugin-driven with no pane fallback).
func (s *Session) applyHookStatus(oldStatus Status, hookStatus, hookReason string, log *slog.Logger) {
	hookSaysDead := false
	errReason := ""
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch hookStatus {
		case "running":
			s.Status = StatusRunning
			s.Acknowledged = false
		case "waiting":
			s.Status = StatusWaiting
			s.Acknowledged = false
		case "finished":
			if s.Acknowledged {
				s.Status = StatusIdle
			} else {
				s.Status = StatusFinished
			}
		case "error":
			// A recoverable in-session error (OpenCode session.error) that didn't
			// kill the pane. Self-corrects on the next running/finished hook.
			s.Status = StatusError
			s.Acknowledged = false
			errReason = "agent_error"
		case "dead":
			s.Status = StatusError
			hookSaysDead = true
			errReason = "hook_dead"
		}
		if s.Status != oldStatus {
			log.Info("status changed (agent hook)", "old", oldStatus, "new", s.Status, "hookStatus", hookStatus)
		}
	}()

	if hookSaysDead {
		s.triggerCrashDump("hook_dead")
	}
	if errReason != "" && newFailure(oldStatus) {
		// hookReason, not s.hookReason: it was read with the hookStatus that chose
		// this branch, so the two can only ever describe the same hook.
		s.reportErrored(errReason, map[string]string{"exit_reason": hookReason})
	}
}

// updateStatusFromHook applies hook-based status with pane overrides.
func (s *Session) updateStatusFromHook(oldStatus Status, hookStatus, hookReason string, hookAge time.Duration, log *slog.Logger) {
	// Capture pane once for content change detection and pane-based overrides.
	var paneContent string
	var paneStatus Status
	if content, err := s.getCapturer().CapturePane(); err == nil {
		paneContent = StripANSI(content)
		paneStatus = detectStatus(paneContent, log)
	}

	// Out-of-pane tiebreaker: a between-bursts frame (the agent is working but its
	// activity line is momentarily gone, so the persistent ❯ box reads as a finished
	// idle prompt) can't be told from a real finish by pane content alone. Consult
	// the transcript. Read here, before the lock — conversationActivePastHook does
	// disk I/O and must not run under s.mu. Gated tightly so it's a rare read.
	convActive := false
	switch hookStatus {
	case "waiting":
		// Stale waiting hook (a granted permission / answered question fires no resume
		// hook) where the pane doesn't structurally confirm a prompt — either an idle ❯
		// box (StatusFinished) or nothing matched ("") because the activity line was
		// pushed out of the detection window. The transcript decides whether the turn
		// resumed. Exclude paneStatus==waiting (a real prompt on screen) and ==running
		// (the pane already flips it) so genuine prompts never read the transcript.
		if paneStatus != StatusRunning && paneStatus != StatusWaiting {
			convActive = s.conversationActivePastHook()
		}
	case "finished":
		// Stale finished hook (e.g. a SessionStart/resume that kicked off one long
		// turn, no Stop since) about to demote a still-running session on an idle/
		// ambiguous frame. Gate on oldStatus==running so a genuinely-finished session
		// (already settled) never reads the transcript every round-robin cycle; the
		// gate is self-sustaining — keeping it running across between-bursts frames
		// keeps oldStatus running, so a live turn can't be demoted by one bad frame.
		if oldStatus == StatusRunning && paneStatus != StatusRunning && paneStatus != StatusWaiting {
			convActive = s.conversationActivePastHook()
		}
	}

	// Claude's own word that it is blocked on the user (see claude_proc_status.go).
	// Read before the lock like the transcript: one small file, keyed by pid.
	claudeWaiting := ""
	if hookStatus != "dead" {
		claudeWaiting = s.claudeWaitingFor()
	}

	hookSaysDead := false
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		// Claude's file has stopped saying waiting: hand back the status it
		// overrode, so the hook and pane below start from their own verdict.
		if claudeWaiting == "" && s.claudeBumpedFrom != "" {
			if s.Status == StatusWaiting {
				s.Status = s.claudeBumpedFrom
				s.Acknowledged = s.claudeBumpedFrom == StatusIdle
			}
			s.claudeBumpedFrom = ""
		}

		switch hookStatus {
		case "running":
			s.applyHookRunning(oldStatus, paneContent, paneStatus, log)
		case "waiting":
			s.applyHookWaiting(paneContent, paneStatus, convActive, log)
		case "finished":
			s.applyHookFinished(paneStatus, convActive, log)
		case "dead":
			s.lastContentHash = ""
			s.lastContentChangeAt = time.Time{}
			s.Status = StatusError
			hookSaysDead = true
		}

		// Applied last, over whatever the hook and pane concluded: when Claude
		// says it is waiting on the user, it is. This covers the gaps where
		// fleet's own signals disagree with the screen — a waiting hook
		// overridden to finished before the prompt rendered, or a queued
		// message's running hook masking an open question. It only ever adds
		// waiting; the latches the apply* functions set stay in place, so once
		// Claude stops saying so the pane takes over exactly as before.
		if hookSaysDead {
			claudeWaiting = ""
		}
		s.claudeWaiting = claudeWaiting
		if claudeWaiting != "" && s.Status != StatusWaiting {
			s.claudeBumpedFrom = s.Status
			s.Status = StatusWaiting
			s.Acknowledged = false
			if oldStatus != StatusWaiting {
				log.Info("claude's status file says waiting, overriding", "waitingFor", claudeWaiting, "hookStatus", hookStatus, "paneStatus", paneStatus)
			}
		}

		if s.Status != oldStatus {
			log.Info("status changed (hook)", "old", oldStatus, "new", s.Status, "hookStatus", hookStatus, "hookAge", hookAge.Round(time.Millisecond))
		}
	}()

	if hookSaysDead {
		s.triggerCrashDump("hook_dead")
		if newFailure(oldStatus) {
			// The snapshot taken with hookStatus, as in applyHookStatus above.
			s.reportErrored("hook_dead", map[string]string{"exit_reason": hookReason})
		}
	}
}

// applyHookRunning handles hook status "running" with content stability detection.
// Must be called with s.mu held.
func (s *Session) applyHookRunning(oldStatus Status, paneContent string, paneStatus Status, log *slog.Logger) {
	// If this stale "running" hook was already overridden to finished/idle,
	// preserve that decision. A new hook (different timestamp) resets the flag
	// via UpdateHookStatus, allowing fresh evaluation.
	//
	// Without this guard, every pane-content change (survey popups, cursor
	// blinks, scrollback redraws) resets Status=Running at the top of this
	// function and clears Acknowledged, causing idle ↔ running ↔ finished
	// oscillation on stale hooks where no Stop event ever fires (e.g. slash
	// commands, session survey popup).
	//
	// Escape: if pane shows an active running indicator, Claude genuinely
	// resumed (sub-agent output burst, or user-initiated work before a new
	// hook landed). Clear the override and fall through to the normal path so
	// the stability heuristic can re-engage if Claude stops again — otherwise
	// the session would be stuck at Running forever until the next hook.
	//
	// The latch also follows a prompt on screen, both ways. A prompt appearing
	// after the override latched finished recovers to waiting; a prompt the
	// override latched as waiting that leaves the screen for an idle box (Esc
	// on the question) settles to finished — answering it resumes the agent,
	// which the running escape above already covers.
	//
	// Only a prompt shown by its layout counts (paneShowsPromptStructurally): the
	// text fallback matches approval wording left in scrollback, and a running
	// hook is otherwise never overridden to waiting by the pane.
	promptOnScreen := paneStatus == StatusWaiting && paneShowsPromptStructurally(paneContent, log)
	if !s.hookOverriddenAt.IsZero() && s.hookOverriddenAt.Equal(s.hookUpdatedAt) {
		switch {
		case paneStatus == StatusRunning:
			s.hookOverriddenAt = time.Time{}
			s.lastContentHash = ""
			s.lastContentChangeAt = time.Time{}
			log.Info("overridden running hook but pane shows running, resuming")
			// fall through to normal running path
		case promptOnScreen:
			if s.Status != StatusWaiting {
				log.Info("overridden running hook but pane shows waiting prompt, recovering to waiting")
			}
			s.Status = StatusWaiting
			s.Acknowledged = false
			return
		case paneStatus == StatusFinished && s.Status == StatusWaiting:
			s.Status = StatusFinished
			log.Info("overridden running hook: prompt left the screen, settling to finished")
			return
		default:
			return // preserve whatever state the stability override concluded
		}
	}

	s.Status = StatusRunning
	s.Acknowledged = false

	// Do NOT override to waiting here — pane detection can false-positive on
	// approval pattern strings (e.g. "(Y/n)") in code diffs or conversation text.
	// When hooks say running, trust them. Real permission prompts trigger a
	// PermissionRequest hook within milliseconds, so applyHookWaiting handles it.
	// Team/sub-agent waiting is caught by applyHookFinished (stale parent Stop).

	if paneContent == "" {
		return
	}

	// Content change detection: if content is stable >10s, Claude likely stopped.
	// Unlike the waiting path, this override is NOT given the transcript tiebreaker
	// (conversationActivePastHook): it already requires 10s of hash-stable content
	// AND defers to a fresh tmux window_activity below, so a single between-bursts
	// frame with the activity line missing can't trip a false finished here.
	hash := hashContent(normalizeForHash(paneContent))
	if hash != s.lastContentHash {
		s.lastContentHash = hash
		s.lastContentChangeAt = time.Now()
	} else if !s.lastContentChangeAt.IsZero() && time.Since(s.lastContentChangeAt) > 10*time.Second {
		// Don't flag as stale if tmux reports recent activity (hash normalization
		// may strip the changing content, but tmux still sees raw output).
		if s.tmuxSession != nil {
			if activity, ok := s.tmuxSession.GetActivity(); ok {
				if time.Since(time.Unix(activity, 0)) < 10*time.Second {
					return // activity recent, trust the hook
				}
			}
		}
		// Don't override if pane detection sees running indicators (spinner,
		// whimsical activity). During extended thinking, normalizeForHash strips
		// the whimsical line so the hash stabilizes, but the line is still
		// visible — trust the pane over the stability heuristic.
		if paneStatus == StatusRunning {
			return
		}
		// Content stable >10s while hook says running — hook is stale.
		//
		// A prompt structurally on screen wins over finished. The newest hook
		// isn't always the truth: a message typed while an AskUserQuestion is
		// open is queued, and queueing fires UserPromptSubmit, so a running hook
		// lands AFTER the PermissionRequest and masks it while nothing runs.
		// The "never override running to waiting" rule above guards a FRESH
		// running hook against approval text in scrollback; this one has
		// already been ruled stale, and the only other answer is finished.
		// Even so, only a structural prompt counts (promptOnScreen), never
		// the approvalPatterns text fallback.
		if promptOnScreen {
			s.Status = StatusWaiting
			s.hookOverriddenAt = s.hookUpdatedAt
			log.Info("content stable >10s, hook says running, but pane shows a prompt — waiting",
				"stableSince", s.lastContentChangeAt.Format(time.TimeOnly))
			return
		}
		// Preserve idle if already acknowledged (don't bounce back to finished).
		if oldStatus == StatusIdle {
			s.Status = StatusIdle
			s.Acknowledged = true
		} else {
			s.Status = StatusFinished
		}
		// Memoize the override so subsequent ticks don't re-run this logic and
		// reset Status=Running at the top on every pane-content change.
		s.hookOverriddenAt = s.hookUpdatedAt
		log.Info("content stable >10s, hook says running, assuming finished",
			"stableSince", s.lastContentChangeAt.Format(time.TimeOnly))
	}
}

// applyHookWaiting handles hook status "waiting" with content change detection.
// convActive is the pre-computed transcript tiebreaker (see conversationActivePastHook);
// it is only meaningful when paneStatus == StatusFinished.
// Must be called with s.mu held.
func (s *Session) applyHookWaiting(paneContent string, paneStatus Status, convActive bool, log *slog.Logger) {
	// If this hook was already overridden by pane detection (stale hook),
	// skip re-evaluation. A new hook (different timestamp) resets the flag.
	// The pane stays authoritative for this stale hook: a running spinner means
	// the user approved and Claude resumed (no hook fires for a permission
	// grant), and an idle prompt means the turn finished. Handling both keeps a
	// stale overridden-waiting hook from staying pinned to the last "running" it
	// saw — e.g. when the real Stop hook was dropped after a session-id rotation.
	if !s.hookOverriddenAt.IsZero() && s.hookOverriddenAt.Equal(s.hookUpdatedAt) {
		// The override latches: once hookOverriddenAt is set on a finished frame, no new
		// hook fires on a permission grant, so without this we'd keep settling finished
		// for the rest of the turn — even if convActive was only momentarily false on the
		// frame that latched it (resumed lead entry not yet flushed, or within the skew).
		// Re-check the transcript tiebreaker first: if the lead turn has since advanced
		// past the hook, the turn resumed and we recover to running (convActive is
		// recomputed every tick).
		if convActive {
			s.Status = StatusRunning
			s.Acknowledged = false
			log.Info("overridden waiting hook but transcript active past hook — resuming")
			return
		}
		switch paneStatus {
		case StatusRunning:
			s.Status = StatusRunning
			s.Acknowledged = false
			log.Info("overridden waiting hook but pane shows running, resuming")
		case StatusWaiting:
			// A real permission prompt is structurally on screen now. The latch was set
			// on an earlier finished/running frame of this same stale hook, but the agent
			// is genuinely blocked — the pane stays authoritative for a stale waiting hook
			// (see above), so recover to waiting instead of staying pinned to the last
			// running we saw. Without this case the switch matched nothing and returned,
			// leaving a genuine prompt stuck showing running when a missed session-id
			// rotation froze the hook so no fresh hook ever reset the latch (issue #23).
			s.Status = StatusWaiting
			s.Acknowledged = false
			log.Info("overridden waiting hook but pane shows waiting prompt, recovering to waiting")
		case StatusFinished:
			if s.Acknowledged {
				s.Status = StatusIdle
			} else {
				s.Status = StatusFinished
			}
			// Match the non-overridden settle below: reset content tracking so a
			// later waiting hook measures change from a clean baseline.
			s.lastContentHash = ""
			s.lastContentChangeAt = time.Time{}
			log.Info("overridden waiting hook but pane shows idle prompt, settling to finished")
		}
		return
	}

	// Hook says waiting — trust hooks unless pane clearly shows idle prompt.
	//
	// Why we allow pane override for finished only:
	// - detectWaiting runs before detectFinished in the detection pipeline,
	//   so a real permission prompt yields paneStatus=StatusWaiting, not StatusFinished.
	//   The "❯ 1. Yes" false-positive concern is already handled by detection order.
	// - waiting→running is NOT overridden (stale spinner text can false-positive)
	// - If user approves, UserPromptSubmit hook fires within milliseconds
	// - If user interrupts/escapes, no hook fires — pane override catches this
	// - Content change detection below handles the gap if hooks are delayed
	if paneStatus == StatusFinished {
		if convActive {
			// Pane reads as a finished idle prompt, but the transcript shows the lead
			// turn still appending past this waiting hook — modern Claude keeps the ❯
			// input box on screen while working, and this is a between-bursts frame
			// where the activity line is momentarily gone. Stay running; do NOT set
			// hookOverriddenAt so each tick re-evaluates until the turn truly ends.
			s.Status = StatusRunning
			s.Acknowledged = false
			log.Info("hook=waiting, pane idle, but transcript active past hook — staying running")
			return
		}
		// Pane shows idle prompt — user is no longer being prompted.
		// Preserve idle if already acknowledged to prevent finished↔idle oscillation.
		if s.Acknowledged {
			s.Status = StatusIdle
		} else {
			s.Status = StatusFinished
		}
		s.lastContentHash = ""
		s.lastContentChangeAt = time.Time{}
		s.hookOverriddenAt = s.hookUpdatedAt // prevent re-evaluation of this stale hook
		log.Info("hook says waiting but pane shows idle prompt, overriding to finished")
		return
	}

	// NOTE: window_activity is NOT used here — sub-agents produce output continuously
	// while the permission prompt sits at the bottom, so activity > hookUpdatedAt is
	// always true during agent team work. Content hash change detection below is the
	// correct mechanism for waiting→running (it detects actual pane content changes).

	s.Status = StatusWaiting
	s.Acknowledged = false

	// Out-of-pane resume signal. The pane shows no running spinner (the activity line
	// was pushed out of the detection window by queued messages / long output) AND the
	// normalized content hash is stable (the spinner is stripped), so neither flip
	// below can fire — yet the transcript's LEAD turn has advanced past this waiting
	// hook and is still fresh. The user approved/answered and the lead resumed (no
	// resume hook fires on a permission grant). Flip to running. Unlike window_activity
	// (deliberately unused here — a sub-agent keeps it fresh during a genuine prompt),
	// the LEAD-only transcript stays static while the lead is truly blocked. Don't set
	// hookOverriddenAt: re-evaluate each tick until a real hook lands or it goes stale.
	if convActive {
		s.Status = StatusRunning
		log.Info("hook=waiting but transcript advanced past hook — assuming running")
		return
	}

	if paneContent == "" {
		return
	}

	// Content change detection: if content changed since waiting started, user acted.
	hash := hashContent(normalizeForHash(paneContent))

	// Decide whether a pane=running signal can be trusted to flip waiting→running.
	// The permission prompt may still be painting when its hook fires, and during
	// that window detectStatus reads the streaming spinner as running (the menu's
	// "Esc to cancel" footer hasn't rendered yet). A just-fired waiting hook with a
	// pane spinner is therefore the prompt rendering, NOT Claude resuming — the user
	// hasn't approved yet.
	//
	// The reliable "the prompt has finished painting" signal is detectStatus itself
	// returning StatusWaiting (the menu is structurally on screen). Once we've seen
	// that for this hook, a later pane=running means the menu went away → the user
	// approved → trust it. The render speed no longer matters: we wait for the actual
	// prompt, not a fixed timer. The time backstop only covers prompts detection never
	// confirms structurally and genuinely stale waiting hooks, so neither a slow render
	// nor the hook ts's whole-second granularity can pin the wrong status.
	if paneStatus == StatusWaiting {
		s.waitingPaneConfirmed = true
	}
	trustPane := s.waitingPaneConfirmed || time.Since(s.hookUpdatedAt) > waitingHookRenderBackstop
	if s.lastContentHash == "" {
		// First tick in waiting state — save baseline hash.
		// Don't set lastContentChangeAt here — it should only be set on actual
		// content changes, otherwise the cooldown triggers falsely on the next tick.
		s.lastContentHash = hash
		// Still trust the pane if it shows an active running indicator — the
		// user may have approved and Claude started working immediately.
		// normalizeForHash strips spinner lines so the hash can appear stable
		// even while Claude is actively working; without this the TUI stays in
		// waiting for multiple ticks. Gated on trustPane so the permission
		// prompt's own render spinner can't trip this before the prompt is seen.
		if paneStatus == StatusRunning && trustPane {
			s.Status = StatusRunning
			s.lastContentChangeAt = time.Now()
		}
	} else if hash != s.lastContentHash {
		// Content changed — refresh hash so the next tick measures from the new baseline.
		s.lastContentHash = hash
		// If pane still structurally shows a waiting prompt (e.g. the user is
		// navigating Claude's AskUserQuestion dialog with arrow/Tab keys, which
		// mutates checkbox/cursor cells without leaving the prompt), keep
		// status=waiting. The override below assumes hash drift means "user
		// approved and Claude resumed", but that's wrong when the prompt is
		// still on screen. Don't bump lastContentChangeAt either — that would
		// extend the running cooldown for every keystroke.
		if paneStatus == StatusWaiting {
			return
		}
		// Pane no longer confirms waiting — user likely approved/escaped.
		// Transition to running (approval is the most common action).
		// Hooks will correct to the right status within milliseconds.
		s.lastContentChangeAt = time.Now()
		s.Status = StatusRunning
		log.Info("content changed while waiting, assuming running")
	} else if !s.lastContentChangeAt.IsZero() && time.Since(s.lastContentChangeAt) < 15*time.Second {
		// Content recently changed — stay running to prevent flicker.
		// Claude outputs in bursts; between bursts the hash is the same for a tick,
		// causing oscillation back to waiting. The 15s cooldown covers burst gaps.
		s.Status = StatusRunning
	} else if paneStatus == StatusRunning && trustPane {
		// Content hash is stable (normalizeForHash strips spinner/whimsical lines)
		// and cooldown expired, but pane detection sees an active running indicator
		// (spinner char or whimsical activity). Trust the pane — Claude is working.
		// Self-correcting: a Stop hook or idle prompt will override when done.
		// Gated on trustPane: before the permission prompt has been seen on screen,
		// a stable-hash spinner is the prompt still rendering, not a resumed session.
		s.Status = StatusRunning
		s.lastContentChangeAt = time.Now()
	}
}

// finishedHoldMaxAge bounds how long after a finished hook the activity-bridge below
// may hold a stale state. Long enough to cover a post-finish render burst, short enough
// that a background agent keeping window_activity fresh can't pin the status forever.
const finishedHoldMaxAge = 5 * time.Second

// waitingHookRenderBackstop bounds how long applyHookWaiting waits to observe the
// permission prompt on screen (detectStatus == StatusWaiting) before falling back to
// trusting a pane=running signal. The prompt being seen is the primary gate; this is
// the safety net for prompts detection never structurally confirms and for genuinely
// stale waiting hooks. Sized so a normally-rendered prompt is always observed first,
// leaving render speed and the hook ts's whole-second granularity unable to flip the
// status prematurely.
const waitingHookRenderBackstop = 5 * time.Second

// paneFinishedConfirmFrames is how many consecutive finished readings the pane
// must give before a running session with no hook data is demoted. Two: the
// frame this guards against is a single repaint, and anything higher would delay
// every genuine finish for no further protection.
const paneFinishedConfirmFrames = 2

// paneFinishedConfirmDelay is the minimum time that must separate the first
// finished reading from the demotion. Counting readings alone is not enough,
// because a reading is not the same thing as a frame: statusWorkerCycle runs on
// its 500ms ticker OR on any statusTrigger kick (a hook change on any session,
// attach exit, reload-all), and tmux.Session.CapturePane serves a 400ms cache
// verbatim — with fewer than two active sessions seedActiveCaptures does not even
// re-capture. Two cycles inside that window therefore read the SAME pane, and a
// bare count would confirm one blink against itself.
//
// Matched to tmux's captureCacheTTL so the confirming reading is provably a fresh
// capture. It costs nothing in practice: the fast pass is 500ms, so a genuine
// finish still lands on the next pass.
const paneFinishedConfirmDelay = 400 * time.Millisecond

// conversationActiveWindow bounds how recent the last lead-conversation transcript
// entry must be for conversationActivePastHook to count the agent as actively
// working. Sized above the longest observed gap between lead entries during silent
// thinking/tool stretches (~80s) so a live agent is never read as finished, while a
// genuinely dropped Stop hook settles to finished once the transcript ages past it.
const conversationActiveWindow = 120 * time.Second

// conversationActiveSkew is how far past the waiting hook's timestamp the last lead
// entry must advance to prove the agent resumed after the hook (not the entry that
// triggered the hook itself). Matches the snapshot's advanced_past_hook >2s rule.
const conversationActiveSkew = 2 * time.Second

// applyHookFinished handles hook status "finished" with pane override for active spinners.
// convActive is the pre-computed transcript tiebreaker (see conversationActivePastHook);
// it is only meaningful when paneStatus is not running/waiting.
// Must be called with s.mu held.
func (s *Session) applyHookFinished(paneStatus Status, convActive bool, log *slog.Logger) {
	s.lastContentHash = ""
	s.lastContentChangeAt = time.Time{}
	if paneStatus == StatusRunning {
		// Hook says finished (e.g. SessionStart after auto-resume) but pane
		// shows an active spinner — Claude is actually working.
		s.Status = StatusRunning
		s.Acknowledged = false
		log.Info("hook says finished but pane shows running, overriding")
		return
	}
	if paneStatus == StatusWaiting {
		// Hook says finished (e.g. parent Stop when delegating to sub-agent)
		// but pane shows a permission prompt — sub-agent is waiting for approval.
		s.Status = StatusWaiting
		s.Acknowledged = false
		log.Info("hook says finished but pane shows waiting, overriding")
		return
	}
	// Pane detection says "finished" or gave no signal. Before committing, bridge
	// the brief burst-gap right after a finished hook fires (auto-resume, or Stop
	// then a final render) where Claude's TUI momentarily shows no spinner: if the
	// pane was written to in the last few seconds AND the finished hook itself is
	// recent, hold the previous state for a tick instead of flipping.
	//
	// Both conditions are required. window_activity alone can't distinguish "Claude
	// mid-burst" from "a long-running background/sub-agent redrawing the pane" — the
	// latter keeps activity perpetually fresh, so the activity check by itself would
	// pin a stale state forever (it once held `waiting` for 24m). Bounding by hook
	// age releases once the finished hook is no longer fresh: a genuinely-working
	// Claude shows a spinner (handled by the paneStatus==running branch above), so
	// reaching here with a stale finished hook means the turn is really done.
	//
	// applyHookWaiting deliberately does NOT use activity at all (see its note):
	// there activity can't distinguish "user approved" from "user still deciding".
	if cap := s.getCapturer(); cap != nil {
		if activity, ok := cap.GetActivity(); ok &&
			time.Since(time.Unix(activity, 0)) < 3*time.Second &&
			time.Since(s.hookUpdatedAt) < finishedHoldMaxAge {
			log.Info("hook=finished, pane idle/ambiguous, recent activity + recent hook — bridging burst gap",
				"paneStatus", paneStatus, "current", s.Status,
				"hookAge", time.Since(s.hookUpdatedAt).Round(time.Millisecond))
			return
		}
	}
	// Stale finished hook, idle-looking pane — but the transcript shows the lead turn
	// still appending past the hook (a SessionStart/resume that began one long turn,
	// caught on a between-bursts frame where the activity line wasn't rendered). The
	// agent is working; don't demote it to finished.
	if convActive {
		s.Status = StatusRunning
		s.Acknowledged = false
		log.Info("hook=finished, pane idle, but transcript active past hook — staying running")
		return
	}
	if s.Acknowledged {
		s.Status = StatusIdle
	} else {
		s.Status = StatusFinished
	}
}

// resetPaneFinishedConfirmLocked drops a part-built finished confirmation. Caller
// holds s.mu.
func (s *Session) resetPaneFinishedConfirmLocked() {
	s.paneFinishedFrames = 0
	s.paneFinishedFirstAt = time.Time{}
}

// updateStatusFromPane detects status from pane capture when no hook data is available.
func (s *Session) updateStatusFromPane(oldStatus Status, log *slog.Logger) {
	log.Debug("no hook data, falling back to pane capture")

	content, err := s.getCapturer().CapturePane()
	if err != nil {
		log.Warn("pane capture failed", "err", err)
		// A frame we could not read is not a frame that agreed. Drop any
		// half-built confirmation rather than letting it bridge the gap.
		s.mu.Lock()
		s.resetPaneFinishedConfirmLocked()
		s.mu.Unlock()
		return // Keep previous status on capture failure.
	}

	content = StripANSI(content)
	status := detectStatus(content, log)

	s.mu.Lock()
	defer s.mu.Unlock()

	switch status {
	case StatusRunning:
		s.Status = StatusRunning
		s.Acknowledged = false
		s.resetPaneFinishedConfirmLocked()
	case StatusWaiting:
		s.Status = StatusWaiting
		s.Acknowledged = false
		s.resetPaneFinishedConfirmLocked()
	case StatusFinished:
		// One frame is not enough to demote a running session. Claude repaints the
		// input box as the user types into it, and on that frame the activity line
		// is briefly absent — leaving `❯ <typed text>`, which detectFinished reads
		// as an idle prompt. That reading is deliberate and must stay: it is the
		// only thing that clears a stale waiting hook when the user escapes a
		// permission prompt and starts typing in default mode, where there is no
		// `⏵⏵` mode bar to fall back on (see applyHookWaiting).
		//
		// With hook data the hook holds the session running through the blink, and
		// applyHookFinished has its own guards for the same between-bursts frame.
		// Here there is no hook at all, so the pane is the only vote and a single
		// bad frame decides everything — it demoted a working session to finished,
		// which also dropped it off the ~500ms fast pass onto the round-robin,
		// where the wrong status then stood for ~18s and pulled the Space rotation
		// onto a session that was busy. So the demotion has to be seen twice.
		//
		// Costs one extra pass (~500ms, since a running session is on the fast
		// pass) before a genuine finish shows.
		if oldStatus == StatusRunning {
			now := time.Now()
			if s.paneFinishedFrames == 0 {
				s.paneFinishedFirstAt = now
			}
			s.paneFinishedFrames++
			// Both gates, because neither alone is sufficient: the count rejects a
			// lone reading, and the delay rejects two readings of one cached frame.
			if s.paneFinishedFrames < paneFinishedConfirmFrames ||
				now.Sub(s.paneFinishedFirstAt) < paneFinishedConfirmDelay {
				log.Debug("pane read finished while running — holding for confirmation",
					"frames", s.paneFinishedFrames, "need", paneFinishedConfirmFrames,
					"since", now.Sub(s.paneFinishedFirstAt).Round(time.Millisecond),
					"needSince", paneFinishedConfirmDelay)
				return
			}
		}
		s.resetPaneFinishedConfirmLocked()
		if s.Acknowledged {
			s.Status = StatusIdle
		} else {
			s.Status = StatusFinished
		}
	default:
		// An unclassified pane is the common case, not a quiet vote for finished.
		// Without this a blink, then minutes of no-match, then another blink would
		// demote a running session on two frames far apart.
		s.resetPaneFinishedConfirmLocked()
		log.Debug("no pattern matched, keeping previous status", "status", s.Status)
	}

	if s.Status != oldStatus {
		log.Info("status changed (pane)", "old", oldStatus, "new", s.Status, "detected", status)
	}
}

// ToRow converts to a storage row.
func (s *Session) ToRow() *SessionRow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &SessionRow{
		ID:              s.ID,
		Title:           s.Title,
		ProjectPath:     s.ProjectPath,
		Agent:           string(s.Agent),
		Account:         s.Account,
		Status:          string(s.Status),
		TmuxSession:     s.TmuxSessionName,
		CreatedAt:       s.CreatedAt,
		LastAccessed:    s.LastAccessedAt,
		Acknowledged:    s.Acknowledged,
		ClaudeSessionID: s.ClaudeSessionID,
		WorkspaceName:   s.WorkspaceName,
		ManuallyRenamed: s.ManuallyRenamed,
		FirstPrompt:     s.FirstPrompt,
		TitleGenerated:  s.TitleGenerated,
		PromptCount:     s.PromptCount,
		SnoozedUntil:    s.snoozedUntil,
		GroupID:         s.groupID,
		NoAutoGroup:     s.noAutoGroup,
	}
}

// StatusSnapshot holds internal diagnostic data for debugging status mismatches.
type StatusSnapshot struct {
	ID              string
	Title           string
	ProjectPath     string
	TmuxSessionName string
	ClaudeSessionID string
	Account         string

	Status       Status
	Acknowledged bool

	HookStatus       string
	HookUpdatedAt    time.Time
	HookOverriddenAt time.Time

	// OwnerSessionID/OwnerPID are the conversation the ownership gate has latched
	// onto. A hook whose session_id differs from OwnerSessionID is dropped, and
	// the in-memory hook then sits frozen while the status file on disk moves on —
	// a divergence that reads, from the outside, as a status stuck forever. These
	// are captured so a report can show it instead of leaving it to be inferred.
	OwnerSessionID string
	OwnerPID       int

	LastContentHash     string
	LastContentChangeAt time.Time

	DetectedPaneStatus Status // what the pane alone says right now (detectPaneStatusFor)
}

// SnapshotData captures a point-in-time copy of all internal status fields.
// rawPane should be the ANSI-preserved pane capture. detectStatus is called
// outside the lock to avoid potential deadlocks from logging.
func (s *Session) SnapshotData(rawPane string) StatusSnapshot {
	s.mu.RLock()
	snap := StatusSnapshot{
		ID:                  s.ID,
		Title:               s.Title,
		ProjectPath:         s.ProjectPath,
		TmuxSessionName:     s.TmuxSessionName,
		ClaudeSessionID:     s.ClaudeSessionID,
		Account:             s.Account,
		Status:              s.Status,
		Acknowledged:        s.Acknowledged,
		HookStatus:          s.hookStatus,
		HookUpdatedAt:       s.hookUpdatedAt,
		HookOverriddenAt:    s.hookOverriddenAt,
		OwnerSessionID:      s.ownerSessionID,
		OwnerPID:            s.ownerPID,
		LastContentHash:     s.lastContentHash,
		LastContentChangeAt: s.lastContentChangeAt,
	}
	s.mu.RUnlock()

	snap.DetectedPaneStatus = detectPaneStatusFor(s.Agent, StripANSI(rawPane))
	return snap
}

// detectPaneStatusFor is what the pane alone says, for the wrong-status report:
// Copilot's own footers for Copilot ("" when its pane is at rest), Claude's
// detector otherwise.
func detectPaneStatusFor(a agent.Type, clean string) Status {
	if a == agent.Antigravity {
		switch {
		case antigravityPaneWaiting(clean):
			return StatusWaiting
		case antigravityPaneRunning(clean):
			return StatusRunning
		}
		return ""
	}
	if a == agent.Copilot {
		switch {
		case copilotPaneWaiting(clean):
			return StatusWaiting
		case copilotPaneRunning(clean):
			return StatusRunning
		}
		return ""
	}
	return detectStatus(clean, debuglog.Logger)
}

// clearLoadedDeadIfPaneOnlyDeath lifts the loaded-dead latch for an agent
// whose only death signal is the pane or tmux session going away (Codex,
// OpenCode): for them, passing those two checks is proof the agent is alive,
// so a row persisted as error was an in-session error (OpenCode's recoverable
// session.error), not a death. Claude and Copilot can also die by hook, which
// the watcher may not have seeded yet on the first pass, so they wait for a
// fresh hook instead (UpdateHookStatus).
func (s *Session) clearLoadedDeadIfPaneOnlyDeath() {
	if s.Agent != agent.Codex && s.Agent != agent.OpenCode {
		return
	}
	s.mu.Lock()
	// A dead hook is still a death report, whatever the pane says.
	if s.hookStatus != "dead" {
		s.loadedDead = false
	}
	s.mu.Unlock()
}

// FromRow reconstructs a Session from a storage row, reconnecting to tmux.
func FromRow(row *SessionRow) *Session {
	ts := tmux.ReconnectSession(row.TmuxSession, row.Title, row.ProjectPath)
	status := Status(row.Status)
	// Don't check ts.Exists() here — let background worker detect dead sessions.

	// ownerSessionID is intentionally left unset: ownership is established at
	// runtime by the first hook and released on the owner's own death. Seeding
	// it from the persisted (non-liveness-checked) ClaudeSessionID could re-pin
	// a dead owner across an app restart and drop a relaunched Claude's hooks.
	return &Session{
		ID:              row.ID,
		Title:           row.Title,
		ProjectPath:     row.ProjectPath,
		Agent:           agent.Parse(row.Agent),
		Account:         row.Account,
		Status:          status,
		TmuxSessionName: row.TmuxSession,
		CreatedAt:       row.CreatedAt,
		LastAccessedAt:  row.LastAccessed,
		Acknowledged:    row.Acknowledged,
		ClaudeSessionID: row.ClaudeSessionID,
		WorkspaceName:   row.WorkspaceName,
		ManuallyRenamed: row.ManuallyRenamed,
		FirstPrompt:     row.FirstPrompt,
		TitleGenerated:  row.TitleGenerated,
		PromptCount:     row.PromptCount,
		// A deadline that lapsed while fleet was closed is kept, not dropped:
		// the UI's startup reconciliation needs to see it to fire the wake
		// reminder and clear the row. Every reader treats a past deadline as
		// not snoozed, so nothing renders stale in the meantime.
		snoozedUntil: row.SnoozedUntil,
		groupID:      row.GroupID,
		noAutoGroup:  row.NoAutoGroup,
		tmuxSession:  ts,
		loadedDead:   status == StatusError,
		loadedAt:     time.Now(),
	}
}

// --- Status detection ---

var (
	busyPatterns = []string{
		"ctrl+c to interrupt",
		"esc to interrupt",
	}
	spinnerChars = []string{
		"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏",
		"✳", "✽", "✶", "✢",
	}
	// approvalPatterns are checked near the bottom of the pane (last 15
	// non-empty lines). Only used as a secondary signal alongside structural
	// checks to avoid false-positives from code diffs in scrollback.
	approvalPatterns = []string{
		"Yes, allow once",
		"No, and tell Claude",
		"Do you trust the files",
		"Yes, I trust this folder", // the folder-trust dialog's wording since it became "Quick safety check"
		"Allow this MCP server",
	}
	// Patterns in recent lines that indicate Claude is idle at the prompt.
	idlePatterns = []string{
		"⏵⏵",            // Claude Code permission mode bar (appears below the prompt)
		"esc to cancel", // Claude Code text input prompt (commit message, etc.)
		"tab to amend",  // Claude Code text input prompt
	}
)

// codexWaitPatterns mark a Codex prompt blocked on the user. These prompts fire
// no hook, so the pane is the only signal. Checked only in the recent (bottom)
// lines to avoid false-positives from scrollback.
var codexWaitPatterns = []string{
	"enter to submit answer", // request_user_input question menu
	"Press enter to confirm", // command/tool approval + plan-approval menus
}

// codexPaneWaiting reports whether Codex's pane shows a prompt awaiting the user.
func codexPaneWaiting(content string) bool {
	return recentContains(content, codexWaitPatterns)
}

// updatePaneLedStatus is the status rule for agents whose hooks are incomplete
// (Codex, Copilot, Antigravity): a definite pane state — a wait prompt, or a working footer —
// overrides a possibly stale hook; only an at-rest pane lets the hook decide
// running/finished/idle, and with no hook at all it settles to idle.
// adjustHook, when set, may rewrite the hook status before it is applied.
func (s *Session) updatePaneLedStatus(name string, oldStatus Status, hasHook bool, hookStatus, hookReason string,
	waiting, running func(string) bool, adjustHook func(string) string, log *slog.Logger) {
	paneWaiting, paneRunning, captured := false, false, false
	if content, err := s.getCapturer().CapturePane(); err == nil {
		clean := StripANSI(content)
		paneWaiting = waiting(clean)
		paneRunning = running(clean)
		captured = true
	} else {
		log.Warn(name+" pane capture failed", "err", err)
	}
	// A transient capture failure must not downgrade an active session: with
	// no pane signal and no hook to fall back on, preserve the current status.
	if !captured && !hasHook {
		return
	}
	if paneWaiting || paneRunning || !captured {
		// The pane disagrees with "at rest" — or couldn't be read, which is not
		// evidence of it — so any confirmation adjustHook has been building
		// (Antigravity's) starts over.
		s.mu.Lock()
		s.resetPaneFinishedConfirmLocked()
		s.mu.Unlock()
	}
	if !captured && adjustHook != nil {
		// The raw hook is exactly what adjustHook exists to correct (a cancelled
		// turn's hook still says running), so applying it unadjusted would undo a
		// turn already settled. Wait for a readable pane.
		return
	}
	switch {
	case paneWaiting:
		if oldStatus != StatusWaiting {
			s.SetStatus(StatusWaiting)
			log.Info("status changed ("+name+" pane)", "old", oldStatus, "new", StatusWaiting)
		}
	case paneRunning:
		if oldStatus != StatusRunning {
			s.SetStatus(StatusRunning)
			log.Info("status changed ("+name+" pane)", "old", oldStatus, "new", StatusRunning)
		}
	case hasHook:
		// Pane at rest (or unreadable) — it can't tell running from finished
		// from idle at the prompt, so the hook decides.
		if adjustHook != nil {
			hookStatus = adjustHook(hookStatus)
		}
		s.applyHookStatus(oldStatus, hookStatus, hookReason, log)
	case oldStatus != StatusIdle:
		// At its prompt with no active turn and no hook — settle to idle.
		s.SetStatus(StatusIdle)
		log.Info("status changed ("+name+" no-hook)", "old", oldStatus, "new", StatusIdle)
	}
}

// codexRunPatterns mark a Codex turn in progress. Codex shows this footer only
// while actively working ("Working (… • esc to interrupt)"), so it's a reliable
// running signal when no hook has arrived. Checked only in the recent (bottom)
// lines to avoid false-positives from scrollback.
var codexRunPatterns = []string{
	"esc to interrupt",
}

// codexPaneRunning reports whether Codex's pane shows an in-progress turn. It is
// the no-hook fallback for the running state, mirroring codexPaneWaiting.
//
// The request_user_input question menu also renders "esc to interrupt" (you can
// interrupt while answering), so a waiting pane takes precedence — running means
// an active turn that is NOT blocked on the user.
func codexPaneRunning(content string) bool {
	return !codexPaneWaiting(content) && recentContains(content, codexRunPatterns)
}

// recentContains reports whether any pattern appears in the pane's last 15
// lines, so the same words in scrollback can't match.
func recentContains(content string, patterns []string) bool {
	return bottomContains(content, patterns, 15)
}

// bottomContains reports whether any pattern appears in the pane's last n
// non-blank lines.
func bottomContains(content string, patterns []string, n int) bool {
	if content == "" {
		return false
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	recent := strings.Join(extractRecentLines(lines, n), "\n")
	for _, p := range patterns {
		if strings.Contains(recent, p) {
			return true
		}
	}
	return false
}

func detectStatus(content string, log *slog.Logger) Status {
	if content == "" {
		log.Debug("detectStatus: empty content")
		return ""
	}

	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	recentLines := extractRecentLines(lines, 50)
	recentContent := strings.Join(recentLines, "\n")

	if s := detectRunning(recentLines, recentContent, log); s != "" {
		return s
	}
	if s := detectWaiting(recentLines, recentContent, log); s != "" {
		return s
	}
	// Background-agents dock is checked after detectWaiting: if a permission prompt
	// renders alongside live dock rows, waiting (needs attention) must win over the
	// running the dock would otherwise report. It runs before detectFinished so a
	// parked lead with in-flight agents reads running rather than idle.
	if detectBackgroundAgentsRunning(recentLines) {
		log.Debug("detectStatus: matched background-agents dock (in-flight)")
		return StatusRunning
	}
	if s := detectFinished(recentLines, recentContent, log); s != "" {
		return s
	}

	if len(recentLines) > 0 {
		log.Debug("detectStatus: no pattern matched",
			"lastLine", strings.TrimSpace(recentLines[0]),
			"lastLineHex", fmt.Sprintf("%x", strings.TrimSpace(recentLines[0])),
			"recentLineCount", len(recentLines),
		)
	} else {
		log.Debug("detectStatus: no recent lines found")
	}
	return "" // No match — caller keeps previous status.
}

// extractRecentLines returns the last n non-empty lines in reverse order.
func extractRecentLines(lines []string, n int) []string {
	var result []string
	for i := len(lines) - 1; i >= 0 && len(result) < n; i-- {
		line := strings.TrimRight(lines[i], " \t")
		if line != "" {
			result = append(result, line)
		}
	}
	return result
}

// backgroundAgentGlyph marks an in-flight agent in Claude Code's background-agents
// dock — the "◯ Explore  <desc>  2m 49s · ↓ 78.1k tokens" rows rendered below the
// input box when the lead delegates to run_in_background agents.
const backgroundAgentGlyph = "◯"

// detectBackgroundAgentsRunning reports whether Claude Code's background-agents dock
// shows at least one in-flight agent. Those agents are doing work even though the
// lead's turn has ended (it fired Stop and is parked until they re-invoke it), so the
// session is Running rather than finished/idle.
//
// Position is the only reliable discriminator. ANSI is stripped before detection, so a
// dock row QUOTED in conversation text (e.g. a session discussing this feature — the
// row is documented verbatim) is byte-identical to a live one; no textual anchor can
// tell them apart. But the live dock always renders at the very bottom of the pane, so
// its rows sit at recentLines[0..2]. A quoted row sits above the idle chrome (~5 lines:
// PR line, status line, border, ❯, border), i.e. index ≥5. So we scan only the bottom
// 3 lines — enough to catch the live dock (its rows are the pane's last lines) while
// staying clear of quoted conversation text. A row looks like:
//
//	"◯ Explore  Map analytics/platform pages   2m 49s · ↓ 78.1k tokens"
//
// Only the in-flight glyph (◯) is matched, so a completed agent (rendered with a
// different glyph) does not keep the session pinned Running after its work ends.
func detectBackgroundAgentsRunning(recentLines []string) bool {
	n := min(3, len(recentLines))
	for _, line := range recentLines[:n] {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, backgroundAgentGlyph) {
			continue
		}
		if strings.Contains(t, "tokens") &&
			(strings.Contains(t, "· ↓") || strings.Contains(t, "· ↑")) {
			return true
		}
	}
	return false
}

// detectRunning checks for busy indicators, spinner chars, and whimsical activity patterns.
func detectRunning(recentLines []string, _ string, log *slog.Logger) Status {
	// Busy patterns only in bottom 5 lines — "ctrl+c to interrupt" always appears
	// near the bottom. Checking all 50 lines false-positives on conversation text
	// that discusses these patterns (meta-problem).
	bottomN := min(5, len(recentLines))
	bottomContent := strings.ToLower(strings.Join(recentLines[:bottomN], "\n"))
	for _, pattern := range busyPatterns {
		if strings.Contains(bottomContent, pattern) {
			log.Debug("detectStatus: matched busy pattern", "pattern", pattern)
			return StatusRunning
		}
	}

	// Spinner chars only in bottom 10 lines — active Claude spinners sit right
	// above the prompt chrome. Checking all 50 lines false-positives on CLI tool
	// output (e.g. braille spinners from `linear`, `npm`) baked into scrollback.
	spinnerN := min(10, len(recentLines))
	for _, line := range recentLines[:spinnerN] {
		for _, sc := range spinnerChars {
			if strings.HasPrefix(strings.TrimSpace(line), sc) {
				// Don't treat spinner chars as running if they're part of a
				// team waiting indicator (e.g. "✢  Waiting for team lead approval").
				lowerLine := strings.ToLower(line)
				if strings.Contains(lowerLine, "waiting for") {
					continue
				}
				log.Debug("detectStatus: matched spinner char", "char", sc, "line", line)
				return StatusRunning
			}
		}
	}

	// Whimsical activity pattern (Claude 2.1.25+) — see isWhimsicalActivity for the
	// two shapes. This is the signal that catches the glyphs spinnerChars above does
	// not cover (`·` U+00B7, `✻` U+273B), so it carries an activity frame whose glyph
	// rotated off that set and which has no token counter to fall back on.
	//
	// Scanned in the bottom 20 lines (not all 50): plan execution can push the
	// activity line down via checklist items rendered below it (deepest known
	// case lands at recentLines[14]), so the limit accommodates that with
	// headroom. Scanning all 50 false-positives on quoted activity lines that
	// can land in scrollback when Claude's prior response embeds an example
	// pane capture or crash-dump snippet — those satisfy every textual guard
	// (leading glyph, ellipsis, real duration, `)` suffix) but are not live
	// indicators.
	whimsicalN := min(20, len(recentLines))
	for _, line := range recentLines[:whimsicalN] {
		if isWhimsicalActivity(line) {
			log.Debug("detectStatus: matched whimsical activity pattern", "line", strings.TrimRight(line, " \t"))
			return StatusRunning
		}
	}
	return ""
}

// activityGutterGlyphs are the structural glyphs Claude uses for tool-result
// gutters and agent-team boxes. The rotating spinner set is deliberately NOT
// enumerated below (Claude keeps extending it), but these are stable chrome, so
// naming them is safe and does not reintroduce that churn.
//
// Excluding them is load-bearing for COUNTER-LESS rows, not tidiness: a gutter row
// carries its own elapsed counter (`⎿  Running… (9s · timeout 5m)` — present
// verbatim in captured panes), and detectRunning runs BEFORE detectWaiting. A bash
// task ticking under a live permission menu would therefore return Running,
// detectWaiting would never run, applyHookWaiting would never set
// waitingPaneConfirmed, and after waitingHookRenderBackstop the pane would pin
// Status to Running — dropping an unanswered prompt out of the Space rotation and
// making Y refuse it.
//
// The protection stops there. A gutter row that DOES carry a token counter
// (`⎿  Running… (12s · ↓ 3.4k tokens)`) is claimed by shape A below before this
// list is ever consulted, so it can still mask Waiting — unchanged from master,
// which had no gutter check at all, and not present in any captured pane. Left
// that way deliberately rather than hoisting this check above shape A, which
// would narrow a shape whose whole purpose is to preserve prior behaviour.
var activityGutterGlyphs = []rune{'⎿', '⏺', '│', '├', '└'}

// isWhimsicalActivity reports whether a line is one of Claude's live activity
// indicators. Two shapes qualify, and they are alternatives on purpose:
//
//	A. a token counter — "Clauding… (53s · ↓ 749 tokens)"
//	                     "✳ Newspapering… (5m 21s · ↓ 3.7k tokens)"
//	B. a glyph + capitalised activity word — "· Improvising… (51s · thinking with xhigh effort)"
//	                                         "✻ Marinating… (33s)"
//	                                         "· Compacting conversation… (2m 27s)"
//
// B exists because Claude renders plenty of activity lines with no counter, and
// spinnerChars covers only part of the rotating glyph set (`·` U+00B7 and `✻`
// U+273B are absent) — so such a frame matched nothing and fell through to the
// prompt check, reading a mid-turn session as finished. That only surfaces when
// the hook layer is also down, but then the status flips frame-to-frame as the
// glyph rotates.
//
// A is kept as an alternative rather than replaced by B: it is the older, proven
// anchor, and it is the shape that still matches if a frame captures with its
// glyph cell blank or clipped. Keeping both means B can afford a strict gate
// without risking a false negative.
//
// A is therefore evaluated on EXACTLY master's terms, and every tightening this
// function adds lives inside B. In particular the ellipsis requirement must not be
// hoisted above A: master required no ellipsis, so `Clauding (53s · ↓ 749 tokens)`
// matched there, and gating A behind a character that a blank-or-clipped frame may
// equally lack would defeat the reason A is kept. Same for `waiting for` — scoping
// it to B keeps A's long-standing behaviour intact.
//
// Used by detectRunning (status detection) and normalizeForHash (content hashing).
func isWhimsicalActivity(line string) bool {
	trimmed := strings.TrimSpace(line)
	lower := strings.ToLower(trimmed)
	if !strings.HasSuffix(lower, ")") {
		return false
	}
	if strings.Contains(lower, "tokens") &&
		(strings.Contains(lower, "· ↓") || strings.Contains(lower, "· ↑")) &&
		hasWhimsicalDuration(lower) {
		return true // shape A — master's predicate, unchanged
	}
	// Shape B. The duration must follow the activity word rather than merely appear
	// on the line, or prose quoting a timing figure would satisfy the check. The
	// `waiting for` guard mirrors the spinner branch in detectRunning, which skips a
	// glyph-prefixed team-waiting line for the same reason.
	ellipsis := strings.Index(lower, "…")
	if ellipsis < 0 || !hasWhimsicalDuration(lower[ellipsis:]) {
		return false
	}
	return hasActivityGlyphPrefix(trimmed) && !strings.Contains(lower, "waiting for")
}

// hasActivityGlyphPrefix reports whether s opens the way Claude's activity lines
// do: one non-ASCII glyph, whitespace, then a capitalised activity word.
//
// The glyph is not matched against a list — that set rotates and grows. But it must
// be non-ASCII, because Claude renders its own replies as markdown: a bullet or
// blockquote closing on a duration (`- Ran the suite… (12s)`, `> Marinating… (33s)`)
// otherwise qualifies as "the glyph" and pins an idle session to Running until the
// line scrolls out of the bottom-20 window. Capitalisation alone does not separate
// those from an activity word — a bullet is capitalised too.
//
// Requiring the following word to be capitalised rejects lowercase prose behind a
// real glyph (`· quoted example… (2s)`), and unlike "the ellipsis must terminate the
// first token" it still admits the two-word `Compacting conversation…`. Accented
// prose (`Éclair… (2s)`) is rejected by the separator check: nothing follows the
// first rune but more letters.
func hasActivityGlyphPrefix(s string) bool {
	glyph, size := utf8.DecodeRuneInString(s)
	if glyph == utf8.RuneError || glyph < utf8.RuneSelf {
		return false
	}
	if slices.Contains(activityGutterGlyphs, glyph) {
		return false
	}
	rest := strings.TrimLeft(s[size:], " \t")
	if rest == s[size:] {
		return false // glyph not separated from the word by whitespace
	}
	word, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsUpper(word)
}

// hasWhimsicalDuration checks for Claude's duration counter pattern "(Ns", "(Nm Ns",
// "(Nh Nm" inside the line — e.g. "(53s", "(5m 42s", "(1h 2m". This anchors the
// whimsical check to actual activity lines and prevents false-positives from
// conversation text that coincidentally mentions "tokens" + "· ↓"/"· ↑" + ")".
func hasWhimsicalDuration(lower string) bool {
	// Look for "(<digits><unit>" where unit is s, m, or h.
	for i := 0; i < len(lower)-2; i++ {
		if lower[i] != '(' {
			continue
		}
		// Must have digit after '('.
		j := i + 1
		if j >= len(lower) || lower[j] < '0' || lower[j] > '9' {
			continue
		}
		// Scan digits.
		for j < len(lower) && lower[j] >= '0' && lower[j] <= '9' {
			j++
		}
		// Must end with a time unit.
		if j < len(lower) && (lower[j] == 's' || lower[j] == 'm' || lower[j] == 'h') {
			return true
		}
	}
	return false
}

// detectWaiting checks for permission prompts using structural layout checks.
// Uses specific UI structures rather than text patterns to avoid false-positives
// from code or conversation text containing approval-related strings.
// recentLines is ordered from bottom (index 0 = last non-empty line).
func detectWaiting(recentLines []string, _ string, log *slog.Logger) Status {
	if detectWaitingStructural(recentLines, log) {
		return StatusWaiting
	}

	// Text pattern fallback: highly specific strings that only appear in
	// Claude's permission UI, not in normal code or conversation.
	bottomContent := strings.Join(recentLines[:min(15, len(recentLines))], "\n")
	for _, pattern := range approvalPatterns {
		if strings.Contains(bottomContent, pattern) {
			log.Debug("detectStatus: matched approval pattern", "pattern", pattern)
			return StatusWaiting
		}
	}

	return ""
}

// paneShowsPromptStructurally reports whether content shows a prompt by its
// layout alone — the numbered menu with its footer, the team waiting box, or
// the AskUserQuestion footer — leaving out detectWaiting's approvalPatterns
// text fallback. It is the bar for overriding a running hook to waiting: the
// fallback matches anywhere in the bottom 15 lines, so a "Yes, allow once"
// still in scrollback would otherwise pin a session to waiting.
func paneShowsPromptStructurally(content string, log *slog.Logger) bool {
	if content == "" {
		return false
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	return detectWaitingStructural(extractRecentLines(lines, 50), log)
}

// detectWaitingStructural is detectWaiting's layout checks, without the text
// fallback. recentLines is ordered from bottom (index 0 = last non-empty line).
func detectWaitingStructural(recentLines []string, log *slog.Logger) bool {
	bottomN := 15
	if bottomN > len(recentLines) {
		bottomN = len(recentLines)
	}
	// A footer is chrome pinned to the bottom of the dialog, so it only counts
	// when it is actually at the bottom. Measured across every pane_waiting_*
	// fixture, the footer sits at index 0-2 from the bottom (max 2, the permission
	// menu with dock rows under it). Prose *about* a footer sits wherever the
	// conversation left it, under the input box and mode bar the TUI always
	// renders below — index 5 and 6 in the two panes that prompted this guard.
	// Same shape as the dock-row check's bottom-3 position guard.
	//
	// Deliberately narrower than bottomN, which the *options* scan still needs:
	// the single-question preview variant puts its "❯ N." cursor line at index 19.
	footerN := min(3, len(recentLines))

	// Structural check: numbered permission menu.
	// Requires three cues: a cursor-on-numbered-option line ("❯ N."), at least
	// one other numbered option line, AND a menu footer nearby. The cursor
	// may sit on any option (1, 2, 3…) depending on what the user has highlighted.
	// The footer ("Esc to cancel" for a standard permission menu, or "approve
	// with this feedback" for the ExitPlanMode plan-approval menu — which has no
	// "Esc to cancel") only appears in Claude's interactive prompts, preventing
	// false-positives from user-typed numbered lists. It is matched only within
	// footerN of the bottom: a session discussing permission prompts prints both a
	// numbered menu and the words "Esc to cancel" in ordinary prose, and matching
	// that anywhere in bottomN pinned a finished session to waiting.
	hasCursorOnOption := false
	hasOtherOption := false
	hasMenuFooter := false
	for i := 0; i < bottomN; i++ {
		trimmed := strings.TrimSpace(recentLines[i])
		if strings.HasPrefix(trimmed, "❯ ") && isNumberedMenuOption(strings.TrimPrefix(trimmed, "❯ ")) {
			hasCursorOnOption = true
		} else if isNumberedMenuOption(trimmed) {
			hasOtherOption = true
		}
		if i < footerN {
			lower := strings.ToLower(trimmed)
			if strings.Contains(lower, "esc to cancel") || strings.Contains(lower, "approve with this feedback") {
				hasMenuFooter = true
			}
		}
	}
	if hasCursorOnOption && hasOtherOption && hasMenuFooter {
		log.Debug("detectStatus: matched permission menu structure")
		return true
	}

	// Structural check: team waiting box.
	// Line starting with box-drawing char │ and containing "Waiting for team lead"
	// — only appears inside the agent team approval box UI.
	for i := 0; i < bottomN; i++ {
		trimmedLine := strings.TrimSpace(recentLines[i])
		if strings.HasPrefix(trimmedLine, "│") && strings.Contains(trimmedLine, "Waiting for team lead") {
			log.Debug("detectStatus: matched team waiting box", "line", trimmedLine)
			return true
		}
	}

	// Structural check: AskUserQuestion tool dialog.
	// Two hints appear only in this tool's footer: "Tab to switch questions" and
	// "n to add notes". Either one paired with "Esc to cancel" as whole fields of
	// the footer's "·"-separated hint list identifies the dialog; matching fields
	// rather than substrings is what keeps conversation text mentioning tabs or
	// notes from matching (see isAskUserQuestionFooter).
	//
	// "n to add notes" is what covers the SINGLE-question variant, which omits the Tab
	// hint because there is nothing to switch to. That variant can also fall outside the
	// menu check's bottomN window above: when the dialog renders a side-by-side preview
	// panel beside the options, the panel is ~20 lines tall and pushes the "❯ N." cursor
	// line past the window while the options and footer stay inside it. Nothing else
	// structurally confirms the prompt, so the session read as running while it was
	// blocked — and flapped as the user arrowed between options whose panels differ in
	// height, sliding the cursor line in and out of the window.
	//
	// The cursor `❯` and numbered options here are unstable as the user navigates
	// (Tab moves focus to checkbox-style question rows where `❯` disappears),
	// so the menu structural check above misses these states. The footer is
	// rendered identically on every tick regardless of which question has focus.
	for i := 0; i < footerN; i++ {
		if isAskUserQuestionFooter(recentLines[i]) {
			log.Debug("detectStatus: matched askuserquestion footer")
			return true
		}
	}
	return false
}

// isAskUserQuestionFooter reports whether line is the AskUserQuestion dialog's
// key-hint footer. The footer is a "·"-separated list of hints, so the hints are
// matched as whole fields of that list rather than as substrings of the line.
//
// Substring matching was a false-positive generator, because the hint wording is
// ordinary English that a session discussing status detection prints verbatim: an
// agent summary reading "detectWaiting accepts the single-question AskUserQuestion
// footer (n to add notes + Esc to cancel)" carried both hints on one line, pinned a
// finished session to waiting through applyHookFinished's pane override, and did so
// on every tick for as long as the sentence stayed in the bottom 15 lines. Requiring
// whole fields keeps prose out: a sentence mentioning the hints has no "·" between
// them, so the hints are never fields of their own.
//
// "Esc to cancel" is required, plus either sibling hint. "n to add notes" is what
// covers the SINGLE-question variant, which omits the Tab hint (see above).
func isAskUserQuestionFooter(line string) bool {
	var hasCancel, hasHint bool
	for _, field := range footerFields(line) {
		switch field {
		case "esc to cancel":
			hasCancel = true
		case "n to add notes", "tab to switch questions":
			hasHint = true
		}
	}
	return hasCancel && hasHint
}

// footerFields splits a hint-list line into its individual hints, lowercased and
// trimmed. Fields are separated by "·" or by a run of two or more spaces; a line
// with neither is one field, so a hint rendered alone on its own line still counts.
//
// Claude renders the footer with "·" today and that is the only separator any
// captured pane shows. The extra accepted forms are not speculation for its own
// sake — this footer is the SOLE signal for the single-question preview variant
// (its "❯ N." cursor line is out of the options window), and the failure direction
// is the silent one: a false not-waiting means fleet never tells you the session is
// blocked, where a false waiting is immediately obvious on screen. Padding and line
// boundaries are what a hint list is separated by; prose separates its words with
// words, so widening to them costs nothing in false positives.
func footerFields(line string) []string {
	var out []string
	for _, part := range strings.Split(line, "·") {
		for _, field := range splitOnWideGaps(part) {
			if f := strings.ToLower(strings.TrimSpace(field)); f != "" {
				out = append(out, f)
			}
		}
	}
	return out
}

// splitOnWideGaps splits s on runs of two or more spaces. A single space is left
// alone — it is the space *inside* a hint ("n to add notes"), not between hints.
func splitOnWideGaps(s string) []string {
	var out []string
	start, run := 0, -1
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] == ' ' {
			if run < 0 {
				run = i
			}
			continue
		}
		if run >= 0 && i-run >= 2 {
			out = append(out, s[start:run])
			start = i
		}
		run = -1
	}
	return append(out, s[start:])
}

// isNumberedMenuOption reports whether s starts with "<digits>.".
// Used to distinguish permission-menu cursor lines ("❯ 2. Yes…") from
// idle prompt lines ("❯ " or "❯ some user text").
func isNumberedMenuOption(s string) bool {
	sawDigit := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			sawDigit = true
			continue
		}
		return sawDigit && r == '.'
	}
	return false
}

// promptRemainder reports whether line is Claude's input-prompt line and returns
// whatever follows the marker. line is expected already trimmed.
//
// The separator is matched with unicode.IsSpace, not a literal " ", because Claude
// renders the gap after the marker as a NO-BREAK SPACE (U+00A0). Matching a plain
// space missed every prompt with text typed into the box: TrimSpace strips a
// *trailing* NBSP, so a bare "❯" still matched and the empty-box case looked fine,
// while "❯\u00a0fix the parser" did not. In auto mode the "⏵⏵" idle pattern covered
// for it; in default mode there is no mode bar, so detectStatus returned no signal
// at all — which disables applyHookWaiting's pane override, the one path that
// clears a stale waiting hook after the user escapes a prompt (no hook fires on
// Esc). The session stayed waiting for as long as text sat in the box.
//
// The menu-cursor check in detectWaiting keeps its literal " ": every captured
// permission menu renders a normal space there, so it has no equivalent bug, and
// this function still skips numbered options either way.
func promptRemainder(line string) (string, bool) {
	for _, marker := range []string{"❯", ">"} {
		rest, ok := strings.CutPrefix(line, marker)
		if !ok {
			continue
		}
		if rest == "" {
			return "", true
		}
		if r, size := utf8.DecodeRuneInString(rest); unicode.IsSpace(r) {
			return strings.TrimSpace(rest[size:]), true
		}
	}
	return "", false
}

// detectFinished checks for prompt indicators and idle patterns.
func detectFinished(recentLines []string, recentContent string, log *slog.Logger) Status {
	if len(recentLines) == 0 {
		return ""
	}

	// Scan last few lines for prompt indicator.
	scanLimit := min(5, len(recentLines))
	for i := 0; i < scanLimit; i++ {
		line := strings.TrimSpace(recentLines[i])
		remainder, isPrompt := promptRemainder(line)
		if isPrompt {
			// Skip permission-menu cursor lines ("❯ 2. Yes…") — those are
			// waiting state, not idle prompts. Defense-in-depth: detectWaiting
			// should have caught these earlier, but if a new menu variant
			// slips past it, we don't want to silently flip to finished.
			if isNumberedMenuOption(remainder) {
				continue
			}
			log.Debug("detectStatus: matched prompt", "line", line, "linesFromBottom", i)
			return StatusFinished
		}
	}

	// Check idle patterns (e.g. permission mode bar).
	for _, pattern := range idlePatterns {
		if strings.Contains(recentContent, pattern) {
			log.Debug("detectStatus: matched idle pattern", "pattern", pattern)
			return StatusFinished
		}
	}
	return ""
}

// normalizeForHash normalizes pane content for stable hashing.
// Removes spinner lines, trailing whitespace, UI chrome, and collapses blank lines.
func normalizeForHash(content string) string {
	content = StripANSI(content)
	lines := strings.Split(content, "\n")

	// Remove lines containing spinner characters or whimsical activity indicators.
	// These are activity indicator lines with ephemeral whimsical words
	// ("Seasoning…", "Thinking…") that change every few seconds.
	// The whimsical activity check handles extended thinking lines that use
	// · (middle dot) instead of spinner chars and contain changing timers/counters.
	filtered := lines[:0]
	for _, line := range lines {
		if isWhimsicalActivity(line) {
			continue
		}
		hasSpinner := false
		for _, sc := range spinnerChars {
			if strings.Contains(line, sc) {
				hasSpinner = true
				break
			}
		}
		if !hasSpinner {
			filtered = append(filtered, line)
		}
	}
	lines = filtered

	// Strip UI chrome: Claude Code renders input line, separators, and status bar
	// at the bottom with animated elements (creature). Find the second-to-last
	// separator line (the one ABOVE the input line) and cut everything from there.
	// Layout: content | separator₁ | ❯ input | separator₂ | status bar
	cutoff := len(lines)
	separatorsFromBottom := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if isSeparatorLine(lines[i]) {
			separatorsFromBottom++
			if separatorsFromBottom >= 2 {
				cutoff = i
				break
			}
		}
	}
	lines = lines[:cutoff]

	// Trim trailing whitespace per line, strip right-margin animations,
	// and collapse consecutive blank lines.
	var result []string
	prevBlank := false
	for _, line := range lines {
		line = stripRightMargin(line)
		line = strings.TrimRight(line, " \t")
		blank := line == ""
		if blank && prevBlank {
			continue
		}
		result = append(result, line)
		prevBlank = blank
	}
	return strings.Join(result, "\n")
}

// isSeparatorLine checks if a line is predominantly box-drawing characters (─━═╌).
// These separator lines mark the boundary between content and UI chrome in Claude Code.
func isSeparatorLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 20 {
		return false
	}
	boxChars := 0
	total := 0
	for _, r := range trimmed {
		total++
		if r == '─' || r == '━' || r == '═' || r == '╌' {
			boxChars++
		}
	}
	return total > 0 && boxChars*100/total >= 70
}

// stripRightMargin truncates a line at the first run of 20+ consecutive spaces.
// Claude Code renders animated elements (whimsical creature, etc.) at the far
// right of the terminal, separated from real content by long space runs.
// Stripping these prevents animations from affecting content hash stability.
func stripRightMargin(line string) string {
	const threshold = 20
	count := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' {
			count++
			if count >= threshold {
				return line[:i-threshold+1]
			}
		} else {
			count = 0
		}
	}
	return line
}

// hashContent returns a truncated SHA256 hash (16 hex chars) of the content.
func hashContent(content string) string {
	h := sha256.Sum256([]byte(content))
	return fmt.Sprintf("%x", h[:8])
}

// PaneIndicatesWaiting reports whether raw pane content shows the agent sitting
// on a prompt that expects a keypress — a permission menu or an approval
// request. It exists for callers outside the status worker that are about to
// *type into* a pane (`fleet send`): text delivered into a numbered menu is
// swallowed, and the trailing Enter then confirms whichever option is
// highlighted. A caller needs to know that before it acts.
//
// Reads the pane rather than the stored hook, on purpose. Granting a permission
// fires no hook, so the hook status stays "waiting" long after the user
// answered — stale in exactly the direction that would block legitimate
// messages. The pane shows what is on screen now.
//
// Returns false for OpenCode: its status is plugin-driven and fleet has no
// structural detector for its UI, so there is nothing to read here. Better a
// caller that knows the check is unavailable than one trusting a guess.
func PaneIndicatesWaiting(a agent.Type, rawPane string) bool {
	clean := StripANSI(rawPane)
	switch a {
	case agent.Codex:
		return codexPaneWaiting(clean)
	case agent.Copilot:
		return copilotPaneWaiting(clean)
	case agent.Antigravity:
		return antigravityPaneWaiting(clean)
	case agent.OpenCode:
		return false
	default:
		return detectStatus(clean, debuglog.Logger) == StatusWaiting
	}
}

// StripANSI removes ANSI escape sequences from content.
// Uses O(n) single-pass algorithm to avoid regex backtracking issues.
func StripANSI(content string) string {
	// Fast path: no escape chars.
	if !strings.ContainsRune(content, '\x1b') && !strings.ContainsRune(content, '\x9B') {
		return content
	}

	var b strings.Builder
	b.Grow(len(content))

	i := 0
	for i < len(content) {
		c := content[i]
		switch {
		case c == '\x1b':
			i = skipESCSequence(content, i+1)
		case c < utf8.RuneSelf:
			b.WriteByte(c)
			i++
		default:
			// Decode before matching the 8-bit CSI: 0x9B is also a UTF-8
			// continuation byte, the last byte of "▛" (U+259B) among others, and
			// matching it bytewise ate the rune and the text after it. Only the
			// C1 control itself (U+009B) or a lone invalid 0x9B byte is a CSI.
			r, size := utf8.DecodeRuneInString(content[i:])
			if r == '\x9B' || (r == utf8.RuneError && size == 1 && c == '\x9B') {
				i = skipCSIParams(content, i+size)
				continue
			}
			b.WriteString(content[i : i+size])
			i += size
		}
	}

	return b.String()
}

// skipESCSequence skips an escape sequence starting after the ESC byte.
func skipESCSequence(content string, i int) int {
	if i >= len(content) {
		return i
	}
	switch content[i] {
	case '[':
		return skipCSIParams(content, i+1)
	case ']':
		return skipOSCBody(content, i+1)
	default:
		return i + 1 // Other escape: skip one byte after ESC.
	}
}

// skipCSIParams skips CSI parameter bytes and the final byte.
func skipCSIParams(content string, i int) int {
	for i < len(content) && content[i] >= 0x20 && content[i] <= 0x3F {
		i++ // parameter bytes
	}
	if i < len(content) && content[i] >= 0x40 && content[i] <= 0x7E {
		i++ // final byte
	}
	return i
}

// skipOSCBody skips an OSC sequence body until ST (ESC \ or BEL).
func skipOSCBody(content string, i int) int {
	for i < len(content) {
		if content[i] == '\x07' {
			return i + 1
		}
		if content[i] == '\x1b' && i+1 < len(content) && content[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return i
}

// --- Repo grouping ---

var (
	repoRootCache   = make(map[string]string)
	repoRootCacheMu sync.RWMutex
)

// SeedRepoRoot pre-populates the repo-root cache so GetRepoRoot returns root for
// projectPath without shelling out to git. Used by the sidebar preview to
// resolve its synthetic paths hermetically (no disk access).
func SeedRepoRoot(projectPath, root string) {
	repoRootCacheMu.Lock()
	repoRootCache[projectPath] = root
	repoRootCacheMu.Unlock()
}

// LookupRepoRoot returns a cached repo root without ever shelling out.
//
// GetRepoRoot runs `git rev-parse` on a miss, with an 8-second ceiling. That is
// fine on the worker and forbidden on the Bubble Tea Update goroutine, where it
// freezes the whole UI. Callers on Update use this and degrade when it misses;
// callers that may block use GetRepoRoot, which also fills this cache for them.
func LookupRepoRoot(projectPath string) (string, bool) {
	repoRootCacheMu.RLock()
	defer repoRootCacheMu.RUnlock()
	root, ok := repoRootCache[projectPath]
	return root, ok
}

// GetRepoRoot returns the git repo root for a path, or the path itself if not a git repo.
func GetRepoRoot(projectPath string) string {
	repoRootCacheMu.RLock()
	if root, ok := repoRootCache[projectPath]; ok {
		repoRootCacheMu.RUnlock()
		return root
	}
	repoRootCacheMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", projectPath, "rev-parse", "--show-toplevel")
	output, err := cmd.Output()
	root := projectPath
	if err == nil {
		root = strings.TrimSpace(string(output))
	}

	repoRootCacheMu.Lock()
	repoRootCache[projectPath] = root
	repoRootCacheMu.Unlock()

	return root
}

// GroupByRepo groups sessions by their git repo root.
func GroupByRepo(sessions []*Session) map[string][]*Session {
	groups := make(map[string][]*Session)
	for _, s := range sessions {
		root := GetRepoRoot(s.ProjectPath)
		groups[root] = append(groups[root], s)
	}
	return groups
}

// GroupByOrigin groups sessions by origin → checkout (repo root) → sessions.
// originOf maps a repo root to a stable origin key (typically a github
// org/repo identity); use [github.com/brizzai/fleet/internal/git.GetOriginKey]
// or a cached lookup. Worktrees of the same repo land under one origin.
func GroupByOrigin(sessions []*Session, originOf func(repoRoot string) string) map[string]map[string][]*Session {
	groups := make(map[string]map[string][]*Session)
	for _, s := range sessions {
		root := GetRepoRoot(s.ProjectPath)
		origin := originOf(root)
		if groups[origin] == nil {
			groups[origin] = make(map[string][]*Session)
		}
		groups[origin][root] = append(groups[origin][root], s)
	}
	return groups
}

func generateID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%d", b, time.Now().Unix())
}

// TitleFromPath generates a session title from a directory path.
func TitleFromPath(path string) string {
	return filepath.Base(path)
}
