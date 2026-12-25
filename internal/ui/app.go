package ui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/analytics"
	"github.com/brizzai/fleet/internal/chrome"
	"github.com/brizzai/fleet/internal/claudeaccount"
	"github.com/brizzai/fleet/internal/config"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/diagnostics"
	"github.com/brizzai/fleet/internal/discovery"
	"github.com/brizzai/fleet/internal/editor"
	"github.com/brizzai/fleet/internal/frost"
	"github.com/brizzai/fleet/internal/git"
	"github.com/brizzai/fleet/internal/github"
	"github.com/brizzai/fleet/internal/hooks"
	"github.com/brizzai/fleet/internal/naming"
	"github.com/brizzai/fleet/internal/perfwatch"
	"github.com/brizzai/fleet/internal/proc"
	"github.com/brizzai/fleet/internal/releasenotes"
	"github.com/brizzai/fleet/internal/session"
	"github.com/brizzai/fleet/internal/shell"
	"github.com/brizzai/fleet/internal/skill"
	"github.com/brizzai/fleet/internal/stats"
	"github.com/brizzai/fleet/internal/termkeys"
	"github.com/brizzai/fleet/internal/ticket"
	"github.com/brizzai/fleet/internal/ticketing"
	"github.com/brizzai/fleet/internal/tmux"
	"github.com/brizzai/fleet/internal/vterm"
	"github.com/brizzai/fleet/internal/workspace"
)

const (
	tickInterval           = 2 * time.Second
	activeStatusInterval   = 500 * time.Millisecond // fast pane re-check for active sessions
	previewTickInterval    = 500 * time.Millisecond
	whatsNewTickInterval   = 60 * time.Millisecond // shimmer cadence for the What's New badge
	previewCacheTTL        = 500 * time.Millisecond
	layoutBreakpointSingle = 50
	layoutBreakpointDual   = 80
	helpBarHeight          = 1 // single row of contextual hotkeys, no top rule
	focusFilterFooterRows  = 2 // border + content line — focus mode / filter active
	statusRoundRobin       = 5 // sessions per tick
	undoDeleteTimeout      = 5 * time.Second

	// agentNameRecheckInterval is the steady-state cadence for re-reading a
	// session's title from the agent (Claude's growing JSONL transcript, Codex's
	// state DB).
	agentNameRecheckInterval = 30 * time.Second
	// agentNameFreshPollWindow is how long after creation a still-untitled
	// session is polled every cycle so it adopts its ai-title promptly. Past
	// this window the transcript is large enough that scanning it every tick is
	// wasteful, so we fall back to agentNameRecheckInterval.
	agentNameFreshPollWindow = 2 * time.Minute
)

// PendingDelete holds state for a deferred session deletion (undo window).
type PendingDelete struct {
	Nonce         string              // unique ID for timer matching
	Session       *session.Session    // kept alive (tmux still running)
	Row           *session.SessionRow // DB snapshot for re-insert
	RepoPath      string
	DestroyWS     bool
	WorkspaceName string
	UnpinRepo     bool // unpin the repo from the sidebar on finalize (header delete)
	DeletedAt     time.Time
	// RetiredLead is the group lead this delete retired, restored by undo.
	RetiredLead *retiredLead
}

// Message types.
type (
	tickMsg          time.Time
	hookChangedMsg   struct{} // HookWatcher detected a status file change
	statusUpdateMsg  struct{ attachedSessionID string }
	sessionDeleteMsg struct {
		id               string
		err              error
		destroyWorkspace bool
		workspaceName    string
		unpinRepo        bool
		repoPath         string
	}
	// repoDeleteMsg deletes every session in a repo/worktree group (header delete).
	repoDeleteMsg struct {
		repoPath         string
		destroyWorkspace bool
		// scope is the session group the header sits in ("" = the top-level
		// tree). Only sessions rendering in that scope are deleted: a checkout
		// can hold sessions in a group and at the top level at once, and a
		// delete never reaches past the header it was pressed on.
		scope string
	}
	// originDeleteMsg forgets a whole origin group: every checkout under it
	// (the main repo plus any worktrees) and all their sessions. Each target
	// carries its own destroy decision, snapshotted at show-time so the periodic
	// gitInfo refresh can't flip a worktree classification between the user
	// ticking the checkbox and execution.
	originDeleteMsg struct {
		targets []originDeleteTarget
	}
	// originDeleteTarget is one checkout in an origin-forget, with the resolved
	// decision of whether its worktree directory is removed from disk.
	originDeleteTarget struct {
		repoPath string
		destroy  bool
		scope    string // see repoDeleteMsg.scope
	}
	pendingDeleteExpireMsg struct {
		nonce string
	}
	sessionRestartMsg struct {
		id  string
		err error
	}
	// sessionsSuspendedMsg reports that n sessions were just hibernated, so
	// Update can rebuild the list and show a toast. Persistence + action-log
	// happen at the suspend site.
	sessionsSuspendedMsg struct {
		n    int
		kind suspendKind
	}
	sessionRestartConfirmedMsg struct{ id string }
	// accountMoveConfirmedMsg is the yes of the "move a busy session?" confirm.
	accountMoveConfirmedMsg struct{ id, email string }
	sessionCreateResultMsg  struct {
		session *session.Session
		err     error
		// group is the session group this start held open (holdGroup), set on
		// failure too so the result handler always releases it.
		group string
	}
	previewMsg struct {
		sessionID string
		content   string
	}
	loadSessionsMsg struct {
		sessions     []*session.Session
		shells       []*shell.Shell
		slotBindings map[int]string
		ghAvailable  bool
		warning      string
		prCache      map[string]*session.PRCacheRow
		groups       []*session.Group
		err          error
	}
	// adoptSessionsMsg carries session rows found in SQLite that this TUI
	// doesn't know about — created by another fleet process while it ran.
	adoptSessionsMsg struct {
		sessions []*session.Session
		// repoRoots maps session ID -> git repo root, resolved on the worker.
		// session.GetRepoRoot shells out to git on a cache miss, and an adopted
		// session's path was created by another process, so the miss is
		// guaranteed — resolving it in Update() would put a git subprocess with
		// an 8s timeout on the UI loop.
		repoRoots map[string]string
	}
	// externalRemovalsMsg carries what another process took away since the last
	// sync sweep: sessions whose row was deleted (`fleet remove`) and the full
	// set of pinned checkouts whose directory no longer exists.
	externalRemovalsMsg struct {
		sessionIDs  []string
		missingPins map[string]bool
		// pinned is the SQLite pin set, so a hidden pin is restored only while
		// it is still pinned. nil means the pin table couldn't be read this
		// sweep, and the handler leaves pins untouched.
		pinned map[string]bool
	}
	// externalRelaunchMsg carries sessions another process relaunched into a
	// new tmux session (`fleet restart`, `fleet resume`, a `fleet send` wake) or
	// suspended (`fleet suspend`) since the last sync sweep.
	externalRelaunchMsg struct {
		changes []externalRelaunch
	}
	openEditorMsg struct{ err error }
	openPRMsg     struct{ err error }
	copyPRLinkMsg struct {
		number int
		err    error
	}
	quickApproveMsg      struct{ err error }
	spinnerTickMsg       struct{}
	whatsNewTickMsg      struct{}
	previewTickMsg       time.Time
	focusTickMsg         time.Time
	slotAssignTimeoutMsg struct{}
	reloadAllResultMsg   struct {
		restarted int
		skipped   int
		errors    []string
	}
	// bootstrapDoneMsg fires when the initial parallel git/origin probe
	// finishes (or hits its deadline). It dismisses the boot splash and
	// hands control to the steady-state status worker.
	bootstrapDoneMsg struct{}
	// gitInfoUpdateMsg carries a per-repo refresh result to Update, which
	// applies it via writeGitInfo. nil info is allowed (signals "no data
	// yet"); Update overwrites whatever was in the cache for `repo`.
	//
	// Update is NOT the only writer of h.gitInfoCache: the git+PR fan-out
	// writes it directly (writeGitInfo is a lock-free COW swap, safe from
	// any goroutine) because routing payloads through Update blocks on
	// Tea's unbuffered channel for the length of an attach. Readers that
	// span several h.gitInfo() loads across one decision must therefore
	// take a single snapshot and index it — see confirmDeleteOrigin.
	gitInfoUpdateMsg struct {
		repo string
		info *git.RepoInfo
	}
	// gitRepaintMsg tells Update that a worker already wrote fresh git info
	// into the cache and the sidebar should reflect it. Deliberately carries
	// no data: the git+PR fan-out publishes via writeGitInfo and only signals
	// here, so a dropped message costs a repaint, never correctness.
	gitRepaintMsg struct {
		structural bool // origin/worktree changed — needs a full flat-item rebuild
	}
	// splashFrameMsg advances the boot-splash spinner. Self-rescheduled
	// while !booted; not emitted after bootstrapDoneMsg.
	splashFrameMsg time.Time
	// shutdownFrameMsg advances the shutdown-overlay spinner. Self-rescheduled
	// while `quitting`, until the teardown command emits tea.Quit.
	shutdownFrameMsg time.Time
	// discoveryMsg carries the launchpad's scan of ~/.claude/projects back to
	// Update. Fired once, only on an empty fleet.
	discoveryMsg struct {
		items []discovery.Recent
	}
)

func spinnerTickCmd() tea.Msg {
	if FreezeAnim {
		return nil
	}
	time.Sleep(100 * time.Millisecond)
	return spinnerTickMsg{}
}

// whatsNewTickCmd paces the What's New badge shimmer. Self-rescheduled only
// while the badge is visible (see the whatsNewTickMsg handler), so it burns no
// CPU when the badge is hidden.
func whatsNewTickCmd() tea.Cmd {
	if FreezeAnim {
		return nil
	}
	return tea.Tick(whatsNewTickInterval, func(time.Time) tea.Msg { return whatsNewTickMsg{} })
}

// Home is the main Bubble Tea model.
type Home struct {
	width  int
	height int

	sessions    []*session.Session
	sessionByID map[string]*session.Session
	storage     *session.StateDB
	flatItems   []SidebarItem

	cursor     int
	viewOffset int

	// Mouse state. layout is written by renderBody each frame and read by the
	// click/wheel handlers; frameCache + viewDirty let View hand back the last
	// frame when a mouse message changed nothing (see mouse.go).
	layout            screenLayout
	frameCache        string
	viewDirty         bool
	lastMousePaint    time.Time
	mouseSettleQueued bool
	lastClickTarget   contextMenuTarget
	lastClickAt       time.Time

	isAttaching atomic.Bool

	// hooksRepaired latches once maybeRepairClaudeHooks has re-pointed a hook
	// command that had been deleted. Written on the worker, read by the tip on
	// the Update tick, hence atomic. Latched rather than sent as a message: the
	// repair happens at most once in a launch, and worker sends are dropped
	// during an attach — losing that one send would lose the tip for good.
	hooksRepaired atomic.Bool
	err           error
	errTime       time.Time
	infoMsg       string
	infoTime      time.Time

	newDialog             *NewSessionDialog
	confirmDialog         *ConfirmDialog
	renameDialog          *RenameDialog
	gate                  *gateDialog
	helpOverlay           *HelpOverlay
	settingsDialog        *SettingsDialog
	worktreeDialog        *WorktreeDialog
	createWorkspaceDialog *CreateWorkspaceDialog
	branchDialog          *BranchCheckoutDialog
	commandPalette        *CommandPaletteDialog
	contextMenu           *ContextMenuDialog
	snoozeDialog          *SnoozeDialog
	accountPicker         *AccountPickerDialog
	allowedAccounts       *AllowedAccountsDialog
	// The row the open context menu was built for. Its entries resolve their
	// subject from h.cursor, which an async rebuild can move — see contextMenuTarget.
	contextMenuTarget   contextMenuTarget
	sessionCreateDialog *SessionCreateDialog
	consentDialog       *ConsentDialog
	onboardingDialog    *OnboardingDialog
	releaseNotes        *ReleaseNotesDialog

	// Stats (stats_wiring.go): the local, never-sent personal analytics.
	// statsStore is set once in NewHome and never reassigned — the worker and the
	// attach callback tee into it off the Update goroutine — and is nil when
	// stats.db could not be opened (every recorder method is nil-safe).
	// statsScanning / statsReportGen / statsRecap* are Update-goroutine only.
	statsStore       *stats.Store
	statsView        *StatsView
	recapView        *RecapView
	statsScanning    bool
	statsReportGen   map[stats.Range]int
	statsRecap       stats.Recap   // last computed recap for the last full week
	statsRecapUnseen bool          // the "Your week" badge is showing
	statsRecapWeek   time.Time     // the last full week the tick has asked a recap for
	statsJumps       statsJumpGate // collapses held-key jump repeats (recordStatsJump)

	// What's New badge: an animated top-right indicator shown while an unseen
	// highlighted release exists. cachedReleases is loaded once at startup so
	// the badge can be computed without opening the dialog.
	cachedReleases     []releasenotes.Release
	hasUnseenWhatsNew  bool
	whatsNewFrame      int  // shimmer animation frame
	whatsNewShimmering bool // whether the ~60ms shimmer loop is currently armed

	// launchpad is the first-run experience shown when the fleet is empty:
	// recent repos mined from Claude Code history, ready to resume.
	// launchpadDismissed lets the user Esc out to the bare empty state.
	// launchpadShownPending holds launchpad_shown's repo count until the consent
	// prompt is answered — see discoveryMsg.
	launchpad             *Launchpad
	launchpadDismissed    bool
	launchpadShownPending int

	pendingWorkspaces []*PendingWorkspace // in-flight workspace creations
	pendingForkCtx    *forkContext        // set while Shift+F worktree picker is open; consumed on pick/cancel
	pendingDeletes    []PendingDelete     // undo stack for deferred deletions
	// finalizingDeletes holds entries whose undo window has expired but whose
	// background cleanup (tmux kill, hook removal, workspace destroy) is still
	// running. Quit drains both this list and pendingDeletes so an in-flight
	// kill isn't lost when fleet exits mid-cleanup.
	finalizingDeletes []PendingDelete
	pinnedRepos       map[string]bool // pinned repo paths (persist in SQLite)
	missingPins       map[string]bool // pins hidden from pinnedRepos because their directory is gone (still pinned in SQLite)

	// failedWorktreeRemovals holds worktree repo paths whose destroy failed
	// (something is still holding the directory). Such repos are re-pinned and
	// flagged in the sidebar so the user can press d to retry; cleared on a
	// successful retry. In-memory only.
	failedWorktreeRemovals map[string]bool

	// holderScanGen monotonically tags each async process scan that backs the
	// delete dialog's "will terminate …" warning, so a stale result can't write
	// onto a later prompt.
	holderScanGen int

	repoExpanded     map[string]bool // checkout-path / "origin:<key>" -> expanded state (default expanded when missing; persisted in SQLite)
	previewCache     map[string]string
	previewCacheTime map[string]time.Time
	statusRRIndex    int       // round-robin index for status updates
	lastHeavyCycleAt time.Time // wall-clock gate: heavy worker work runs at most every tickInterval
	// lastSuspendSweepAt throttles the memory-pressure idle-suspend sweep so it
	// runs on its own slow cadence inside the ~2s heavy pass.
	lastSuspendSweepAt time.Time
	// lastAdoptSweepAt throttles the externally-created-session sweep, mirroring
	// lastSuspendSweepAt. Worker-goroutine-only, so it needs no lock.
	lastAdoptSweepAt time.Time
	// lastHookRepairAt throttles the hook-command existence check, mirroring
	// lastSuspendSweepAt. Worker-goroutine-only, so it needs no lock.
	lastHookRepairAt time.Time

	// groupSnooze maps a sidebar group key ("origin:<key>" or a checkout path)
	// to its umbrella snooze deadline. Read only while building the sidebar
	// tree and written only by the wake sweep — both on the Update goroutine —
	// so a plain map needs no lock. (Deliberately NOT on the worker: unlike the
	// idle-suspend sweep, which lives there because it probes sysctl, expiry is
	// clock arithmetic and a tiny SQLite write.)
	groupSnooze map[string]time.Time
	// sessionGroups are the session groups, oldest first — the sidebar order.
	// SQLite is authoritative (a `fleet wt` run from inside a session creates
	// and joins groups from another process); the sync sweep reconciles this
	// copy. Update-goroutine only.
	sessionGroups []*session.Group
	// groupGen counts local group mutations. The sync sweep stamps the value it
	// read SQLite under, and a reply stamped before a later local change is
	// dropped rather than reverting that change in memory for a sweep.
	groupGen atomic.Int64
	// createGroup is the session group the in-flight create joins: the group
	// the cursor was in when the user started it (`a`/`A`/`n`/`w`). Captured at
	// the keypress, because a worktree create finishes long after the cursor
	// has moved on. "" = top level.
	createGroup string
	// startingInGroup counts session starts in flight per group: between
	// dispatch and the result handler's SaveSession no row references the
	// group, so collectEmptyGroups must leave it alone (holdGroup).
	startingInGroup map[string]int
	// ticketKeysByRepo memoizes ticketing.Keys per checkout for group labels,
	// which are resolved on every rebuild (Update goroutine) and would
	// otherwise re-read .fleet.json each time.
	ticketKeysByRepo map[string][]string
	// groupSnoozedAt records when each group in groupSnooze was snoozed, in
	// whole seconds like the row. Only an "until I wake it" group reads it: it
	// parks the sessions that were already in it, untouched, at that moment
	// (see parkIntent). Same goroutine and lifetime as groupSnooze; every
	// removal goes through clearGroupSnooze or dropGroupSnooze, which drop both.
	groupSnoozedAt map[string]time.Time
	// snoozeMuted is the resolved "is this session attention-muted" answer for
	// every session, recomputed in rebuildFlatItems. Exists so fleet-wide
	// consumers (statusCountsLine) consult the same resolution the sidebar rows
	// were stamped with instead of re-deriving the precedence rule — see
	// snoozeState's doc. Keyed by session ID.
	snoozeMuted map[string]bool
	// lastSnoozeSweepAt throttles the snooze sweep (wake, then park), mirroring
	// lastSuspendSweepAt.
	lastSnoozeSweepAt time.Time
	// attachAfterResumeID: when a suspended session is resumed via Enter, the
	// resume runs async; this holds its id so the sessionRestartMsg handler
	// attaches once the tmux is live again. Empty otherwise.
	attachAfterResumeID string
	// attachedSessionID is the session the user is currently attached to (empty
	// when detached). Guarded by workerMu; the memory-pressure sweep reads it to
	// avoid hibernating the pane the user is sitting in. Set/cleared in attachSession.
	attachedSessionID string

	// Status-worker liveness stamps (unix-nano), written by statusWorkerCycle and
	// read lock-free by the snapshot + the dev-only watchdog. lastWorkerCycleNano
	// is the last COMPLETED cycle; workerCycleStartNano is the in-flight cycle's
	// start (0 when idle). A stale lastWorkerCycleNano means the worker wedged —
	// the failure mode where every session's status freezes while the UI stays
	// responsive (it waits synchronously on the per-cycle git+PR fan-out).
	lastWorkerCycleNano  atomic.Int64
	workerCycleStartNano atomic.Int64
	// Same pair for gitWorker. The git+PR fan-out is the blocking work the
	// watchdog exists to catch, and it no longer runs on statusWorker — without
	// its own stamps a permanently wedged gitWorker would leave branch/dirty/PR
	// frozen while workerHeartbeat() still read healthy off statusWorker's.
	lastGitCycleNano  atomic.Int64
	gitCycleStartNano atomic.Int64
	// attachStartedAt is when the current tea.Exec attach began (0 when not
	// attached). The watchdog subtracts this window instead of skipping its
	// check, so an attach can't manufacture a stall — nor hide a real one.
	attachStartedAt atomic.Int64

	// lastTmuxStatusBar tracks the most recent (status, theme) tuple applied
	// to each session's tmux status bar so the worker can skip no-op
	// re-applies. Map is only read/written from the worker goroutine — no
	// lock needed.
	lastTmuxStatusBar map[string]string // sessionID -> "status|theme"

	// gitInfoCache holds the latest known git+PR state per repo. Stored as
	// an atomic pointer to an immutable map so reads are lock-free and
	// writes are copy-on-write: workers carry-forward by reading the
	// loaded snapshot; Update applies gitInfoUpdateMsg by copying the
	// current map, mutating the copy, and atomically swapping it in. The
	// loaded map MUST NOT be mutated by readers — always make a fresh map
	// for any write. Replaces the prior `map[string]*RepoInfo` + workerMu
	// pair, which deadlocked when callers double-locked via rebuildFlatItems.
	gitInfoCache  atomic.Pointer[map[string]*git.RepoInfo]
	repoLastHotAt map[string]time.Time // repo root -> last time a session in it was Running (worker-only access)
	// gitForceNext makes the next gitWorkerCycle refresh every repo regardless
	// of its cadence. Set by triggerGitRefresh, consumed by the cycle.
	gitForceNext atomic.Bool
	// prCacheUnsaved holds repo roots whose PR cache row failed to persist, so
	// the next refresh retries the write. Written from the fan-out goroutines.
	prCacheUnsaved sync.Map
	ghAvailable    bool // cached gh CLI availability

	hookWatcher *hooks.HookWatcher

	// Focus mode (split view).
	focusMode     bool
	controlClient *tmux.ControlClient
	cachedSidebar string // cached sidebar render for focus mode
	sidebarDirty  bool   // true when sidebar needs rebuild

	// Filter.
	filterInput  textinput.Model
	filterActive bool
	filterText   string

	// Terminal drawer (shells). Shells are non-agent terminals scoped to a
	// repo/worktree, shown in the drawer (never the sidebar). The drawer is
	// either hidden or focused (always-typing: keystrokes go to the active
	// shell, a few Ctrl chords drive the chrome). See drawer.go.
	shells            []*shell.Shell // all live shells, all repos (mirror of the shells table)
	drawerMode        drawerMode     // drawerHidden / drawerTyping
	drawerProgress    float64        // animated slide 0 (closed) → 1 (open)
	drawerTarget      float64        // where the slide is heading
	drawerActiveTab   int            // index into shellsForActiveRepo()
	drawerHeight      int            // max body rows when open (from config; clamped at render)
	drawerCloseArmed  bool           // ⌃W pressed once on a running shell; confirm close with ⌃W again
	drawerTickRunning bool           // a drawerTypeTick loop is live; guards against spawning duplicates on fast toggling
	drawerRepo        string         // repo the drawer is scoped to (frozen at open)
	drawerInnerW      int            // last-rendered drawer body inner width (drives the live emulator size)
	drawerInnerH      int            // last-rendered drawer body inner height (stable terminal rows)

	// Live terminal stream for the active shell: a tmux control-mode reader
	// streams the pane's %output into an insulated emulator, rendered each frame
	// (replaces the old capture-pane polling). shellStreamTarget is the tmux
	// session the reader is attached to (changes on tab switch / restart).
	shellReader        *tmux.OutputReader
	shellTerm          *vterm.Terminal
	shellStreamTarget  string
	shellStreamPending string      // target of an in-flight async attach ("" = none); dedups dispatches
	shellReseedPending bool        // a capture-pane re-seed of a blank emulator is in flight
	shellWake          atomic.Bool // coalesces output→render wakes (true = one shellOutputMsg in flight)

	// Slot hotkeys (RTS-style quick access: digit=jump, double-digit=attach, alt+digit or =<digit>=bind).
	slotBindings      map[int]string // slot (0-9) -> session ID
	lastSlotTapSlot   int            // -1 when no pending tap
	lastSlotTapAt     time.Time
	slotAssignMode    int // 0=off, 1=bind pending (=<digit>), 2=unbind pending (==<digit>)
	slotAssignExpires time.Time

	// Floating toast overlay (bottom-right).
	toasts *ToastStack

	// Contextual tips (bottom-right hint box). See tips.go.
	tipEpisodeDismissed map[string]bool          // recurring tips dismissed this episode (in-memory)
	tipVisibleFor       map[string]time.Duration // tipOnce: cumulative time actually on screen
	lastTipTickAt       time.Time                // wall clock of the previous refreshTips, for the delta
	activeTipID         string                   // tip currently rendered (set by refreshTips)
	// agentSkillInstalled drives the `fleet skill install` tip. Sampled once in
	// NewHome rather than from the tip's active() func, which runs on the ~2s
	// Update tick where filesystem calls don't belong. An install performed
	// mid-session therefore isn't noticed until the next launch — acceptable,
	// since the tip is tipOnce and retires on its own either way.
	agentSkillInstalled bool
	// zellijShiftEnterTip drives the zellij Shift+Enter tip: running inside
	// zellij, on a tmux where fleet enables extended keys (on 3.5 / 3.6.x it
	// doesn't, and the binding the tip suggests couldn't work). Sampled once
	// in NewHome, like agentSkillInstalled; the tmux half is only asked under
	// zellij, so nobody else pays for it.
	zellijShiftEnterTip bool

	// macOS TCC: tmux can't read ~/Documents/~/Desktop/~/Downloads once its server
	// daemonizes. Probed lazily (once per protected root per launch) when a session
	// or shell is created under one; drives the tcc-blocked tip. Read/written on the
	// Update goroutine only. See probeTCCCmd / tips.go.
	tccProbed       map[string]bool // protected root -> probe dispatched this launch
	tccBlockedRoots map[string]bool // protected root -> tmux read blocked

	// Recently picked palette item IDs (most recent first). In-memory only.
	recentPaletteIDs []string

	// Config.
	cfg     *config.Config
	version string

	// Claude accounts. accounts is the on-disk set of subscriptions; usage is
	// their quota state, written by the background worker and read while
	// assigning a session, so it follows gitInfoCache's immutable-snapshot
	// pattern rather than a lock.
	accounts       *claudeaccount.Store
	accountUsage   atomic.Pointer[map[string]claudeaccount.Usage]
	accountsDialog *AccountsDialog
	connectLinear  *ConnectLinearDialog
	connectJira    *ConnectJiraDialog

	// pendingTicketID is set when a ticket was picked from the palette and the
	// worktree dialog is being opened for it. Consumed when that dialog shows,
	// so it can never leak into the next unrelated `w`.
	pendingTicketID string
	// pendingTicketProvider is the Kind of the tracker pendingTicketID came
	// from, consumed with it. It is what lets the dialog resolve a ticket the
	// repo's own keys don't cover — picking a ticket IS choosing to work on it.
	pendingTicketProvider string
	// accountWorkerOnce guards the quota poller — see startAccountWorker.
	accountWorkerOnce sync.Once
	// identityCheckedAt paces the per-account login check. Touched only by the
	// account worker goroutine, so it needs no lock.
	identityCheckedAt map[string]time.Time
	// ambientEmail is who the default (no pinned account) login is, resolved
	// off-thread by the account worker; "" until known. See ambientIdentity.
	ambientMu        sync.RWMutex
	ambientEmail     string
	ambientCheckedAt time.Time
	// accountLoginCancel stops the in-flight login watcher, if any. Written from
	// Update and from the tea.Exec completion callback, hence the mutex.
	accountLoginMu     sync.Mutex
	accountLoginCancel context.CancelFunc
	// originKeyCache memoizes git.GetOriginKey per repo path — see
	// allowedAccountsFor, which needs the answer on the Update goroutine.
	originKeyMu    sync.Mutex
	originKeyCache map[string]string

	// Pre-resolved per-install identity (device hash + git name/email +
	// OS version). Discovered in main.go before the TUI starts so Init
	// doesn't shell out on the Bubble Tea Update() thread.
	identity analytics.Identity

	// Bug report / diagnostics.
	errorHistory *ErrorHistory
	actionLog    *ActionLog
	bugReport    *BugReportDialog

	// Background worker for async status/git/PR updates.
	statusTrigger         chan struct{} // buffered(1), triggers worker
	gitTrigger            chan struct{} // buffered(1), triggers gitWorker out of band
	priorityStatusUpdates chan string   // buffered, session IDs with fresh hook changes — drained before round-robin
	// workerMu now protects only h.sessions (worker snapshots the slice at
	// the top of each cycle; Update mutates on add/remove/restore). The
	// git/PR cache moved off the lock entirely — see h.gitInfoCache /
	// h.gitInfo / h.writeGitInfo, which use an atomic.Pointer with
	// copy-on-write writes for fully lock-free reads.
	workerMu      sync.Mutex
	ctx           context.Context
	cancel        context.CancelFunc
	workerStarted bool

	// program is the running tea.Program, injected by cmd/fleet/main.go via
	// SetProgram before p.Run(). Worker goroutines push state updates back
	// to Update via h.send(msg) so Update remains the writer of model fields
	// — no lock contracts to honor at call sites. The exception is
	// gitInfoCache, which the git+PR fan-out writes directly via its atomic
	// COW swap; h.send blocks for the whole of an attach, which is too long
	// to hold a fan-out goroutine. Nil during tests that drive Update
	// directly; send() is a no-op in that case.
	program *tea.Program

	startTime time.Time // app start time for uptime tracking

	// First-run action trace (internal/ui/firstrun_trace.go). Set once in
	// NewHome and never reassigned — the status worker and the attach callback
	// read it off the Update goroutine — and nil for every run past the first,
	// which is the whole cost a regular pays for this.
	firstRun *firstRunTrace
	// The dialog traceModalOpened last saw, so a dialog appearing is recorded
	// once rather than on every Update it is up for. Update-goroutine only.
	traceModal string

	// Throttles the "gh rate-limited" WARN log so it doesn't fire every
	// 2s tick. Reset to time.Time{} when a refresh comes back clean.
	lastRateLimitWarn time.Time

	// Boot splash. `booted` is false until the bootstrap fan-out resolves
	// every visible repo's OriginKey (or the 4s deadline expires); while
	// false, View() returns the splash and the steady-state worker has
	// not started.
	booted            bool
	splashFrame       int
	bootstrapRepos    int          // total repos the bootstrap is waiting on (for progress UI)
	bootstrapResolved atomic.Int32 // goroutines that have finished within the current bootstrap fan-out

	// Shutdown overlay. Once `quitting` is set, View() renders `frozenFrame`
	// (the last body, captured at quit time) dimmed with a "Shutting down…"
	// box overlaid, while the blocking teardown runs off the Update loop.
	// `shutdownFrame` advances the box's spinner.
	quitting      bool
	shutdownFrame int
	frozenFrame   string

	// Frost mode (frost.go). frost is nil unless a run is active; keyTrail is
	// the trailing window of sidebar keys its trigger matches against.
	frost    *frost.Scene
	keyTrail []string

	// Rendering diagnostics (accumulated counters for bug reports).
	renderStats RenderStats
}

// NewHome creates the main TUI model.
func NewHome(storage *session.StateDB, cfg *config.Config, version string, identity analytics.Identity) *Home {
	ctx, cancel := context.WithCancel(context.Background())

	fi := NewTextInput()
	fi.Placeholder = "filter..."
	fi.CharLimit = 64
	fi.SetWidth(20)

	// Apply theme — PaletteByName falls back to the flagship default when
	// cfg.Theme is empty or unknown.
	ApplyPalette(PaletteByName(cfg.Theme))
	ApplyDisplayConfig(cfg)
	// Every worktree provider is resolved from a repo path alone, so the
	// user-wide placement setting rides package state set once here.
	workspace.SetGlobalWorktreePath(cfg.WorktreePath)

	h := &Home{
		storage:                storage,
		sessionByID:            make(map[string]*session.Session),
		repoExpanded:           make(map[string]bool),
		groupSnooze:            make(map[string]time.Time),
		groupSnoozedAt:         make(map[string]time.Time),
		lastTmuxStatusBar:      make(map[string]string),
		slotBindings:           make(map[int]string),
		lastSlotTapSlot:        -1,
		toasts:                 NewToastStack(),
		tipEpisodeDismissed:    make(map[string]bool),
		tipVisibleFor:          make(map[string]time.Duration),
		agentSkillInstalled:    skill.AnyInstalled(),
		zellijShiftEnterTip:    os.Getenv("ZELLIJ") != "" && tmux.ExtendedKeysUsable(),
		tccProbed:              make(map[string]bool),
		tccBlockedRoots:        make(map[string]bool),
		pinnedRepos:            make(map[string]bool),
		missingPins:            make(map[string]bool),
		failedWorktreeRemovals: make(map[string]bool),
		newDialog:              NewNewSessionDialog(),
		confirmDialog:          NewConfirmDialog(),
		renameDialog:           NewRenameDialog(),
		gate:                   newGateDialog(),
		helpOverlay:            NewHelpOverlay(),
		settingsDialog:         NewSettingsDialog(cfg),
		worktreeDialog:         NewWorktreeDialog(),
		createWorkspaceDialog:  NewCreateWorkspaceDialog(),
		branchDialog:           NewBranchCheckoutDialog(),
		commandPalette:         NewCommandPaletteDialog(),
		contextMenu:            NewContextMenuDialog(),
		snoozeDialog:           NewSnoozeDialog(),
		accountPicker:          NewAccountPickerDialog(),
		allowedAccounts:        NewAllowedAccountsDialog(),
		sessionCreateDialog:    NewSessionCreateDialog(),
		consentDialog:          NewConsentDialog(),
		onboardingDialog:       NewOnboardingDialog(cfg),
		releaseNotes:           NewReleaseNotesDialog(),
		statsView:              NewStatsView(),
		recapView:              NewRecapView(),
		launchpad:              NewLaunchpad(),
		bugReport:              NewBugReportDialog(),
		previewCache:           make(map[string]string),
		previewCacheTime:       make(map[string]time.Time),
		repoLastHotAt:          make(map[string]time.Time),
		filterInput:            fi,
		cfg:                    cfg,
		version:                version,
		identity:               identity,
		errorHistory:           NewErrorHistory(50),
		actionLog:              NewActionLog(100),
		statusTrigger:          make(chan struct{}, 1),
		gitTrigger:             make(chan struct{}, 1),
		priorityStatusUpdates:  make(chan string, 256),
		ctx:                    ctx,
		cancel:                 cancel,
		startTime:              time.Now(),
	}
	if firstRunTraceShouldRecord() {
		h.firstRun = newFirstRunTrace(h.startTime)
	}
	h.statsStore = openStatsStoreOrNil()
	// The startup scan computes this week's recap; the tick only asks again
	// once the week rolls over (maybeRecapNewWeek).
	h.statsRecapWeek = stats.LastFullWeekStart(time.Now())
	h.drawerHeight = cfg.GetDrawerHeight()
	// Seed the What's New "seen" version only on a genuinely fresh install, so a
	// brand-new install doesn't light up the badge for releases that predate it.
	// An existing user meeting this feature for the first time also has an empty
	// seen version, but IsFirstRun is false for them — so they still get the
	// current release's highlights (including What's New's own announcement)
	// instead of being silently stamped as caught-up.
	if cfg.IsFirstRun() && cfg.GetReleaseNotesSeenVersion() == "" {
		cfg.MarkReleaseNotesSeen(releasenotes.NormalizeVersion(version))
	}
	emptyCache := make(map[string]*git.RepoInfo)
	h.gitInfoCache.Store(&emptyCache)

	h.accounts = claudeaccount.Load()
	h.accountsDialog = NewAccountsDialog()
	h.connectLinear = NewConnectLinearDialog()
	h.connectJira = NewConnectJiraDialog()
	// Fleet identifies as itself to Anthropic, not as claude-code. Measured
	// 2026-08-04: the messages endpoint serves fleet/<version> identically, so
	// there is nothing to gain by impersonating the CLI.
	claudeaccount.SetUserAgent(version)
	// One startup line carrying the whole multi-account picture, so a bug
	// report shows the configuration without needing the user to describe it.
	debuglog.Logger.Info("claude accounts ready",
		"count", h.accounts.Len(), "strategy", cfg.GetAccountStrategy(),
		"manual_default", cfg.DefaultAccount, "origins_restricted", len(cfg.AllowedAccounts),
		"conflicting_auth", claudeaccount.GuardConflictingAuth().Name)
	emptyUsage := make(map[string]claudeaccount.Usage)
	h.accountUsage.Store(&emptyUsage)
	// Sessions resolve their token at launch through this, so re-adding an
	// account with a fresh token takes effect on the next relaunch without
	// touching any live Session.
	session.SetAccountConfigDirFunc(h.accounts.ConfigDirFor)
	return h
}

// writeAccountUsage swaps one account's reading into the snapshot.
//
// CompareAndSwap, not Load-copy-Store: the quota poll runs on the worker and an
// account add runs on the Update goroutine, so a plain store can land on top of
// a concurrent one and silently drop the newer reading until the next poll
// cycle. Same shape and same fix as writeGitInfo.
func (h *Home) writeAccountUsage(mutate func(map[string]claudeaccount.Usage)) {
	for {
		cur := h.accountUsage.Load()
		next := make(map[string]claudeaccount.Usage, len(*cur)+1)
		maps.Copy(next, *cur)
		mutate(next)
		if h.accountUsage.CompareAndSwap(cur, &next) {
			return
		}
	}
}

// accountUsageSnapshot returns the current immutable quota snapshot. The
// returned map MUST NOT be mutated.
func (h *Home) accountUsageSnapshot() map[string]claudeaccount.Usage {
	if p := h.accountUsage.Load(); p != nil {
		return *p
	}
	return nil
}

// allowedAccountsFor returns the accounts permitted for sessions at repoPath,
// or nil for unrestricted.
//
// Resolved from the cached git info rather than shelling out, since this runs
// on the Update goroutine. An origin the cache hasn't reached yet reads as
// unrestricted — which is also the default, so the fallback can only ever be
// permissive in the same way an unconfigured origin already is.
func (h *Home) allowedAccountsFor(repoPath string) []string {
	if len(h.cfg.AllowedAccounts) == 0 {
		return nil
	}
	// The cache is populated asynchronously, so for the first seconds after
	// launch it has no OriginKey for a repo. Returning nil there would read as
	// "no restriction" — Select treats an empty allowlist as unrestricted — and
	// a session created in that window could land on a disallowed account. With
	// an allowlist configured, resolve it directly rather than guess.
	origin := ""
	if info, ok := h.gitInfo()[repoPath]; ok && info != nil {
		origin = info.OriginKey
	}
	if origin == "" {
		origin = h.originKeyFor(repoPath)
	}
	// GetOriginKey always answers — a repo with no remote keys as
	// "local:<dir>", which is exactly how the sidebar groups it, so an origin
	// allowlist can be written against a local-only checkout too.
	return h.cfg.GetAllowedAccounts(OriginExpandKey(origin))
}

// accountAllowedFor reports whether email passes an origin's allowlist. An empty
// allowlist means unrestricted, matching claudeaccount.Select.
func accountAllowedFor(email string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	return slices.Contains(allowed, email)
}

// originKeyFor resolves a repo's origin key, memoized for the process.
//
// git.GetOriginKey shells out, and this runs on the Update goroutine — pressing
// `a` on a repo on a slow or networked filesystem would block the whole TUI, and
// launchLaunchpadSet multiplies it by one call per selected repo. A repo's
// origin does not meaningfully change while fleet is open, so one exec per repo
// per process buys the correctness without the recurring stall.
//
// Only reached when an allowlist is configured and the git cache has not yet
// warmed, which is a few seconds after launch at most.
func (h *Home) originKeyFor(repoPath string) string {
	h.originKeyMu.Lock()
	defer h.originKeyMu.Unlock()
	if origin, ok := h.originKeyCache[repoPath]; ok {
		return origin
	}
	origin := git.GetOriginKey(repoPath)
	if h.originKeyCache == nil {
		h.originKeyCache = make(map[string]string)
	}
	h.originKeyCache[repoPath] = origin
	return origin
}

// Init implements tea.Model.
func (h *Home) Init() tea.Cmd {
	return tea.Batch(
		h.loadSessions,
		h.tick(),
		h.previewTick(),
		h.loadReleaseNotes(), // compute the What's New badge without opening the dialog
		warmTickets(),        // resolve tracker credentials off the Update goroutine
		statsKickCmd(),       // first incremental transcript scan, after boot settles
	)
}

// warmTickets resolves every stored tracker credential once, at startup.
//
// It has to happen here rather than lazily because a provider's Available() is
// consulted from the Update goroutine — the worktree dialog asks it while a
// frame is being built — and it must never be the thing that reads a keychain.
// So the keychain reads are done once, here, and Available() afterwards is two
// atomic loads. Reading the account behind each one is the same story one level
// up: the Connect dialogs and the tracker-key display want it, and neither is a
// good place to discover you need a network round trip.
func warmTickets() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for kind, err := range ticketing.WarmAccounts(ctx) {
			debuglog.Logger.Debug("ticket: could not read account at startup",
				"provider", kind, "error", err)
		}
		return ticketsWarmedMsg{}
	}
}

// ticketsWarmedMsg says warmTickets has finished. Group labels memoize each
// checkout's tracker keys (ticketKeysByRepo), and a rebuild that ran before the
// warm-up memoized none — credentials unread, team memberships unknown — which
// would otherwise hold for the rest of the session, leaving group headers
// without their ticket prefix and letting a departing lead freeze that.
type ticketsWarmedMsg struct{}

// SetProgram wires up the running tea.Program so worker goroutines can
// push state updates back to Update via h.send. Called once from
// cmd/fleet/main.go after tea.NewProgram and before p.Run().
func (h *Home) SetProgram(p *tea.Program) {
	h.program = p
}

// gitInfo returns the current immutable snapshot of the git/PR cache.
// Safe to read from any goroutine. The returned map MUST NOT be mutated —
// readers are guaranteed it won't change underneath them only because
// writers copy-on-write via writeGitInfo.
func (h *Home) gitInfo() map[string]*git.RepoInfo {
	if p := h.gitInfoCache.Load(); p != nil {
		return *p
	}
	return nil
}

// writeGitInfo COW-updates the cache: copies the current map, runs the
// mutation, and CAS-swaps the new map in. CAS retries on contention so
// concurrent writers (production: only Update; tests: bootstrap per-repo
// goroutines) can all succeed without locks. If mutate returns false the
// swap is skipped.
func (h *Home) writeGitInfo(mutate func(m map[string]*git.RepoInfo) bool) {
	for {
		oldP := h.gitInfoCache.Load()
		var old map[string]*git.RepoInfo
		if oldP != nil {
			old = *oldP
		}
		next := make(map[string]*git.RepoInfo, len(old)+1)
		for k, v := range old {
			next[k] = v
		}
		if mutate != nil && !mutate(next) {
			return
		}
		if h.gitInfoCache.CompareAndSwap(oldP, &next) {
			return
		}
	}
}

// send pushes a message to the Update loop from a background goroutine.
// In production h.program is wired by main.go; tests skip that, leaving this a
// no-op — every remaining sender already applies its own state and uses the
// message purely as a repaint/toast hint.
//
// Callers on the status or git worker MUST guard this with isAttaching:
// program.Send is a rendezvous on Tea's unbuffered msgs channel, and tea.Exec
// suspends the loop that drains it for the whole of an attach.
func (h *Home) send(msg tea.Msg) {
	if h.program != nil {
		h.program.Send(msg)
		return
	}
}

// Update implements tea.Model.
func (h *Home) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if perfwatch.Enabled() {
		tok := perfwatch.MarkUpdateStart(fmt.Sprintf("%T", msg))
		defer perfwatch.MarkUpdateEnd(tok)
	}
	// While shutting down, the blocking teardown runs off-loop (see beginQuit);
	// keep the spinner animating and swallow everything else so no key or worker
	// message mutates state the teardown goroutine is touching concurrently. A
	// second Ctrl+C is the escape hatch: if teardown wedges (a stuck worktree
	// remove, a wedged telemetry drain), force an immediate exit rather than
	// spinning forever with no way out.
	if h.quitting {
		switch m := msg.(type) {
		case shutdownFrameMsg:
			h.shutdownFrame++
			return h, h.shutdownTick()
		case tea.KeyPressMsg:
			if m.String() == "ctrl+c" {
				return h, tea.Quit
			}
		}
		return h, nil
	}
	// A dialog can open from a message as easily as from a key, so the check
	// runs after the message is handled rather than at each Show() call site.
	if h.firstRun != nil {
		defer h.traceModalOpened()
	}
	// Every message repaints, because any of them may have changed the screen —
	// except a mouse message, which is guilty until proven innocent: the wheel
	// arrives in bursts of hundreds per second and v2 renders after every one
	// (see mouse.go). A handler that changes something sets this back.
	_, isMouse := msg.(tea.MouseMsg)
	h.viewDirty = !isMouse

	// Stats' own messages (scan progress, reports, the recap). Command results,
	// not keys, so routeToModal never sees them.
	if cmd, ok := h.handleStatsMsg(msg); ok {
		return h, cmd
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		h.renderStats.RecordResize(msg.Width, msg.Height)
		resized := msg.Width != h.width || msg.Height != h.height
		// Only log resizes after the initial one (startup always sends one).
		if h.width > 0 && resized {
			debuglog.Logger.Info("window resized",
				"from", fmt.Sprintf("%dx%d", h.width, h.height),
				"to", fmt.Sprintf("%dx%d", msg.Width, msg.Height),
				"resize_count", h.renderStats.ResizeCount,
			)
		}
		h.width = msg.Width
		h.height = msg.Height
		h.sidebarDirty = true
		// Bubble Tea sends one of these on every SIGWINCH, size change or not —
		// a tmux client attaching is enough — so only a real change ends the run.
		if h.frost != nil && resized {
			h.endFrost() // the frozen frame no longer fits
		}
		h.newDialog.SetSize(msg.Width, msg.Height)
		h.confirmDialog.SetSize(msg.Width, msg.Height)
		h.renameDialog.SetSize(msg.Width, msg.Height)
		h.gate.SetSize(msg.Width, msg.Height)
		h.helpOverlay.SetSize(msg.Width, msg.Height)
		h.settingsDialog.SetSize(msg.Width, msg.Height)
		h.worktreeDialog.SetSize(msg.Width, msg.Height)
		h.createWorkspaceDialog.SetSize(msg.Width, msg.Height)
		h.branchDialog.SetSize(msg.Width, msg.Height)
		h.commandPalette.SetSize(msg.Width, msg.Height)
		h.contextMenu.SetSize(msg.Width, msg.Height)
		h.snoozeDialog.SetSize(msg.Width, msg.Height)
		h.accountPicker.SetSize(msg.Width, msg.Height)
		h.allowedAccounts.SetSize(msg.Width, msg.Height)
		h.sessionCreateDialog.SetSize(msg.Width, msg.Height)
		h.accountsDialog.SetSize(msg.Width, msg.Height)
		h.connectLinear.SetSize(msg.Width, msg.Height)
		h.connectJira.SetSize(msg.Width, msg.Height)
		h.consentDialog.SetSize(msg.Width, msg.Height)
		h.onboardingDialog.SetSize(msg.Width, msg.Height)
		h.bugReport.SetSize(msg.Width, msg.Height)
		h.releaseNotes.SetSize(msg.Width, msg.Height)
		h.statsView.SetSize(msg.Width, msg.Height)
		h.recapView.SetSize(msg.Width, msg.Height)
		h.syncViewport()
		// The dropdown is pinned to a sidebar row, and a resize moves that row
		// (syncViewport may also re-scroll). Re-anchor so it doesn't strand.
		if h.contextMenu.IsVisible() {
			h.contextMenu.SetAnchor(h.contextMenuAnchor())
		}
		if h.snoozeDialog.IsVisible() {
			h.snoozeDialog.SetAnchor(h.contextMenuAnchor())
		}
		if h.accountPicker.IsVisible() {
			h.accountPicker.SetAnchor(h.contextMenuAnchor())
		}
		if h.allowedAccounts.IsVisible() {
			h.allowedAccounts.SetAnchor(h.contextMenuAnchor())
		}
		return h, nil

	case tea.KeyPressMsg:
		return h.handleKey(msg)

	case tea.MouseMsg:
		return h.handleMouse(msg)

	case mouseSettleMsg:
		// The trailing frame a throttled wheel burst skipped. viewDirty is
		// already true (this is not a mouse message), so returning paints it.
		h.mouseSettleQueued = false
		h.lastMousePaint = time.Now()
		return h, nil

	case tea.PasteMsg: // cmd+v — v2 delivers paste as its own message, not a KeyMsg
		return h.handlePaste(msg)

	case drawerAnimTickMsg: // drive the terminal-drawer slide
		h.syncShellStream() // attach/resize the live stream as the drawer opens
		if h.drawerStep() {
			return h, h.drawerAnimTick()
		}
		return h, nil

	case drawerTypeTickMsg: // backstop: keep the live stream attached + sized while open
		if h.drawerMode != drawerTyping {
			h.drawerTickRunning = false // stop the loop (teardown ran on close); a reopen starts a fresh one
			return h, nil
		}
		h.syncShellStream()
		return h, h.drawerTypeTick()

	case shellOutputMsg:
		// The reader pushed new bytes into the emulator; clear the wake latch so
		// the next chunk can schedule another frame. Returning re-renders the View.
		h.shellWake.Store(false)
		return h, nil

	case shellStreamReadyMsg:
		// An async stream attach completed; install it if still wanted.
		h.applyShellStream(msg)
		return h, nil

	case shellReseedMsg:
		// A capture-pane re-seed of a blank emulator completed off-thread. Apply
		// only if the same shell is still streaming AND still blank, so we never
		// clobber content the live reader has since delivered.
		h.shellReseedPending = false
		if len(msg.seed) > 0 && h.shellTerm != nil && h.shellStreamTarget == msg.target &&
			strings.TrimSpace(h.shellTerm.Render()) == "" {
			h.shellTerm.Write(msg.seed)
			h.shellWake.Store(false)
		}
		return h, nil

	case shellCreateResultMsg:
		if msg.err != nil {
			h.setError("shell_create_failed", msg.err)
			return h, nil
		}
		h.workerMu.Lock()
		h.shells = append(h.shells, msg.sh)
		h.workerMu.Unlock()
		if err := h.storage.SaveShell(msg.sh.ToRow()); err != nil {
			debuglog.Logger.Error("storage: SaveShell", "id", msg.sh.ID, "err", err)
		}
		// Focus the new tab if it's in the drawer's current scope.
		shells := h.shellsForActiveRepo()
		for i, s := range shells {
			if s.ID == msg.sh.ID {
				h.drawerActiveTab = i
			}
		}
		h.syncShellStream() // attach the live stream to the newly-focused shell
		// Probe for a TCC-blocked folder against the now-live tmux server.
		return h, h.probeTCCCmd(msg.sh.RepoPath)

	case shellRestartMsg:
		if msg.err != nil {
			h.setError("shell_restart_failed", msg.err)
			return h, nil
		}
		if err := h.storage.UpdateShellTmuxName(msg.id, msg.tmuxName); err != nil {
			debuglog.Logger.Error("storage: UpdateShellTmuxName", "id", msg.id, "err", err)
		}
		h.syncShellStream() // re-attach the live stream to the restarted session
		return h, nil

	case tickMsg:
		return h.handleTick()

	case hookChangedMsg:
		// HookWatcher detected a status file change. Do immediate hook-only sync,
		// then hand sessions whose hook changed to the worker via the priority queue
		// so they get a full UpdateStatus() within ~100ms instead of waiting for round-robin.
		h.workerMu.Lock()
		changed := h.syncHookStatuses(h.sessions, false) // UI loop: no rotation I/O
		h.workerMu.Unlock()
		h.rebuildFlatItems()
		h.enqueuePriorityUpdates(changed)
		return h, h.listenForHookChanges

	case statusUpdateMsg:
		// Returned after detaching from session.
		h.isAttaching.Store(false)
		// Immediate hook sync (data already in HookWatcher from hooks that fired during attach).
		h.workerMu.Lock()
		changed := h.syncHookStatuses(h.sessions, false) // UI loop: no rotation I/O
		h.workerMu.Unlock()
		h.rebuildFlatItems()
		h.enqueuePriorityUpdates(changed)
		// Also trigger full background refresh for pane captures, git, etc.
		// Both workers: git skipped every cycle during the attach we just left,
		// so branch/dirty/PR are as stale as the attach was long.
		h.triggerGitRefresh()
		select {
		case h.statusTrigger <- struct{}{}:
		default:
		}
		return h, nil

	case sessionCreateMsg:
		return h.handleSessionCreate(msg)

	case accountLoginMsg:
		return h, h.runAccountLogin(msg.relogin)

	case accountLoggedInMsg:
		return h.handleAccountLoggedIn(msg)

	case accountRemoveMsg:
		// Read before Remove drops the record — it is the only thing that knows
		// where this account's directory lives.
		dir := h.accounts.ConfigDirFor(msg.email)
		if !h.accounts.Remove(msg.email) {
			return h, nil
		}
		// A deliberate remove used to leak what an abandoned add cleans up: the
		// dir stayed on disk holding the mirrored .claude.json, Provision kept
		// refreshing it on every launch, and re-adding the same subscription minted
		// a fresh random dir and orphaned another one.
		//
		// The Keychain login is deliberately left alone. Deleting it would log that
		// subscription out of Claude Code entirely — a far larger action than
		// "remove from fleet", and not fleet's credential to revoke. The confirm
		// dialog says so, because a survivor nobody names is a surprise.
		//
		// Handed back as a tea.Cmd rather than run here: this is a RemoveAll, and
		// nothing that touches the filesystem for an unbounded time belongs on the
		// Update goroutine. The dir is small in practice (RemoveAll unlinks the
		// shared symlinks rather than walking into ~/.claude) but it holds Claude
		// Code's own caches, and on a network-mounted home it would stall every
		// frame.
		cleanup := h.removeConfigDirCmd(msg.email, dir)
		// Sessions still naming this account fall back to the ambient login
		// rather than failing to launch — see Store.ConfigDirFor.
		if h.cfg.DefaultAccount == msg.email {
			h.cfg.DefaultAccount = ""
			if err := h.cfg.Save(); err != nil {
				debuglog.Logger.Error("failed to save config after clearing default account", "err", err)
			}
		}
		return h, tea.Batch(h.persistAccounts("Removed "+msg.email), cleanup)

	case accountRenameMsg:
		if !h.accounts.SetLabel(msg.email, msg.label) {
			return h, nil
		}
		return h, h.persistAccounts("")

	case accountReorderMsg:
		if !h.accounts.Reorder(msg.email, msg.delta) {
			return h, nil
		}
		return h, h.persistAccounts("")

	case accountStrategyMsg:
		h.cfg.AccountStrategy = claudeaccount.ParseStrategy(msg.strategy)
		if err := h.cfg.Save(); err != nil {
			h.setError("account_strategy_save_failed", fmt.Errorf("could not save account strategy: %w", err))
			return h, nil
		}
		h.logAction("account strategy", h.cfg.AccountStrategy, true)
		// Manual with nothing pinned is a mode that silently does nothing —
		// Select falls through to the automatic modes — so the toast asks for the
		// second keystroke rather than reporting success and leaving it there.
		if h.accountsDialog.manualNeedsDefault() {
			h.setInfo("Strategy: Manual — press ⏎ on an account to pin it")
		} else {
			h.setInfo("Strategy: " + claudeaccount.StrategyLabel(h.cfg.AccountStrategy))
		}
		return h, nil

	case accountDefaultPickedMsg:
		return h, h.setDefaultAccount(msg.email)

	case accountSetDefaultMsg:
		// Only the manual strategy consults this, so setting it under an
		// automatic strategy would be a control that visibly does nothing.
		if h.cfg.GetAccountStrategy() != claudeaccount.StrategyManual {
			h.setInfo("Press s to switch to the Manual strategy before pinning an account")
			return h, nil
		}
		h.cfg.DefaultAccount = msg.email
		if err := h.cfg.Save(); err != nil {
			h.setError("default_account_save_failed", fmt.Errorf("could not save default account: %w", err))
			return h, nil
		}
		return h, h.persistAccounts("Default account: " + msg.email)

	case forkSessionMsg:
		ag := msg.agent
		if ag == "" {
			ag = agent.Parse(h.cfg.GetDefaultAgent())
		}
		if !ag.SupportsFork() {
			// forkSelected refuses first; this keeps any other sender from
			// resuming — and taking over — the parent's conversation.
			h.setInfo("cannot fork: " + ag.DisplayName() + " has no fork")
			return h, nil
		}
		analytics.Track(analytics.EventForkSession, map[string]interface{}{"agent": string(ag)})
		s := session.NewSession(msg.title, msg.path)
		s.WorkspaceName = msg.workspaceName
		s.ForkFromID = msg.parentClaudeSessionID
		s.Agent = ag
		if h.groupByID(msg.group) != nil {
			s.SetGroupID(msg.group)
		}
		heldGroup := h.holdGroup(s.GroupID())
		// Inherit rather than re-pick: the fork resumes the parent's
		// conversation, so it has to authenticate as the account that
		// conversation belongs to. A fork whose account was chosen afresh would
		// resume against a different subscription and lose the prompt cache.
		// An empty account is only re-picked when the parent never carried one.
		// "" is a live identity — it means the ambient login — so using it as
		// the "unset" sentinel would reassign a fork whose conversation belongs
		// to the ambient account, and the fork would resume it as someone else.
		s.Account = msg.account
		if !msg.accountSet && s.Account == "" {
			// A blocked policy leaves the fork on the ambient login here rather
			// than refusing: this is the fork of a session that already exists,
			// and the parent's own creation was gated by the same rule. The
			// refusal belongs at creation, not on a resume of work already done.
			s.Account, _ = h.resolveAccount(ag, msg.path)
		}
		// Record which conversation we're forking from. The fork resumes the
		// source session's ClaudeSessionID; if that id is stale (a missed
		// rotation), the fork opens the wrong conversation (issue #142). Logging
		// the source id + parent claude id here lets a bug report pin whether the
		// parent we forked was the source's current conversation. staleClaude is
		// set only when ResolveLaunchID caught a frozen id and forked past it
		// (issue #226) — the one line that says the recovery fired.
		forkLog := []any{
			"newID", s.ID,
			"newTitle", msg.title,
			"sourceID", msg.sourceSessionID,
			"sourceTitle", msg.sourceTitle,
			"parentClaude", msg.parentClaudeSessionID,
			"destPath", msg.path,
		}
		if msg.staleClaudeSessionID != "" {
			forkLog = append(forkLog, "staleClaude", msg.staleClaudeSessionID)
		}
		debuglog.Logger.Info("forking session", forkLog...)
		parentSessionID := msg.parentClaudeSessionID
		sourcePath := msg.sourcePath
		destPath := msg.path
		return h, func() tea.Msg {
			// Stage the parent's Claude transcript into the destination cwd's
			// project dir so `claude --resume <id> --fork-session` finds it.
			// Only needed when forking into a different cwd — same-cwd forks
			// already have the transcript in place.
			if sourcePath != "" && sourcePath != destPath {
				if err := session.CopyClaudeForkTranscript(parentSessionID, sourcePath, destPath); err != nil {
					return sessionCreateResultMsg{err: fmt.Errorf("stage parent transcript: %w", err), group: heldGroup}
				}
			}
			seedDirTrust(ag, destPath)
			if err := s.Start(); err != nil {
				return sessionCreateResultMsg{err: err, group: heldGroup}
			}
			return sessionCreateResultMsg{session: s, group: heldGroup}
		}

	case sessionCreateResultMsg:
		return h.handleSessionCreateResult(msg)

	case adoptSessionsMsg:
		return h.handleAdoptSessions(msg)

	case groupSyncMsg:
		return h.handleGroupSync(msg)

	case ticketsWarmedMsg:
		h.forgetTicketKeys()
		return h, nil

	case externalRemovalsMsg:
		return h.handleExternalRemovals(msg)

	case externalRelaunchMsg:
		return h.handleExternalRelaunches(msg)

	case tccProbeResultMsg:
		if !msg.determined {
			// Inconclusive (no server yet / tmux error) — unlatch so a later create
			// re-probes instead of caching a false "not blocked" for the whole launch.
			delete(h.tccProbed, msg.root)
			return h, nil
		}
		h.tccBlockedRoots[msg.root] = msg.blocked
		if msg.blocked {
			debuglog.Logger.Info("tcc: tmux blocked from protected folder", "root", msg.root)
		}
		return h, nil

	case slotAssignTimeoutMsg:
		if h.slotAssignMode != 0 && !time.Now().Before(h.slotAssignExpires) {
			h.slotAssignMode = 0
		}
		return h, nil

	case sessionDeleteMsg:
		if msg.err != nil {
			h.setError("session_delete_failed", msg.err)
			return h, nil
		}
		// Engagement signals: lifetime, prompt count, and orphaned-flag tell us
		// whether the session was actually used before being thrown away.
		if s, ok := h.sessionByID[msg.id]; ok {
			lifetime := time.Since(s.CreatedAt).Seconds()
			analytics.Distribution(analytics.MetricSessionLifetimeSeconds, lifetime, nil)
			if s.PromptCount > 0 {
				analytics.Distribution(analytics.MetricSessionPromptsPerSession, float64(s.PromptCount), nil)
			}
			if s.LastAccessedAt.IsZero() {
				analytics.Track(analytics.EventSessionOrphaned, map[string]interface{}{
					"lifetime_seconds": int(lifetime),
				})
			}
		}
		analytics.Track(analytics.EventSessionDeleted, nil)
		h.recordStats(stats.ActionDelete) // here, not at the confirm prompt: this is the yes
		return h.deferDelete(msg)

	case repoDeleteMsg:
		h.recordStats(stats.ActionDelete)
		return h.deferDeleteRepo(msg)

	case originDeleteMsg:
		h.recordStats(stats.ActionDelete)
		return h.deferDeleteOrigin(msg)

	case pendingDeleteExpireMsg:
		return h.handlePendingDeleteExpire(msg)

	case sessionRestartMsg:
		if msg.err != nil {
			h.setError("restart_failed", fmt.Errorf("restart failed: %w", msg.err))
		}
		// Update storage with new status and tmux session name.
		if s, ok := h.sessionByID[msg.id]; ok {
			if err := h.storage.UpdateStatus(s.ID, string(s.GetStatus())); err != nil {
				debuglog.Logger.Error("storage: UpdateStatus after restart", "id", s.ID, "err", err)
			}
			// The relaunch ran off-loop and set the status there, so the status it
			// left behind is the one fact we have.
			h.recordStatus(s.ID, "", s.GetStatus())
			if err := h.storage.UpdateTmuxSession(s.ID, s.TmuxSessionName); err != nil {
				debuglog.Logger.Error("storage: UpdateTmuxSession after restart", "id", s.ID, "err", err)
			}
		}
		h.rebuildFlatItems()
		// A resume-from-suspend requested an attach once the tmux was live again.
		if h.attachAfterResumeID == msg.id {
			h.attachAfterResumeID = ""
			if msg.err != nil {
				// Resume failed — return the row to Suspended so Enter can retry,
				// instead of stranding it in Starting/Error (which Enter can't wake).
				if s, ok := h.sessionByID[msg.id]; ok {
					h.recordStatus(s.ID, s.GetStatus(), session.StatusSuspended)
					s.SetStatus(session.StatusSuspended)
					if err := h.storage.UpdateStatus(s.ID, string(session.StatusSuspended)); err != nil {
						debuglog.Logger.Error("storage: UpdateStatus after failed resume", "id", s.ID, "err", err)
					}
					h.rebuildFlatItems()
				}
				return h, nil
			}
			// Attach the session we actually resumed — the cursor may have moved
			// during the async Restart, so attachSelected() (cursor-based) could
			// drop the user into a different session.
			return h, h.attachSessionByID(msg.id)
		}

	case sessionsSuspendedMsg:
		// Persistence + action-log already happened at the suspend site (worker or
		// manual cmd goroutine). Here we just refresh the list and confirm to the user.
		h.rebuildFlatItems()
		if msg.n > 0 {
			noun := "session"
			if msg.n > 1 {
				noun = "sessions"
			}
			switch msg.kind {
			case suspendSnoozed:
				h.setInfo(fmt.Sprintf("Suspended %d snoozed %s to free memory · enter to resume", msg.n, noun))
			case suspendIdleSweep:
				h.setInfo(fmt.Sprintf("Suspended %d idle %s to free memory · enter to resume", msg.n, noun))
			default:
				h.setInfo(fmt.Sprintf("Suspended %d %s · enter to resume", msg.n, noun))
			}
		}

	case sessionRestartConfirmedMsg:
		if s, ok := h.sessionByID[msg.id]; ok {
			return h, h.restartSession(s)
		}
		return h, nil

	case commandPaletteMsg:
		return h.dispatchPaletteSelection(msg)

	case gateOpenMsg:
		// The prompt has already closed itself, so the frozen frame is the
		// ordinary screen, not the prompt.
		return h, h.startFrost()

	case snoozeSelectedMsg:
		// Same discipline as contextMenuMsg: the picker names a row, and an
		// async rebuild may have moved the cursor while it was open, so put the
		// cursor back before applying — otherwise a session finishing mid-pick
		// could snooze a row the dialog never named.
		if !h.focusContextMenuTarget() {
			h.setInfo("That row is gone — nothing to snooze")
			return h, nil
		}
		sc, ok := h.snoozeScopeAtCursor()
		if !ok {
			return h, nil
		}
		h.applySnoozeUntil(sc, msg.until, msg.durationID)
		// An "until I wake it" snooze suspends what is already at rest now
		// rather than on the next sweep. A no-op unless such a snooze (the
		// session's own or its group's) covers something in this scope.
		return h, h.parkSnoozedNow(h.inSnoozeScope(sc))

	case accountPickedMsg:
		// Same discipline as snoozeSelectedMsg: the picker named one row, and an
		// async rebuild may have moved the cursor while it was open. Getting this
		// wrong here bills a different session's work to the chosen subscription.
		if !h.focusContextMenuTarget() {
			h.setInfo("That session is gone — nothing to move")
			return h, nil
		}
		return h, h.requestMoveToAccount(msg.email)

	case accountMoveConfirmedMsg:
		// The confirm is modal, but an async rebuild can still move the cursor
		// under it; moving the wrong session bills the wrong subscription.
		if s := h.selectedSession(); s == nil || s.ID != msg.id {
			h.setInfo("That session is gone — nothing to move")
			return h, nil
		}
		return h, h.moveSelectedToAccount(msg.email)

	case allowedAccountsSetMsg:
		// Deliberately not the focusContextMenuTarget dance the pickers above do.
		// That exists because those handlers resolve their subject from the cursor,
		// which an async rebuild can move; this write is keyed by an origin the
		// message carries, so there is no cursor left to race.
		//
		// Checked here rather than inside SetAllowedAccounts, because "empty" is
		// only expressible on the raw key: OriginExpandKey always prefixes
		// "origin:", so a guard on its result can never fire, and an empty origin
		// would sail past it as the bare key "origin:" — persisted, and reported
		// back to the user as a saved rule.
		if msg.originKey == "" {
			debuglog.Logger.Error("allowed accounts: refusing to save a rule with no origin")
			return h, nil
		}
		if err := h.cfg.SetAllowedAccounts(OriginExpandKey(msg.originKey), msg.emails); err != nil {
			h.setError("account_rules_save_failed", fmt.Errorf("could not save account rules: %w", err))
			return h, nil
		}
		h.logAction("allowed accounts", fmt.Sprintf("%s → %s", msg.originKey, allowedSummary(msg.emails)), true)
		h.setInfo(fmt.Sprintf("%s — %s", labelForOrigin(msg.originKey), allowedSummary(msg.emails)))
		return h, nil

	case contextMenuMsg:
		// Put the cursor back on the row the menu was opened for before dispatching —
		// an async rebuild may have moved it while the menu was up, and every handler
		// resolves its subject from the cursor.
		if !h.focusContextMenuTarget() {
			h.setInfo("That row is gone — nothing to act on")
			return h, nil
		}
		// The group picker's ids carry a group id; the action log and the
		// first-run trace get the enum part only.
		logged := msg.id
		if strings.HasPrefix(logged, moveToGroupPrefix) {
			logged = strings.TrimSuffix(moveToGroupPrefix, ":")
		}
		h.logAction("context menu: "+logged, "", true)
		return h.dispatchCommand(msg.id)

	case reloadAllResultMsg:
		for _, s := range h.sessions {
			if err := h.storage.UpdateStatus(s.ID, string(s.GetStatus())); err != nil {
				debuglog.Logger.Error("storage: UpdateStatus after reload all", "id", s.ID, "err", err)
			}
			if err := h.storage.UpdateTmuxSession(s.ID, s.TmuxSessionName); err != nil {
				debuglog.Logger.Error("storage: UpdateTmuxSession after reload all", "id", s.ID, "err", err)
			}
		}
		h.rebuildFlatItems()
		// Trigger immediate status refresh.
		select {
		case h.statusTrigger <- struct{}{}:
		default:
		}
		if len(msg.errors) > 0 {
			h.setError("reload_all_failed", fmt.Errorf("reloaded %d sessions, %d failed: %s",
				msg.restarted, len(msg.errors), strings.Join(msg.errors, ", ")))
		} else if msg.restarted > 0 {
			h.setInfo(fmt.Sprintf("Reloaded %d sessions (%d skipped)", msg.restarted, msg.skipped))
		}
		return h, nil

	case groupRenameMsg:
		h.renameGroup(msg.id, msg.name)
		return h, nil

	case groupCreateMsg:
		h.createGroupForSession(msg.sessionID, msg.name)
		return h, h.fetchPreviewForSelected()

	case sessionRenameMsg:
		if s, ok := h.sessionByID[msg.id]; ok {
			// Manual rename on a previously auto-named session = signal that
			// our auto-title heuristic produced a bad name.
			if s.TitleGenerated && !s.ManuallyRenamed {
				analytics.Track(analytics.EventManualRenameAfterAuto, nil)
			}
			s.Title = msg.newTitle
			s.ManuallyRenamed = true
			analytics.Track(analytics.EventSessionRenamed, nil)
			h.recordStats(stats.ActionRename)
			if err := h.storage.UpdateTitle(s.ID, msg.newTitle); err != nil {
				debuglog.Logger.Error("storage: UpdateTitle (rename)", "id", s.ID, "err", err)
			}
			if err := h.storage.MarkManuallyRenamed(s.ID); err != nil {
				debuglog.Logger.Error("storage: MarkManuallyRenamed", "id", s.ID, "err", err)
			}
			h.rebuildFlatItems()
		}
		return h, nil

	case settingsClosedMsg:
		// Re-read tick interval from config after settings change.
		// Also reconcile the live analytics client with the (possibly
		// changed) telemetry mode — otherwise the change only takes
		// effect on next launch. If the user just enabled telemetry
		// mid-session, mark them active today so DAU catches them now.
		analytics.SyncEnabled(h.cfg.GetTelemetryMode(), h.version, h.identity)
		analytics.Heartbeat()
		// Once per commit with the final theme, not once per ←/→ through the live
		// preview — and only after SyncEnabled, so a user who turned telemetry off
		// (or down to Basic) in this same visit isn't tracked by the old client.
		if msg.theme != "" {
			analytics.Track(analytics.EventThemeChanged, map[string]interface{}{"theme": msg.theme})
		}
		// Re-read the drawer height (clamped) so a change takes effect without a
		// relaunch; the next render/sync resizes the live stream to match.
		h.drawerHeight = h.cfg.GetDrawerHeight()
		// Worktree placement is package state read at provider resolution, so a
		// change applies to the next worktree without a relaunch.
		workspace.SetGlobalWorktreePath(h.cfg.WorktreePath)
		// Display toggles are live, but the density flag changes BuildFlatItems
		// output (inter-group spacer rows), so rebuild the flattened list.
		h.rebuildFlatItems()
		return h, nil

	case onboardingClosedMsg:
		// Theme was applied live during the picker; nothing to re-read.
		if msg.kept {
			h.trace(traceThemeKeep)
		} else {
			h.trace(traceThemeSkip)
		}
		return h, nil

	case consentResultMsg:
		// Accept → full (usage + git identity); decline → minimal (the same
		// usage, anonymously). "Off" is Settings-only. Persist
		// the mode so we don't ask again, clearing any legacy bool so it can't
		// shadow the new field, then run startup analytics in the chosen mode.
		mode := config.TelemetryMinimal
		if msg.accepted {
			mode = config.TelemetryFull
			h.trace(traceConsentFull)
		} else {
			h.trace(traceConsentBasic)
		}
		h.cfg.TelemetryMode = mode
		h.cfg.Telemetry = nil
		h.cfg.AnalyticsConsentSeen = true
		if err := h.cfg.Save(); err != nil {
			debuglog.Logger.Error("config: save after consent", "err", err)
		}
		// Both outcomes initialize the client and send the same events; only
		// full mode attaches git identity and a people profile.
		h.workerMu.Lock()
		repoCount := len(session.GroupByRepo(h.sessions))
		h.workerMu.Unlock()
		h.fireStartupAnalytics(repoCount)
		if h.launchpadShownPending > 0 {
			analytics.Track(analytics.EventLaunchpadShown, map[string]interface{}{
				"discovered_repos": h.launchpadShownPending,
			})
			h.launchpadShownPending = 0
		}
		// First-run theme onboarding follows the consent prompt.
		h.maybeShowOnboarding()
		return h, nil

	case releaseNotesLoadedMsg:
		h.releaseNotes.SetData(msg.releases, msg.err)
		if msg.err == nil {
			h.cachedReleases = msg.releases
			h.recomputeWhatsNew()
		}
		return h, h.ensureWhatsNewShimmer()

	case bugReportClosedMsg:
		// Closing here covers the submit path too: it files the issue from inside
		// a tea.Cmd, which cannot reach the dialog, so without this the form sat
		// on "Creating issue..." forever and had to be dismissed by hand (#233).
		//
		// Gated on submitting because the message carries no identity: esc during
		// a submit hides the form and emits one, so pressing `!` again lands a
		// fresh form that the still-pending gh result would otherwise close —
		// taking the description typed into it. A form that isn't mid-submit is
		// never the one this result belongs to.
		if h.bugReport.submitting {
			h.bugReport.Hide()
		}
		if msg.url != "" {
			// The submit path also opens the URL in a browser, but that is only a
			// logged warning when it fails — this line is the confirmation the
			// user is guaranteed to get.
			h.setInfo("Issue created: " + msg.url)
		}
		return h, nil

	case bugReportOpenErrMsg:
		h.bugReport.submitting = false
		h.setError("bug_report_submit_failed", msg.err)
		return h, nil

	case openEditorMsg:
		if msg.err != nil {
			h.setError("editor_open_failed", fmt.Errorf("editor: %w", msg.err))
			return h, nil
		}
		h.recordStats(stats.ActionEditorOpen)
		return h, nil

	case openPRMsg:
		if msg.err != nil {
			h.setError("pr_open_failed", msg.err)
			return h, nil
		}
		h.recordStats(stats.ActionPROpen)
		return h, nil

	case copyPRLinkMsg:
		if msg.err != nil {
			h.setError("pr_link_copy_failed", msg.err)
			return h, nil
		}
		h.recordStats(stats.ActionCopyPRLink)
		h.setInfo(fmt.Sprintf("Copied PR #%d link", msg.number))
		return h, nil

	case quickApproveMsg:
		if msg.err != nil {
			h.setError("approve_failed", fmt.Errorf("approve: %w", msg.err))
			return h, nil
		}
		h.recordStats(stats.ActionQuickApprove)
		return h, nil

	case branchListMsg:
		if msg.err != nil {
			h.branchDialog.ShowError(msg.err.Error())
			return h, nil
		}
		h.branchDialog.Show(msg.branches, msg.repoPath, msg.isDirty, msg.userEmail)
		return h, nil

	case branchCheckoutMsg:
		h.branchDialog.Hide()
		if msg.err != nil {
			h.setError("checkout_failed", fmt.Errorf("checkout: %w", msg.err))
			return h, nil
		}
		// Refresh git info off the Update goroutine — RefreshGitInfo shells
		// out to git, which would otherwise block repaint/key handling until
		// it returns. The existing gitInfoUpdateMsg pipeline writes the new
		// info into the lock-free cache and rebuilds the sidebar.
		repoPath := msg.repoPath
		refresh := func() tea.Msg {
			return gitInfoUpdateMsg{repo: repoPath, info: git.RefreshGitInfo(repoPath)}
		}
		// Trigger PR refresh for new branch. Git lives on its own worker now, so
		// this needs gitTrigger — statusTrigger would only wake pane detection.
		h.triggerGitRefresh()
		select {
		case h.statusTrigger <- struct{}{}:
		default:
		}
		return h, refresh

	case statusSnapshotMsg:
		if msg.err != nil {
			h.setError("snapshot_failed", fmt.Errorf("snapshot: %w", msg.err))
		} else {
			h.setInfo("Snapshot saved: " + msg.path)
		}
		return h, nil

	case reportSnapshotMsg:
		// Silent on failure: the dialog renders the reason inline, and a toast
		// behind a modal would only stack noise the reporter can't act on.
		h.bugReport.SetSnapshot(msg.snap)
		return h, nil

	case statusMisdetectedMsg:
		analytics.Track(analytics.EventStatusMisdetected, map[string]interface{}{
			"shown":            msg.shown,
			"expected":         msg.expected,
			"agent":            msg.agent,
			"hook_status":      msg.hookStatus,
			"pane_detected":    msg.paneDetect,
			"mismatch":         msg.mismatch,
			"included_content": msg.wroteContent,
		})
		return h, nil

	case previewMsg:
		h.previewCache[msg.sessionID] = msg.content
		h.previewCacheTime[msg.sessionID] = time.Now()
		return h, nil

	case workspaceListMsg:
		if msg.err != nil {
			h.worktreeDialog.Hide()
			h.clearPendingFork()
			h.setError("worktree_list_failed", fmt.Errorf("worktree list: %w", msg.err))
			return h, nil
		}
		if msg.provider.IsCustom() {
			// Custom provider: go straight to create workspace dialog.
			h.worktreeDialog.Hide()
			h.createWorkspaceDialog.Show(msg.provider, msg.repoPath)
			return h, nil
		}
		// Seed gitInfoCache for the normalized main-clone path when it isn't
		// already tracked, so the Creating… phantom (and the anti-flicker seed in
		// workspaceCreateResultMsg) group under the real origin instead of a
		// spurious local:<dir> header. Harmless when the path is already known.
		if msg.originKey != "" {
			h.writeGitInfo(func(next map[string]*git.RepoInfo) bool {
				if _, ok := next[msg.repoPath]; ok {
					return false
				}
				next[msg.repoPath] = &git.RepoInfo{OriginKey: msg.originKey}
				return true
			})
		}
		h.worktreeDialog.Show(msg.workspaces, h.sessions, msg.provider, msg.repoPath, msg.defaultBranch, msg.bound, msg.branches)
		if id := h.pendingTicketID; id != "" {
			// Consumed here and nowhere else, so a ticket picked once cannot
			// leak into the next unrelated `w`.
			kind := h.pendingTicketProvider
			h.pendingTicketID, h.pendingTicketProvider = "", ""
			// Resolved here rather than in the dialog, which acts only on what
			// it was handed. Nil when the provider is unknown or has since
			// disconnected; the dialog then falls back to the repo's own keys.
			var p ticket.Provider
			if found, ok := ticketing.ByKind(kind); ok && found.Available() {
				p = found
			}
			if cmd := h.worktreeDialog.PrefillTicket(id, p); cmd != nil {
				return h, cmd
			}
		}
		return h, nil

	case workspaceSelectedMsg:
		if ctx := h.pendingForkCtx; ctx != nil {
			h.clearPendingFork()
			return h, h.dispatchForkToWorktree(ctx, msg.info.Path, msg.info.Name)
		}
		return h.handleSessionCreate(sessionCreateMsg{
			path:          msg.info.Path,
			title:         msg.info.Name,
			workspaceName: msg.info.Name,
		})

	case showCreateWorkspaceMsg:
		h.worktreeDialog.Hide()
		h.createWorkspaceDialog.Show(msg.provider, msg.repoPath)
		return h, nil

	case showWorktreeDialogMsg:
		h.createWorkspaceDialog.Hide()
		// Re-fetch worktree list for the same repo.
		if msg.repoPath != "" {
			h.worktreeDialog.ShowLoading()
			return h, tea.Batch(h.fetchWorkspaceListForRepo(msg.repoPath), spinnerTickCmd)
		}
		return h, nil

	case workspaceCreateMsg:
		// Close dialog immediately — creation runs in background.
		h.createWorkspaceDialog.Hide()
		analytics.Track(analytics.EventWorkspaceCreated, map[string]interface{}{
			"provider": func() string {
				if msg.provider.IsCustom() {
					return "shell"
				}
				return "git"
			}(),
		})

		pw := &PendingWorkspace{
			ID:       generatePendingID(),
			Name:     msg.name,
			RepoPath: msg.repoPath,
			// Decided now: the create finishes seconds later, by which time the
			// cursor — and the next create's group — may be anywhere.
			GroupID: h.takeCreateGroup(),
		}
		h.pendingWorkspaces = append(h.pendingWorkspaces, pw)

		// Expand the origin group and the checkout, then rebuild sidebar so the
		// phantom is visible — when creation is triggered from an origin header the
		// group may be collapsed, which would otherwise hide the phantom row.
		if pw.GroupID != "" {
			h.setExpanded(GroupExpandKey(pw.GroupID), true)
		}
		h.setExpanded(scopedKey(pw.GroupID, OriginExpandKey(h.originOf(msg.repoPath))), true)
		h.setExpanded(scopedKey(pw.GroupID, msg.repoPath), true)
		h.rebuildFlatItems()

		// Auto-select the phantom entry.
		for i, item := range h.flatItems {
			if item.Pending != nil && item.Pending.ID == pw.ID {
				h.cursor = i
				h.syncViewport()
				break
			}
		}

		pendingID := pw.ID
		provider := msg.provider
		repoPath := msg.repoPath
		name := msg.name
		branch := msg.branch
		baseBranch := msg.baseBranch
		copyClaudeSettings := h.cfg.IsCopyClaudeSettingsEnabled() && !provider.IsCustom()
		tkt := msg.ticket
		moveState := h.cfg.IsTicketStartStateEnabled()
		tracker := ""
		if tkt != nil {
			if p, ok := ticketing.ByKind(tkt.Provider); ok {
				tracker = p.Name()
			}
		}
		return h, tea.Batch(func() tea.Msg {
			// Refresh the base ref before branching from it: `worktree add`
			// resolves origin/<base> out of this clone and never asks the
			// remote, so without this a worktree silently starts behind and the
			// first thing it needs is a merge. Advisory, exactly like the file
			// copies below — a failed fetch costs freshness, never the worktree.
			//
			// Here rather than when `w` opens: the dialog is already closed and
			// the Creating… phantom is already spinning, so the round trip is
			// invisible. Fetching at open time would either hold the box shut
			// for it or move the suggestion rows under the cursor when it landed.
			//
			// Skipped for a branch that already exists, on the same rule the CLI
			// path keeps: Create's no-`-b` retry drops the base, so the fetch
			// would refresh a ref `worktree add` never reads.
			if !provider.IsCustom() && baseBranch != "" && !git.BranchExists(repoPath, branch) {
				if ferr := git.FetchBaseRef(repoPath, baseBranch); ferr != nil {
					debuglog.Logger.Debug("base fetch failed; branching from local refs",
						"repo", repoPath, "base", baseBranch, "err", ferr)
				}
			}
			info, err := provider.Create(repoPath, name, branch, baseBranch)
			var tres *ticket.Result
			var terr error
			if err == nil && info != nil && info.Path != "" {
				if copyClaudeSettings {
					copyClaudeSettingsFile(repoPath, info.Path)
				}
				workspace.CopyConfiguredFiles(repoPath, info.Path)
				// Third file step, same posture as the two above: advisory
				// only. Once the worktree exists the session always starts, so
				// a tracker outage costs the prompt, never the worktree.
				tres, terr = materializeTicket(repoPath, info.Path, tkt, moveState)
			} else if err == nil && info != nil && info.Path == "" {
				debuglog.Logger.Debug("workspace create returned empty path — skipping file copies",
					"repo", repoPath, "name", name)
			}
			return workspaceCreateResultMsg{
				info: info, err: err, pendingID: pendingID, repoPath: repoPath,
				ticket: tres, ticketErr: terr, ticketTracker: tracker,
			}
		}, spinnerTickCmd)

	case workspaceCreateResultMsg:
		createdGroup := h.pendingGroup(msg.pendingID)
		h.removePendingWorkspace(msg.pendingID)

		if msg.err != nil {
			h.setError("workspace_create_failed", fmt.Errorf("workspace create failed: %w", msg.err))
			analytics.Track(analytics.EventGitCommandFailure, map[string]interface{}{"command": "worktree_create"})
			h.clearPendingFork()
			h.rebuildFlatItems()
			// Clamp cursor if it was on the removed phantom.
			if h.cursor >= len(h.flatItems) && len(h.flatItems) > 0 {
				h.cursor = len(h.flatItems) - 1
			}
			return h, nil
		}
		// Seed gitInfoCache for the new checkout from the source repo's
		// OriginKey so the first sidebar render groups it under the
		// parent origin instead of flickering through a "local:<dir>"
		// header until the worker observes the new path. If the source
		// itself isn't resolved yet (cold start), skip — RefreshGitInfo
		// will fill it in on the next cycle.
		if msg.info != nil && msg.info.Path != "" {
			h.writeGitInfo(func(next map[string]*git.RepoInfo) bool {
				src, ok := next[msg.repoPath]
				if !ok || src == nil || src.OriginKey == "" {
					return false
				}
				next[msg.info.Path] = &git.RepoInfo{
					OriginKey:      src.OriginKey,
					IsWorktreeRepo: true,
				}
				return true
			})
		}

		h.recordStats(stats.ActionWorktreeNew)
		if ctx := h.pendingForkCtx; ctx != nil {
			h.clearPendingFork()
			return h, h.dispatchForkToWorktree(ctx, msg.info.Path, msg.info.Name)
		}
		if line := ticketStatusLine(msg.ticketTracker, msg.ticket, msg.ticketErr); line != "" {
			h.setInfo(line)
		}
		prompt := ""
		if msg.ticket != nil {
			prompt = msg.ticket.Prompt
		}
		return h.handleSessionCreate(sessionCreateMsg{
			path:          msg.info.Path,
			title:         msg.info.Name,
			workspaceName: msg.info.Name,
			prompt:        prompt,
			group:         createdGroup,
			groupSet:      true,
		})

	case paletteTicketsMsg:
		// Routed here for the same reason the worktree dialog's messages are:
		// routeToModal only carries key and paste messages, so a tea.Cmd result
		// reaches a dialog only if Update forwards it.
		if msg.err != nil {
			debuglog.Logger.Debug("ticket: could not list assigned issues", "error", msg.err)
			h.commandPalette.SetTickets(nil)
			return h, nil
		}
		h.commandPalette.SetTickets(h.ticketPaletteItems(msg.tickets))
		return h, nil

	case worktreeTicketTickMsg, worktreeTicketsMsg:
		// Routed here, not through routeToModal: that is only reached from
		// handleKey and handlePaste, so it carries key and paste messages only.
		// These two are tea.Cmd results — the debounce firing and the lookup
		// replying — and with no case here they were dropped in Update and the
		// suggestion list never appeared at all. Both self-guard on visibility
		// and generation, so forwarding unconditionally is safe.
		dialog, cmd := h.worktreeDialog.Update(msg)
		h.worktreeDialog = dialog
		return h, cmd
	case linearDisconnectedMsg:
		h.forgetTicketKeys()
		h.connectLinear.Show() // re-reads the (now empty) credential state
		// Show() resets the dialog's error, so the failure is applied after it,
		// not before. Forwarding is what makes a refused keychain delete visible
		// at all: it used to be discarded outright, leaving the credential on
		// disk to reappear at the next launch with nothing having said so.
		dialog, cmd := h.connectLinear.Update(msg)
		h.connectLinear = dialog
		return h, cmd
	case linearConnectedMsg:
		h.forgetTicketKeys()
		dialog, cmd := h.connectLinear.Update(msg)
		h.connectLinear = dialog
		h.setInfo("Linear connected — " + msg.workspace.Name)
		return h, cmd
	case jiraDisconnectedMsg:
		h.forgetTicketKeys()
		h.connectJira.Show() // re-reads the (now empty) credential state
		dialog, cmd := h.connectJira.Update(msg)
		h.connectJira = dialog
		return h, cmd
	case jiraConnectedMsg:
		h.forgetTicketKeys()
		dialog, cmd := h.connectJira.Update(msg)
		h.connectJira = dialog
		h.setInfo("Jira connected — " + msg.account.Name)
		return h, cmd
	case jiraConnectFailedMsg:
		dialog, cmd := h.connectJira.Update(msg)
		h.connectJira = dialog
		return h, cmd
	case linearConnectFailedMsg:
		// Routed here rather than through routeToModal, which only carries key
		// presses: this arrives from a tea.Cmd while the dialog is showing a
		// spinner, and it is the only thing that can take it out of that state.
		dialog, cmd := h.connectLinear.Update(msg)
		h.connectLinear = dialog
		return h, cmd
	case deleteCleanupDoneMsg:
		for i, pd := range h.finalizingDeletes {
			if pd.Session.ID == msg.sessionID {
				h.finalizingDeletes = append(h.finalizingDeletes[:i], h.finalizingDeletes[i+1:]...)
				break
			}
		}
		if msg.destroyAttempted {
			h.handleWorktreeDestroyResult(msg)
		} else if msg.workspaceErr != nil {
			h.setError("workspace_destroy_failed", fmt.Errorf("workspace destroy: %w", msg.workspaceErr))
		}
		return h, nil

	case worktreeHoldersScannedMsg:
		names := uniqueCommands(msg.holders)
		line := "No background processes to stop"
		if len(names) > 0 {
			line = fmt.Sprintf("Will terminate %d process(es): %s", len(msg.holders), strings.Join(names, ", "))
		}
		h.confirmDialog.SetScan(msg.gen, msg.dirtyPrefix+line)
		return h, nil

	case previewTickMsg:
		// Fast preview-only tick — skips status/git work, just refreshes the preview pane.
		if h.focusMode {
			return h, h.previewTick() // focus mode has its own faster tick
		}
		cmds := []tea.Cmd{h.previewTick()}
		// Cache-only liveness. IsAlive forks `tmux has-session` on a cache miss,
		// and this runs every 500ms on the Update goroutine — when the status
		// worker is busy the cache goes stale and that fork became the single
		// largest stall class in the perfwatch dumps. An unknown answer fetches
		// anyway: fetchPreview is a tea.Cmd, so it costs nothing here, and
		// skipping would blank a live session's preview.
		if sel := h.selectedSession(); sel != nil {
			if alive, known := sel.IsAliveCached(); !known || alive {
				cmds = append(cmds, h.fetchPreview(sel))
			}
		}
		return h, tea.Batch(cmds...)

	case focusTickMsg:
		if !h.focusMode {
			return h, nil
		}
		s := h.selectedSession()
		if s == nil {
			h.focusMode = false
			h.sidebarDirty = true
			return h, nil
		}
		// Only a *known* dead session drops focus mode. focusTick is 100ms, so
		// resolving a cache miss here would fork tmux ten times a second on the
		// Update goroutine; and ejecting the user because the cache happened to
		// be stale is the worse of the two ways to be wrong.
		if alive, known := s.IsAliveCached(); known && !alive {
			h.focusMode = false
			h.sidebarDirty = true
			return h, nil
		}
		return h, tea.Batch(h.fetchPreviewFresh(s), h.focusTick())

	case spinnerTickMsg:
		// Advance spinner in whichever dialog is active.
		if h.worktreeDialog.IsVisible() && h.worktreeDialog.loading {
			h.worktreeDialog.frame++
			return h, spinnerTickCmd
		}
		if h.branchDialog.IsVisible() && h.branchDialog.loading {
			h.branchDialog.frame++
			return h, spinnerTickCmd
		}
		if h.createWorkspaceDialog.IsVisible() && h.createWorkspaceDialog.creating {
			h.createWorkspaceDialog.frame++
			return h, spinnerTickCmd
		}
		// Animate pending workspace spinners in sidebar.
		if len(h.pendingWorkspaces) > 0 {
			for _, pw := range h.pendingWorkspaces {
				pw.Frame++
			}
			return h, spinnerTickCmd
		}
		return h, nil

	case frostTickMsg:
		// Self-rescheduling only while a run is active.
		if h.frost == nil {
			return h, nil
		}
		h.frost.Step()
		if h.frost.Done() {
			h.endFrost()
			return h, nil
		}
		return h, frostTickCmd()

	case whatsNewTickMsg:
		// Advance the badge shimmer; stop the loop (and stop burning CPU) the
		// moment the badge is hidden or a modal takes the screen.
		if !h.hasUnseenWhatsNew || h.modalOpen() {
			h.whatsNewShimmering = false
			return h, nil
		}
		h.whatsNewFrame++
		return h, whatsNewTickCmd()

	case gitInfoUpdateMsg:
		// Workers push per-repo refresh results here. Update is the sole
		// writer of gitInfoCache and goes through writeGitInfo's COW so
		// concurrent readers (View, worker carry-forward) see a stable
		// immutable snapshot. Empty repo paths are filtered defensively.
		//
		// Only origin grouping and the worktree flag feed BuildFlatItems;
		// branch/dirty/PR are rendered live from the cache. So rebuild the
		// flat item list only when one of those structural fields actually
		// changed — otherwise a refresh just marks the sidebar dirty for a
		// re-render. This collapses the per-cycle, all-repos burst (one
		// message per repo) from N full rebuilds down to, in steady state,
		// zero.
		if msg.repo != "" {
			prev := h.gitInfo()[msg.repo]
			h.writeGitInfo(func(next map[string]*git.RepoInfo) bool {
				next[msg.repo] = msg.info
				return true
			})
			if structuralGitChange(prev, msg.info) {
				h.rebuildFlatItems()
			} else {
				h.sidebarDirty = true
			}
		}
		return h, nil

	case gitRepaintMsg:
		// The cache is already current (the fan-out wrote it); this only
		// decides how much of the sidebar has to be recomputed.
		if msg.structural {
			h.rebuildFlatItems()
		} else {
			h.sidebarDirty = true
		}
		return h, nil

	case bootstrapDoneMsg:
		h.booted = true
		h.rebuildFlatItems()
		// Land the cursor on the first actionable row (a session) instead
		// of the first origin header — first keystroke does something
		// useful immediately.
		if idx := FirstSessionItem(h.flatItems); idx >= 0 {
			h.cursor = idx
			h.syncViewport()
		}
		go h.statusWorker()
		// Started here, not earlier: gitWorker and the bootstrap probe both
		// touch repoLastHotAt unlocked, and bootstrap is done by now.
		go h.gitWorker()
		h.startAccountWorker()
		return h, nil

	case splashFrameMsg:
		if h.booted {
			return h, nil
		}
		h.splashFrame++
		return h, h.splashTick()

	case discoveryMsg:
		h.launchpad.SetItems(msg.items)
		// The boot splash stayed up during the scan; reveal the UI now in one
		// transition (launchpad if we found anything, bare empty state if not).
		if !h.booted {
			h.booted = true
			go h.statusWorker()
			// Empty fleet still needs git/PR refresh: this path never emits
			// bootstrapDoneMsg, so without this gitWorker would never start and
			// branch/dirty/PR would stay blank for the whole process lifetime.
			// No bootstrap probe runs here, so the repoLastHotAt reasoning holds.
			go h.gitWorker()
			h.startAccountWorker()
		}
		if h.launchpadActive() {
			h.trace(traceLaunchpadShown)
		}
		if len(msg.items) > 0 {
			// On a first launch the consent prompt is still unanswered, so no
			// analytics client exists yet and Track would drop this silently —
			// every time, since the splash hides the prompt until this handler
			// flips booted. Hold the count; consentResultMsg sends it.
			if h.consentDialog.IsVisible() {
				h.launchpadShownPending = len(msg.items)
			} else {
				analytics.Track(analytics.EventLaunchpadShown, map[string]interface{}{
					"discovered_repos": len(msg.items),
				})
			}
		}
		return h, nil

	case loadSessionsMsg:
		if msg.err != nil {
			h.setError("load_sessions_failed", msg.err)
			return h, nil
		}
		if msg.warning != "" {
			h.setError("load_sessions_warning", fmt.Errorf("%s", msg.warning))
		}
		h.sessionGroups = msg.groups
		h.sessions = msg.sessions
		h.shells = msg.shells
		h.rebuildSessionMap()
		h.noteStatsSessions(msg.sessions...)
		// Keep only bindings whose session is present in the loaded view. Do
		// NOT delete absent bindings from storage here: FLEET_DEMO_PREFIX and
		// similar filters shrink the session set transiently, and writing back
		// would permanently destroy real bindings. The FK cascade on session
		// delete handles the only case where a binding should actually vanish.
		if msg.slotBindings != nil {
			h.slotBindings = make(map[int]string, len(msg.slotBindings))
			for slot, id := range msg.slotBindings {
				if _, ok := h.sessionByID[id]; ok {
					h.slotBindings[slot] = id
				}
			}
		}
		// Load pinned repos from storage.
		if pinnedPaths, err := h.storage.LoadPinnedRepos(); err == nil {
			for _, p := range pinnedPaths {
				h.pinnedRepos[p] = true
			}
		}
		// Restore persisted collapse state before defaulting — the default
		// loops below only fill missing keys, so loaded collapses survive.
		if collapsed, err := h.storage.LoadCollapsedGroups(); err == nil {
			for _, key := range collapsed {
				h.repoExpanded[key] = false
			}
		}
		// Restore group snoozes, dropping any that lapsed while fleet was
		// closed so the very first frame is already correct (waiting for the
		// sweep would paint a stale dim group for up to one interval).
		if snoozed, snoozedAt, err := h.storage.LoadSnoozedGroupsAt(); err == nil {
			now := time.Now()
			for key, until := range snoozed {
				if until.After(now) {
					h.groupSnooze[key] = until
					h.groupSnoozedAt[key] = snoozedAt[key]
					continue
				}
				if h.clearGroupSnooze(key) != nil {
					h.groupSnooze[key] = until // the live sweep retries
					continue
				}
				// Undo the auto-collapse, exactly as wakeSnoozed does on
				// the live path. Without this the two wake paths disagree: a
				// "Tomorrow" snooze — the preset most likely to span a restart —
				// would come back folded forever, with no marker left to
				// explain why. Runs after the persisted-collapse restore above,
				// so it deliberately overrides the row this snooze wrote.
				h.setExpanded(key, true)
			}
		}
		// Session snoozes that lapsed while fleet was closed fire their
		// reminder here, on the same terms as the live sweep: FromRow keeps
		// the lapsed deadline so this is the one place that both clears it
		// in storage and flips an idle session to finished. Dropping it at
		// load without persisting (as FromRow once did) would re-fire the
		// reminder on every launch until something else rewrote the row.
		now := time.Now()
		for _, s := range h.sessions {
			if until := s.SnoozedUntil(); !until.IsZero() && !until.After(now) {
				h.expireSessionSnooze(s)
			}
		}
		// Default all repos to expanded on first load.
		groups := session.GroupByRepo(h.sessions)
		for repo := range groups {
			if _, exists := h.repoExpanded[repo]; !exists {
				h.repoExpanded[repo] = true
			}
		}
		// Also expand pinned repos that have no sessions.
		for repo := range h.pinnedRepos {
			if _, exists := h.repoExpanded[repo]; !exists {
				h.repoExpanded[repo] = true
			}
		}
		h.ghAvailable = msg.ghAvailable
		// Hydrate gitInfoCache from the persisted PR cache before bootstrap
		// fires. The branch-match guard in refreshAllGitAndPR will drop
		// entries whose checkout has moved since the cache was written;
		// we apply a 24h age cap here as a coarse outer bound — a PR that
		// hasn't been touched for a day shouldn't outlast its row.
		if msg.prCache != nil {
			cutoff := 24 * time.Hour
			now := time.Now()
			h.writeGitInfo(func(next map[string]*git.RepoInfo) bool {
				wrote := false
				for repo, row := range msg.prCache {
					if now.Sub(row.LastPRRefresh) > cutoff {
						continue
					}
					next[repo] = &git.RepoInfo{
						Branch:          row.Branch,
						OriginKey:       row.OriginKey,
						PR:              row.PR,
						LastPRRefresh:   row.LastPRRefresh,
						PRRateLimitedAt: row.PRRateLimitedAt,
					}
					wrote = true
				}
				return wrote
			})
		}
		h.rebuildFlatItems()
		if len(h.flatItems) > 0 && h.cursor == 0 {
			h.cursor = FirstSelectableItem(h.flatItems)
		}

		// Start hook watcher.
		if h.hookWatcher == nil {
			if watcher, err := hooks.NewHookWatcher(); err == nil {
				h.hookWatcher = watcher
				go watcher.Start()
			}
		}

		// Kick off the bootstrap fan-out: resolve every visible repo's
		// origin/branch/dirty info in parallel before the steady-state
		// worker starts. While this runs, View() shows the boot splash.
		// First-launch consent flow: prompt iff (a) the user hasn't
		// been asked yet AND (b) they haven't already opted out via
		// FLEET_TELEMETRY_DISABLED / DO_NOT_TRACK. When env opt-out is
		// set there's nothing to ask about — analytics.Init would
		// refuse to send anyway. We do NOT persist AnalyticsConsentSeen
		// here so the prompt re-appears if the user later unsets the
		// env var. fireStartupAnalytics is still safe to call: Init
		// re-checks opt-out and creates a disabled client.
		var startupCmd tea.Cmd
		if !h.workerStarted {
			h.workerStarted = true
			repos := h.bootstrapRepoSet()
			h.bootstrapRepos = len(repos)
			if len(repos) == 0 {
				// Empty fleet → first-run launchpad. Keep the boot splash up as
				// the single loading page while we scan Claude history, then
				// flip to the launchpad in one transition (see discoveryMsg).
				// This avoids a splash → "scanning" → list flicker. booted and
				// the status worker are deferred to discoveryMsg.
				startupCmd = tea.Batch(h.scanDiscovery(), h.splashTick())
			} else {
				startupCmd = tea.Batch(h.bootstrapGitInfo(repos), h.splashTick())
			}

			switch {
			case h.cfg.AnalyticsConsentSeen:
				h.fireStartupAnalytics(len(groups))
			case analytics.IsOptedOutByEnv():
				h.fireStartupAnalytics(len(groups))
			case h.cfg.TelemetryConfigured():
				// User already set a telemetry preference in config (e.g. from a
				// pre-consent-dialog version). Don't re-prompt; honor the
				// configured mode (GetTelemetryMode migrates the legacy bool).
				h.fireStartupAnalytics(len(groups))
			default:
				h.consentDialog.Show()
			}

			// The theme onboarding is a brand-new-user experience. When the
			// consent prompt is shown it follows that (see consentResultMsg).
			// When no consent prompt is shown we decide here based on whether
			// this is a genuinely fresh install: a brand-new user who skipped
			// consent only because they're env-opted-out of telemetry still
			// deserves onboarding; an existing/returning install must never be
			// surprised by it (it could overwrite their theme), so mark it seen.
			if !h.consentDialog.IsVisible() {
				if h.cfg.IsFirstRun() {
					h.maybeShowOnboarding()
				} else {
					h.markOnboardingSeen()
				}
			}
		}

		// Start listening for hook changes.
		if h.hookWatcher != nil {
			if startupCmd != nil {
				return h, tea.Batch(startupCmd, h.listenForHookChanges)
			}
			return h, h.listenForHookChanges
		}
		return h, startupCmd
	}

	return h, nil
}

// View implements tea.Model.
func (h *Home) View() tea.View {
	if h.isAttaching.Load() {
		return h.chrome("")
	}
	if h.width == 0 {
		return h.chrome(lipgloss.NewStyle().Bold(true).Foreground(ColorAccent).Render("   fleet"))
	}
	// Shutting down: dim the last frame and float a "Shutting down…" box while the
	// blocking teardown runs off-loop. Same overlay pipeline as the command palette.
	if h.quitting {
		base := dimBackdrop(h.frozenFrame)
		box := renderShutdownBox(h.shutdownFrame)
		x := (h.width - lipgloss.Width(box)) / 2
		y := (h.height - lipgloss.Height(box)) / 2
		return h.chrome(overlayAt(box, base, x, y))
	}
	if !h.booted {
		return h.chrome(RenderSplash(h.width, h.height, h.bootProgress(), h.splashFrame))
	}
	if h.frost != nil {
		// The run owns the keys, not the toasts: worker and async results still
		// land, and an error raised mid-run has to be shown before its TTL
		// prunes it. The tip is already held back by modalOpen.
		base := h.frost.Render()
		if toast := h.toasts.View(h.width); toast != "" {
			base = h.anchorBottomRight(toast, base)
		}
		return h.chrome(base)
	}
	return h.chrome(h.screen())
}

// screen is composeScreen behind a one-frame cache. Bubble Tea v2 renders after
// every message and offers no way to decline, so this is where a message that
// changed nothing stops costing a full compose — see mouse.go, the only thing
// that ever leaves viewDirty false.
//
// Deliberately not on composeScreen itself: beginQuit and frost call that to
// freeze the live frame, and a freeze must never be served a stale one.
func (h *Home) screen() string {
	if !h.viewDirty && h.frameCache != "" {
		return h.frameCache
	}
	h.frameCache = h.composeScreen()
	h.viewDirty = false
	return h.frameCache
}

// composeScreen paints everything View shows once the app is up: the body,
// the header overlays, any dropdown or palette, and the tip/toast stack. It
// is what a caller freezing "the current frame" wants — beginQuit's dimmed
// backdrop and the frost freeze both take it — so a frozen picture matches
// the live one instead of renderBody alone.
func (h *Home) composeScreen() string {
	// Cleared before renderBody, which clears the sidebar rect: between them,
	// a frame that paints no overlay leaves the pointer with nothing stale to
	// hit. renderBody cannot do it — the overlays composite out here, after it.
	h.layout.overlay = mouseRect{}
	h.layout.overlayRows = nil

	base := h.renderBody()
	// Animated "What's New" badge, top-right of the header row. Only when there
	// are unseen highlights and no modal owns the screen (a modal makes
	// renderBody return its own full-screen view).
	// Both live on the header's top-right, so they share it: the badge keeps the
	// corner (it is transient and demands attention) and the quota readout is
	// laid out to its left. Tracking the badge's occupied width here is what
	// keeps them from overprinting each other.
	rightEdge := h.width - 1
	if h.hasUnseenWhatsNew && !h.modalOpen() {
		badge := renderWhatsNewBadge(h.whatsNewFrame)
		badgeW := lipgloss.Width(badge)
		base = overlayAt(badge, base, rightEdge-badgeW, 0)
		rightEdge -= badgeW + 2
	} else if h.statsRecapUnseen && !h.modalOpen() {
		// The weekly recap badge takes the same corner, and yields it to What's
		// New when both are due: a release is rarer than a week. It is sized to
		// the room the breadcrumb leaves — dropping its key hint, then itself —
		// rather than overprinting a session title mid-word.
		room := rightEdge - lipgloss.Width(h.renderHeader()) - accountReadoutGap
		if badge := fitStatsRecapBadge(room); badge != "" {
			badgeW := lipgloss.Width(badge)
			base = overlayAt(badge, base, rightEdge-badgeW, 0)
			rightEdge -= badgeW + 2
		}
	}
	if AccountUsageStyle != config.AccountUsageOff && !h.modalOpen() {
		// The budget is the space left of rightEdge, not rightEdge itself.
		// rightEdge is an x-coordinate: passing it as a width let the strip
		// believe it had the *whole screen* (~74 columns for two labelled chips)
		// and then overlay itself on top of the breadcrumb, cutting it mid-word.
		// The badge gets away with the same pattern only because it is ~14
		// columns wide.
		//
		// Measured from what was actually drawn, so a long session title shrinks
		// the strip rather than colliding with it. A budget that goes non-positive
		// yields "" from the fit loop, which is the right answer — no strip is
		// better than a broken header.
		budget := rightEdge - lipgloss.Width(h.renderHeader()) - accountReadoutGap
		readout := renderAccountUsageHeader(h.accounts.List(), h.accountUsageSnapshot(), AccountUsageStyle, budget, time.Now())
		if readout != "" {
			base = overlayAt(readout, base, rightEdge-lipgloss.Width(readout), 0)
		}
	}
	// Command palette is a true overlay: render it on top of the main UI so
	// the sidebar/preview stay visible behind the dialog box. The base is
	// dimmed first so the palette visually lifts above the content.
	if h.commandPalette.IsVisible() {
		base = dimBackdrop(base)
		pv := h.commandPalette.View()
		x := (h.width - lipgloss.Width(pv)) / 2
		y := (h.height - lipgloss.Height(pv)) / 2
		h.recordOverlay(pv, x, y, h.commandPalette)
		base = overlayAt(pv, base, x, y)
	}
	// Weekly recap reel: a centred card over a dimmed backdrop, like the palette.
	// It holds no clickable rows, and the sidebar behind it must not take clicks
	// meant for the reel either.
	if h.recapView.IsVisible() {
		h.layout.sidebar = mouseRect{}
		base = dimBackdrop(base)
		rv := h.recapView.View()
		x := (h.width - lipgloss.Width(rv)) / 2
		y := (h.height - lipgloss.Height(rv)) / 2
		base = overlayAt(rv, base, x, y)
	}
	// Context menu: a dropdown pinned to the cursor's sidebar row. Deliberately
	// no dimBackdrop — it's a small box sitting beside the row it acts on, and
	// dimming the whole app for it would read as a modal takeover.
	if mv := h.contextMenu.View(); mv != "" {
		x, y := h.contextMenu.Position(lipgloss.Width(mv), lipgloss.Height(mv))
		h.recordOverlay(mv, x, y, h.contextMenu)
		base = overlayAt(mv, base, x, y)
	}
	// Account picker: same row-anchored dropdown treatment as the context menu.
	if av := h.accountPicker.View(); av != "" {
		x, y := h.accountPicker.Position(lipgloss.Width(av), lipgloss.Height(av))
		h.recordOverlay(av, x, y, h.accountPicker)
		base = overlayAt(av, base, x, y)
	}
	// Allowed-accounts editor: same row-anchored dropdown treatment.
	if lv := h.allowedAccounts.View(); lv != "" {
		x, y := h.allowedAccounts.Position(lipgloss.Width(lv), lipgloss.Height(lv))
		h.recordOverlay(lv, x, y, h.allowedAccounts)
		base = overlayAt(lv, base, x, y)
	}
	// Snooze picker: same row-anchored dropdown treatment as the context menu.
	if sv := h.snoozeDialog.View(); sv != "" {
		x, y := h.snoozeDialog.Position(lipgloss.Width(sv), lipgloss.Height(sv))
		h.recordOverlay(sv, x, y, h.snoozeDialog)
		base = overlayAt(sv, base, x, y)
	}
	// Contextual tip box — suppressed while a modal owns the screen so a sticky
	// tip never paints over a dialog.
	tip := ""
	if !h.modalOpen() {
		tip = h.tipView()
	}
	toast := h.toasts.View(h.width)
	if tip == "" && toast == "" {
		return base
	}
	// Stack toast(s) above the tip.
	stack := toast
	if tip != "" {
		if stack != "" {
			stack = lipgloss.JoinVertical(lipgloss.Right, toast, tip)
		} else {
			stack = tip
		}
	}
	return h.anchorBottomRight(stack, base)
}

// recordOverlay notes where an overlay box was composited, so a click can be
// resolved against the frame the user is actually looking at.
//
// Called for each overlay in composite order, so the last one recorded is the
// topmost — which is the one a click has to hit. The dropdowns are mutually
// exclusive in practice, but ordering it this way means a future overlap
// resolves the way the screen looks rather than the way the code is ordered.
func (h *Home) recordOverlay(box string, x, y int, rows clickableOverlay) {
	h.layout.overlay = mouseRect{x: x, y: y, w: lipgloss.Width(box), h: lipgloss.Height(box)}
	h.layout.overlayRows = rows
}

// anchorBottomRight composites block onto base at the bottom-right, with a
// 1-cell right margin and a 1-row lift so it clears the help-bar baseline.
func (h *Home) anchorBottomRight(block, base string) string {
	x := h.width - lipgloss.Width(block) - 1
	y := h.height - lipgloss.Height(block) - 1
	return overlayAt(block, base, x, y)
}

// chrome wraps rendered content into the tea.View that carries fleet's terminal
// modes. Bubble Tea v2 reads AltScreen/MouseMode off the View every frame, so
// every View() return path must set them or the renderer would toggle
// alt-screen/mouse off mid-run. (v1 set these once via NewProgram options.)
func (h *Home) chrome(content string) tea.View {
	v := tea.NewView(content)
	v.AltScreen = true
	// Reporting is on unless FLEET_NO_MOUSE says otherwise. Cell motion is the
	// smallest mode v2 offers — there is no click-only variant — so the wheel
	// arrives whether or not it is wanted, and v2's eventLoop re-renders after
	// *every* message: that pairing is what made one trackpad flick ~300 ignored
	// MouseWheelMsg/sec at 220% CPU (#268) back when nothing handled them.
	// internal/ui/mouse.go is what keeps that from coming back — an event that
	// changes nothing skips the repaint, and one that doesn't repaints at most
	// once a frame.
	//
	// With reporting off, internal/termkeys' DECSET 1007 clear is what stops the
	// terminal synthesizing arrow keys from the wheel instead; it stays either
	// way, since it also covers the window before the first frame.
	v.MouseMode = tea.MouseModeNone
	if mouseEnabled() {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// overlayAt composites top over base with top's top-left at (x, y) using Lip
// Gloss v2's layer compositor. Replaces rmhubbert/bubbletea-overlay, which has
// no v2 release — its maintainer points to Lip Gloss compositing instead.
func overlayAt(top, base string, x, y int) string {
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	return lipgloss.NewCompositor(
		lipgloss.NewLayer(base),
		lipgloss.NewLayer(top).X(x).Y(y).Z(1),
	).Render()
}

// modalOpen reports whether any full-screen view currently owns the screen.
// Mirrors the early-returns in renderBody (plus the command-palette overlay) so
// a sticky bottom-right tip is never composited on top of a dialog.
func (h *Home) modalOpen() bool {
	return h.consentDialog.IsVisible() ||
		h.onboardingDialog.IsVisible() ||
		h.helpOverlay.IsVisible() ||
		h.releaseNotes.IsVisible() ||
		h.statsView.IsVisible() ||
		h.recapView.IsVisible() ||
		h.bugReport.IsVisible() ||
		h.settingsDialog.IsVisible() ||
		h.createWorkspaceDialog.IsVisible() ||
		h.worktreeDialog.IsVisible() ||
		h.branchDialog.IsVisible() ||
		h.sessionCreateDialog.IsVisible() ||
		h.accountsDialog.IsVisible() ||
		h.connectLinear.IsVisible() ||
		h.connectJira.IsVisible() ||
		h.newDialog.IsVisible() ||
		h.confirmDialog.IsVisible() ||
		h.renameDialog.IsVisible() ||
		h.gate.IsVisible() ||
		h.commandPalette.IsVisible() ||
		h.contextMenu.IsVisible() ||
		h.snoozeDialog.IsVisible() ||
		h.accountPicker.IsVisible() ||
		h.allowedAccounts.IsVisible() ||
		h.frost != nil ||
		h.launchpadActive()
}

// sidebarContentTop is the screen row the sidebar's first content row lands on,
// in every layout: the header takes row 0 and the panel's top border row 1.
// Shared by contextMenuAnchor (row → y) and renderBody's layout rect (y → row),
// which are inverses of each other and have to stay that way.
const sidebarContentTop = 2

func (h *Home) renderBody() string {
	// Cleared here and refilled by whichever branch below actually paints the
	// sidebar, so a modal or the launchpad — both of which return early — leaves
	// the pointer with nothing to hit rather than the geometry of a frame that is
	// no longer on screen.
	h.layout = screenLayout{}

	// Modals take priority. Consent goes first — it gates analytics init
	// and must be the user's first interaction with the TUI.
	if h.consentDialog.IsVisible() {
		return h.consentDialog.View()
	}
	if h.onboardingDialog.IsVisible() {
		return h.onboardingDialog.View()
	}
	if h.helpOverlay.IsVisible() {
		return h.helpOverlay.View()
	}
	if h.releaseNotes.IsVisible() {
		return h.releaseNotes.View()
	}
	if h.statsView.IsVisible() {
		h.statsView.SetCovered(h.recapView.IsVisible())
		return h.statsView.View()
	}
	if h.bugReport.IsVisible() {
		return h.bugReport.View()
	}
	if h.settingsDialog.IsVisible() {
		return h.settingsDialog.View()
	}
	if h.createWorkspaceDialog.IsVisible() {
		return h.createWorkspaceDialog.View()
	}
	if h.worktreeDialog.IsVisible() {
		return h.worktreeDialog.View()
	}
	if h.branchDialog.IsVisible() {
		return h.branchDialog.View()
	}
	if h.sessionCreateDialog.IsVisible() {
		return h.sessionCreateDialog.View()
	}
	if h.connectJira.IsVisible() {
		return h.connectJira.View()
	}
	if h.connectLinear.IsVisible() {
		return h.connectLinear.View()
	}
	if h.accountsDialog.IsVisible() {
		return h.accountsDialog.View()
	}
	if h.newDialog.IsVisible() {
		return h.newDialog.View()
	}
	if h.confirmDialog.IsVisible() {
		return h.confirmDialog.View()
	}
	if h.renameDialog.IsVisible() {
		return h.renameDialog.View()
	}
	if h.gate.IsVisible() {
		return h.gate.View()
	}

	// First-run launchpad owns the screen while the fleet is empty.
	if h.launchpadActive() {
		return h.launchpad.View(h.width, h.height)
	}

	var b strings.Builder

	// Load the immutable git/PR snapshot. Lock-free — writers COW into a
	// new map and atomic-swap, so the returned map is stable for the rest
	// of this render pass.
	gitInfoSnap := h.gitInfo()

	// Header.
	header := h.renderHeader()
	b.WriteString(header)
	b.WriteString("\n") // line break that starts panel row 0 — NOT a blank padding row

	// Content area. Header is 1 row, footer is helpBarHeight rows (or
	// focusFilterFooterRows when focus/filter UI is showing the border+content
	// stack), leaving the rest for the panels.
	footerH := h.footerHeight()
	contentHeight := h.height - 1 - footerH
	if contentHeight < 1 {
		contentHeight = 1
	}

	mode := h.layoutMode()

	// Terminal drawer placement depends on the layout. In dual it splits the
	// right column (rendered inside that branch, so it doesn't steal global
	// content height). In single/stacked there is no right column, so it falls
	// back to a full-width band at the bottom — contentHeight shrinks to make
	// room and the panels above appear pushed up.
	bottomDrawer := ""
	if h.drawerVisible() && mode != "dual" {
		bottomDrawer = h.renderDrawer(h.width, h.height-1-footerH-3)
		contentHeight -= lipgloss.Height(bottomDrawer)
		if contentHeight < 1 {
			contentHeight = 1
		}
	}

	h.stampAccountBadges(h.flatItems)

	// Status counts ride the Sessions panel's top-right border (inset into
	// the title border, after the "Sessions" label). The top app bar no
	// longer renders them.
	statusTitle := h.statusCountsLine(nil)

	// When the drawer is closed, the selected repo's shells ride the bottom
	// border of whichever panel the drawer would open from (preview in
	// dual/stacked, sidebar in single). "" while the drawer is open/absent.
	shellChips := h.collapsedShellChips()

	switch mode {
	case "single":
		// Inner content area = total - 2 for the border on each side.
		innerW := h.width - 2
		innerH := contentHeight - 2
		sidebar := RenderSidebar(h.flatItems, h.sessions, gitInfoSnap, h.slotBindings, h.cursor, h.viewOffset, innerW, innerH, !h.drawerHasFocus())
		sidebar = ensureExactHeight(sidebar, innerH)
		sidebar = ensureExactWidth(sidebar, innerW)
		// Single layout: the sidebar is the only (bottom-most) panel, so the
		// collapsed shell chips ride its bottom border.
		h.layout.sidebar = mouseRect{x: 1, y: sidebarContentTop, w: innerW, h: innerH}
		b.WriteString(RenderBorderedPanelInsets(sidebar, "Sessions", statusTitle, shellChips, "", h.width, contentHeight, h.focusMode))
	case "stacked":
		sidebarHeight := (contentHeight * 55) / 100
		if sidebarHeight < 3 {
			sidebarHeight = 3
		}
		previewHeight := contentHeight - sidebarHeight - 1 // 1 for gap row
		innerW := h.width - 2

		sidebarInner := RenderSidebar(h.flatItems, h.sessions, gitInfoSnap, h.slotBindings, h.cursor, h.viewOffset, innerW, sidebarHeight-2, !h.drawerHasFocus())
		sidebarInner = ensureExactHeight(sidebarInner, sidebarHeight-2)
		sidebarInner = ensureExactWidth(sidebarInner, innerW)
		h.layout.sidebar = mouseRect{x: 1, y: sidebarContentTop, w: innerW, h: sidebarHeight - 2}
		b.WriteString(RenderBorderedPanelTopRight(sidebarInner, "Sessions", statusTitle, h.width, sidebarHeight, h.focusMode))
		b.WriteString("\n\n")

		s, content := h.selectedPreview()
		previewRepoInfo := h.repoInfoFromSnap(gitInfoSnap)
		previewInner := RenderPreview(s, content, previewRepoInfo, innerW, previewHeight-2, h.focusMode)
		previewInner = ensureExactHeight(previewInner, previewHeight-2)
		previewInner = ensureExactWidth(previewInner, innerW)
		previewTitle := BuildPreviewTitle(s, previewRepoInfo, h.focusMode, h.width-6)
		previewFooter := BuildPreviewFooter(s, h.previewAccountLabel(s), h.width-6)
		// Stacked: preview is the bottom-most panel, so it carries the chips.
		b.WriteString(RenderBorderedPanelInsets(previewInner, previewTitle, "", shellChips, previewFooter, h.width, previewHeight, h.focusMode))
	default: // dual
		gap := 1 // single-column gap between the two bordered panels
		// Sidebar wants a ~target absolute width that's comfortable for long
		// branch names and session titles — so on a Mac 14" (~150 cols) it's
		// ~40%, on a wide monitor (~250 cols) it shrinks to ~25% so the
		// preview keeps its share. Cap at 45% of total so it never dominates
		// a small terminal; floor at 22 cols so the headers don't collapse.
		const sidebarTargetCols = 65
		sidebarWidth := sidebarTargetCols
		if cap := h.width * 45 / 100; sidebarWidth > cap {
			sidebarWidth = cap
		}
		if sidebarWidth < 22 {
			sidebarWidth = 22
		}
		previewWidth := h.width - sidebarWidth - gap

		sidebarInnerW := sidebarWidth - 2
		previewInnerW := previewWidth - 2
		innerH := contentHeight - 2

		// In focus mode, reuse cached sidebar to avoid expensive rebuild on every keystroke.
		var leftPanel string
		if h.focusMode && !h.sidebarDirty && h.cachedSidebar != "" {
			leftPanel = h.cachedSidebar
		} else {
			inner := RenderSidebar(h.flatItems, h.sessions, gitInfoSnap, h.slotBindings, h.cursor, h.viewOffset, sidebarInnerW, innerH, !h.drawerHasFocus())
			inner = ensureExactHeight(inner, innerH)
			inner = ensureExactWidth(inner, sidebarInnerW)
			leftPanel = RenderBorderedPanelTopRight(inner, "Sessions", statusTitle, sidebarWidth, contentHeight, h.focusMode)
			h.cachedSidebar = leftPanel
			h.sidebarDirty = false
		}
		// Outside the cache branch: a cached panel is still on screen, so the
		// pointer still has to be able to hit it.
		h.layout.sidebar = mouseRect{x: 1, y: sidebarContentTop, w: sidebarInnerW, h: innerH}

		// Right column: preview on top; the terminal drawer (when open) splits
		// the bottom of the same column, leaving the session list untouched.
		previewPanelH := contentHeight
		rightDrawer := ""
		if h.drawerVisible() {
			rightDrawer = h.renderDrawer(previewWidth, contentHeight-drawerMinPreviewRows)
			previewPanelH = contentHeight - lipgloss.Height(rightDrawer)
			if previewPanelH < drawerMinPreviewRows {
				previewPanelH = drawerMinPreviewRows
			}
		}
		previewInnerH := previewPanelH - 2
		if previewInnerH < 1 {
			previewInnerH = 1
		}

		s, content := h.selectedPreview()
		previewRepoInfo := h.repoInfoFromSnap(gitInfoSnap)
		previewInner := RenderPreview(s, content, previewRepoInfo, previewInnerW, previewInnerH, h.focusMode)
		previewInner = ensureExactHeight(previewInner, previewInnerH)
		previewInner = ensureExactWidth(previewInner, previewInnerW)
		previewTitle := BuildPreviewTitle(s, previewRepoInfo, h.focusMode, previewWidth-6)
		previewFooter := BuildPreviewFooter(s, h.previewAccountLabel(s), previewWidth-6)
		// Dual: the drawer opens from the bottom of this right column, so its
		// collapsed chips ride the preview's bottom-left border (shellChips is
		// "" while the drawer is open, since the drawer then shows the shells).
		rightPanel := RenderBorderedPanelInsets(previewInner, previewTitle, "", shellChips, previewFooter, previewWidth, previewPanelH, h.focusMode)
		if rightDrawer != "" {
			rightPanel = lipgloss.JoinVertical(lipgloss.Left, rightPanel, rightDrawer)
		}

		// Build the single-column gap as transparent spaces.
		gapLines := make([]string, contentHeight)
		for i := range gapLines {
			gapLines[i] = " "
		}
		gapCol := strings.Join(gapLines, "\n")

		b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, leftPanel, gapCol, rightPanel))
	}

	// Terminal drawer band, below the panels (single/stacked only; dual renders
	// the drawer inside its right column above).
	if bottomDrawer != "" {
		b.WriteString("\n")
		b.WriteString(bottomDrawer)
	}

	// Pad to fill content area.
	lineCount := strings.Count(b.String(), "\n") + 1
	for lineCount < h.height-footerH {
		b.WriteString("\n")
		lineCount++
	}

	// Focus mode bar / Filter bar / Help bar.
	if h.focusMode {
		border := lipgloss.NewStyle().Foreground(ColorAccent).Render(strings.Repeat("─", h.width))
		b.WriteString("\n")
		b.WriteString(border + "\n")
		b.WriteString(" " + HelpKeyStyle.Render("esc") + " " + HelpDescStyle.Render("Unfocus") + "  " +
			DimStyle.Render("all keys forwarded to session"))
		lineCount += 2 // border + shortcut line
	} else if h.filterActive {
		border := lipgloss.NewStyle().Foreground(ColorBorder).Render(strings.Repeat("─", h.width))
		b.WriteString("\n")
		b.WriteString(border + "\n")
		b.WriteString(" " + HelpKeyStyle.Render("/") + " " + h.filterInput.View())
		lineCount += 2
	} else if h.filterText != "" {
		// Show active filter indicator even when not typing.
		border := lipgloss.NewStyle().Foreground(ColorBorder).Render(strings.Repeat("─", h.width))
		b.WriteString("\n")
		b.WriteString(border + "\n")
		b.WriteString(" " + HelpKeyStyle.Render("/") + " " + DimStyle.Render(h.filterText) + "  " + DimStyle.Render("(/ to edit, esc to clear)"))
		lineCount += 2
	} else {
		// Help bar: 1 row of contextual hotkeys. The leading \n in
		// renderHelpBar's output is the row break from the panel bottom;
		// the row of keys itself is the only visible content.
		b.WriteString(h.renderHelpBar())
		lineCount++
	}

	// Track height mismatches (counter for bug report, log only on first occurrence).
	// Uses incremental lineCount instead of re-scanning the output.
	if h.height > 0 && lineCount != h.height {
		diff := lineCount - h.height
		prevCount := h.renderStats.HeightMismatchCount
		h.renderStats.RecordHeightMismatch(diff)
		if prevCount == 0 {
			debuglog.Logger.Warn("View height mismatch detected",
				"output_lines", lineCount,
				"expected", h.height,
				"diff", diff,
				"layout", h.layoutMode(),
			)
		}
	}

	return b.String()
}

// --- Key handling ---

// routeToModal forwards msg to the topmost visible modal dialog/overlay and
// reports whether one consumed it. Shared by handleKey and handlePaste so text
// dialogs receive both key presses and bracketed paste (tea.PasteMsg, which is
// not a KeyMsg in Bubble Tea v2 and so never flows through handleKey).
func (h *Home) routeToModal(msg tea.Msg) (tea.Cmd, bool) {
	// Dialogs that hold no text field get the keypress remapped from a non-Latin
	// layout, so a delete confirm still answers to Hebrew 'ט' as "y". The ones
	// that do hold a field keep the original — a Hebrew rename must stay Hebrew.
	// TestNormalizedDialogsHoldNoTextInput guards which side each lands on.
	cmdMsg := msg
	if km, ok := msg.(tea.KeyPressMsg); ok {
		cmdMsg = normalizeKey(km)
		h.traceModalKey(km)
	}

	switch {
	case h.helpOverlay.IsVisible():
		// Raw, not remapped: the help sheet filters as you type, so a Hebrew or
		// Greek user's characters must arrive as themselves. Nothing is lost by
		// it — every key the sheet still acts on is a named one (arrows, PgUp,
		// Home, esc), and normalizeKey returns those untouched anyway.
		overlay, cmd := h.helpOverlay.Update(msg)
		h.helpOverlay = overlay
		return cmd, true
	case h.releaseNotes.IsVisible():
		dialog, cmd := h.releaseNotes.Update(cmdMsg)
		h.releaseNotes = dialog
		return cmd, true
	case h.recapView.IsVisible():
		// Above statsView: the reel can open on top of the Stats screen.
		view, cmd := h.recapView.Update(cmdMsg)
		h.recapView = view
		return cmd, true
	case h.statsView.IsVisible():
		view, cmd := h.statsView.Update(cmdMsg)
		h.statsView = view
		return cmd, true
	case h.consentDialog.IsVisible():
		dialog, cmd := h.consentDialog.Update(cmdMsg)
		h.consentDialog = dialog
		return cmd, true
	case h.onboardingDialog.IsVisible():
		// Comparing the cursor either side of Update records a theme cycle
		// without a second copy of which keys cycle it.
		before := h.onboardingDialog.ThemeCursor()
		dialog, cmd := h.onboardingDialog.Update(cmdMsg)
		h.onboardingDialog = dialog
		if h.onboardingDialog.IsVisible() && h.onboardingDialog.ThemeCursor() != before {
			h.trace(traceThemeCycle)
		}
		return cmd, true
	case h.bugReport.IsVisible():
		dialog, cmd := h.bugReport.Update(msg)
		h.bugReport = dialog
		return cmd, true
	case h.settingsDialog.IsVisible():
		dialog, cmd := h.settingsDialog.Update(cmdMsg)
		h.settingsDialog = dialog
		return cmd, true
	case h.createWorkspaceDialog.IsVisible():
		dialog, cmd := h.createWorkspaceDialog.Update(msg)
		h.createWorkspaceDialog = dialog
		// User cancelled with ESC — drop fork ctx. Submit (Enter) also hides
		// the dialog but emits a workspaceCreateMsg that consumes the ctx,
		// so we must NOT clear on every Hide.
		if isEscKey(msg) && !h.createWorkspaceDialog.IsVisible() && !h.worktreeDialog.IsVisible() {
			h.clearPendingFork()
		}
		return cmd, true
	case h.worktreeDialog.IsVisible():
		dialog, cmd := h.worktreeDialog.Update(msg)
		h.worktreeDialog = dialog
		// Same reasoning as createWorkspaceDialog above: only ESC clears.
		if isEscKey(msg) && !h.worktreeDialog.IsVisible() && !h.createWorkspaceDialog.IsVisible() {
			h.clearPendingFork()
		}
		return cmd, true
	case h.branchDialog.IsVisible():
		dialog, cmd := h.branchDialog.Update(msg)
		h.branchDialog = dialog
		return cmd, true
	case h.commandPalette.IsVisible():
		dialog, cmd := h.commandPalette.Update(msg)
		h.commandPalette = dialog
		return cmd, true
	case h.accountPicker.IsVisible():
		dialog, cmd := h.accountPicker.Update(msg)
		h.accountPicker = dialog
		return cmd, true
	case h.allowedAccounts.IsVisible():
		dialog, cmd := h.allowedAccounts.Update(cmdMsg)
		h.allowedAccounts = dialog
		return cmd, true
	case h.snoozeDialog.IsVisible():
		dialog, cmd := h.snoozeDialog.Update(msg)
		h.snoozeDialog = dialog
		return cmd, true
	case h.contextMenu.IsVisible():
		dialog, cmd := h.contextMenu.Update(cmdMsg)
		h.contextMenu = dialog
		return cmd, true
	case h.sessionCreateDialog.IsVisible():
		dialog, cmd := h.sessionCreateDialog.Update(cmdMsg)
		h.sessionCreateDialog = dialog
		return cmd, true
	case h.connectJira.IsVisible():
		dialog, cmd := h.connectJira.Update(msg)
		h.connectJira = dialog
		return cmd, true
	case h.connectLinear.IsVisible():
		dialog, cmd := h.connectLinear.Update(msg)
		h.connectLinear = dialog
		return cmd, true
	case h.accountsDialog.IsVisible():
		dialog, cmd := h.accountsDialog.Update(msg)
		h.accountsDialog = dialog
		return cmd, true
	case h.newDialog.IsVisible():
		dialog, cmd := h.newDialog.Update(msg)
		h.newDialog = dialog
		return cmd, true
	case h.confirmDialog.IsVisible():
		dialog, cmd := h.confirmDialog.Update(cmdMsg)
		h.confirmDialog = dialog
		return cmd, true
	case h.renameDialog.IsVisible():
		dialog, cmd := h.renameDialog.Update(msg)
		h.renameDialog = dialog
		return cmd, true
	case h.gate.IsVisible():
		dialog, cmd := h.gate.Update(msg)
		h.gate = dialog
		return cmd, true
	}
	return nil, false
}

// handlePaste routes bracketed paste (cmd+v → tea.PasteMsg) to whatever owns
// text input: a modal dialog, the focused split session, the drawer's shell, or
// the sidebar filter. v2 delivers paste as its own message, not a KeyMsg, so it
// bypasses handleKey.
func (h *Home) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if cmd, handled := h.routeToModal(msg); handled {
		return h, cmd
	}
	if h.focusMode {
		if s := h.selectedSession(); s != nil && s.IsAlive() {
			if cc := h.getControlClient(); cc != nil {
				_ = cc.SendLiteralKeys(s.GetTmuxSession().Name, msg.Content)
			}
		}
		return h, nil
	}
	if h.drawerHasFocus() {
		if sh := h.activeShell(); sh != nil {
			if cc := h.getControlClient(); cc != nil {
				_ = cc.SendLiteralKeys(sh.TmuxName(), msg.Content)
			}
		}
		return h, nil
	}
	if h.filterActive {
		var cmd tea.Cmd
		h.filterInput, cmd = h.filterInput.Update(msg)
		h.filterText = h.filterInput.Value()
		h.rebuildFlatItems()
		if len(h.flatItems) > 0 {
			h.cursor = FirstSelectableItem(h.flatItems)
		} else {
			h.cursor = 0
		}
		h.syncViewport()
		if previewCmd := h.fetchPreviewForSelected(); previewCmd != nil {
			return h, tea.Batch(cmd, previewCmd)
		}
		return h, cmd
	}
	return h, nil
}

func (h *Home) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// An active frost run owns every key until the user leaves it — except
	// fleet's own quit key, which ends the run and quits, as the help bar says.
	if h.frost != nil {
		if msg.String() != "ctrl+c" {
			if h.frost.Key(normalizeKey(msg).String()) {
				h.endFrost()
			}
			return h, nil
		}
		h.endFrost()
	}

	// Route to the active modal dialog/overlay first (keys + paste share this).
	if cmd, handled := h.routeToModal(msg); handled {
		return h, cmd
	}

	// First-run launchpad: drive the recent-repos picker. Space multi-selects,
	// Enter launches the checked set (or the cursor row). Unhandled keys
	// (n to type a path, ?, S, q, …) fall through to the main switch below.
	//
	// Matched on the US position for the same reason the drawer's chrome is: this
	// branch sits above the remap, and unlike every other branch here it does not
	// return on a miss. A Hebrew 'ח' would fall through, normalize to "j" below,
	// and move the hidden sidebar cursor instead of the launchpad's — worse than
	// the dead press it used to be, and on the first screen a user ever sees. Safe
	// because the launchpad owns no text input (its `n` opens newDialog, a modal),
	// and the fall-through still carries the raw key down to the remap.
	if h.launchpadActive() {
		switch normalizeKey(msg).String() {
		case "j", "down":
			h.launchpad.Move(1)
			h.trace(traceNav)
			return h, nil
		case "k", "up":
			h.launchpad.Move(-1)
			h.trace(traceNav)
			return h, nil
		case "space":
			h.launchpad.Toggle()
			h.trace(traceLaunchpadToggle)
			return h, nil
		case "A":
			h.launchpad.ToggleAll()
			h.trace(traceLaunchpadToggle)
			return h, nil
		case "enter":
			// Consume the launchpad as we fire the set: launching is async, so
			// without this a second Enter (before the new sessions register)
			// would re-launch the whole set and duplicate every resumed
			// conversation.
			set := h.launchpad.LaunchSet()
			h.launchpadDismissed = true
			h.trace(traceLaunchpadEnter)
			return h, h.launchLaunchpadSet(set)
		case "esc":
			h.launchpadDismissed = true
			h.trace(traceLaunchpadEsc)
			analytics.Track(analytics.EventLaunchpadSkipped, map[string]interface{}{
				"discovered": h.launchpad.ItemCount(),
			})
			return h, nil
		}
	}

	// Focus mode: forward keys to tmux session.
	if h.focusMode {
		return h.handleFocusKey(msg)
	}

	// Filter mode: route keys to filter input.
	if h.filterActive {
		switch msg.String() {
		case "esc":
			h.filterActive = false
			h.filterText = ""
			h.filterInput.SetValue("")
			h.filterInput.Blur()
			h.rebuildFlatItems()
			// Reset cursor to first item.
			if len(h.flatItems) > 0 {
				h.cursor = FirstSelectableItem(h.flatItems)
			}
			h.syncViewport()
			return h, h.fetchPreviewForSelected()
		case "enter":
			// Accept filter and exit filter mode.
			h.filterActive = false
			h.filterInput.Blur()
			return h, nil
		default:
			var cmd tea.Cmd
			h.filterInput, cmd = h.filterInput.Update(msg)
			h.filterText = h.filterInput.Value()
			h.rebuildFlatItems()
			// Reset cursor when filter changes.
			if len(h.flatItems) > 0 {
				h.cursor = FirstSelectableItem(h.flatItems)
			} else {
				h.cursor = 0
			}
			h.syncViewport()
			if previewCmd := h.fetchPreviewForSelected(); previewCmd != nil {
				return h, tea.Batch(cmd, previewCmd)
			}
			return h, cmd
		}
	}

	// While the terminal drawer is focused it captures keys (tab nav, type-mode,
	// lifecycle) so they don't also drive the session list. Sits after the focus
	// (split) route above so split focus mode wins if somehow both are set.
	if h.drawerHasFocus() {
		return h.handleTypingKey(msg)
	}

	// Snapshot and clear the double-tap window: only a consecutive digit press
	// should attach, so any other key falling through this switch invalidates
	// the window for free. The digit case restores the snapshot before jumping.
	prevSlotTapSlot := h.lastSlotTapSlot
	prevSlotTapAt := h.lastSlotTapAt
	h.lastSlotTapSlot = -1

	// A non-Latin layout delivers the character it produced, not the key that was
	// pressed, so every case below would miss (Hebrew's `j` key arrives as 'ח').
	// Safe to do unconditionally here: every branch that owns text — modals, focus
	// mode, the filter, the drawer — has already returned above, so nothing
	// downstream of this line can be typing. (The launchpad is the one branch that
	// falls through rather than returning; it owns no text and matches on the US
	// position itself, above.)
	msg = normalizeKey(msg)
	h.traceKey(msg.String())

	// Frost trigger (see noteTrail). Every key of the run still does its
	// usual job; only the one that completes it is taken.
	if h.noteTrail(msg.String()) {
		return h, h.startFrost()
	}

	switch msg.String() {
	case "`": // open the terminal drawer + move focus into it
		return h, h.openDrawerTyping()
	case "j", "down":
		h.cursor = NextSelectableItem(h.flatItems, h.cursor, 1)
		h.syncViewport()
		return h, h.fetchPreviewForSelected()
	case "k", "up":
		h.cursor = NextSelectableItem(h.flatItems, h.cursor, -1)
		h.syncViewport()
		return h, h.fetchPreviewForSelected()
	case "shift+down":
		h.jumpToHeader(1)
		analytics.Track(analytics.EventHeaderJump, headerJumpProps("checkout"))
		return h, h.fetchPreviewForSelected()
	case "shift+up":
		h.jumpToHeader(-1)
		analytics.Track(analytics.EventHeaderJump, headerJumpProps("checkout"))
		return h, h.fetchPreviewForSelected()
	case "ctrl+shift+down":
		h.jumpToOrigin(1)
		analytics.Track(analytics.EventHeaderJump, headerJumpProps("origin"))
		return h, h.fetchPreviewForSelected()
	case "ctrl+shift+up":
		h.jumpToOrigin(-1)
		analytics.Track(analytics.EventHeaderJump, headerJumpProps("origin"))
		return h, h.fetchPreviewForSelected()
	case "pgdown":
		target := h.cursor + h.sidebarPanelRows()
		if target > len(h.flatItems)-1 {
			target = len(h.flatItems) - 1
		}
		if target < 0 {
			target = 0
		}
		h.cursor = target
		h.syncViewport()
		return h, h.fetchPreviewForSelected()
	case "pgup":
		target := h.cursor - h.sidebarPanelRows()
		if target < 0 {
			target = 0
		}
		h.cursor = target
		h.syncViewport()
		return h, h.fetchPreviewForSelected()
	case "enter":
		return h, h.activateCursorRow()
	case "tab":
		if h.cursor >= 0 && h.cursor < len(h.flatItems) && h.flatItems[h.cursor].IsRepoHeader {
			return h, nil
		}
		if h.cfg.GetEnterMode() == "split" {
			if s := h.selectedSession(); s != nil {
				h.logAction("attach session", s.Title, true)
			}
			return h, h.attachSelected()
		}
		return h, h.enterFocusMode()
	case "space":
		// Jump to next waiting (or finished) session.
		h.jumpToNextAttentionSession()
		analytics.Track(analytics.EventSpaceJump, nil)
		return h, h.fetchPreviewForSelected()
	case "left", "h":
		h.collapseRepoAtCursor()
		return h, nil
	case "right", "l":
		h.expandRepoAtCursor()
		return h, nil
	case "a":
		// Instant session at current repo path.
		h.beginCreate()
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			h.newDialog.Show()
			return h, nil
		}
		repoName := filepath.Base(repoPath)
		h.logAction("create session", repoPath, true)
		return h.handleSessionCreate(sessionCreateMsg{
			path:  repoPath,
			title: repoName,
		})
	case "A":
		// Session creation dialog with agent picker.
		h.beginCreate()
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			h.newDialog.Show()
			return h, nil
		}
		h.sessionCreateDialog.Show(repoPath, filepath.Base(repoPath), agent.Parse(h.cfg.GetDefaultAgent()), h.sessionCreateAccountRows(repoPath))
		return h, nil
	case "n":
		// New session at any repo path.
		h.beginCreate()
		h.newDialog.Show()
		return h, nil
	case "w":
		// New worktree session (works on a session, checkout header, or origin header).
		h.beginCreate()
		repoPath := h.resolveWorktreeBaseRepo()
		if repoPath == "" {
			h.setInfo("no repo selected")
			return h, nil
		}
		h.worktreeDialog.ShowLoading()
		return h, tea.Batch(h.fetchWorkspaceListForRepo(repoPath), spinnerTickCmd)
	case "f":
		return h, h.forkSelected()
	case "F":
		return h, h.forkToWorktreeSelected()
	case "z":
		// Scope follows the cursor, like `d`. On an already-snoozed row this
		// wakes immediately rather than re-opening the picker — the common
		// follow-up to "I snoozed this" is "actually, bring it back".
		sc, ok := h.snoozeScopeAtCursor()
		if !ok {
			return h, nil
		}
		if h.snoozed(sc) {
			h.clearSnooze(sc)
			return h, nil
		}
		return h.dispatchCommand("snooze")
	case ".":
		// Context menu for the row under the cursor. No items means there's nothing
		// actionable there (spacer, pending workspace, empty fleet) — stay silent
		// rather than pop an empty box.
		title, items := h.buildContextMenuItems()
		if len(items) == 0 {
			return h, nil
		}
		// Remember which row this menu speaks for, so the pick can't land on a
		// different one if an async rebuild moves the cursor meanwhile.
		h.contextMenuTarget = h.targetForCursor()
		h.contextMenu.SetAnchor(h.contextMenuAnchor())
		h.contextMenu.Show(title, items)
		return h, nil
	case "d":
		return h, h.deleteAtCursor()
	case "u":
		return h.undoDelete()
	case "r":
		return h, h.confirmRestartSelected()
	case "@":
		return h, h.openAccountPickerForKey()
	case "R":
		return h, h.renameSelected()
	case "m":
		if s := h.selectedSession(); s != nil {
			h.logAction("mark unread", s.Title, true)
		}
		h.markUnreadSelected()
		return h, nil
	case "e":
		if s := h.selectedSession(); s != nil {
			h.logAction("open editor", fmt.Sprintf("%q at %s", h.cfg.GetEditor(), s.ProjectPath), true)
			analytics.Track(analytics.EventEditorOpened, map[string]interface{}{"editor": editorName(h.cfg.GetEditor())})
		}
		return h, h.openEditorSelected()
	case "p":
		h.logAction("open PR", "", true)
		analytics.Track(analytics.EventPROpened, nil)
		return h, h.openPRInBrowser()
	case "ctrl+p":
		h.logAction("copy PR link", "", true)
		analytics.Track(analytics.EventPRLinkCopied, nil)
		return h, h.copyPRLink()
	case "P":
		// Jump to next red (or, failing that, green) PR.
		h.jumpToNextAttentionPR()
		analytics.Track(analytics.EventPRJump, nil)
		return h, h.fetchPreviewForSelected()
	case "Y":
		if s := h.selectedSession(); s != nil {
			h.logAction("quick approve", s.Title, true)
			analytics.Track(analytics.EventQuickApprove, nil)
		}
		return h, h.quickApproveSelected()
	case "b":
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			return h, nil
		}
		h.branchDialog.ShowLoading()
		return h, tea.Batch(h.fetchBranchList(repoPath), spinnerTickCmd)
	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9":
		digit := int(msg.String()[0] - '0')
		switch h.slotAssignMode {
		case 1:
			h.slotAssignMode = 0
			h.bindCurrentSessionToSlot(digit)
			return h, nil
		case 2:
			h.slotAssignMode = 0
			h.unbindSlot(digit)
			return h, nil
		}
		// Restore double-tap state so two consecutive digit presses attach.
		h.lastSlotTapSlot = prevSlotTapSlot
		h.lastSlotTapAt = prevSlotTapAt
		return h.jumpToSlot(digit)
	case "alt+0", "alt+1", "alt+2", "alt+3", "alt+4", "alt+5", "alt+6", "alt+7", "alt+8", "alt+9":
		s := msg.String()
		digit := int(s[len(s)-1] - '0')
		h.bindCurrentSessionToSlot(digit)
		return h, nil
	case "=":
		switch h.slotAssignMode {
		case 0:
			h.slotAssignMode = 1
			h.setInfo("Slot: digit=bind · = again=unbind · Esc=cancel")
		case 1:
			h.slotAssignMode = 2
			h.setInfo("Unbind slot: digit=clear · Esc=cancel")
		default:
			h.slotAssignMode = 0
			h.setInfo("Slot assign cancelled")
			return h, nil
		}
		h.slotAssignExpires = time.Now().Add(2 * time.Second)
		return h, tea.Tick(2*time.Second, func(time.Time) tea.Msg { return slotAssignTimeoutMsg{} })
	case "/":
		h.filterActive = true
		h.filterInput.Focus()
		analytics.Track(analytics.EventFilterUsed, nil)
		return h, nil
	case "esc":
		// Cancel pending slot-assign leader.
		if h.slotAssignMode != 0 {
			h.slotAssignMode = 0
			h.setInfo("Slot assign cancelled")
			return h, nil
		}
		// Clear active filter.
		if h.filterText != "" {
			h.filterText = ""
			h.filterInput.SetValue("")
			h.rebuildFlatItems()
			if len(h.flatItems) > 0 {
				h.cursor = FirstSelectableItem(h.flatItems)
			}
			h.syncViewport()
			return h, h.fetchPreviewForSelected()
		}
		return h, nil
	case "ctrl+k":
		h.recordStats(stats.ActionPaletteOpen)
		h.commandPalette.Show(h.buildPaletteItems(), h.recentPaletteIDs)
		h.cfg.NoteFeatureUsed(tipCmdPaletteID, tipLearnedThreshold) // retire the discovery tip once they know it
		analytics.Track(analytics.EventCommandPalette, nil)
		return h, h.maybeLoadPaletteTickets()
	case "t":
		// Straight to the tickets tab: `t` means "show me my tickets", not
		// "show me everything and let me cycle".
		if !ticketing.Available() {
			h.setInfo("No ticket tracker connected — Ctrl+K → Connect Linear or Connect Jira")
			return h, nil
		}
		h.recordStats(stats.ActionPaletteOpen)
		h.commandPalette.ShowOnTab(h.buildPaletteItems(), h.recentPaletteIDs, PaletteTabTickets)
		analytics.Track(analytics.EventCommandPalette, nil)
		return h, h.maybeLoadPaletteTickets()
	case "S":
		h.settingsDialog.Show()
		analytics.Track(analytics.EventSettingsOpened, nil)
		return h, nil
	case "W":
		return h.openReleaseNotes(true)
	case "i":
		return h, h.openStats()
	case "X":
		h.dismissActiveTip()
		return h, nil
	case "!":
		return h.openBugReport()
	case "D":
		s := h.selectedSession()
		if s == nil {
			return h, nil
		}
		h.logAction("status snapshot", s.Title, true)
		hb := h.workerHeartbeat()
		return h, func() tea.Msg {
			snap := captureStatusSnapshot(s, s.ID, hb, true, true)
			return statusSnapshotMsg{path: snap.path, err: snap.err}
		}
	case "?":
		h.helpOverlay.Show()
		h.recordStats(stats.ActionHelpOpen)
		return h, nil
	case "ctrl+c":
		return h, h.beginQuit("ctrl+c")
	}

	return h, nil
}

// shutdownTick schedules the next shutdown-overlay spinner advance (~80ms).
//
// That is splashTick's interval times splashSpinnerDiv, and the equality is the
// point rather than a coincidence: the splash runs its tick fast for the shine
// and divides the counter back down for its spinner, so both spinners advance
// at the same wall-clock rate off different tick rates. Move either constant
// and the other has to follow, or the two spinners visibly disagree on a
// screen the user sees fleet start and stop with.
//
// Self-rescheduled by Update while `quitting`, until the teardown command emits
// tea.Quit and the program exits.
func (h *Home) shutdownTick() tea.Cmd {
	if FreezeAnim {
		return nil
	}
	return tea.Tick(80*time.Millisecond, func(t time.Time) tea.Msg {
		return shutdownFrameMsg(t)
	})
}

// beginQuit starts the shutdown sequence. It flips into the "Shutting down…"
// overlay (freezing the current frame behind it) and hands the blocking teardown
// off to performShutdown, so a frame renders and the spinner animates instead of
// the UI appearing frozen. Shared by Ctrl+C and the command-palette Quit command.
func (h *Home) beginQuit(source string) tea.Cmd {
	if h.quitting {
		return nil // already tearing down; ignore repeat presses
	}
	debuglog.Logger.Info("quit requested", "source", source)
	h.trace(traceQuit)
	h.quitting = true
	// Capture the frame to dim behind the overlay, mirroring View()'s guard
	// order so a quit during boot freezes what the user is actually looking at
	// (splash) rather than a half-built body — and never runs renderBody with a
	// negative inner width in the pre-first-WindowSizeMsg (width == 0) window.
	switch {
	case h.width == 0:
		h.frozenFrame = "" // nothing meaningful to freeze yet
	case !h.booted:
		h.frozenFrame = RenderSplash(h.width, h.height, h.bootProgress(), h.splashFrame)
	default:
		h.frozenFrame = h.composeScreen()
	}
	h.cancel() // stop the worker now so it stops feeding Update
	return tea.Batch(h.shutdownTick(), h.performShutdown())
}

// performShutdown runs the full teardown off the Update loop — close the hook
// watcher / control client / drawer stream, finalize pending deletes, emit quit
// analytics, drain telemetry — then returns tea.Quit. Runs in a command
// goroutine; the Update loop is guarded (see the h.quitting short-circuit) so
// nothing else touches the state this mutates concurrently.
func (h *Home) performShutdown() tea.Cmd {
	return func() tea.Msg {
		if h.hookWatcher != nil {
			h.hookWatcher.Stop()
		}
		if h.controlClient != nil {
			h.controlClient.Close()
		}
		h.teardownShellStream()
		// Finalize all pending deletes before quitting.
		h.finalizeAllPendingDeletes()

		uptime := time.Since(h.startTime).Seconds()

		// h.cancel() (in beginQuit) only signals the status worker — it can
		// still be mid-cycle, holding workerMu and mutating h.sessions. Take
		// the lock for the direct reads; collectSnapshot and anyAttached
		// self-lock.
		h.workerMu.Lock()
		runningCount := 0
		waitingCount := 0
		for _, s := range h.sessions {
			switch s.GetStatus() {
			case session.StatusRunning:
				runningCount++
			case session.StatusWaiting:
				waitingCount++
			}
		}
		sessionCount := len(h.sessions)
		h.workerMu.Unlock()

		analytics.Track(analytics.EventAppQuit, map[string]interface{}{
			"uptime_seconds": int(uptime),
			"session_count":  sessionCount,
		})
		analytics.Distribution(analytics.MetricAppUptimeSeconds, uptime, nil)
		analytics.EmitSnapshot(h.collectSnapshot(), analytics.SnapshotQuit)

		if runningCount > 0 || waitingCount > 0 {
			analytics.Track(analytics.EventQuitWithRunningSessions, map[string]interface{}{
				"running_count": runningCount,
				"waiting_count": waitingCount,
			})
		}

		if analytics.MarkOnboardingMilestone(analytics.MilestoneFirstQuit) {
			analytics.Track(analytics.EventOnboardingFirstQuit, map[string]interface{}{
				"uptime_seconds":         int(uptime),
				"session_count":          sessionCount,
				"attached_at_least_once": h.anyAttached(),
			})
		}
		h.sendFirstRunTrace(int(uptime))
		// Drains the recorder queue, so the last few seconds of activity land.
		if err := h.statsStore.Close(); err != nil {
			debuglog.Logger.Warn("stats: close failed", "err", err)
		}

		analytics.Shutdown()
		return tea.Quit()
	}
}

// --- Session operations ---

func (h *Home) markSessionAccessed(s *session.Session) {
	s.MarkAccessed()
	if err := h.storage.UpdateLastAccessed(s.ID); err != nil {
		debuglog.Logger.Error("storage: UpdateLastAccessed", "id", s.ID, "err", err)
	}
}

// activateCursorRow does what Enter does on the row under the cursor: toggle a
// repo group, wake a suspended session, focus the split, or attach.
//
// Extracted so a double-click means literally the same thing as Enter rather
// than a second copy that forgets a case — the split-mode branch and the
// suspended-session branch are both easy to miss, and handleSlotJump's
// double-tap already misses the first of them.
func (h *Home) activateCursorRow() tea.Cmd {
	// Toggle repo group or attach session.
	if h.cursor >= 0 && h.cursor < len(h.flatItems) && h.flatItems[h.cursor].IsRepoHeader {
		h.toggleRepoGroup()
		return nil
	}
	// A suspended session has no live tmux — resume it (recreates tmux +
	// `--resume`), then attach once it's up. Overrides split mode: there is no
	// live preview to focus.
	if s := h.selectedSession(); s != nil && s.GetStatus() == session.StatusSuspended {
		return h.resumeSelected(s)
	}
	if h.cfg.GetEnterMode() == "split" {
		return h.enterFocusMode()
	}
	if s := h.selectedSession(); s != nil {
		h.logAction("attach session", s.Title, true)
		analytics.Track(analytics.EventSessionAttached, map[string]interface{}{"agent": string(s.Agent)})
		if analytics.MarkOnboardingMilestone(analytics.MilestoneFirstAttach) {
			analytics.Track(analytics.EventOnboardingFirstAttach, map[string]interface{}{
				"seconds_since_install": int(analytics.SecondsSinceInstall()),
			})
		}
	}
	return h.attachSelected()
}

func (h *Home) attachSelected() tea.Cmd {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) || h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	return h.attachSession(h.flatItems[h.cursor].Session)
}

// attachSessionByID attaches a specific session regardless of the cursor. Used by
// resume-from-suspend, where the cursor may have moved during the async Restart —
// attaching the cursor's row would drop the user into a session they didn't pick.
func (h *Home) attachSessionByID(id string) tea.Cmd {
	s, ok := h.sessionByID[id]
	if !ok {
		return nil
	}
	return h.attachSession(s)
}

// attachBailThreshold is how short an attach has to be to count as a bail: the
// user entered a session and came straight back out.
const attachBailThreshold = 10 * time.Second

func (h *Home) attachSession(s *session.Session) tea.Cmd {
	if s == nil || !s.IsAlive() {
		return nil
	}

	h.markSessionAccessed(s)
	// Attaching is picking it back up, same as resuming (see resumeSelected).
	h.endIndefiniteSnooze(s)
	s.Acknowledge()
	if err := h.storage.SetAcknowledged(s.ID, true); err != nil {
		debuglog.Logger.Error("storage: SetAcknowledged", "id", s.ID, "err", err)
	}

	h.isAttaching.Store(true)
	h.attachStartedAt.Store(time.Now().UnixNano())
	// Record the attached session so the memory-pressure sweep never hibernates
	// the pane the user is sitting in (LastAccessedAt doesn't refresh mid-attach).
	// Guarded by workerMu — the worker reads it.
	h.workerMu.Lock()
	h.attachedSessionID = s.ID
	h.workerMu.Unlock()
	attachStart := time.Now()

	return tea.Exec(attachCmd{session: s.GetTmuxSession()}, func(err error) tea.Msg {
		// CRITICAL: Clear isAttaching before returning the message.
		// Prevents race where View() returns empty string after detach.
		h.isAttaching.Store(false)
		h.attachStartedAt.Store(0)
		h.workerMu.Lock()
		h.attachedSessionID = ""
		h.workerMu.Unlock()
		// Only record uptime when the attach actually entered the session
		// and exited via a normal detach (Ctrl+Q). A non-nil err here means
		// the attach failed before / during entry (tmux gone, etc.) — the
		// near-zero "uptime" would be noise in the distribution.
		if err == nil {
			attached := time.Since(attachStart)
			h.statsStore.RecordAttach(s.ID, attachStart, attached)
			analytics.Distribution(analytics.MetricAttachedSessionUptimeSecs, attached.Seconds(), nil)
			if attached < attachBailThreshold {
				h.trace(traceDetachBail)
				analytics.Track(analytics.EventAttachBailed, map[string]interface{}{
					"agent":   string(s.Agent),
					"seconds": int(attached.Seconds()),
				})
			} else {
				h.trace(traceDetach)
			}
		}
		return statusUpdateMsg{attachedSessionID: s.ID}
	})
}

type attachCmd struct {
	session *tmux.Session
}

func (a attachCmd) Run() error {
	err := a.session.Attach(context.Background())
	// Every attach path (session, drawer shell, account login pane) runs through
	// here, so the terminal is put back in one place rather than in three tea.Exec
	// callbacks a fourth path could forget. The attach ends by killing the tmux
	// client rather than detaching it (Ctrl+Q, internal/tmux/pty.go), so tmux never
	// runs its terminal cleanup and the mouse reporting it enabled for `mouse on`
	// stays on in our terminal — where nothing else would ever turn it off, and the
	// next trackpad scroll lands as the MouseWheelMsg repaint storm #268 fixed.
	// Mouse and 1007 only: Bubble Tea's RestoreTerminal, which exec.go runs the
	// moment this returns, rewrites key reporting itself (see termkeys.Reassert).
	if rerr := termkeys.Reassert(os.Stdout); rerr != nil {
		debuglog.Logger.Warn("failed to re-assert mouse reporting after attach", "err", rerr)
	}
	return err
}

func (a attachCmd) SetStdin(r io.Reader)  {}
func (a attachCmd) SetStdout(w io.Writer) {}
func (a attachCmd) SetStderr(w io.Writer) {}

// scanDiscovery reads the user's Claude Code history off the UI thread and
// feeds the launchpad. Best-effort: a nil/empty result just leaves the bare
// empty state in place.
func (h *Home) scanDiscovery() tea.Cmd {
	return func() tea.Msg {
		return discoveryMsg{items: discovery.RecentRepos(8)}
	}
}

// launchpadActive reports whether the launchpad should own the screen: a truly
// empty fleet (no sessions, no pinned repos), not dismissed, with the scan
// having found something. The scan completes before booted flips (the splash
// covers it), so by the time this can return true the items are already in;
// an empty scan steps aside for the bare empty state.
func (h *Home) launchpadActive() bool {
	if !h.booted || h.launchpadDismissed {
		return false
	}
	if len(h.sessions) > 0 || len(h.pinnedRepos) > 0 {
		return false
	}
	return h.launchpad.HasItems()
}

// maybeShowOnboarding shows the one-time first-run theme/onboarding screen,
// unless the user has already seen it. Called after the consent flow resolves
// so the order is consent → theme onboarding → launchpad.
func (h *Home) maybeShowOnboarding() {
	if !h.cfg.DisplayOnboardingSeen {
		h.onboardingDialog.Show()
	}
}

// markOnboardingSeen records that onboarding need not appear, without showing
// it — used for existing/returning installs so an upgrade never surprises them
// with the first-run theme picker (which would overwrite their chosen theme).
func (h *Home) markOnboardingSeen() {
	if h.cfg.DisplayOnboardingSeen {
		return
	}
	h.cfg.DisplayOnboardingSeen = true
	if err := h.cfg.Save(); err != nil {
		debuglog.Logger.Error("config: save onboarding-seen", "err", err)
	}
}

// seedDirTrust pre-trusts path for agents that otherwise open on a blocking
// folder-trust prompt (Codex, Copilot), and makes sure Copilot's and
// Antigravity's hooks exist (Antigravity's trust rides its launch instead).
// File I/O: call it from the launch's tea.Cmd, never the Update loop.
func seedDirTrust(ag agent.Type, path string) {
	var err error
	switch ag {
	case agent.Codex:
		err = hooks.EnsureCodexDirTrust(hooks.GetCodexConfigDir(), path)
	case agent.Copilot:
		// Hooks too: startup installs them only if copilot was on PATH then,
		// and without them a Copilot session has no status beyond the pane.
		// A no-op when the file is current.
		if _, herr := hooks.InjectCopilotHooks(hooks.GetCopilotConfigDir()); herr != nil {
			debuglog.Logger.Error("copilot hook inject failed", "err", herr)
		}
		err = hooks.EnsureCopilotDirTrust(hooks.GetCopilotConfigDir(), path)
	case agent.Antigravity:
		// Trust needs no seeding: it rides the launch's --settings. Hooks do,
		// for the same reason as Copilot's.
		_, err = hooks.InjectAntigravityHooks(hooks.GetAntigravityConfigDir())
	}
	if err != nil {
		debuglog.Logger.Error("dir trust seeding failed", "agent", ag, "path", path, "err", err)
	}
}

func (h *Home) handleSessionCreate(msg sessionCreateMsg) (tea.Model, tea.Cmd) {
	// Empty agent → configured default.
	ag := msg.agent
	if ag == "" {
		ag = agent.Parse(h.cfg.GetDefaultAgent())
	}
	if _, err := exec.LookPath(ag.Binary()); err != nil {
		h.setError("agent_cli_missing", errors.New(ag.MissingBinaryMessage()))
		return h, nil
	}
	msg.agent = ag
	if msg.account == "" {
		account, blocked := h.resolveAccount(ag, msg.path)
		if blocked != "" {
			// Refused rather than launched on the ambient login: the allowlist
			// exists precisely because using an account it excludes is worse than
			// not proceeding, and the ambient login may be that account.
			h.setError("account_not_allowed", errors.New(blocked))
			return h, nil
		}
		msg.account = account
	} else if !accountAllowedFor(msg.account, h.allowedAccountsFor(msg.path)) {
		// An explicit account skips resolveAccount, and with it the per-origin
		// allowlist. The `A` dialog already refuses one it dimmed, but the
		// policy has to hold at the chokepoint too: the CLI makes exactly this
		// check for an explicit --account (resolveLaunchAccount), and a policy
		// enforced in one surface and not the other is worse than not having
		// one — the cost of a miss here is billing work to the wrong
		// subscription.
		h.setError("account_not_allowed", fmt.Errorf("account not allowed for this repo: %s isn't in allowed_accounts", h.accountLabel(msg.account)))
		return h, nil
	}
	// A conflicting ambient credential outranks the per-session login, so the
	// session would run on that credential while every fleet surface claimed it
	// was on the chosen account.
	//
	// Refusing is right when one `unset` fixes it — a wrong-subscription charge
	// is not recoverable and the cost of stopping is a single command. It is
	// wrong for apiKeyHelper, which no shell command clears: refusing there meant
	// a user who configured a helper months ago could not create *any* Claude
	// session, by any route, and the error told them to unset a JSON key. So the
	// helper says its piece and the session launches.
	if msg.account != "" {
		if conflict := claudeaccount.GuardConflictingAuth(); !conflict.Empty() {
			if conflict.Fatal {
				h.setError("conflicting_auth", errors.New(conflict.Message(msg.account)))
				return h, nil
			}
			h.setInfo(conflict.Message(msg.account))
		}
	}
	if !msg.groupSet {
		msg.group = h.takeCreateGroup()
	}
	if h.groupByID(msg.group) == nil {
		msg.group = "" // dissolved while the create was in flight
	}
	// msg.prompt is whatever the caller set and nothing more. Deliberately no
	// inference here: a seeded first message is the worktree-creation gesture
	// ("start on this ticket"), and a session added by hand to a checkout that
	// already holds a materialized ticket is not that gesture — it re-asked the
	// original task, forever, on every session after the first.
	return h, h.startSessionCmd(msg)
}

// resolveAccount picks the Claude account a new session at path should run as,
// per the configured strategy. Returns "" for the ambient /login account, which
// is both the no-accounts-configured case and the fallback when an origin's
// allowlist leaves nothing to choose from.
//
// Claude-only: the account token is a claude.ai subscription credential
// that the other agents neither read nor need.
// The second return is a user-facing refusal reason, empty when there is none.
// A session must not be created while it is set: it names the case where an
// origin's allowlist excludes every account fleet has, and launching anyway
// would run on the ambient login — possibly the very account being excluded.
// Returned rather than logged so no caller can create a session without having
// seen it; "" for the account already means "the ambient login", which is a
// legitimate answer everywhere else.
func (h *Home) resolveAccount(ag agent.Type, path string) (string, string) {
	if ag != agent.Claude {
		return "", ""
	}
	if h.accounts == nil || h.accounts.Len() == 0 {
		debuglog.Logger.Info("account select: none configured, using ambient login", "path", path)
		return "", ""
	}
	strategy := h.cfg.GetAccountStrategy()
	allowed := h.allowedAccountsFor(path)
	usage := h.accountUsageSnapshot()

	acct, ok := h.selectAccountFor(path)
	if !ok {
		// Select's one false answer covers two situations that want opposite
		// responses — see claudeaccount.AllowedConfigured. An allowlist naming
		// nothing configured must not fall through to the ambient login, which
		// may be the very account it excludes; everything being logged out
		// deliberately does fall through, and only needs saying out loud.
		if !claudeaccount.AllowedConfigured(h.accounts.List(), allowed) {
			debuglog.Logger.Error("account select: allowed_accounts names no configured account",
				"path", path, "allowed", allowed, "configured", h.accounts.Len())
			return "", fmt.Sprintf("allowed_accounts for this repo names no account fleet knows about (%s) — "+
				"add one, or drop the restriction", strings.Join(allowed, ", "))
		}
		debuglog.Logger.Warn("account select: all allowed accounts logged out, using the ambient login",
			"path", path, "strategy", strategy, "allowed", allowed, "configured", h.accounts.Len())
		h.setInfo("Every account allowed for this repo is logged out — starting on your logged-in account.")
		return "", ""
	}
	// The inputs as well as the verdict: "why this account" is unanswerable
	// from the choice alone, and the usual answer is a stale or missing poll.
	debuglog.Logger.Info("account select",
		"chosen", acct.Email, "strategy", strategy, "path", path,
		"allowed", allowed, "candidates", h.accounts.Len(),
		"usage_known", len(usage), "chosen_five_hour_pct", usage[acct.Email].FiveHourPct)
	return acct.Email, ""
}

// selectAccountFor returns the account the configured strategy would give a new
// session at path, and whether it could choose one at all.
//
// Shared by resolveAccount, which acts on the answer, and the `A` dialog's
// Account cycler, which only previews it under "Auto". Two hand-built SelectOpts
// would eventually disagree, and a label naming a different account than the one
// that gets billed is exactly the lie the account labelling exists to stop
// telling.
func (h *Home) selectAccountFor(path string) (claudeaccount.Account, bool) {
	return claudeaccount.Select(claudeaccount.SelectOpts{
		Accounts: h.accounts.List(),
		Usage:    h.accountUsageSnapshot(),
		Strategy: h.cfg.GetAccountStrategy(),
		Manual:   h.cfg.DefaultAccount,
		Allowed:  h.allowedAccountsFor(path),
	})
}

// sessionCreateAccountRows builds the Account cycler offered by the `A` dialog
// for a new session at repoPath: an "Auto" head naming what account_strategy
// would pick, then every configured account with its 5-hour quota.
//
// Nil below two accounts — with one or none every session runs on the same
// credential, so the row would be a constant. Same rule previewAccountLabel
// applies to the preview footer, and the same reason.
//
// Modelled on openAccountPicker, minus its "current" clause: there is no session
// yet, so no account is the one being moved off.
func (h *Home) sessionCreateAccountRows(repoPath string) []accountPickerRow {
	if h.accounts == nil || h.accounts.Len() < 2 {
		return nil
	}
	usage := h.accountUsageSnapshot()

	// "Auto" carries the resolved account's own quota, so the default option
	// answers "and what would that get me" without being cycled off.
	auto := accountPickerRow{label: "Auto", enabled: true}
	if acct, ok := h.selectAccountFor(repoPath); ok {
		auto.label = "Auto — " + acct.Name()
		auto.usage = usage[acct.Email]
	}
	rows := make([]accountPickerRow, 0, h.accounts.Len()+1)
	rows = append(rows, auto)

	// The same per-origin allowlist every other assignment path applies. An
	// explicit pick skips resolveAccount, so without this the `A` dialog would
	// be the one surface that could bill an origin's work to an account its
	// owner had excluded.
	allowed := h.allowedAccountsFor(repoPath)
	for _, a := range h.accounts.List() {
		r := accountPickerRow{email: a.Email, label: a.Name(), usage: usage[a.Email], enabled: true}
		switch {
		case usage[a.Email].LoggedOut:
			// Starting a session on an account nobody is logged into would open
			// a pane that cannot answer.
			r.enabled, r.note = false, "logged out"
		case usage[a.Email].Mismatch != "":
			r.enabled, r.note = false, "login mismatch"
		case !accountAllowedFor(a.Email, allowed):
			// Dimmed rather than dropped from the cycle: an option that vanishes
			// reads as a missing account, where a disabled one with its reason
			// teaches the policy the user set.
			r.enabled, r.note = false, "not allowed here"
		}
		rows = append(rows, r)
	}
	return rows
}

// accountUnusableReason says why a session's pinned account cannot run it right
// now, or "" when it can. The strings are user-facing — they go in the toast
// that explains why the session moved.
//
// Deliberately three separate causes rather than one "broken": they call for
// different responses. A spent window fixes itself at the reset, a rejected
// token needs a new one, and a removed account was the user's own doing.
func (h *Home) accountUnusableReason(email string) string {
	if h.accounts.ConfigDirFor(email) == "" {
		return "its account was removed"
	}
	u := h.accountUsageSnapshot()[email]
	if u.LoggedOut {
		return "it is logged out"
	}
	if u.Mismatch != "" {
		return "its login is now " + u.Mismatch
	}
	// Named from the window that is actually blocking it, not assumed to be the
	// 5-hour one. Exhausted covers both buckets, and they differ by days — an
	// account whose week is gone is not coming back this afternoon.
	if win, _, spent := u.SpentWindow(time.Now()); spent {
		return "its " + win.Name() + " window is spent"
	}
	return ""
}

// healAccountBeforeRelaunch re-picks a session's account when the pinned one can
// no longer run it, and reports whether it moved.
//
// Sessions are pinned at creation and deliberately never rotate: Claude's prompt
// cache is per-account, so re-picking on every restart would throw away the very
// thing a restart is trying to preserve. That reasoning holds only while the pin
// is usable. A pin to a rejected token, a spent window or an account that has
// been removed is not protecting a cache — it is a session that cannot run, and
// "restart it and carry on" is precisely what the user wants from `r`.
//
// So the rule is: keep the pin whenever it could possibly work, heal it when it
// can't. An unpollable account is left alone — fleet failing to reach Anthropic
// is not evidence against the credential, and healing on it would rotate the
// whole fleet during an outage.
func (h *Home) healAccountBeforeRelaunch(s *session.Session) bool {
	if s == nil || agentOf(s) != agent.Claude || s.Account == "" || h.accounts.Len() == 0 {
		return false
	}
	reason := h.accountUnusableReason(s.Account)
	if reason == "" {
		return false
	}

	// Select refuses to hand back a logged-out account, but when every candidate
	// is spent it returns one anyway — the soonest to reset, which is routinely a
	// *different* spent account. So the question is not "did it pick me again",
	// it is "is what it picked any better": moving from a spent A to a spent C
	// forces the full Restart path, discards the prompt cache and toasts a move,
	// for an account that also cannot run the session.
	// An empty next is not an unusable account, it is the ambient login — what
	// Select falls back to when every candidate is logged out, and the better
	// failure by design: the login the user is already using probably works.
	next, blocked := h.resolveAccount(agent.Claude, s.ProjectPath)
	if blocked != "" {
		// The allowlist names nothing usable, so there is nowhere to heal *to*.
		// Keeping the broken pin beats moving to the ambient login, which is the
		// one account this origin may specifically not use.
		debuglog.Logger.Warn("account heal: policy leaves no account to move to, keeping the pin",
			"id", s.ID, "account", s.Account, "reason", reason, "blocked", blocked)
		return false
	}
	if why := h.accountUnusableReason(next); next != "" && why != "" {
		debuglog.Logger.Info("account heal: no usable account available, keeping the pin",
			"id", s.ID, "account", s.Account, "reason", reason,
			"candidate", next, "candidate_reason", why)
		return false
	}

	from := h.accountLabel(s.Account)
	if err := h.storage.UpdateAccount(s.ID, next); err != nil {
		// The in-memory move still stands: launching on a working account and
		// forgetting by the next restart beats refusing to launch at all.
		debuglog.Logger.Error("account heal: could not persist the move",
			"id", s.ID, "from", s.Account, "to", next, "err", err)
	}
	debuglog.Logger.Info("account heal: moved session to a usable account",
		"id", s.ID, "title", s.Title, "from", s.Account, "to", next, "reason", reason)
	s.SetAccount(next)

	// Said out loud, not just logged: the session is about to bill a different
	// subscription than the one the user assigned it, which they must never
	// discover from an invoice.
	h.logAction("move account", fmt.Sprintf("%s → %s (%s)", from, h.accountLabel(next), reason), true)
	h.setInfo(fmt.Sprintf("Moved to %s — %s %s", h.accountLabel(next), from, reason))
	return true
}

// openAccountPicker offers the other subscriptions for the session under the
// cursor. The automatic heal on restart covers an account that has plainly
// stopped working; this covers everything it deliberately won't — moving off an
// account that is merely busy, or onto a specific one, which is a judgement call
// fleet has no business making on its own.
func (h *Home) openAccountPicker() {
	s := h.selectedSession()
	if s == nil {
		return
	}
	usage := h.accountUsageSnapshot()
	// The same per-origin allowlist every other assignment path applies. This
	// surface was the one that missed it: a user who restricted an origin to their
	// work subscription could open the picker on one of its sessions, choose their
	// personal account, and fleet would pin and relaunch — billing client work to
	// the wrong subscription with no warning anywhere.
	allowed := h.allowedAccountsFor(s.ProjectPath)
	rows := make([]accountPickerRow, 0, h.accounts.Len())
	for _, a := range h.accounts.List() {
		r := accountPickerRow{email: a.Email, label: a.Name(), usage: usage[a.Email], enabled: true}
		switch {
		case a.Email == s.Account:
			// Shown, never pickable: the row explains where the session is now,
			// and "moving" it to itself would restart for no reason.
			r.enabled, r.note = false, "current"
		case usage[a.Email].LoggedOut:
			// Offering an account nobody is logged into would trade a busy
			// account for one that cannot run at all.
			r.enabled, r.note = false, "logged out"
		case usage[a.Email].Mismatch != "":
			r.enabled, r.note = false, "login mismatch"
		case !accountAllowedFor(a.Email, allowed):
			// Dimmed rather than hidden: a row that vanishes reads as a missing
			// account, where a disabled one with a reason teaches the policy.
			r.enabled, r.note = false, "not allowed here"
		}
		rows = append(rows, r)
	}

	// Remember which row this picker speaks for and re-anchor from the cursor:
	// reached from the context menu the target is already set, but the palette
	// and any future key entry point set neither.
	h.contextMenuTarget = h.targetForCursor()
	h.accountPicker.SetAnchor(h.contextMenuAnchor())
	h.accountPicker.Show("Move "+s.Title+" to", rows)
}

// openDefaultAccountPicker offers the accounts as the default for new sessions.
func (h *Home) openDefaultAccountPicker() {
	if h.accounts.Len() == 0 {
		h.setInfo("No Claude accounts yet — add one with Ctrl+K → Manage Claude Accounts")
		return
	}
	usage := h.accountUsageSnapshot()
	rows := make([]accountPickerRow, 0, h.accounts.Len())
	for _, a := range h.accounts.List() {
		r := accountPickerRow{email: a.Email, label: a.Name(), usage: usage[a.Email], enabled: true}
		switch {
		case a.Email == h.cfg.DefaultAccount:
			r.enabled, r.note = false, "default"
		case usage[a.Email].LoggedOut:
			r.enabled, r.note = false, "logged out"
		case usage[a.Email].Mismatch != "":
			r.enabled, r.note = false, "login mismatch"
		}
		rows = append(rows, r)
	}
	h.accountPicker.SetAnchor(h.contextMenuAnchor())
	h.accountPicker.ShowPicking("Default account", rows, func(email string) tea.Msg {
		return accountDefaultPickedMsg{email: email}
	})
}

// setDefaultAccount pins email as the default for new sessions. The default is
// only read by the Manual strategy, so under any other strategy it also switches
// to Manual — and says so, rather than leaving a pin that visibly does nothing.
func (h *Home) setDefaultAccount(email string) tea.Cmd {
	a, ok := h.accounts.Get(email)
	if !ok {
		h.setInfo("That account no longer exists")
		return nil
	}
	prevStrategy := h.cfg.GetAccountStrategy()
	h.cfg.DefaultAccount = email
	h.cfg.AccountStrategy = claudeaccount.StrategyManual
	if err := h.cfg.Save(); err != nil {
		h.setError("default_account_save_failed", fmt.Errorf("could not save default account: %w", err))
		return nil
	}
	h.logAction("default account", a.Name(), true)
	notice := "Default account: " + a.Name()
	if prevStrategy != claudeaccount.StrategyManual {
		notice += " — strategy switched to Manual (was " + claudeaccount.StrategyLabel(prevStrategy) + ")"
	}
	return h.persistAccounts(notice)
}

// openAccountPickerForKey is the `@` / palette entry to the account picker. The
// context menu greys the item out with a note; a key has no row to grey, so each
// refusal says why in a toast instead of doing nothing.
func (h *Home) openAccountPickerForKey() tea.Cmd {
	s := h.selectedSession()
	switch {
	case s == nil:
		h.setInfo("Select a session to move to another account")
	case agentOf(s) != agent.Claude:
		h.setInfo("Accounts apply to Claude sessions only")
	case h.accounts.Len() < 2:
		h.setInfo("Only one Claude account — add another with Ctrl+K → Manage Claude Accounts")
	default:
		h.openAccountPicker()
	}
	return nil
}

// sessionBusyForMove reports whether relaunching the session would interrupt
// something: it is working, starting, or waiting on the user.
func sessionBusyForMove(s *session.Session) bool {
	switch s.GetStatus() {
	case session.StatusRunning, session.StatusStarting, session.StatusWaiting:
		return true
	}
	return false
}

// requestMoveToAccount moves right away when the session is idle, and asks
// first when it is busy: the move restarts the process.
func (h *Home) requestMoveToAccount(email string) tea.Cmd {
	s := h.selectedSession()
	if s == nil || email == "" || email == s.Account {
		return nil
	}
	if !sessionBusyForMove(s) {
		return h.moveSelectedToAccount(email)
	}
	id := s.ID
	h.confirmDialog.ShowWarning("Move to "+h.accountLabel(email)+"?", s.Title,
		[]string{"The session is busy: it restarts, resuming the conversation"},
		func() tea.Msg { return accountMoveConfirmedMsg{id: id, email: email} })
	return nil
}

// moveSelectedToAccount pins the selected session to email and relaunches it.
//
// The relaunch is not optional. The token is baked into the tmux session's
// environment at launch, so changing the record alone would leave the sidebar
// naming one account while the live process billed another — the exact lie the
// account labelling was fixed to stop telling. So the picker says "move +
// restart" and this does both, or neither.
func (h *Home) moveSelectedToAccount(email string) tea.Cmd {
	s := h.selectedSession()
	if s == nil || email == "" || email == s.Account {
		return nil
	}
	from := h.accountLabel(s.Account)
	if err := h.storage.UpdateAccount(s.ID, email); err != nil {
		// Refuse rather than half-move: an in-memory move that isn't persisted
		// would silently revert at the next fleet restart, and a session quietly
		// returning to a spent account is worse than one that never left.
		h.setError("account_move_failed", fmt.Errorf("could not move account: %w", err))
		return nil
	}
	s.SetAccount(email)
	debuglog.Logger.Info("moved session account",
		"id", s.ID, "title", s.Title, "from", from, "to", email)
	h.logAction("move account", fmt.Sprintf("%s → %s", from, h.accountLabel(email)), true)
	h.setInfo(fmt.Sprintf("Moved to %s — restarting", h.accountLabel(email)))

	// Full restart, never a respawn: see the comment in restartSession for why a
	// changed account can't ride respawn-pane's layered environment.
	h.markSessionAccessed(s)
	id := s.ID
	return func() tea.Msg {
		err := s.Restart()
		if err != nil {
			debuglog.Logger.Error("restart after account move failed", "id", id, "err", err)
		}
		return sessionRestartMsg{id: id, err: err}
	}
}

// tccProbeResultMsg carries the outcome of a lazy macOS-TCC access probe.
// determined is false when the probe was inconclusive (no server / tmux error).
type tccProbeResultMsg struct {
	root       string
	blocked    bool
	determined bool
}

// protectedRoot reports whether path lives inside a macOS TCC-protected user
// folder (~/Documents, ~/Desktop, ~/Downloads) and returns that root. A
// daemonized tmux server is denied access to these unless the user grants Full
// Disk Access, so anything fleet spawns there fails with "Operation not
// permitted". Returns ("", false) for any other location.
func protectedRoot(path string) (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || path == "" {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	// Resolve symlinks so a repo reached via a link into a protected folder is
	// still caught. Best-effort — EvalSymlinks fails on a path that doesn't exist
	// yet (e.g. a worktree mid-creation), so fall back to abs.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	for _, name := range []string{"Documents", "Desktop", "Downloads"} {
		root := filepath.Join(home, name)
		// Case-insensitive compare: the default macOS APFS/HFS+ volume is
		// case-insensitive, so ~/documents is the same folder as ~/Documents.
		if strings.EqualFold(abs, root) ||
			strings.HasPrefix(strings.ToLower(abs), strings.ToLower(root)+string(os.PathSeparator)) {
			return root, true
		}
	}
	return "", false
}

// probeTCCCmd returns a command that checks — once per protected root per launch
// — whether tmux is blocked from reading a macOS-protected folder that path sits
// under. Returns nil when path isn't under such a root or its root was already
// probed. The probe is blocking I/O (a tmux run-shell), so it runs off the Update
// goroutine and reports back via tccProbeResultMsg. Scheduled from the session/
// shell *result* handlers, after Start() has spun up the tmux server, so the
// probe always runs against a live server (no cold-start race).
func (h *Home) probeTCCCmd(path string) tea.Cmd {
	root, ok := protectedRoot(path)
	if !ok || h.tccProbed[root] {
		return nil
	}
	h.tccProbed[root] = true // guard against concurrent duplicate probes
	return func() tea.Msg {
		blocked, determined := tmux.DirAccessBlocked(root)
		return tccProbeResultMsg{root: root, blocked: blocked, determined: determined}
	}
}

// openFullDiskAccessSettings opens the macOS Full Disk Access settings pane so
// the user can grant access to their terminal + tmux in one hop. The URL scheme
// is the Ventura+/Tahoe form; older macOS used
// x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles.
func openFullDiskAccessSettings() tea.Cmd {
	return func() tea.Msg {
		_ = exec.Command("open", "x-apple.systempreferences:com.apple.settings.PrivacySecurity.extension?Privacy_AllFiles").Start()
		return nil
	}
}

// anyTCCBlocked reports whether any probed protected root is blocked. Pure read
// of tccBlockedRoots (Update goroutine only) — drives the tcc-blocked tip.
func (h *Home) anyTCCBlocked() bool {
	for _, blocked := range h.tccBlockedRoots {
		if blocked {
			return true
		}
	}
	return false
}

// firstTCCBlockedRoot returns the lowest-sorted blocked root (stable across
// renders when several are blocked), or "" if none.
func (h *Home) firstTCCBlockedRoot() string {
	roots := make([]string, 0, len(h.tccBlockedRoots))
	for root, blocked := range h.tccBlockedRoots {
		if blocked {
			roots = append(roots, root)
		}
	}
	if len(roots) == 0 {
		return ""
	}
	sort.Strings(roots)
	return roots[0]
}

// startSessionCmd builds the tea.Cmd that creates and starts one session off
// the UI thread. Shared by the new-session flow and the launchpad (which fires
// several at once). A non-empty resumeClaudeID makes buildClaudeCmd() launch
// `claude --resume <id>` to continue an existing conversation. An empty agent
// falls back to agent.Default (Claude) at launch.
func (h *Home) startSessionCmd(msg sessionCreateMsg) tea.Cmd {
	debuglog.Logger.Info("creating session", "title", msg.title, "path", msg.path, "agent", msg.agent, "resume", msg.resumeClaudeID)
	s := session.NewSession(msg.title, msg.path)
	s.WorkspaceName = msg.workspaceName
	s.Agent = msg.agent
	s.Account = msg.account
	s.SetGroupID(msg.group)
	heldGroup := h.holdGroup(msg.group)
	if msg.resumeClaudeID != "" {
		s.ClaudeSessionID = msg.resumeClaudeID
	}
	// One-shot: Session.Start clears it via consumeLaunchOverridesLocked, and it
	// is never persisted, so a restart doesn't re-ask the original question.
	s.InitialPrompt = msg.prompt
	return func() tea.Msg {
		seedDirTrust(msg.agent, msg.path)
		if err := s.Start(); err != nil {
			debuglog.Logger.Error("session Start() failed", "title", msg.title, "path", msg.path, "err", err)
			analytics.Track(analytics.EventTmuxCommandFailure, map[string]interface{}{"command": "new_session"})
			return sessionCreateResultMsg{err: err, group: heldGroup}
		}
		return sessionCreateResultMsg{session: s, group: heldGroup}
	}
}

// launchLaunchpadSet starts every chosen recent project at once, resuming each
// one's most recent Claude conversation. This is the launchpad's payoff:
// rehydrate a whole working set in a single keystroke.
func (h *Home) launchLaunchpadSet(items []discovery.Recent) tea.Cmd {
	if len(items) == 0 {
		return nil
	}
	if _, err := exec.LookPath("claude"); err != nil {
		h.setError("agent_cli_missing", fmt.Errorf("claude CLI not found: install Claude Code to create sessions"))
		analytics.Track(analytics.EventStartupFailed, map[string]interface{}{"reason": "claude_missing"})
		return nil
	}
	analytics.Track(analytics.EventLaunchpadLaunched, map[string]interface{}{
		"selected":   len(items),
		"discovered": h.launchpad.ItemCount(),
	})
	cmds := make([]tea.Cmd, 0, len(items))
	// startSessionCmd is called directly here rather than through
	// handleSessionCreate, so the account has to be resolved per item — without
	// this every session the launchpad creates lands on the ambient login
	// regardless of account_strategy, on the one path that makes several at once.
	// Claude whatever default_agent says: every item resumes a conversation found
	// in Claude Code's own history.
	ag := agent.Claude
	for _, it := range items {
		account, blocked := h.resolveAccount(ag, it.Path)
		if blocked != "" {
			// Skipped, not aborted: this creates several sessions at once, and one
			// repo with an unsatisfiable allowlist must not cost the user the rest
			// of their selection. Named so the gap in the sidebar has a reason.
			h.setError("launchpad_repo_skipped", fmt.Errorf("launchpad skipped a repo: %s — %s", filepath.Base(it.Path), blocked))
			h.logAction("launchpad skip", it.Path, false)
			continue
		}
		h.logAction("launchpad add", it.Path, true)
		cmds = append(cmds, h.startSessionCmd(sessionCreateMsg{
			path:           it.Path,
			title:          it.Title,
			agent:          ag,
			resumeClaudeID: it.ClaudeSessionID,
			account:        account,
		}))
	}
	return tea.Batch(cmds...)
}

func (h *Home) handleSessionCreateResult(msg sessionCreateResultMsg) (tea.Model, tea.Cmd) {
	// Released before the row is saved below; nothing else runs on this
	// goroutine in between, so the collector never sees the gap.
	h.releaseGroup(msg.group)
	if msg.err != nil {
		h.setError("session_start_failed", fmt.Errorf("failed to start session: %w", msg.err))
		return h, nil
	}

	// "source" is also set on the adopted-session path, so it must be set here
	// too — otherwise it reads as null on every TUI-created session and the
	// property can't be split on.
	analytics.Track(analytics.EventSessionCreated, map[string]interface{}{
		"agent":  string(msg.session.Agent),
		"source": "tui",
	})
	if analytics.MarkOnboardingMilestone(analytics.MilestoneFirstSession) {
		analytics.Track(analytics.EventOnboardingFirstSessionCreated, map[string]interface{}{
			"seconds_since_install": int(analytics.SecondsSinceInstall()),
		})
	}

	s := msg.session
	h.workerMu.Lock()
	h.sessions = append(h.sessions, s)
	h.rebuildSessionMap()
	h.workerMu.Unlock()
	h.noteStatsSessions(s)
	h.recordStats(stats.ActionSessionNew)

	// Ensure the repo group is expanded for the new session and pin it —
	// inside its session group, when it joined one.
	repo := session.GetRepoRoot(s.ProjectPath)
	h.revealSession(s)
	h.setExpanded(scopedKey(h.effectiveGroup(s), repo), true)
	if !h.pinnedRepos[repo] {
		h.pinnedRepos[repo] = true
		if err := h.storage.PinRepo(repo); err != nil {
			debuglog.Logger.Error("failed to pin repo", "repo", repo, "err", err)
		}
	}
	h.rebuildFlatItems()

	// Save to storage.
	if err := h.storage.SaveSession(s.ToRow()); err != nil {
		h.setError("session_save_failed", fmt.Errorf("failed to save session: %w", err))
	}

	// Auto-select the new session.
	for i, item := range h.flatItems {
		if !item.IsRepoHeader && item.Session != nil && item.Session.ID == s.ID {
			h.cursor = i
			h.syncViewport()
			break
		}
	}

	// Probe for a TCC-blocked folder now that Start() has spun up the tmux server
	// (covers both new sessions and forks, which flow through here).
	return h, tea.Batch(h.probeTCCCmd(s.ProjectPath), h.fetchPreviewForSelected())
}

// handleAdoptSessions folds sessions created by another fleet process into the
// running TUI. It mirrors handleSessionCreateResult's bookkeeping minus the
// parts that don't apply: the DB row already exists (no SaveSession), and this
// isn't a session *this* user just asked for (no analytics, no auto-select).
func (h *Home) handleAdoptSessions(msg adoptSessionsMsg) (tea.Model, tea.Cmd) {
	// The worker diffed against a snapshot taken at cycle start, so it can offer
	// a session the Update loop created in the meantime. This is the only place
	// the check is authoritative.
	fresh := make([]*session.Session, 0, len(msg.sessions))
	for _, s := range msg.sessions {
		if _, exists := h.sessionByID[s.ID]; !exists {
			fresh = append(fresh, s)
		}
	}
	if len(fresh) == 0 {
		return h, nil
	}

	// Unlike a session the user just created, an adopted row arrives on a timer.
	// Inserting it above the cursor would silently move the selection out from
	// under whoever is mid-keystroke, so re-find the row by identity afterwards.
	target := h.targetForCursor()

	h.workerMu.Lock()
	h.sessions = append(h.sessions, fresh...)
	h.rebuildSessionMap()
	h.workerMu.Unlock()
	h.noteStatsSessions(fresh...)

	cmds := make([]tea.Cmd, 0, len(fresh))
	for _, s := range fresh {
		// Resolved on the worker — see adoptSessionsMsg.repoRoots.
		repo := msg.repoRoots[s.ID]
		if repo == "" {
			repo = s.ProjectPath
		}
		// Deliberately NOT setExpanded(repo, true), unlike
		// handleSessionCreateResult: that runs because the user just pressed a
		// key, this runs off a timer. setExpanded also persists, so auto-opening
		// would overwrite a collapse the user chose. The snooze case is the
		// sharp one — snoozing a group collapses it, and that collapse is the
		// visual half of the snooze, so re-expanding leaves an open group still
		// carrying a ☾ countdown.
		if h.canAutoExpand(repo) {
			h.setExpanded(repo, true)
		}
		if !h.pinnedRepos[repo] {
			h.pinnedRepos[repo] = true
			if err := h.storage.PinRepo(repo); err != nil {
				debuglog.Logger.Error("failed to pin repo", "repo", repo, "err", err)
			}
		}
		analytics.Track(analytics.EventSessionCreated, map[string]interface{}{
			"agent":  string(s.Agent),
			"source": "cli",
		})
		if analytics.MarkOnboardingMilestone(analytics.MilestoneFirstSession) {
			analytics.Track(analytics.EventOnboardingFirstSessionCreated, map[string]interface{}{
				"seconds_since_install": int(analytics.SecondsSinceInstall()),
			})
		}
		// The creating process already spun up the tmux server, so the probe
		// runs against a live one. Self-guards: nil unless the path sits under
		// an unprobed macOS-protected folder.
		if cmd := h.probeTCCCmd(s.ProjectPath); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	h.rebuildFlatItems()
	if idx := target.find(h.flatItems); idx >= 0 {
		h.cursor = idx
	}
	// Outside the branch: adoption only ever adds rows, so even when the target
	// is gone the cursor index is still in range — but the rows under it moved,
	// so the viewport has to be re-synced either way.
	h.syncViewport()
	return h, tea.Batch(cmds...)
}

// handleExternalRemovals applies what the sync sweep found another process took
// away. Sessions leave memory only: their row is already deleted, and tmux
// belongs to whoever removed them. Pins are hidden, never unpinned — the SQLite
// row stays, so a checkout whose directory comes back (a remounted volume, a
// worktree re-created at the same path) reappears on a later sweep, unless it
// was unpinned in the meantime. Like
// adoption this arrives on a timer, so the cursor is re-found by identity.
func (h *Home) handleExternalRemovals(msg externalRemovalsMsg) (tea.Model, tea.Cmd) {
	target := h.targetForCursor()
	changed := false
	for _, id := range msg.sessionIDs {
		// The worker diffed a cycle-start snapshot, so a session this TUI
		// deleted since is already gone from memory.
		if _, ok := h.sessionByID[id]; !ok {
			continue
		}
		debuglog.Logger.Info("dropping session removed by another process", "id", id)
		h.forgetSession(id)
		changed = true
	}
	if msg.pinned != nil {
		for repo := range msg.missingPins {
			if h.pinnedRepos[repo] {
				debuglog.Logger.Info("hiding pinned repo whose directory is gone", "repo", repo)
				delete(h.pinnedRepos, repo)
				h.missingPins[repo] = true
				changed = true
			}
		}
		for repo := range h.missingPins {
			if msg.missingPins[repo] {
				continue
			}
			delete(h.missingPins, repo)
			// Dropping out of the missing set means either the directory is back
			// or the pin is gone from SQLite (the header delete unpins). Only the
			// first restores it.
			if msg.pinned[repo] {
				h.pinnedRepos[repo] = true
				changed = true
			}
		}
	}
	if !changed {
		return h, nil
	}

	h.rebuildFlatItems()
	if idx := target.find(h.flatItems); idx >= 0 {
		h.cursor = idx
		h.syncViewport()
		return h, nil
	}
	h.clampCursor()
	h.syncViewport()
	return h, h.fetchPreviewForSelected()
}

// forgetSession drops a session from the in-memory model: the session list, the
// ID index, and any slot binding pointing at it. The FK cascade on the session
// row drops the stored binding, but the in-memory map needs explicit cleanup so
// the [N] badge disappears. Callers rebuild the sidebar.
func (h *Home) forgetSession(id string) {
	for slot, sid := range h.slotBindings {
		if sid == id {
			delete(h.slotBindings, slot)
		}
	}
	if h.lastSlotTapSlot >= 0 {
		if sid, ok := h.slotBindings[h.lastSlotTapSlot]; !ok || sid == id {
			h.lastSlotTapSlot = -1
		}
	}

	var remaining []*session.Session
	for _, sess := range h.sessions {
		if sess.ID != id {
			remaining = append(remaining, sess)
		}
	}
	h.workerMu.Lock()
	h.sessions = remaining
	h.rebuildSessionMap()
	h.workerMu.Unlock()
}

// clampCursor pulls the cursor back in range after rows were removed from under
// it, stepping off a header onto the nearest selectable row.
func (h *Home) clampCursor() {
	if h.cursor >= len(h.flatItems) {
		h.cursor = len(h.flatItems) - 1
	}
	if h.cursor < 0 {
		h.cursor = 0
	}
	if len(h.flatItems) > 0 && h.flatItems[h.cursor].IsRepoHeader {
		h.cursor = NextSelectableItem(h.flatItems, h.cursor, 1)
	}
	// A spacer (blank line, the "repos" divider) is never a row to act on.
	if len(h.flatItems) > 0 && h.flatItems[h.cursor].IsSpacer {
		if next := NextSelectableItem(h.flatItems, h.cursor, 1); next != h.cursor {
			h.cursor = next
		} else {
			h.cursor = NextSelectableItem(h.flatItems, h.cursor, -1)
		}
	}
}

// canAutoExpand reports whether a group may be opened without the user asking.
// False when they collapsed it themselves, and false while it's snoozed — a
// snooze collapses its group on purpose, so re-opening it would leave the two
// halves of the snooze contradicting each other.
func (h *Home) canAutoExpand(repo string) bool {
	if expanded, set := h.repoExpanded[repo]; set && !expanded {
		return false
	}
	if _, snoozed := h.groupSnooze[repo]; snoozed {
		return false
	}
	if origin := OriginExpandKey(h.originOf(repo)); origin != "" {
		if _, snoozed := h.groupSnooze[origin]; snoozed {
			return false
		}
	}
	return true
}

// deleteAtCursor runs the delete whose scope follows the cursor: an origin
// header forgets the whole group, any other header acts on the container
// (§ confirmDeleteHeader), and a session row deletes just that session. Shared by
// the `d` key and the context menu's delete entry so the two can't drift.
func (h *Home) deleteAtCursor() tea.Cmd {
	if h.cursor >= 0 && h.cursor < len(h.flatItems) && h.flatItems[h.cursor].IsRepoHeader {
		item := h.flatItems[h.cursor]
		if item.IsGroupHeader {
			return h.confirmDeleteGroup(item)
		}
		if item.IsOriginHeader {
			return h.confirmDeleteOrigin(item)
		}
		return h.confirmDeleteHeader(item)
	}
	if s := h.selectedSession(); s != nil {
		h.logAction("delete session", s.Title, true)
	}
	return h.confirmDeleteSelected()
}

func (h *Home) confirmDeleteSelected() tea.Cmd {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) || h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	s := h.flatItems[h.cursor].Session
	if s == nil {
		return nil
	}

	id := s.ID
	repoPath := session.GetRepoRoot(s.ProjectPath)

	details := []string{
		"Press u to undo within 5s",
	}
	// Discoverability nudge: when this is the last session in a destroyable
	// worktree, the worktree dir is kept — point the user at the header.
	if s.WorkspaceName != "" && h.countSessionsForRepo(repoPath) == 1 &&
		workspace.ResolveProvider(repoPath).CanDestroy() {
		details = append(details, "Worktree kept — press d on its header to remove it")
	}

	h.confirmDialog.ShowDanger("Delete Session?", s.Title, details, func() tea.Msg {
		return sessionDeleteMsg{id: id}
	})
	return nil
}

// worktreeHoldersScannedMsg carries the result of the async process scan that
// backs the delete dialog's "will terminate …" warning (part C).
type worktreeHoldersScannedMsg struct {
	gen     int
	holders []proc.Holder
	// dirtyPrefix carries an uncommitted-changes warning the scan found live
	// that the dialog's cached reading missed (dirtyScanPrefix). The git cache
	// can be minutes old for a repo whose sessions are idle or suspended
	// (git_cadence.go), and the removal is `git worktree remove --force` — so
	// the live answer must be able to add the warning the cache left out.
	dirtyPrefix string
}

// countDirty runs a live `git status` in each dir and counts the dirty ones
// and the ones git could not answer for. Never on the Update goroutine: it
// runs inside the delete dialog's scan tea.Cmd.
func countDirty(dirs []string) (dirty, failed int) {
	for _, d := range dirs {
		isDirty, err := git.UncommittedChanges(d)
		switch {
		case err != nil:
			failed++
		case isDirty:
			dirty++
		}
	}
	return dirty, failed
}

// dirtyScanPrefix is the warning the live dirty check adds to the scan line:
// changes it found beyond what the cached reading already warned about, and
// any worktree it could not inspect. The removal is --force, so a check that
// failed must never read as clean.
func dirtyScanPrefix(dirty, failed, cachedDirty, scanned int) string {
	var b strings.Builder
	if dirty > cachedDirty {
		if scanned == 1 {
			b.WriteString("Uncommitted changes will be discarded · ")
		} else {
			// The cached count may already be on screen as its own bullet, so
			// this one names itself as the newer, live reading instead of
			// contradicting it.
			fmt.Fprintf(&b, "Live check: %d worktree(s) have uncommitted changes · ", dirty)
		}
	}
	if failed > 0 {
		if scanned == 1 {
			b.WriteString("Couldn't check for uncommitted changes · ")
		} else {
			fmt.Fprintf(&b, "Couldn't check %d worktree(s) for uncommitted changes · ", failed)
		}
	}
	return b.String()
}

// confirmDeleteHeader handles `d` pressed on a repo/worktree header. Scope is the
// container: a worktree header removes the worktree dir + its sessions; a real-repo
// header "forgets" the repo from fleet (deletes its sessions + unpins, folder kept).
func (h *Home) confirmDeleteHeader(item SidebarItem) tea.Cmd {
	repoPath := item.RepoPath
	scope := item.GroupID
	count := len(h.sessionsInScope(repoPath, scope))
	outside := h.countUsesOutsideScope(repoPath, scope)
	// A worktree whose removal previously failed leaves an orphaned dir that git
	// may no longer classify as a worktree; treat it as one so the retry routes
	// to destroy (not instant-unpin) and actually removes the leftover.
	isWorktree := h.repoIsWorktree(repoPath) || h.failedWorktreeRemovals[repoPath]

	// Empty plain repo: instant unpin, no dialog (unchanged behavior). Top
	// level only: inside a group the header can be holding just a "Creating…"
	// row, and the pin belongs to the repo, not to the group.
	if count == 0 && !isWorktree && outside == 0 {
		if scope != "" {
			h.setInfo("Nothing to delete here yet")
			return nil
		}
		return h.unpinRepoHeader(repoPath)
	}

	base := filepath.Base(repoPath)
	// Read the cached dirty flag once: the warning shown and the baseline the
	// live scan compares against must be the same reading, or a background
	// refresh landing in between would let the scan suppress a warning that
	// was never on screen.
	cachedDirty := false
	if info := h.gitInfo()[repoPath]; info != nil && info.IsDirty {
		cachedDirty = true
	}
	var title string
	var details []string
	switch {
	case outside > 0:
		// Sessions in another tree (a session group, or the top level) still
		// live in this checkout, so the directory stays whatever it is.
		title = "Delete sessions?"
		details = []string{
			fmt.Sprintf("Deletes %d session(s) here", count),
			keptOutsideNote(outside, scope),
			"Press u to undo within 5s",
		}
		h.logAction("delete scoped sessions", base, true)
		h.confirmDialog.ShowDanger(title, base, details, func() tea.Msg {
			return repoDeleteMsg{repoPath: repoPath, scope: scope}
		})
		return nil
	case isWorktree && count > 0:
		title = "Remove Worktree?"
		details = append([]string{fmt.Sprintf("Deletes %d session(s) + the worktree directory", count)}, h.worktreeDeleteWarnings(repoPath, cachedDirty)...)
		details = append(details, "Press u to undo within 5s")
	case isWorktree: // empty worktree
		title = "Remove Worktree?"
		details = append([]string{"Removes the worktree directory"}, h.worktreeDeleteWarnings(repoPath, cachedDirty)...)
	case scope != "": // real repo inside a group: it stays pinned
		title = "Delete sessions in this group?"
		details = []string{
			fmt.Sprintf("Deletes %d session(s) here — repo and folder kept", count),
			"Press u to undo within 5s",
		}
	default: // real repo with sessions
		title = "Remove repo from fleet?"
		details = []string{
			fmt.Sprintf("Deletes %d session(s) — folder untouched", count),
			"Press u to undo within 5s",
		}
	}

	h.logAction("delete "+map[bool]string{true: "worktree", false: "repo"}[isWorktree], base, true)
	h.confirmDialog.ShowDanger(title, base, details, func() tea.Msg {
		return repoDeleteMsg{repoPath: repoPath, destroyWorkspace: isWorktree, scope: scope}
	})

	// Removing a worktree kills the dev processes still holding it. The lsof
	// scan is ~0.5s — too slow for the Update loop — so fill that warning in
	// asynchronously; SetScan ignores the result if the prompt has moved on.
	if isWorktree {
		gen := h.nextHolderScanGen()
		h.confirmDialog.StartScan(gen, "Checking for running processes and uncommitted changes…")
		editor := h.cfg.GetEditor()
		cachedCount := 0
		if cachedDirty {
			cachedCount = 1
		}
		return func() tea.Msg {
			holders, _ := proc.FindHolders(repoPath, []string{editor})
			dirty, failed := countDirty([]string{repoPath})
			return worktreeHoldersScannedMsg{gen: gen, holders: holders,
				dirtyPrefix: dirtyScanPrefix(dirty, failed, cachedCount, 1)}
		}
	}
	return nil
}

// checkoutsForOrigin returns every known checkout (repo root) that maps to the
// given origin key, scanning the same three sources the sidebar renders from
// (sessions, pinned repos, pending workspaces). Deduped. Origin-level delete must
// reach every checkout even when the origin group is collapsed — collapsed
// checkouts aren't present in flatItems.
func (h *Home) checkoutsForOrigin(origin string) []string {
	return h.checkoutsForOriginIn(h.gitInfo(), origin)
}

// checkoutsForOriginIn resolves against a caller-supplied snapshot — see originOfIn.
func (h *Home) checkoutsForOriginIn(m map[string]*git.RepoInfo, origin string) []string {
	if origin == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(repo string) {
		if repo == "" || originOfIn(m, repo) != origin {
			return
		}
		if _, ok := seen[repo]; ok {
			return
		}
		seen[repo] = struct{}{}
		out = append(out, repo)
	}
	for _, s := range h.sessions {
		add(session.GetRepoRoot(s.ProjectPath))
	}
	for repo := range h.pinnedRepos {
		add(repo)
	}
	for _, pw := range h.pendingWorkspaces {
		if pw != nil {
			add(pw.RepoPath)
		}
	}
	return out
}

// confirmDeleteOrigin handles `d` pressed on an origin header. Scope is the whole
// group: every checkout under the origin (the main repo plus any worktrees) and
// all their sessions. Because that wipes a group at once, the confirm is gated
// behind a checkbox. Whether worktree directories are removed from disk follows
// the origin_delete_removes_worktrees setting (default on); the main repo's
// folder is always kept.
func (h *Home) confirmDeleteOrigin(item SidebarItem) tea.Cmd {
	// One git snapshot for the whole decision. The git+PR fan-out swaps this
	// map from its own goroutine, so re-loading per lookup would let the set of
	// checkouts and the per-checkout destroy decisions come from two different
	// generations — the dialog counts N worktrees while a different set gets
	// `git worktree remove`. Most reachable right after boot or just after a
	// worktree is created, when OriginKey/IsWorktreeRepo are still settling.
	gitSnap := h.gitInfo()

	scope := item.GroupID
	checkouts := h.checkoutsInScope(gitSnap, item.OriginKey, scope)
	if len(checkouts) == 0 {
		return nil
	}
	removeWorktrees := h.cfg.GetOriginDeleteRemovesWorktrees()
	inScope := make(map[string]bool, len(checkouts))
	for _, repo := range checkouts {
		inScope[repo] = true
	}

	// Snapshot each checkout's destroy decision now, at show-time, so the periodic
	// gitInfo refresh can't flip a worktree classification between the user
	// ticking the box and execution. destroyDirs (the dirs actually removed) and
	// the dirty count are derived from the same snapshot the user approves.
	var targets []originDeleteTarget
	var destroyDirs []string
	dirtyWorktrees := 0
	hasImmediateDestroy := false
	keptWorktrees := 0
	for _, repo := range checkouts {
		isWorktree := repoIsWorktreeIn(gitSnap, repo) || h.failedWorktreeRemovals[repo]
		destroy := removeWorktrees && isWorktree
		if destroy && h.countUsesOutsideScope(repo, scope) > 0 {
			destroy = false // still used by a session this delete doesn't reach
			keptWorktrees++
		}
		targets = append(targets, originDeleteTarget{repoPath: repo, destroy: destroy, scope: scope})
		if destroy {
			destroyDirs = append(destroyDirs, repo)
			if info := gitSnap[repo]; info != nil && info.IsDirty {
				dirtyWorktrees++
			}
			// An empty worktree is removed immediately (deferDeleteRepo's
			// len(sess)==0 branch) — that removal is not undoable.
			if len(h.sessionsInScope(repo, scope)) == 0 {
				hasImmediateDestroy = true
			}
		}
	}

	// Session totals across the whole group in one pass (mirrors the per-repo
	// warnings worktreeDeleteWarnings surfaces for a single checkout).
	sessionCount, runningCount := 0, 0
	for _, s := range h.sessions {
		if !inScope[session.GetRepoRoot(s.ProjectPath)] || h.effectiveGroup(s) != scope {
			continue
		}
		sessionCount++
		switch s.GetStatus() {
		case session.StatusRunning, session.StatusWaiting, session.StatusStarting:
			runningCount++
		}
	}

	// Inside a session group this reaches only the group's sessions here: the
	// repo stays pinned and keeps its other sessions (deferDeleteRepo unpins a
	// scoped checkout only when removing it from disk). Saying "forget the
	// entire origin" there described a much bigger delete than the one it runs.
	title, checkbox := "Forget entire origin?", "Yes, forget the whole origin group"
	summary := fmt.Sprintf("Forgets %d checkout(s) · %d session(s)", len(checkouts), sessionCount)
	nothingRemoved := "No directories removed — checkouts just un-tracked"
	if scope != "" {
		title, checkbox = "Delete sessions in this group?", "Yes, delete these sessions"
		if len(destroyDirs) > 0 {
			checkbox = "Yes, delete these sessions and worktrees"
		}
		summary = fmt.Sprintf("Deletes %d session(s) here", sessionCount)
		nothingRemoved = "No directories removed — repo kept"
	}

	details := []string{summary}
	if len(destroyDirs) > 0 {
		details = append(details, fmt.Sprintf("Removes %d worktree director(ies) from disk", len(destroyDirs)))
		// Only reassure about a main folder when a non-worktree checkout is
		// actually in scope (not when every checkout is a worktree).
		if len(checkouts) > len(destroyDirs) {
			details = append(details, "Main repo folder kept")
		}
	} else {
		details = append(details, nothingRemoved)
	}
	if keptWorktrees > 0 {
		details = append(details, fmt.Sprintf("Keeps %d worktree(s) used outside this %s", keptWorktrees, scopeNoun(scope)))
	}
	// Surface the same safety warnings the single-checkout path shows, aggregated.
	if dirtyWorktrees > 0 {
		details = append(details, fmt.Sprintf("%d worktree(s) have uncommitted changes", dirtyWorktrees))
	}
	if runningCount > 0 {
		details = append(details, fmt.Sprintf("%d session(s) here are still running", runningCount))
	}
	// List the checkouts so a local:<basename> collision (two unrelated repos
	// sharing a folder name → one origin) is visible before the box is ticked.
	details = append(details, checkoutPathLines(checkouts)...)
	// Undo only restores deferred session deletes; an empty worktree is removed
	// immediately and an all-empty group is just unpinned — neither is undoable.
	// Match confirmDeleteHeader: promise undo only when something undoable is in scope.
	if sessionCount > 0 && !hasImmediateDestroy {
		details = append(details, "Press u to undo within 5s")
	}

	label := item.OriginLabel
	if label == "" {
		label = labelForOrigin(item.OriginKey)
	}
	h.logAction("delete origin", label, true)
	h.confirmDialog.ShowDanger(title, label, details, func() tea.Msg {
		return originDeleteMsg{targets: targets}
	})
	h.confirmDialog.RequireCheckbox(checkbox)

	// Best-effort: list the dev processes that removing the worktrees will
	// force-stop. Aggregate across every worktree under the origin into the one
	// async scan line, deduping by PID so a daemon holding two sibling worktrees
	// isn't double-counted (reuses the worktreeHoldersScannedMsg handler).
	if len(destroyDirs) > 0 {
		gen := h.nextHolderScanGen()
		h.confirmDialog.StartScan(gen, "Checking for running processes and uncommitted changes…")
		editor := h.cfg.GetEditor()
		dirs := destroyDirs
		cachedDirty := dirtyWorktrees
		return func() tea.Msg {
			seen := make(map[int]bool)
			var holders []proc.Holder
			for _, dir := range dirs {
				hs, _ := proc.FindHolders(dir, []string{editor})
				for _, hd := range hs {
					if seen[hd.PID] {
						continue
					}
					seen[hd.PID] = true
					holders = append(holders, hd)
				}
			}
			dirty, failed := countDirty(dirs)
			return worktreeHoldersScannedMsg{gen: gen, holders: holders,
				dirtyPrefix: dirtyScanPrefix(dirty, failed, cachedDirty, len(dirs))}
		}
	}
	return nil
}

// checkoutPathLines renders up to 4 home-shortened checkout paths as bullet
// detail lines, collapsing the remainder into a "+N more" line. Lets the user
// eyeball which checkouts a group-forget actually covers.
func checkoutPathLines(checkouts []string) []string {
	const max = 4
	var lines []string
	for i, repo := range checkouts {
		if i == max {
			lines = append(lines, fmt.Sprintf("…and %d more", len(checkouts)-max))
			break
		}
		lines = append(lines, shortenPath(repo))
	}
	return lines
}

// deferDeleteOrigin forgets a whole origin group by replaying the show-time
// snapshot through deferDeleteRepo per checkout — so each checkout follows its
// own rule (sessions → undoable deferred delete, worktree → optional
// `git worktree remove`, empty main repo → unpin) and `u`-undo keeps working per
// session (LIFO), against exactly the destroy decisions the user approved.
func (h *Home) deferDeleteOrigin(msg originDeleteMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	for _, t := range msg.targets {
		_, cmd := h.deferDeleteRepo(repoDeleteMsg{repoPath: t.repoPath, destroyWorkspace: t.destroy, scope: t.scope})
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return h, tea.Batch(cmds...)
}

func (h *Home) nextHolderScanGen() int {
	h.holderScanGen++
	return h.holderScanGen
}

// worktreeDeleteWarnings returns the instant (cache-backed) pre-flight warnings
// for removing a worktree: uncommitted changes and still-running sessions. The
// process-kill warning is filled in asynchronously (see confirmDeleteHeader).
// cachedDirty is passed in rather than read here so the caller's live scan
// compares against exactly the reading this warning showed.
func (h *Home) worktreeDeleteWarnings(repoPath string, cachedDirty bool) []string {
	var w []string
	if cachedDirty {
		w = append(w, "Uncommitted changes will be discarded")
	}
	active := 0
	for _, s := range h.sessions {
		if session.GetRepoRoot(s.ProjectPath) != repoPath {
			continue
		}
		switch s.GetStatus() {
		case session.StatusRunning, session.StatusWaiting, session.StatusStarting:
			active++
		}
	}
	if active > 0 {
		w = append(w, fmt.Sprintf("%d session(s) here are still running", active))
	}
	if n := h.countShellsForRepo(repoPath); n > 0 {
		w = append(w, fmt.Sprintf("%d terminal(s) here will be closed", n))
	}
	return w
}

// countShellsForRepo returns how many shells are scoped to repoPath.
func (h *Home) countShellsForRepo(repoPath string) int {
	n := 0
	for _, sh := range h.shells {
		if sh.RepoPath == repoPath {
			n++
		}
	}
	return n
}

// killShellsForRepo forgets every shell scoped to repoPath and returns a tea.Cmd
// that kills their tmux sessions + deletes their rows. The in-memory removal and
// live-stream re-point happen synchronously on the Update goroutine (single
// writer of h.shells/stream), but the actual `tmux kill-session` subprocess per
// shell + DB delete run in the returned command OFF the Update goroutine (per the
// no-blocking-I/O rule). Because a shell's dev server holds the worktree dir open
// (like a session's detached daemon, and proc.FindHolders spares shells), the
// caller must run this command BEFORE `git worktree remove` — see deferDeleteRepo,
// which tea.Sequence()s it ahead of the destroy. Returns nil when nothing is
// scoped here. No undo (shells carry no state).
func (h *Home) killShellsForRepo(repoPath string) tea.Cmd {
	var doomed []*shell.Shell
	h.workerMu.Lock()
	kept := make([]*shell.Shell, 0, len(h.shells))
	for _, sh := range h.shells {
		if sh.RepoPath == repoPath {
			doomed = append(doomed, sh)
		} else {
			kept = append(kept, sh)
		}
	}
	h.shells = kept
	h.workerMu.Unlock()
	// If the active drawer shell was among the doomed, re-point (or tear down) the
	// live stream now instead of leaving it on a killed session until the next tick.
	h.syncShellStream()
	if len(doomed) == 0 {
		return nil
	}
	storage := h.storage
	return func() tea.Msg {
		for _, sh := range doomed {
			if err := storage.DeleteShell(sh.ID); err != nil {
				debuglog.Logger.Error("storage: DeleteShell", "id", sh.ID, "err", err)
			}
			_ = sh.Kill()
		}
		return nil
	}
}

// repoIsWorktree reports whether a repo group is a git worktree, reading from
// the lock-free git/PR snapshot. Cold cache → false. bootstrapGitInfo pre-warms
// every visible repo within 6s of launch and the steady-state worker covers
// every session-repo each cycle, so the realistic cold-cache window is empty.
// If a brand-new worktree header is somehow hit before the worker resolves it,
// `d` falls through to "forget repo" (instant unpin, no disk touch) instead of
// "Remove Worktree?" — the worktree directory stays put and the user can
// `git worktree remove` it manually. Never shells out, so Update() stays
// blocking-I/O-free per project rules.
func (h *Home) repoIsWorktree(repoPath string) bool {
	return repoIsWorktreeIn(h.gitInfo(), repoPath)
}

// repoIsWorktreeIn resolves against a caller-supplied snapshot — see originOfIn.
func repoIsWorktreeIn(m map[string]*git.RepoInfo, repoPath string) bool {
	if info := m[repoPath]; info != nil {
		return info.IsWorktreeRepo
	}
	return false
}

// unpinRepoHeader unpins a repo from the sidebar and fixes the cursor.
func (h *Home) unpinRepoHeader(repoPath string) tea.Cmd {
	if !h.pinnedRepos[repoPath] {
		return nil
	}
	delete(h.pinnedRepos, repoPath)
	if err := h.storage.UnpinRepo(repoPath); err != nil {
		debuglog.Logger.Error("failed to unpin repo", "repo", repoPath, "err", err)
	}
	h.forgetCollapse(repoPath)
	h.forgetSnooze(repoPath)
	h.logAction("unpin repo", filepath.Base(repoPath), true)
	h.rebuildFlatItems()
	if h.cursor >= len(h.flatItems) {
		h.cursor = len(h.flatItems) - 1
	}
	if h.cursor < 0 {
		h.cursor = 0
	}
	return nil
}

// deferDeleteRepo deletes every session in a repo/worktree group, routing through
// the per-session deferred-delete machinery so `u`-undo still works (LIFO). The last
// session carries the container-level side effects (unpin, optional worktree destroy).
// An empty worktree (no sessions) is removed directly in the background.
func (h *Home) deferDeleteRepo(msg repoDeleteMsg) (tea.Model, tea.Cmd) {
	sess := h.sessionsInScope(msg.repoPath, msg.scope)
	// Re-checked at execution, not trusted from the dialog: a session can join
	// this checkout from another tree (a `fleet wt` child, a move) while the
	// confirm is up, and removing the directory would delete its work.
	outside := h.countUsesOutsideScope(msg.repoPath, msg.scope)
	if outside > 0 {
		msg.destroyWorkspace = false
	}
	// The pin belongs to the repo, not to a session group: a group-scoped
	// delete unpins only a checkout it is removing from disk. At the top level
	// the long-standing rule holds — forgetting a repo unpins it — as long as
	// no grouped session still lives there.
	unpin := outside == 0 && (msg.scope == "" || msg.destroyWorkspace)
	// The checkout's rows leave the group whether or not it is unpinned, so
	// the fold and snooze state the group kept for it goes with them.
	h.forgetScopedState(msg.scope, msg.repoPath)

	// Remove the worktree's shells up front so their tmux sessions (and the dev
	// servers they host) don't pin the dir against `git worktree remove`. Only
	// when the directory is actually being destroyed — a plain "forget repo"
	// leaves the folder (and its shells) alone. The in-memory removal is
	// synchronous; killShellsForRepo returns a command for the (off-Update) kills.
	var killShellsCmd tea.Cmd
	if msg.destroyWorkspace {
		killShellsCmd = h.killShellsForRepo(msg.repoPath)
	}

	var cmds []tea.Cmd
	if len(sess) == 0 {
		if !unpin {
			return h, nil
		}
		// Empty worktree: unpin + background `git worktree remove` (not undoable;
		// the confirm dialog is the safety gate, nothing live to lose).
		h.unpinRepoHeader(msg.repoPath)
		if msg.destroyWorkspace {
			repoPath := msg.repoPath
			name := filepath.Base(repoPath)
			editor := h.cfg.GetEditor()
			storage := h.storage
			destroyCmd := func() tea.Msg {
				// Memory said nothing here uses it; SQLite may know of a session
				// another fleet process made that this TUI hasn't adopted yet.
				if checkoutUsedByStoredSession(storage, repoPath) {
					return deleteCleanupDoneMsg{repoPath: repoPath, workspaceName: name}
				}
				remaining, err := destroyWorktree(repoPath, name, editor, 2*time.Second)
				return deleteCleanupDoneMsg{
					workspaceErr:     err,
					repoPath:         repoPath,
					workspaceName:    name,
					remainingHolders: remaining,
					destroyAttempted: true,
				}
			}
			// Kill the shells FIRST (frees the dir), THEN remove the worktree.
			// tea.Sequence drops a nil killShellsCmd, so this is just destroyCmd
			// when there were no shells.
			cmds = append(cmds, tea.Sequence(killShellsCmd, destroyCmd))
		}
		return h, tea.Batch(cmds...)
	}

	// Non-empty path: the per-session finalize→destroyWorktree is 5s-deferred, so
	// the async kills complete well before it — just fire them alongside.
	if killShellsCmd != nil {
		cmds = append(cmds, killShellsCmd)
	}

	for i, s := range sess {
		dm := sessionDeleteMsg{id: s.ID}
		if i == len(sess)-1 && (unpin || msg.destroyWorkspace) {
			dm.unpinRepo = unpin
			dm.repoPath = msg.repoPath
			if msg.destroyWorkspace {
				dm.destroyWorkspace = true
				// Destroy matches the worktree by path, but finalizeDelete guards on a
				// non-empty name; fall back to the dir basename when unset.
				dm.workspaceName = s.WorkspaceName
				if dm.workspaceName == "" {
					dm.workspaceName = filepath.Base(msg.repoPath)
				}
			}
		}
		_, cmd := h.deferDelete(dm)
		cmds = append(cmds, cmd)
	}
	return h, tea.Batch(cmds...)
}

// confirmRestartSelected gates restart behind a y/n confirm (default), or
// restarts immediately when confirm_before_restart is disabled.
func (h *Home) confirmRestartSelected() tea.Cmd {
	s := h.selectedSession()
	if s == nil {
		return nil
	}
	if !h.cfg.IsConfirmBeforeRestartEnabled() {
		return h.restartSession(s)
	}
	id := s.ID
	h.confirmDialog.ShowWarning("Restart Session?", s.Title,
		[]string{"Kills the running process and starts it fresh"},
		func() tea.Msg { return sessionRestartConfirmedMsg{id: id} })
	return nil
}

// restartSession respawns (or full-restarts) the given session. Action-log and
// analytics fire here so they reflect an actual restart — not a cancelled
// confirm — regardless of entry point (key, palette, confirmed dialog).
func (h *Home) restartSession(s *session.Session) tea.Cmd {
	h.logAction("restart session", s.Title, true)
	analytics.Track(analytics.EventSessionRestarted, nil)
	h.markSessionAccessed(s)
	// Restarting is picking the session back up, like attach and resume.
	h.endIndefiniteSnooze(s)
	// A restart is the moment a stuck session gets unstuck, so it is also the
	// moment to get it off an account that cannot run it.
	healed := h.healAccountBeforeRelaunch(s)
	id := s.ID
	title := s.Title
	debuglog.Logger.Info("restarting session", "id", id, "title", title)
	return func() tea.Msg {
		var err error
		// A heal always takes the full-restart path. respawn-pane layers its -e
		// over the environment tmux created the session with, so a move *to* the
		// ambient login — which sets no variable at all — would silently inherit
		// the old account's token and bill exactly the account we just left.
		// Rebuilding the tmux session is the only way the env is precisely what
		// sessionEnv says, and a heal is rare enough to pay for it.
		if !healed && s.IsAlive() && !s.GetTmuxSession().IsPaneDead() {
			// Tmux session alive, just respawn the pane.
			err = s.RespawnClaude()
			if err != nil {
				debuglog.Logger.Error("RespawnClaude failed", "id", id, "err", err)
			}
		} else {
			// Tmux session dead or pane dead — full restart.
			err = s.Restart()
			if err != nil {
				debuglog.Logger.Error("Restart failed", "id", id, "err", err)
			}
		}
		return sessionRestartMsg{id: id, err: err}
	}
}

// resumeSelected wakes a suspended session: it recreates the tmux session and
// resumes the conversation (Restart() → `--resume <ClaudeSessionID>`), then
// attaches once the pane is live (via attachAfterResumeID in the sessionRestartMsg
// handler). Optimistically shows StatusStarting so the ⏸ row clears immediately.
func (h *Home) resumeSelected(s *session.Session) tea.Cmd {
	h.logAction("resume session", s.Title, true)
	// Resuming a parked session is picking it back up: drop its "until I wake
	// it" snooze, or the next sweep would suspend it again once it settles.
	h.endIndefiniteSnooze(s)
	analytics.Track(analytics.EventSessionRestarted, nil)
	h.markSessionAccessed(s)
	// Waking is a relaunch like any other, and a session suspended for hours is
	// the likeliest of all to find its account spent or its token expired. No
	// healed/respawn branch here: this path is always a full Restart.
	h.healAccountBeforeRelaunch(s)
	h.attachAfterResumeID = s.ID
	h.recordStatus(s.ID, s.GetStatus(), session.StatusStarting)
	s.SetStatus(session.StatusStarting)
	h.rebuildFlatItems()
	id := s.ID
	title := s.Title
	debuglog.Logger.Info("resuming suspended session", "id", id, "title", title)
	return func() tea.Msg {
		// Suspended tmux is gone, so this is always a full Restart (which resumes
		// because ClaudeSessionID is set), never an in-place respawn.
		err := s.Restart()
		if err != nil {
			debuglog.Logger.Error("resume (Restart) failed", "id", id, "err", err)
		}
		return sessionRestartMsg{id: id, err: err}
	}
}

// Memory-pressure idle-suspend tunables.
const (
	// suspendSweepInterval throttles the sweep to its own slow cadence inside the
	// ~2s heavy worker pass — probing pressure and shedding every 2s would suspend
	// in bursts; ~20s lets pressure settle between batches.
	suspendSweepInterval = 20 * time.Second
	// suspendSweepBatch caps how many sessions one auto-sweep hibernates, so a
	// fleet sheds gradually and re-checks pressure before shedding more.
	suspendSweepBatch = 5
)

// maybeSuspendIdleSessions hibernates the most-idle sessions under memory pressure,
// per the configured aggressiveness mode, so a full fleet can't OOM-kill the shared
// tmux server. Runs on the worker goroutine (it shells out to sysctl). Only
// StatusIdle sessions are ever suspended.
func (h *Home) maybeSuspendIdleSessions(sessions []*session.Session) {
	mode := h.cfg.GetSessionSuspendMode()
	if mode == config.SuspendOff {
		return
	}
	if !h.lastSuspendSweepAt.IsZero() && time.Since(h.lastSuspendSweepAt) < suspendSweepInterval {
		return
	}
	h.lastSuspendSweepAt = time.Now()

	// Never hibernate the session the user is currently attached to — its
	// LastAccessedAt doesn't refresh mid-attach, so it would look idle and get
	// killed out from under them, ejecting them into a dead pane.
	attached := h.attachedID()

	// Gather idle candidates first (cheap, no I/O) so we can skip the sysctl probe
	// entirely when there's nothing we could shed.
	type cand struct {
		s    *session.Session
		idle time.Duration
	}
	var cands []cand
	for _, s := range sessions {
		if s.GetStatus() != session.StatusIdle || s.ID == attached {
			continue
		}
		// No captured resume id → Restart() would launch a fresh claude with no
		// --resume and silently discard the conversation. "Nothing is lost" only
		// holds when we can actually resume it, so never auto-park these.
		if s.GetClaudeSessionID() == "" {
			continue
		}
		cands = append(cands, cand{s, s.IdleFor()})
	}
	if len(cands) == 0 {
		return
	}

	level, swapFreeMB := perfwatch.MemoryPressure()
	// Whether low free swap escalates the level is a per-platform judgment:
	// trusted outright on macOS (demand-grown swap, Jetsam lags thrash), but on
	// Linux only when PSI already reports warning — fixed partitions sit
	// partially used on healthy boxes.
	if perfwatch.SwapEscalatesPressure(level, swapFreeMB) {
		level = perfwatch.PressureCritical
	}
	minIdle, act := suspendIdleThreshold(mode, level)
	if !act {
		// Debug-only (FLEET_DEBUG): answers "why isn't auto-suspend firing?" —
		// idle sessions exist but the current pressure/mode doesn't warrant action.
		// Info would spam every ~20s; this stays quiet unless you're debugging.
		debuglog.Logger.Debug("memory sweep: below threshold, no action",
			"mode", mode, "pressure", level, "swapFreeMB", swapFreeMB, "idleCandidates", len(cands))
		return
	}

	sort.Slice(cands, func(i, j int) bool { return cands[i].idle > cands[j].idle }) // most-idle first

	n := 0
	for _, c := range cands {
		if n >= suspendSweepBatch || c.idle < minIdle {
			break // sorted desc: once one is too fresh, so is everything after it
		}
		// Re-validate right before the irreversible kill: the user may have
		// attached to or reactivated this session (Update thread) since we gathered
		// candidates, so a stale snapshot must not kill live work or eject an attach.
		attachedNow := h.attachedID()
		if c.s.GetStatus() != session.StatusIdle || c.s.ID == attachedNow {
			continue
		}
		if err := c.s.Suspend(); err != nil { // Suspend() logs the per-session event
			debuglog.Logger.Error("suspend idle session failed", "id", c.s.ID, "title", c.s.Title, "err", err)
			continue
		}
		if err := h.storage.UpdateStatus(c.s.ID, string(session.StatusSuspended)); err != nil {
			debuglog.Logger.Error("storage: UpdateStatus after suspend", "id", c.s.ID, "err", err)
		}
		h.recordStatus(c.s.ID, session.StatusIdle, session.StatusSuspended)
		h.logAction("suspend session", c.s.Title, true)
		n++
	}
	if n > 0 {
		// One Info summary per acting sweep — the "why" (mode + live pressure) trail,
		// on top of the per-session `session suspend` lines from Suspend().
		debuglog.Logger.Info("memory sweep: suspended idle sessions",
			"count", n, "mode", mode, "pressure", level, "swapFreeMB", swapFreeMB, "minIdle", minIdle.String())
		// Runs on the status worker, so this send must not be able to park:
		// program.Send is a rendezvous on Tea's unbuffered channel and tea.Exec
		// suspends the loop that drains it, which would freeze every session's
		// status for the rest of the attach — the exact wedge this file's
		// git fan-out was moved off this goroutine to avoid.
		//
		// Skipping costs only the toast. Status was already written under
		// workerMu by Suspend(), so the ~2s tick re-derives the sidebar anyway;
		// nothing here carries state the UI cannot recover on its own.
		if !h.isAttaching.Load() {
			h.send(sessionsSuspendedMsg{n: n, kind: suspendIdleSweep})
		}
	} else {
		// act==true but nothing was idle enough (e.g. balanced's 4h housekeeping
		// with no session that old). Debug-only, so no ~20s Info churn.
		debuglog.Logger.Debug("memory sweep: eligible but none idle enough",
			"mode", mode, "pressure", level, "minIdle", minIdle.String(),
			"idleCandidates", len(cands), "maxIdle", cands[0].idle.Round(time.Second).String())
	}
}

// hookRepairInterval throttles the hook-command existence check. Slow on purpose:
// the condition it catches (the injected command's binary deleted out from under
// a running fleet) changes at most once in a session's life, and the check reads
// settings.json and stats a path.
const hookRepairInterval = 60 * time.Second

// maybeRepairClaudeHooks re-points Claude's hooks when the command they name no
// longer exists on disk.
//
// Hooks are injected once, at launch, against the running binary's own path —
// which in a dev checkout is a worktree's build/fleet. Delete that worktree and
// every hook in ~/.claude/settings.json silently fails: no status file is ever
// written, every session falls back to pane capture, and nothing anywhere says
// so. Measured on a real fleet: 19 hours and 37 live sessions with not one hook
// firing. Launch-time injection cannot cover it, because the path is clobbered
// by a *sibling* fleet instance and then deleted while this one keeps running.
//
// RepairClaudeHooks writes only when the path is actually missing, never when it
// merely differs from ours — otherwise two instances launched from different
// worktrees would rewrite each other's settings.json every minute.
//
// Both the active config dir and the literal ~/.claude are repaired, and the
// second one is not redundant. GetClaudeConfigDir honours $CLAUDE_CONFIG_DIR,
// which sessionEnv sets to a per-account dir — and fleet is very often launched
// from inside a fleet session, so the "active" dir is routinely an account dir.
// claudeaccount.Provision mirrors settings.json out of the real ~/.claude on
// every session launch, so repairing only the account dir would be copied back
// over within minutes: the blackout would survive its own fix, in exactly the
// setup that produces it. Repairing ~/.claude alone is not enough either — a user
// may have set CLAUDE_CONFIG_DIR themselves, and that dir is the one their
// sessions read. Each call is a read that writes nothing when healthy, so doing
// both costs a stat.
func (h *Home) maybeRepairClaudeHooks() {
	if !h.lastHookRepairAt.IsZero() && time.Since(h.lastHookRepairAt) < hookRepairInterval {
		return
	}
	h.lastHookRepairAt = time.Now()

	dirs := []string{hooks.GetClaudeConfigDir()}
	if home, err := os.UserHomeDir(); err == nil {
		if real := filepath.Join(home, ".claude"); real != dirs[0] {
			dirs = append(dirs, real)
		}
	}

	for _, dir := range dirs {
		repaired, err := hooks.RepairClaudeHooks(dir)
		if err != nil {
			debuglog.Logger.Error("hook repair failed", "dir", dir, "err", err)
			continue
		}
		if repaired {
			h.hooksRepaired.Store(true)
			debuglog.Logger.Info("claude hooks re-pointed at the running binary",
				"dir", dir, "command", hooks.GetHookCommand())
		}
	}
	if _, err := hooks.RepairCopilotHooks(hooks.GetCopilotConfigDir()); err != nil {
		debuglog.Logger.Error("copilot hook repair failed", "err", err)
	}
	// Not only a moved binary: Antigravity's own /hooks manager erases fleet's
	// entry whenever the user edits a hook in a session started before fleet
	// installed it (see RepairAntigravityHooks).
	if _, err := hooks.RepairAntigravityHooks(hooks.GetAntigravityConfigDir()); err != nil {
		debuglog.Logger.Error("antigravity hook repair failed", "err", err)
	}
}

// adoptSweepInterval throttles the externally-created-session sweep to its own
// cadence inside the ~2s heavy worker pass. Re-reading the sessions table every
// heavy cycle would buy nothing: the payoff is a CLI-created session showing up
// without a restart, and a few seconds is a fine latency for that.
const adoptSweepInterval = 5 * time.Second

// maybeSyncExternalSessions folds in session changes another fleet process made
// while this TUI is running: rows written by `fleet worktree` / `fleet add` are
// adopted, rows deleted by `fleet remove` are dropped. Sessions are otherwise
// read from SQLite exactly once, at startup (loadSessions), so without this the
// sidebar shows its startup snapshot until restart. The same sweep hides pinned
// checkouts whose directory has been deleted.
//
// Runs on the worker goroutine (it reads SQLite and stats directories); the
// actual mutation happens on the Update goroutine via adoptSessionsMsg and
// externalRemovalsMsg.
func (h *Home) maybeSyncExternalSessions(known []*session.Session) {
	if !h.lastAdoptSweepAt.IsZero() && time.Since(h.lastAdoptSweepAt) < adoptSweepInterval {
		return
	}
	h.lastAdoptSweepAt = time.Now()

	// Stamped before the read — see groupSyncMsg.gen.
	groupGen := h.groupGen.Load()
	rows, err := h.storage.LoadSessions()
	if err != nil {
		debuglog.Logger.Error("adopt sweep: failed to load sessions", "err", err)
		return
	}
	h.adoptExternalSessions(rows, known)
	h.sendExternalRemovals(rows, known)
	h.sendExternalRelaunches(rows, known)
	// After the adopt send, so a CLI-created child and the group it joined
	// land in the same pass.
	h.sendGroupSync(groupGen, rows)
}

// sendExternalRelaunches reports sessions another process relaunched or
// suspended. The tmux liveness checks run here, on the worker.
func (h *Home) sendExternalRelaunches(rows []*session.SessionRow, known []*session.Session) {
	changes := relaunchedElsewhere(rows, known, func(name string) bool {
		return tmux.ReconnectSession(name, "", "").Exists()
	})
	// Same rendezvous hazard as the adopt send; the next sweep recomputes it.
	if len(changes) == 0 || h.isAttaching.Load() {
		return
	}
	h.send(externalRelaunchMsg{changes: changes})
}

// sendExternalRemovals reports what another process took away, every sweep: the
// handler reconciles memory against disk and SQLite and skips the rebuild when
// nothing changed. Sending only when the missing set changed missed memory
// drifting on its own — a hidden pin unpinned and then undone before the next
// sweep is back in memory while the set looks the same.
func (h *Home) sendExternalRemovals(rows []*session.SessionRow, known []*session.Session) {
	msg := h.buildExternalRemovals(rows, known)
	// Same rendezvous hazard as the adopt send; the next sweep recomputes it.
	if h.isAttaching.Load() {
		return
	}
	h.send(msg)
}

// buildExternalRemovals computes a sync sweep's removals. pinned stays nil when
// the pin table can't be read, so the handler leaves pins alone rather than
// read every hidden pin as unpinned.
func (h *Home) buildExternalRemovals(rows []*session.SessionRow, known []*session.Session) externalRemovalsMsg {
	msg := externalRemovalsMsg{sessionIDs: goneSessions(rows, known, (*session.Session).IsAlive)}
	pins, err := h.storage.LoadPinnedRepos()
	if err != nil {
		debuglog.Logger.Error("sync sweep: failed to load pinned repos", "err", err)
		return msg
	}
	msg.pinned = make(map[string]bool, len(pins))
	for _, p := range pins {
		msg.pinned[p] = true
	}
	msg.missingPins = missingDirs(pins)
	return msg
}

// adoptExternalSessions sends the stored rows this TUI doesn't know yet.
func (h *Home) adoptExternalSessions(rows []*session.SessionRow, known []*session.Session) {
	adopted := unknownSessions(rows, known, os.Getenv("FLEET_DEMO_PREFIX"))
	if len(adopted) == 0 {
		return
	}
	debuglog.Logger.Info("adopting externally-created sessions", "count", len(adopted))
	// Resolve repo roots here, on the worker: these paths were created by
	// another process, so session.GetRepoRoot's cache always misses and it
	// shells out to git. Doing it in the Update handler would violate the
	// no-blocking-I/O-in-Update() rule once per adopted session.
	roots := make(map[string]string, len(adopted))
	for _, s := range adopted {
		roots[s.ID] = session.GetRepoRoot(s.ProjectPath)
	}
	// Same rendezvous hazard as the suspend sweep's send: program.Send blocks on
	// Tea's unbuffered channel, and tea.Exec suspends the loop that drains it.
	// Skipping costs nothing — the next sweep re-finds these rows.
	if !h.isAttaching.Load() {
		h.send(adoptSessionsMsg{sessions: adopted, repoRoots: roots})
	}
}

// unknownSessions returns the stored rows that aren't in known, hydrated into
// sessions. demoPrefix mirrors the FLEET_DEMO_PREFIX filter loadSessions
// applies, so a demo-mode TUI doesn't adopt back the sessions it was launched
// to hide; "" disables it.
//
// This is a cheap pre-filter only: the caller's snapshot is taken at worker
// cycle start, so it can miss a session the Update loop created since. The
// adoptSessionsMsg handler re-checks sessionByID, which is where dedupe is
// authoritative.
func unknownSessions(rows []*session.SessionRow, known []*session.Session, demoPrefix string) []*session.Session {
	seen := make(map[string]bool, len(known))
	for _, s := range known {
		seen[s.ID] = true
	}
	var out []*session.Session
	for _, row := range rows {
		if seen[row.ID] {
			continue
		}
		if demoPrefix != "" && !strings.HasPrefix(row.ProjectPath, demoPrefix) {
			continue
		}
		out = append(out, session.FromRow(row))
	}
	return out
}

// goneSessions returns the IDs of known sessions with no stored row and no live
// tmux — removed by another process, e.g. `fleet remove`. Both halves are
// needed: a session this TUI just created joins the in-memory list with its tmux
// already running but before its SaveSession lands, so a sweep can briefly see
// it without a row. A removed session's tmux is already gone, so requiring both
// costs nothing. alive is only asked about sessions whose row is missing.
func goneSessions(rows []*session.SessionRow, known []*session.Session, alive func(*session.Session) bool) []string {
	stored := make(map[string]bool, len(rows))
	for _, row := range rows {
		stored[row.ID] = true
	}
	var out []string
	for _, s := range known {
		if !stored[s.ID] && !alive(s) {
			out = append(out, s.ID)
		}
	}
	return out
}

// externalRelaunch is one session whose stored row moved on without this TUI:
// a new tmux session, or a suspend.
type externalRelaunch struct {
	id string
	// fromTmux is the tmux session memory named when the worker diffed. The
	// change is stale once memory names another: this TUI relaunched it since.
	fromTmux        string
	tmuxSession     string
	claudeSessionID string
	suspended       bool
}

// relaunchedElsewhere returns the known sessions another process relaunched
// into a new tmux session or suspended.
//
// Direction is the whole difficulty: this TUI's own relaunch changes memory
// first and the row later, so the two disagree for a moment then too. The test
// that separates them is liveness — another process's relaunch leaves memory
// pointing at a tmux session that is gone, while the row points at one that is
// up. This TUI's own relaunch is the reverse: memory points at the live one. A
// suspend is the same shape: memory's tmux is gone and the row says suspended,
// whereas this TUI's own suspend marks memory first. A session suspended here
// and woken elsewhere (`fleet resume`, a `fleet send` wake) is a relaunch like
// any other — this TUI's own suspend never renames the tmux session, so it
// can't be mistaken for one.
func relaunchedElsewhere(rows []*session.SessionRow, known []*session.Session, alive func(tmuxName string) bool) []externalRelaunch {
	byID := make(map[string]*session.SessionRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	var out []externalRelaunch
	for _, s := range known {
		row := byID[s.ID]
		// Mid-relaunch here, memory already names a tmux session that isn't up
		// yet — exactly what another process's work looks like.
		if row == nil || s.Relaunching() {
			continue
		}
		suspendedHere := s.GetStatus() == session.StatusSuspended
		switch {
		case session.Status(row.Status) == session.StatusSuspended:
			if suspendedHere {
				continue // already agrees
			}
			if !alive(s.TmuxSessionName) {
				out = append(out, externalRelaunch{id: s.ID, fromTmux: s.TmuxSessionName, suspended: true})
			}
		case row.TmuxSession != "" && row.TmuxSession != s.TmuxSessionName:
			if alive(row.TmuxSession) && !alive(s.TmuxSessionName) {
				out = append(out, externalRelaunch{
					id: s.ID, fromTmux: s.TmuxSessionName, tmuxSession: row.TmuxSession, claudeSessionID: row.ClaudeSessionID,
				})
			}
		}
	}
	return out
}

// adoptExternalLaunch checks one session's row for a suspend or relaunch made
// by another process, and adopts it. Worker goroutine only: it reads SQLite and
// asks tmux. Returns whether anything was adopted.
func (h *Home) adoptExternalLaunch(s *session.Session) bool {
	row, ok, err := h.storage.LoadSessionLaunch(s.ID)
	if err != nil || !ok {
		return false
	}
	changes := relaunchedElsewhere([]*session.SessionRow{row}, []*session.Session{s}, func(name string) bool {
		return tmux.ReconnectSession(name, "", "").Exists()
	})
	if len(changes) == 0 {
		return false
	}
	applyExternalRelaunch(s, changes[0])
	return true
}

// applyExternalRelaunch adopts one change found by relaunchedElsewhere.
func applyExternalRelaunch(s *session.Session, c externalRelaunch) {
	if c.suspended {
		debuglog.Logger.Info("session suspended by another process", "id", s.ID)
		s.AdoptExternalSuspend()
		return
	}
	debuglog.Logger.Info("session relaunched by another process", "id", s.ID,
		"old", s.TmuxSessionName, "new", c.tmuxSession)
	s.AdoptExternalRelaunch(c.tmuxSession, c.claudeSessionID)
}

// handleExternalRelaunches points sessions at the tmux sessions another process
// relaunched them into, and marks the ones it suspended.
func (h *Home) handleExternalRelaunches(msg externalRelaunchMsg) (tea.Model, tea.Cmd) {
	changed := false
	for _, c := range msg.changes {
		s := h.sessionByID[c.id]
		// Re-checked against memory: the worker diffed a cycle-start snapshot,
		// and this TUI may have relaunched or suspended the session since. A
		// relaunch finished here in between leaves memory on a new tmux session;
		// adopting the stale change would orphan it, and with both tmux sessions
		// up no later sweep would notice.
		if s == nil || s.Relaunching() || s.TmuxSessionName != c.fromTmux {
			continue
		}
		if c.suspended && s.GetStatus() == session.StatusSuspended {
			continue
		}
		if !c.suspended && s.TmuxSessionName == c.tmuxSession {
			continue
		}
		applyExternalRelaunch(s, c)
		if !c.suspended {
			// `fleet resume` / a `fleet send` wake picked the session back up.
			// Ending its own "until I wake it" snooze and marking it accessed
			// (which exempts it from a parked group's sweep) keep it from
			// being suspended again the moment it settles. The CLI's
			// persistRelaunch already wrote both to the row, so adopt the row
			// rather than clearing memory: a snooze set here after the CLI's
			// write (and before this message) is in the row too, and survives.
			h.adoptSessionRow(s)
			s.MarkAccessed()
		}
		changed = true
	}
	if !changed {
		return h, nil
	}
	h.rebuildFlatItems()
	return h, h.fetchPreviewForSelected()
}

// missingDirs returns the paths that no longer exist on disk. Only a definite
// not-exist counts: a permission error is not evidence the checkout was deleted.
func missingDirs(paths []string) map[string]bool {
	var out map[string]bool
	for _, p := range paths {
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[p] = true
		}
	}
	return out
}

// suspendIdleThreshold returns the minimum idle duration a StatusIdle session must
// exceed to be auto-suspended in the given mode at the given memory-pressure level,
// and whether any suspension should happen at all right now.
func suspendIdleThreshold(mode string, level int) (minIdle time.Duration, act bool) {
	warn := level >= perfwatch.PressureWarning
	critical := level >= perfwatch.PressureCritical
	// Every mode gates on memory pressure — nothing is suspended on a healthy
	// machine. The mode picks how long-idle a session must be once pressure hits.
	switch mode {
	case config.SuspendLight:
		if critical {
			return 24 * time.Hour, true
		}
	case config.SuspendBalanced:
		if warn {
			return 4 * time.Hour, true
		}
	case config.SuspendAggressive:
		if warn {
			return 1 * time.Hour, true
		}
	}
	return 0, false
}

// suspendIdleNow (manual palette command) hibernates every currently-idle session
// immediately, ignoring the pressure/idle gates — the user explicitly asked to free
// memory. Runs the tmux teardown off the Update loop.
func (h *Home) suspendIdleNow() tea.Cmd {
	var targets []*session.Session
	for _, s := range h.sessions {
		// Only idle, and only if resumable — parking a session with no captured
		// ClaudeSessionID would lose its conversation on the next Restart.
		if s.GetStatus() == session.StatusIdle && s.CanSuspend() {
			targets = append(targets, s)
		}
	}
	if len(targets) == 0 {
		h.setInfo("No idle sessions to suspend")
		return nil
	}
	return h.suspendSessions(targets, suspendManual)
}

// suspendKind says which path suspended sessions, for the toast.
type suspendKind int

const (
	suspendManual    suspendKind = iota // a palette command
	suspendIdleSweep                    // the memory-pressure sweep
	suspendSnoozed                      // an "until I wake it" snooze (see parkSnoozedNow)
)

// suspendSessions hibernates targets: the shared core of the manual suspend
// commands and the snooze park. Each target is re-checked and marked Suspended
// in one step (MarkSuspendedIfAtRest), on the Update thread and BEFORE the
// background teardown, so the status worker sees Suspended and short-circuits
// instead of racing tmux death into a spurious StatusError (and the dot changes
// immediately). One that is no longer at rest is skipped. The kills run in the
// returned command, each skipped if the session was picked back up since its
// mark (SuspendMarked); a failed kill restores the status the mark replaced.
func (h *Home) suspendSessions(targets []*session.Session, kind suspendKind) tea.Cmd {
	type marked struct {
		s     *session.Session
		prior session.Status
	}
	var batch []marked
	for _, s := range targets {
		prior, ok := s.MarkSuspendedIfAtRest()
		if !ok {
			continue
		}
		h.recordStatus(s.ID, prior, session.StatusSuspended)
		if err := h.storage.UpdateStatus(s.ID, string(session.StatusSuspended)); err != nil {
			debuglog.Logger.Error("storage: UpdateStatus (pre-suspend)", "id", s.ID, "err", err)
		}
		batch = append(batch, marked{s, prior})
	}
	if len(batch) == 0 {
		return nil
	}
	h.rebuildFlatItems()
	return func() tea.Msg {
		n := 0
		for _, m := range batch {
			did, err := m.s.SuspendMarked(m.prior)
			if err != nil {
				debuglog.Logger.Error("suspend failed", "id", m.s.ID, "title", m.s.Title, "kind", kind, "err", err)
				h.recordStatus(m.s.ID, session.StatusSuspended, m.prior)
				if err := h.storage.UpdateStatus(m.s.ID, string(m.prior)); err != nil {
					debuglog.Logger.Error("storage: UpdateStatus (suspend rollback)", "id", m.s.ID, "err", err)
				}
				continue
			}
			if !did {
				continue // picked back up meanwhile; the resume owns its status now
			}
			h.logAction("suspend session", m.s.Title, true)
			n++
		}
		return sessionsSuspendedMsg{n: n, kind: kind}
	}
}

// suspendSelected (manual palette command) hibernates the selected session if it's
// at rest (idle or finished). Refuses running/starting sessions so an in-progress
// turn is never silently killed.
func (h *Home) suspendSelected() tea.Cmd {
	s := h.selectedSession()
	if s == nil {
		return nil
	}
	switch s.GetStatus() {
	case session.StatusIdle, session.StatusFinished:
		// at rest — ok to park
	case session.StatusSuspended:
		h.setInfo("Session already suspended — enter to resume")
		return nil
	default:
		h.setInfo("Only idle or finished sessions can be suspended")
		return nil
	}
	if s.GetClaudeSessionID() == "" {
		// No resume id yet → resuming would discard the conversation. Refuse rather
		// than silently lose it.
		h.setInfo("Can't suspend yet — no resumable session id captured")
		return nil
	}
	if s.Relaunching() {
		h.setInfo("Can't suspend while the session is relaunching")
		return nil
	}
	return h.suspendSessions([]*session.Session{s}, suspendManual)
}

func (h *Home) forkSelected() tea.Cmd {
	s := h.selectedSession()
	if s == nil {
		h.setInfo("cannot fork: no session selected")
		return nil
	}
	if !s.Agent.SupportsFork() {
		h.setInfo("cannot fork: " + s.Agent.DisplayName() + " has no fork")
		return nil
	}
	if s.GetClaudeSessionID() == "" {
		h.setError("fork_no_conversation_id", fmt.Errorf("cannot fork: session has no Claude conversation ID yet"))
		return nil
	}
	h.logAction("fork session", s.Title, true)
	title := s.Title + " (fork)"
	sourceID := s.ID
	sourceTitle := s.Title
	path := s.ProjectPath
	workspaceName := s.WorkspaceName
	parentAgent := s.Agent
	parentAccount := s.Account
	parentGroup := h.effectiveGroup(s)
	return func() tea.Msg {
		// Off the Update loop: ResolveLaunchID may read transcripts.
		claudeSessionID, stale := s.ResolveLaunchID()
		return forkSessionMsg{
			parentClaudeSessionID: claudeSessionID,
			staleClaudeSessionID:  stale,
			sourceSessionID:       sourceID,
			sourceTitle:           sourceTitle,
			sourcePath:            path,
			path:                  path,
			title:                 title,
			workspaceName:         workspaceName,
			agent:                 parentAgent,
			account:               parentAccount,
			accountSet:            true,
			group:                 parentGroup,
		}
	}
}

// forkContext holds the parent-session fields captured when Shift+F opens the
// worktree picker, so the deferred result handlers can build a forkSessionMsg
// targeting the chosen destination.
type forkContext struct {
	parentSession     *session.Session
	parentSessionID   string // fleet id of the session being forked (for diagnostics)
	parentProjectPath string
	parentTitle       string
}

// clearPendingFork resets fork-target picker state. Safe to call when nothing
// is pending.
func (h *Home) clearPendingFork() {
	h.pendingForkCtx = nil
}

// isEscKey reports whether msg is a KeyMsg representing the ESC key.
func isEscKey(msg tea.Msg) bool {
	km, ok := msg.(tea.KeyPressMsg)
	return ok && km.Code == tea.KeyEsc
}

// dispatchForkToWorktree builds the forkSessionMsg for a resolved destination
// (existing or newly-created worktree). Title includes the destination
// workspace name so the sidebar tells the user where the fork landed.
func (h *Home) dispatchForkToWorktree(ctx *forkContext, destPath, destWorkspaceName string) tea.Cmd {
	title := ctx.parentTitle + " (fork)"
	if destWorkspaceName != "" {
		title = ctx.parentTitle + " (" + destWorkspaceName + ")"
	}
	parent := ctx.parentSession
	sourceID := ctx.parentSessionID
	sourceTitle := ctx.parentTitle
	sourcePath := ctx.parentProjectPath
	// Both inherited from the parent, captured on the Update goroutine. The
	// fork resumes the parent's conversation, so it must run the same agent and
	// authenticate as the same account — re-picking either would resume against
	// something that doesn't hold that conversation.
	parentAgent := parent.Agent
	parentAccount := parent.Account
	parentGroup := h.effectiveGroup(parent)
	return func() tea.Msg {
		// Off the Update loop: ResolveLaunchID may read transcripts.
		parentClaudeSessionID, stale := parent.ResolveLaunchID()
		return forkSessionMsg{
			parentClaudeSessionID: parentClaudeSessionID,
			staleClaudeSessionID:  stale,
			sourceSessionID:       sourceID,
			sourceTitle:           sourceTitle,
			sourcePath:            sourcePath,
			path:                  destPath,
			title:                 title,
			workspaceName:         destWorkspaceName,
			agent:                 parentAgent,
			account:               parentAccount,
			accountSet:            true,
			group:                 parentGroup,
		}
	}
}

// forkToWorktreeSelected stashes parent context and opens the worktree picker
// in fork-target mode.
func (h *Home) forkToWorktreeSelected() tea.Cmd {
	s := h.selectedSession()
	if s == nil {
		h.setInfo("cannot fork to worktree: no session selected")
		return nil
	}
	// Fork-to-worktree stages the parent's Claude transcript into the new cwd so
	// `claude --resume --fork-session` finds it — a Claude-only mechanism. Codex
	// and OpenCode resume from their own stores and have no such staging, so
	// reject any non-Claude agent here rather than dropping the agent and
	// launching a broken Claude fork. Plain 'f' (in-place fork) handles Codex
	// and OpenCode; Copilot can't fork at all.
	if !s.Agent.SupportsFork() {
		h.setInfo("cannot fork: " + s.Agent.DisplayName() + " has no fork")
		return nil
	}
	if s.Agent != agent.Claude {
		h.setError("fork_worktree_claude_only", fmt.Errorf("fork to worktree is Claude-only; use 'f' to fork this session in place"))
		return nil
	}
	if s.GetClaudeSessionID() == "" {
		h.setError("fork_no_conversation_id", fmt.Errorf("cannot fork to worktree: session has no Claude conversation ID yet"))
		return nil
	}
	repoPath := session.GetRepoRoot(s.ProjectPath)
	if repoPath == "" {
		h.setError("fork_worktree_not_a_repo", fmt.Errorf("cannot fork to worktree: session is not inside a git repo"))
		return nil
	}
	h.logAction("fork to worktree", s.Title, true)
	h.beginCreate()
	h.pendingForkCtx = &forkContext{
		parentSession:     s,
		parentSessionID:   s.ID,
		parentProjectPath: s.ProjectPath,
		parentTitle:       s.Title,
	}
	h.worktreeDialog.ShowLoading()
	return tea.Batch(h.fetchWorkspaceListForRepo(repoPath), spinnerTickCmd)
}

// expandKeyFor returns the repoExpanded key for the header at cursor — the
// group key for a session group, the origin key (prefixed) for origin headers,
// the repo path for checkouts, each scoped to the group the row renders in.
// A session row answers with its checkout's key. Empty otherwise.
func (h *Home) expandKeyFor(item SidebarItem) string {
	switch {
	case item.IsGroupHeader:
		return GroupExpandKey(item.GroupID)
	case item.IsOriginHeader:
		return item.originFoldKey()
	case item.IsCheckoutHeader, item.Session != nil:
		return item.checkoutFoldKey()
	}
	return ""
}

// setExpanded updates the in-memory expand state for a sidebar group key and
// persists it so the choice survives restarts. A storage row exists only while
// the group is collapsed (absence = expanded). Every mutation that reflects a
// user intent (toggle, expand/collapse all, revealing a freshly-created
// session) routes through here so the persisted set never drifts from the map.
// Purely transient reveals (jump navigation) deliberately write the map
// directly so they don't overwrite a deliberate collapse on disk.
func (h *Home) setExpanded(key string, expanded bool) {
	if key == "" {
		return
	}
	h.repoExpanded[key] = expanded
	if err := h.storage.SetGroupCollapsed(key, !expanded); err != nil {
		debuglog.Logger.Error("failed to persist collapse state", "key", key, "expanded", expanded, "err", err)
	}
}

// clearCollapse drops a key's collapse state entirely — both the in-memory
// entry (back to the expanded default) and any persisted row.
func (h *Home) clearCollapse(key string) {
	delete(h.repoExpanded, key)
	if err := h.storage.SetGroupCollapsed(key, false); err != nil {
		debuglog.Logger.Error("failed to clear collapse state", "key", key, "err", err)
	}
}

// forgetCollapse drops collapse state for a checkout being forgotten, so a
// later re-add starts expanded rather than resurrecting a stale collapse. If
// the checkout was the last one under its origin, the origin's row is dropped
// too — otherwise it would orphan with no checkout left to render beneath it.
func (h *Home) forgetCollapse(repoPath string) {
	h.clearCollapse(repoPath)
	origin := h.originOf(repoPath)
	if origin == "" || h.originHasCheckoutExcept(origin, repoPath) {
		return
	}
	h.clearCollapse(OriginExpandKey(origin))
}

// forgetSnooze drops group-snooze state for a checkout being forgotten, exactly
// mirroring forgetCollapse (same key space, same last-checkout rule for the
// origin). The two tables share a keyspace by design, so they have to share a
// lifecycle: without this, snoozing a worktree and then removing it leaves the
// row behind, and a worktree later created at the same path is born muted —
// dimmed, skipped by Space, absent from the pills — with a countdown nobody set.
func (h *Home) forgetSnooze(repoPath string) {
	h.forgetGroupSnooze(repoPath)
	origin := h.originOf(repoPath)
	if origin == "" || h.originHasCheckoutExcept(origin, repoPath) {
		return
	}
	h.forgetGroupSnooze(OriginExpandKey(origin))
}

// clearGroupSnooze drops a group key's snooze from memory and storage. No-op
// when the key isn't snoozed, so it's safe on every delete path.
func (h *Home) clearGroupSnooze(key string) error {
	if key == "" {
		return nil
	}
	// Row first: an "until I wake it" snooze has no deadline to clear it
	// later, so dropping it from memory on a failed write would show it woken
	// until the next launch brought it back (and parked it again).
	if err := h.storage.SetGroupSnooze(key, time.Time{}); err != nil {
		debuglog.Logger.Error("failed to clear group snooze", "key", key, "err", err)
		return err
	}
	h.dropGroupSnooze(key)
	return nil
}

// forgetGroupSnooze drops a group's snooze for a group or checkout being
// forgotten: from memory whatever the row write does (it logs its own
// failure), since nothing is left to render it.
func (h *Home) forgetGroupSnooze(key string) {
	if h.clearGroupSnooze(key) != nil {
		h.dropGroupSnooze(key)
	}
}

// dropGroupSnooze forgets a group's snooze in memory only, for when the row is
// already gone (another fleet process woke it).
func (h *Home) dropGroupSnooze(key string) {
	delete(h.groupSnooze, key)
	delete(h.groupSnoozedAt, key)
}

// attachedID is the session the user is attached to, "" when none. Written by
// the attach path under workerMu, so read under it too.
func (h *Home) attachedID() string {
	h.workerMu.Lock()
	defer h.workerMu.Unlock()
	return h.attachedSessionID
}

// originHasCheckoutExcept reports whether any currently-known checkout other
// than `except` maps to `origin`, scanning the same sources the sidebar renders
// from (sessions, pinned repos, pending workspaces). Sessions sharing `except`'s
// repo root are excluded, so it answers correctly even mid-deferred-delete when
// the forgotten checkout's sessions are still in the list.
func (h *Home) originHasCheckoutExcept(origin, except string) bool {
	match := func(repo string) bool {
		return repo != "" && repo != except && h.originOf(repo) == origin
	}
	for _, s := range h.sessions {
		if match(session.GetRepoRoot(s.ProjectPath)) {
			return true
		}
	}
	for repo := range h.pinnedRepos {
		if match(repo) {
			return true
		}
	}
	for _, pw := range h.pendingWorkspaces {
		if pw != nil && match(pw.RepoPath) {
			return true
		}
	}
	return false
}

func (h *Home) toggleRepoGroup() {
	h.trace(traceToggleGroup)
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return
	}
	item := h.flatItems[h.cursor]
	if !item.IsGroupHeader && !item.IsOriginHeader && !item.IsCheckoutHeader {
		return
	}
	key := h.expandKeyFor(item)
	if key == "" {
		return
	}
	h.setExpanded(key, !IsExpanded(h.repoExpanded, key))
	h.rebuildFlatItems()
	// Keep cursor on the same header.
	for i, it := range h.flatItems {
		if sameRow(it, item) {
			h.cursor = i
			break
		}
	}
	h.syncViewport()
}

func (h *Home) expandRepoAtCursor() {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return
	}
	key := h.expandKeyFor(h.flatItems[h.cursor])
	if key == "" || IsExpanded(h.repoExpanded, key) {
		return
	}
	h.setExpanded(key, true)
	h.rebuildFlatItems()
	h.syncViewport()
}

func (h *Home) collapseRepoAtCursor() {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return
	}
	item := h.flatItems[h.cursor]
	key := h.expandKeyFor(item)
	if key == "" || !IsExpanded(h.repoExpanded, key) {
		return
	}
	h.setExpanded(key, false)
	h.rebuildFlatItems()
	// Move cursor to the matching header row: the header itself, or — from a
	// session row — its checkout header in the same tree.
	header := item
	if item.Session != nil {
		header = SidebarItem{IsCheckoutHeader: true, GroupID: item.GroupID, RepoPath: item.RepoPath}
	}
	for i, fi := range h.flatItems {
		if sameRow(fi, header) {
			h.cursor = i
			break
		}
	}
	h.syncViewport()
}

// jumpToHeader moves the cursor to the nearest group header (origin or checkout)
// in `direction`, clamping to the edge of the list when there is none.
//
// Unlike the other jumps below, this needs no reveal/rebuild: a collapsed group
// still emits its header row, so every target is already in flatItems.
func (h *Home) jumpToHeader(direction int) {
	h.cursor = NextHeaderItem(h.flatItems, h.cursor, direction)
	h.syncViewport()
}

// headerJumpProps labels which of the two header motions fired. Both emit
// EventHeaderJump, so without the level they are one indistinguishable number
// and there is no way to ask whether anyone presses ctrl+shift+↑/↓. Both are
// labelled rather than only the new one, so the split reads as origin vs.
// checkout instead of origin vs. unlabelled.
func headerJumpProps(level string) map[string]interface{} {
	return map[string]interface{}{"level": level}
}

// jumpToOrigin is jumpToHeader over origin headers only — the same motion one
// level up, so a repo with a dozen worktrees costs one press instead of a dozen.
func (h *Home) jumpToOrigin(direction int) {
	h.cursor = NextOriginItem(h.flatItems, h.cursor, direction)
	h.syncViewport()
}

// jumpToNextAttentionSession moves the cursor to the next session needing
// attention — waiting first, then finished — cycling in on-screen (tree) order
// and wrapping.
//
// Collapse semantics: a COLLAPSED ORIGIN is muted — its sessions are never jump
// targets. A collapsed CHECKOUT (branch) under an expanded origin is NOT muted:
// jump reaches its sessions and expands just that checkout to reveal the target.
// Filtered-out sessions are skipped. Silent no-op when nothing qualifies.
func (h *Home) jumpToNextAttentionSession() {
	// Candidate order: the tree with every checkout force-expanded but origins
	// keeping their real collapse state. So a target in a folded checkout is
	// reachable, while one inside a folded origin stays excluded.
	cand := h.buildJumpTree()
	n := len(cand)
	if n == 0 {
		return
	}

	// Anchor at the current row's position in the candidate order — including
	// header rows, so jumping from an origin/checkout header continues from
	// that header instead of restarting at the top. A collapsed origin header
	// has no children in cand, so the scan simply moves on to the next group.
	start := -1
	prevID := "" // the session the cursor starts on, for recordStatsJump
	if h.cursor >= 0 && h.cursor < len(h.flatItems) {
		cur := h.flatItems[h.cursor]
		if cur.Session != nil {
			prevID = cur.Session.ID
		}
		for i, it := range cand {
			if sameRow(it, cur) {
				start = i
				break
			}
		}
	}

	findNext := func(status session.Status) (SidebarItem, bool) {
		for off := 1; off <= n; off++ {
			it := cand[(start+off+n)%n] // +n keeps the index non-negative when start == -1
			// Snoozed sessions are muted from the rotation — that IS the
			// feature. BuildFlatItems already resolved the group umbrella, so
			// this needs no origin/checkout lookup of its own.
			if it.Snooze.Muted {
				continue
			}
			if !it.IsRepoHeader && it.Session != nil && it.Session.GetStatus() == status {
				return it, true
			}
		}
		return SidebarItem{}, false
	}

	hit, ok := findNext(session.StatusWaiting)
	if !ok {
		hit, ok = findNext(session.StatusFinished)
	}
	if !ok {
		debuglog.Logger.Debug("spacejump: no waiting/finished target outside collapsed origins", "cursor", h.cursor)
		return // Silent no-op.
	}
	target := hit.Session

	// Reveal just the target's checkout (its origin is already expanded — a
	// collapsed origin would have excluded it above), then land on it. The key
	// is the row's own, so a checkout inside a session group opens there.
	h.repoExpanded[hit.checkoutFoldKey()] = true
	h.rebuildFlatItems()
	for i, it := range h.flatItems {
		if !it.IsRepoHeader && it.Session != nil && it.Session.ID == target.ID {
			debuglog.Logger.Debug("spacejump: landed", "targetID", target.ID, "newCursor", i)
			// Counted only on landing somewhere new, and once per held key.
			h.recordStatsJump(stats.ActionSpaceJump, stats.ActionSpaceJump, prevID != target.ID)
			h.cursor = i
			h.syncViewport()
			return
		}
	}
}

// buildJumpTree returns the sidebar tree as jump should see it: origins keep
// their real collapse state (collapsed origins are muted), but checkouts are
// forced expanded so a session in a folded branch is still reachable.
func (h *Home) buildJumpTree() []SidebarItem {
	exp := make(map[string]bool, len(h.repoExpanded))
	for k, v := range h.repoExpanded {
		if !isCheckoutExpandKey(k) {
			exp[k] = v // keep origin and group collapse; drop checkout keys → default expanded
		}
	}
	originOf, isWorktreeOf := h.originResolvers()
	return BuildFlatItems(h.sessions, h.pendingWorkspaces, h.sidebarGroups(), exp, h.filterText, h.pinnedRepos, h.failedWorktreeRemovals, h.groupSnooze, time.Now(), originOf, isWorktreeOf)
}

// jumpToNextAttentionPR moves the cursor to the first session of the next
// checkout whose PR badge is red — CI failed, changes requested, unresolved
// threads, or conflicts — and, when no badge on screen is red, of the next
// green one (approved + CI passed). Cycles in on-screen order and wraps;
// silent no-op when nothing qualifies. A checkout with no sessions lands on
// its header.
//
// Red and green are prVerdict's own answers, the same ones prBadgeStyle paints,
// so the jump can never land on a badge a different colour than the one it
// claims to seek. Candidates are the checkout headers already on screen: a
// collapsed origin hides its headers, which mutes it exactly as Space mutes its
// sessions, while a collapsed checkout still shows its header, so its PR stays
// reachable — and is expanded to reveal the session, as Space does. Snoozed
// checkouts — by their own deadline or their origin's — are skipped, since
// snooze is the attention mute and this is an attention surface.
//
// With PR badges turned off (Settings → Appearance) there is no badge to land
// on, so the jump is a no-op rather than stopping on a bare branch row with
// nothing on screen saying why.
func (h *Home) jumpToNextAttentionPR() {
	if !ShowPRBadges {
		return
	}
	n := len(h.flatItems)
	if n == 0 {
		return
	}
	prev := h.targetForCursor() // for recordStatsJump
	gitInfo := h.gitInfo()
	now := time.Now()
	findNext := func(want prBadgeVerdict) int {
		for off := 1; off <= n; off++ {
			i := (h.cursor + off + n) % n // +n keeps the index non-negative for a stale cursor
			it := h.flatItems[i]
			if !it.IsCheckoutHeader {
				continue
			}
			if snoozeState(nil, it.GroupID, it.OriginKey, it.RepoPath, h.groupSnooze, now).Muted {
				continue
			}
			info := gitInfo[it.RepoPath]
			if info != nil && prVerdict(info.PR) == want {
				return i
			}
		}
		return -1
	}

	target := findNext(prBadgeFail)
	if target == -1 {
		target = findNext(prBadgeReady)
	}
	if target == -1 {
		debuglog.Logger.Debug("prjump: no red/green PR on screen", "cursor", h.cursor)
		return // Silent no-op.
	}
	h.cursor = target
	if hdr := h.flatItems[target]; hdr.SessionCount > 0 {
		h.repoExpanded[hdr.checkoutFoldKey()] = true
		h.rebuildFlatItems()
		for i, it := range h.flatItems {
			if it.Session != nil && it.RepoPath == hdr.RepoPath && it.GroupID == hdr.GroupID {
				h.cursor = i
				break
			}
		}
	}
	// Compared by row identity, not index: the reveal's rebuild shifts rows.
	h.recordStatsJump(stats.ActionPRJump, stats.ActionPRJump, h.targetForCursor() != prev)
	h.syncViewport()
}

func (h *Home) renameSelected() tea.Cmd {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return nil
	}
	if item := h.flatItems[h.cursor]; item.IsGroupHeader {
		// Prefilled with the explicit name only: an unnamed group's label is
		// derived, and committing it unchanged would freeze a label that is
		// meant to follow its lead.
		name := ""
		if g := h.groupByID(item.GroupID); g != nil {
			name = g.Name
		}
		h.renameDialog.ShowGroup(item.GroupID, name)
		return nil
	}
	if h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	s := h.flatItems[h.cursor].Session
	if s == nil {
		return nil
	}
	h.renameDialog.Show(s.ID, s.Title)
	return nil
}

func (h *Home) openEditorSelected() tea.Cmd {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) || h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	s := h.flatItems[h.cursor].Session
	if s == nil {
		return nil
	}
	spec := h.cfg.GetEditor()
	projectPath := s.ProjectPath
	return func() tea.Msg {
		if err := editor.Launch(spec, projectPath); err != nil {
			debuglog.Logger.Error("editor launch failed", "editor", spec, "path", projectPath, "err", err)
			return openEditorMsg{err: err}
		}
		return openEditorMsg{}
	}
}

func (h *Home) quickApproveSelected() tea.Cmd {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) || h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	s := h.flatItems[h.cursor].Session
	if s == nil || !s.IsAlive() {
		return nil
	}
	if s.GetStatus() != session.StatusWaiting {
		h.setInfo("session not waiting for approval")
		return nil
	}
	h.markSessionAccessed(s)
	ts := s.GetTmuxSession()
	debuglog.Logger.Info("quick approve", "id", s.ID, "title", s.Title)
	typeY := s.Agent != agent.Copilot && s.Agent != agent.Antigravity
	isAntigravity := s.Agent == agent.Antigravity
	return func() tea.Msg {
		// Send "y" then Enter: menu-style prompts ignore "y" and Enter confirms;
		// (Y/n) and (y/N) prompts accept "y" as approval, Enter submits.
		// Copilot's menus are numbered with "1. Yes" pre-highlighted, and a typed
		// letter there can land in the "No, and tell Copilot…" text row — so
		// Enter alone. Antigravity's prompts also open on "1. Yes …", but a
		// subagent's approval is a banner that only Ctrl+K answers, so the pane
		// decides the key.
		if typeY {
			_ = ts.SendKeys("y")
		}
		key := "Enter"
		if isAntigravity {
			if pane, err := ts.CapturePane(); err == nil {
				key = session.AntigravityApproveKey(pane)
			}
		}
		err := ts.SendKeys(key)
		return quickApproveMsg{err: err}
	}
}

// --- Focus mode (split preview) ---

func (h *Home) getControlClient() *tmux.ControlClient {
	if h.controlClient == nil || h.controlClient.IsClosed() {
		cc, err := tmux.NewControlClient()
		if err != nil {
			debuglog.Logger.Error("failed to create control client", "err", err)
			return nil
		}
		h.controlClient = cc
	}
	return h.controlClient
}

func (h *Home) enterFocusMode() tea.Cmd {
	s := h.selectedSession()
	if s == nil {
		h.setError("focus_not_running", fmt.Errorf("cannot focus: session not running"))
		return nil
	}
	// Cache-only, like focusTick and handleFocusKey: all three callers are
	// keypress-driven, so resolving an unknown would fork tmux on the Update
	// goroutine. A known-dead session still refuses, so the cached path — which
	// is nearly every press — behaves exactly as before; only an unknown enters
	// optimistically, and the next known-dead reading ejects.
	if alive, known := s.IsAliveCached(); known && !alive {
		h.setError("focus_not_running", fmt.Errorf("cannot focus: session not running"))
		return nil
	}
	h.focusMode = true
	h.sidebarDirty = true // separator color changes
	h.logAction("focus preview", s.Title, true)
	// Typing into a session is picking it back up, as attaching is: end its
	// "until I wake it" snooze and mark it accessed, or once focus ends the
	// park sweep would suspend it (or a parked group's sweep would) as soon
	// as it settles.
	h.endIndefiniteSnooze(s)
	h.markSessionAccessed(s)
	return h.focusTick()
}

func (h *Home) focusTick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
		return focusTickMsg(t)
	})
}

func (h *Home) handleFocusKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := h.selectedSession()
	if s == nil {
		h.focusMode = false
		h.sidebarDirty = true
		return h, nil
	}
	// Per-keystroke, so this is typing latency: same cache-only rule as
	// focusTick, and the same reason not to eject on an unknown.
	if alive, known := s.IsAliveCached(); known && !alive {
		h.focusMode = false
		h.sidebarDirty = true
		return h, nil
	}

	if msg.Code == tea.KeyEsc {
		h.focusMode = false
		h.sidebarDirty = true
		h.logAction("unfocus preview", s.Title, true)
		return h, nil
	}

	cc := h.getControlClient()
	if cc == nil {
		h.setError("tmux_connect_failed", fmt.Errorf("failed to connect to tmux"))
		h.focusMode = false
		h.sidebarDirty = true
		return h, nil
	}

	target := s.GetTmuxSession().Name

	switch msg.Code {
	case tea.KeyEnter:
		cc.SendKeys(target, "Enter")
	case tea.KeyBackspace:
		cc.SendKeys(target, "BSpace")
	case tea.KeyTab:
		cc.SendKeys(target, "Tab")
	case tea.KeySpace:
		cc.SendKeys(target, "Space")
	case tea.KeyUp:
		cc.SendKeys(target, "Up")
	case tea.KeyDown:
		cc.SendKeys(target, "Down")
	case tea.KeyLeft:
		cc.SendKeys(target, "Left")
	case tea.KeyRight:
		cc.SendKeys(target, "Right")
	case tea.KeyHome:
		cc.SendKeys(target, "Home")
	case tea.KeyEnd:
		cc.SendKeys(target, "End")
	case tea.KeyPgUp:
		cc.SendKeys(target, "PageUp")
	case tea.KeyPgDown:
		cc.SendKeys(target, "PageDown")
	case tea.KeyDelete:
		cc.SendKeys(target, "DC")
	default:
		// Ctrl chords (⌃C/⌃D/⌃A/⌃U/⌃L/⌃W/⌃K/…) map to tmux "C-x" so the
		// session's own line-editing keeps working; printable text passes
		// through literally.
		if c, ok := ctrlChord(msg.String()); ok {
			cc.SendKeys(target, c)
		} else if msg.Text != "" {
			cc.SendLiteralKeys(target, msg.Text)
		}
	}
	return h, nil
}

func (h *Home) fetchPreviewFresh(s *session.Session) tea.Cmd {
	id := s.ID
	ts := s.GetTmuxSession()
	return func() tea.Msg {
		content, _ := ts.CapturePaneFresh()
		return previewMsg{sessionID: id, content: content}
	}
}

func (h *Home) openPRInBrowser() tea.Cmd {
	repo := h.resolveCurrentRepo()
	if repo == "" {
		debuglog.Logger.Debug("openPR: no repo selected")
		h.setInfo("no repo selected")
		return nil
	}

	info := h.gitInfo()[repo]
	if info == nil || info.PR == nil || info.PR.URL == "" {
		debuglog.Logger.Debug("openPR: no PR for branch", "repo", repo)
		h.setInfo("no PR for this branch")
		return nil
	}

	prURL := info.PR.URL
	repoName := filepath.Base(repo)

	return func() tea.Msg {
		// Try Chrome extension first.
		client := &chrome.Client{}
		cmd := &chrome.Command{
			ID:     fmt.Sprintf("pr-%d", time.Now().UnixNano()),
			Action: chrome.ActionOpenOrFocus,
			URL:    prURL,
			Group:  repoName,
		}

		_, err := client.Send(cmd)
		if err != nil {
			// Fallback to opening in the default browser (open / xdg-open).
			debuglog.Logger.Debug("chrome extension unavailable, falling back to browser (open/xdg-open)", "err", err)
			if openErr := openURL(prURL); openErr != nil {
				debuglog.Logger.Error("failed to open PR in browser", "url", prURL, "err", openErr)
				return openPRMsg{err: fmt.Errorf("open PR: %w", openErr)}
			}
		}
		return openPRMsg{}
	}
}

// copyPRLink copies the cursor's PR URL to the system clipboard, resolving the
// PR exactly as openPRInBrowser does.
func (h *Home) copyPRLink() tea.Cmd {
	repo := h.resolveCurrentRepo()
	if repo == "" {
		h.setInfo("no repo selected")
		return nil
	}
	info := h.gitInfo()[repo]
	if info == nil || info.PR == nil || info.PR.URL == "" {
		h.setInfo("no PR for this branch")
		return nil
	}
	prURL, number := info.PR.URL, info.PR.Number
	return func() tea.Msg {
		if err := tmux.CopyToClipboard(prURL); err != nil {
			return copyPRLinkMsg{err: fmt.Errorf("copy PR link: %w", err)}
		}
		return copyPRLinkMsg{number: number}
	}
}

// deferDelete removes a session from the UI and DB but defers tmux/hook/workspace
// cleanup for the undo window. Returns a tick command for expiry.
func (h *Home) deferDelete(msg sessionDeleteMsg) (tea.Model, tea.Cmd) {
	s, ok := h.sessionByID[msg.id]
	if !ok {
		return h, nil
	}

	debuglog.Logger.Info("deferred delete", "id", msg.id, "title", s.Title)

	// Snapshot DB row before deleting.
	row := s.ToRow()
	repoPath := session.GetRepoRoot(s.ProjectPath)
	// Group membership is the one field another process rewrites on a row this
	// TUI holds (a child launch moves its parent into a new group), and memory
	// learns of it only on the next sync sweep. Undo restores this snapshot, so
	// take the stored value: memory's would quietly regroup the session.
	if stored, ok := h.storedGroupID(s.ID); ok && stored != row.GroupID {
		row.GroupID = stored
		s.SetGroupID(stored)
	}

	// A group this session led keeps the label it is showing now, rather than
	// falling back to "group · N sessions" once its lead is gone.
	retired := h.retireLeadIfLeaving(s, h.effectiveGroup(s))

	// Delete from SQLite immediately (crash-safe).
	if err := h.storage.DeleteSession(msg.id); err != nil {
		debuglog.Logger.Error("failed to delete session from storage", "id", msg.id, "err", err)
	}

	// Handle repo unpin if requested.
	if msg.unpinRepo {
		delete(h.pinnedRepos, msg.repoPath)
		if err := h.storage.UnpinRepo(msg.repoPath); err != nil {
			debuglog.Logger.Error("failed to unpin repo", "repo", msg.repoPath, "err", err)
		}
		h.forgetCollapse(msg.repoPath)
		h.forgetSnooze(msg.repoPath)
	}

	// Remove from memory, slot bindings included. Slot bindings do NOT survive
	// undo: restoring the session via `u` leaves it unbound, and the user can
	// re-press Alt+<N> to rebind.
	leftGroup := h.effectiveGroup(s)
	h.forgetSession(msg.id)
	h.forgetScopedStateIfLeft(leftGroup, repoPath)
	h.rebuildFlatItems()
	h.clampCursor()

	// Generate nonce for timer matching.
	nonce := fmt.Sprintf("%s-%d", msg.id, time.Now().UnixNano())

	// Push onto undo stack.
	h.pendingDeletes = append(h.pendingDeletes, PendingDelete{
		Nonce:         nonce,
		Session:       s,
		Row:           row,
		RepoPath:      repoPath,
		DestroyWS:     msg.destroyWorkspace,
		WorkspaceName: msg.workspaceName,
		UnpinRepo:     msg.unpinRepo,
		DeletedAt:     time.Now(),
		RetiredLead:   retired,
	})

	// Show undo flash.
	h.setInfo(h.buildUndoFlashMessage())

	// Start expiry timer.
	return h, tea.Tick(undoDeleteTimeout, func(t time.Time) tea.Msg {
		return pendingDeleteExpireMsg{nonce: nonce}
	})
}

// undoDelete restores the most recent pending delete.
func (h *Home) undoDelete() (tea.Model, tea.Cmd) {
	if len(h.pendingDeletes) == 0 {
		return h, nil
	}

	// Pop most recent.
	pd := h.pendingDeletes[len(h.pendingDeletes)-1]
	h.pendingDeletes = h.pendingDeletes[:len(h.pendingDeletes)-1]

	debuglog.Logger.Info("undo delete", "id", pd.Session.ID, "title", pd.Session.Title)

	// Re-insert into SQLite.
	if err := h.storage.SaveSession(pd.Row); err != nil {
		h.setError("undo_delete_failed", fmt.Errorf("undo failed: %w", err))
		return h, nil
	}

	// Re-pin repo if it was unpinned.
	if pd.UnpinRepo {
		h.pinnedRepos[pd.RepoPath] = true
		if err := h.storage.PinRepo(pd.RepoPath); err != nil {
			debuglog.Logger.Error("failed to re-pin repo on undo", "repo", pd.RepoPath, "err", err)
		}
	}

	// Re-add to session list (tmux is still alive).
	h.workerMu.Lock()
	h.sessions = append(h.sessions, pd.Session)
	h.rebuildSessionMap()
	h.workerMu.Unlock()

	h.restoreLead(pd.RetiredLead)

	// Open every level above the restored row — its session group, origin and
	// checkout — or a collapsed group hides the session undo just announced.
	h.revealSession(pd.Session)
	h.rebuildFlatItems()

	// Move cursor to restored session.
	for i, item := range h.flatItems {
		if !item.IsRepoHeader && item.Session != nil && item.Session.ID == pd.Session.ID {
			h.cursor = i
			h.syncViewport()
			break
		}
	}

	h.logAction("undo delete", pd.Session.Title, true)
	h.setInfo(fmt.Sprintf("Restored %q", pd.Session.Title))
	return h, nil
}

// handlePendingDeleteExpire finalizes a deferred delete after the undo window.
func (h *Home) handlePendingDeleteExpire(msg pendingDeleteExpireMsg) (tea.Model, tea.Cmd) {
	// Find by nonce.
	idx := -1
	for i, pd := range h.pendingDeletes {
		if pd.Nonce == msg.nonce {
			idx = i
			break
		}
	}
	if idx < 0 {
		return h, nil // already undone
	}

	pd := h.pendingDeletes[idx]
	h.pendingDeletes = append(h.pendingDeletes[:idx], h.pendingDeletes[idx+1:]...)
	// Move into finalizingDeletes so an in-flight cleanup is visible to
	// finalizeAllPendingDeletes if the user quits mid-finalize.
	h.finalizingDeletes = append(h.finalizingDeletes, pd)

	// The undo window was what kept an emptied session group alive.
	if pd.Row != nil && pd.Row.GroupID != "" {
		before := len(h.sessionGroups)
		h.collectEmptyGroups()
		if len(h.sessionGroups) != before {
			// On a timer, five seconds after the keypress: keep the cursor on
			// its row, or a key pressed now lands on the row below.
			h.rebuildKeepingCursor()
		}
	}

	// The destroy was decided when the delete was queued; the undo window has
	// passed since. Anything now using the checkout keeps it on disk.
	if pd.DestroyWS && h.checkoutUsedInMemory(pd.RepoPath) {
		pd.DestroyWS = false
	}
	return h, h.finalizeDelete(pd)
}

// checkoutUsedInMemory reports whether a session this TUI holds lives in
// checkout repo, or a worktree creation is running from it. The sessions being
// deleted are already out of h.sessions, so a hit is one the delete didn't
// reach — restored with u, or started in the checkout since. Update goroutine.
func (h *Home) checkoutUsedInMemory(repo string) bool {
	for _, s := range h.sessions {
		if session.GetRepoRoot(s.ProjectPath) == repo {
			return true
		}
	}
	for _, pw := range h.pendingWorkspaces {
		if pw != nil && pw.RepoPath == repo {
			return true
		}
	}
	return false
}

// checkoutUsedByStoredSession reports whether a session row in SQLite still
// lives in checkout repo. The deleted sessions' rows are gone by now
// (deferDelete drops them up front), so a hit is a session the delete didn't
// reach — including one another fleet process created that this TUI hasn't
// adopted yet, which memory can't see. A failed read answers true: the removal
// is --force, so not knowing means keeping the directory. Reads SQLite and may
// ask git for a repo root, so never on the Update goroutine.
func checkoutUsedByStoredSession(storage *session.StateDB, repo string) bool {
	if storage == nil {
		return false
	}
	rows, err := storage.LoadSessions()
	if err != nil {
		debuglog.Logger.Error("keeping worktree: couldn't read sessions before removal", "repo", repo, "err", err)
		return true
	}
	for _, r := range rows {
		if session.GetRepoRoot(r.ProjectPath) == repo {
			debuglog.Logger.Info("keeping worktree: a session still lives in it", "repo", repo, "session", r.ID)
			return true
		}
	}
	return false
}

// finalizeDelete schedules cleanup (tmux kill, hook removal, optional
// workspace destruction) on a background goroutine. All steps shell out or
// hit the filesystem, so they must stay off the Bubble Tea Update loop —
// otherwise an undo-window expiry blocks keystroke processing for the
// duration of `tmux kill-session`. Always returns deleteCleanupDoneMsg so
// the entry can be removed from finalizingDeletes.
func (h *Home) finalizeDelete(pd PendingDelete) tea.Cmd {
	editor := h.cfg.GetEditor() // capture on the Update loop; the goroutine must not touch h
	storage := h.storage
	return func() tea.Msg {
		debuglog.Logger.Info("finalizing delete", "id", pd.Session.ID, "title", pd.Session.Title)

		if pd.Session.IsAlive() {
			if err := pd.Session.Kill(); err != nil {
				debuglog.Logger.Error("failed to kill tmux session", "id", pd.Session.ID, "err", err)
			}
		}

		if err := os.Remove(filepath.Join(hooks.GetHooksDir(), pd.Session.ID+".json")); err != nil && !os.IsNotExist(err) {
			debuglog.Logger.Error("failed to remove hook status file", "id", pd.Session.ID, "err", err)
		}

		var workspaceErr error
		var remaining []string
		attempted := pd.DestroyWS && pd.WorkspaceName != "" && !checkoutUsedByStoredSession(storage, pd.RepoPath)
		if attempted {
			remaining, workspaceErr = destroyWorktree(pd.RepoPath, pd.WorkspaceName, editor, 2*time.Second)
		}
		return deleteCleanupDoneMsg{
			sessionID:        pd.Session.ID,
			workspaceErr:     workspaceErr,
			repoPath:         pd.RepoPath,
			workspaceName:    pd.WorkspaceName,
			remainingHolders: remaining,
			destroyAttempted: attempted,
		}
	}
}

// destroyWorktree terminates the dev-stack processes still holding a worktree
// (they detached from the session's tmux pane, so killing the pane didn't stop
// them) and then removes the worktree. Editors, language servers, and shells
// are spared via the proc denylist plus the configured editor. On failure it
// re-scans and returns the remaining holder names so the caller can surface
// what's still blocking removal. Runs on a background goroutine — must not
// touch Home.
func destroyWorktree(repoPath, workspaceName, editor string, grace time.Duration) (remaining []string, err error) {
	provider := workspace.ResolveProvider(repoPath)
	if provider == nil || !provider.CanDestroy() {
		return nil, nil
	}

	// killHolders terminates the dev daemons (process-compose, air, vite/node)
	// still holding the worktree, sparing editors/shells via the proc denylist.
	killHolders := func() {
		holders, ferr := proc.FindHolders(repoPath, []string{editor})
		if ferr != nil || len(holders) == 0 {
			return
		}
		pids := make([]int, len(holders))
		for i, hd := range holders {
			pids[i] = hd.PID
		}
		debuglog.Logger.Info("killing worktree holders before destroy", "repo", repoPath, "procs", strings.Join(uniqueCommands(holders), ", "))
		_ = proc.Kill(pids, grace)
	}

	// Kill holders before removal so nothing re-creates files mid-delete.
	killHolders()

	if err = provider.Destroy(repoPath, workspaceName); err == nil {
		return nil, nil
	}

	// Destroy failed. If the worktree is now an orphan — git's linkage is gone
	// (a failed `git worktree remove` deletes the admin entry before the rmdir
	// that fails) but the directory persists — git can no longer remove it, so
	// fall back to a direct RemoveAll. Guarded on IsWorktree==false so a healthy
	// worktree (which keeps .git intact) can never be force-removed on a
	// transient git error.
	if _, statErr := os.Stat(repoPath); statErr == nil && !git.IsWorktree(repoPath) {
		killHolders() // re-kill: a holder may have respawned during Destroy
		if rmErr := os.RemoveAll(repoPath); rmErr != nil {
			debuglog.Logger.Error("orphan worktree RemoveAll failed", "repo", repoPath, "err", rmErr)
		}
		if _, statErr := os.Stat(repoPath); statErr != nil {
			return nil, nil // gone now — success
		}
	}

	// Still failed — re-scan to report what's holding it (for part B's message).
	if holders, ferr := proc.FindHolders(repoPath, []string{editor}); ferr == nil {
		remaining = uniqueCommands(holders)
	}
	return remaining, err
}

// uniqueCommands returns the distinct command names from holders, order-stable.
func uniqueCommands(holders []proc.Holder) []string {
	seen := make(map[string]bool, len(holders))
	var out []string
	for _, hd := range holders {
		if hd.Command == "" || seen[hd.Command] {
			continue
		}
		seen[hd.Command] = true
		out = append(out, hd.Command)
	}
	return out
}

// handleWorktreeDestroyResult applies part B. On a failed worktree destroy it
// re-pins the worktree (so its header reappears as an empty checkout to retry
// with d) and flags it for a persistent sidebar marker + error; on success it
// clears any prior failure flag.
func (h *Home) handleWorktreeDestroyResult(msg deleteCleanupDoneMsg) {
	if msg.workspaceErr == nil {
		if h.failedWorktreeRemovals[msg.repoPath] {
			delete(h.failedWorktreeRemovals, msg.repoPath)
			h.rebuildFlatItems()
		}
		return
	}

	// Re-pin so the worktree reappears in the sidebar as a retry target.
	if !h.pinnedRepos[msg.repoPath] {
		h.pinnedRepos[msg.repoPath] = true
		if err := h.storage.PinRepo(msg.repoPath); err != nil {
			debuglog.Logger.Error("failed to re-pin failed worktree", "repo", msg.repoPath, "err", err)
		}
	}
	h.failedWorktreeRemovals[msg.repoPath] = true
	analytics.Track(analytics.EventGitCommandFailure, map[string]interface{}{"command": "worktree_remove"})
	h.rebuildFlatItems()

	name := filepath.Base(msg.repoPath)
	if len(msg.remainingHolders) > 0 {
		h.setError("worktree_remove_blocked", fmt.Errorf("couldn't remove worktree %q — still held by %s; d to retry", name, strings.Join(msg.remainingHolders, ", ")))
	} else {
		h.setError("worktree_remove_failed", fmt.Errorf("couldn't remove worktree %q: %w; d to retry", name, msg.workspaceErr))
	}
}

// finalizeAllPendingDeletes synchronously drains both pendingDeletes (undo
// window still open) and finalizingDeletes (cleanup goroutine in flight) on
// quit. tmux kill and hook-file removal are idempotent and run for both lists.
// Workspace Destroy is NOT idempotent (GitWorktreeProvider.Destroy errors when
// the worktree is already gone, and a concurrent run would race with the
// in-flight goroutine's `git worktree remove`), so it only runs for
// pendingDeletes — finalizingDeletes entries already have a goroutine
// responsible for the destroy.
func (h *Home) finalizeAllPendingDeletes() {
	editor := h.cfg.GetEditor()
	finalize := func(pd PendingDelete, destroyWorkspace bool) {
		debuglog.Logger.Info("finalizing pending delete on quit", "id", pd.Session.ID, "title", pd.Session.Title)
		if pd.Session.IsAlive() {
			if err := pd.Session.Kill(); err != nil {
				debuglog.Logger.Error("failed to kill tmux session on quit", "id", pd.Session.ID, "err", err)
			}
		}
		if err := os.Remove(filepath.Join(hooks.GetHooksDir(), pd.Session.ID+".json")); err != nil && !os.IsNotExist(err) {
			debuglog.Logger.Error("failed to remove hook status file on quit", "id", pd.Session.ID, "err", err)
		}
		if destroyWorkspace && pd.DestroyWS && pd.WorkspaceName != "" &&
			!h.checkoutUsedInMemory(pd.RepoPath) && !checkoutUsedByStoredSession(h.storage, pd.RepoPath) {
			// Route through destroyWorktree so leftover dev daemons are killed
			// before removal — grace 0 (immediate SIGKILL) so quit isn't delayed.
			if _, err := destroyWorktree(pd.RepoPath, pd.WorkspaceName, editor, 0); err != nil {
				debuglog.Logger.Error("failed to destroy workspace on quit", "id", pd.Session.ID, "workspace", pd.WorkspaceName, "err", err)
			}
		}
	}

	for _, pd := range h.pendingDeletes {
		finalize(pd, true)
	}
	for _, pd := range h.finalizingDeletes {
		finalize(pd, false)
	}
	h.pendingDeletes = nil
	h.finalizingDeletes = nil
}

// buildUndoFlashMessage builds the flash message for the undo prompt.
func (h *Home) buildUndoFlashMessage() string {
	n := len(h.pendingDeletes)
	if n == 0 {
		return ""
	}
	last := h.pendingDeletes[n-1]
	title := last.Session.Title
	if n == 1 {
		return fmt.Sprintf("Deleted %q. u to undo", title)
	}
	return fmt.Sprintf("Deleted %q. u to undo (%d pending)", title, n)
}

// countSessionsForRepo counts live sessions for a given repo path.
func (h *Home) countSessionsForRepo(repoPath string) int {
	count := 0
	for _, s := range h.sessions {
		if session.GetRepoRoot(s.ProjectPath) == repoPath {
			count++
		}
	}
	return count
}

// --- Tick / status ---

func (h *Home) tick() tea.Cmd {
	interval := tickInterval
	if h.cfg != nil && h.cfg.TickIntervalSec > 0 {
		interval = time.Duration(h.cfg.TickIntervalSec) * time.Second
	}
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (h *Home) previewTick() tea.Cmd {
	return tea.Tick(previewTickInterval, func(t time.Time) tea.Msg {
		return previewTickMsg(t)
	})
}

// listenForHookChanges blocks until the HookWatcher signals a status change,
// then returns a hookChangedMsg. Runs as a tea.Cmd in its own goroutine.
func (h *Home) listenForHookChanges() tea.Msg {
	if h.hookWatcher == nil {
		return nil
	}
	select {
	case <-h.hookWatcher.Changes():
		return hookChangedMsg{}
	case <-h.ctx.Done():
		return nil
	}
}

func (h *Home) handleTick() (tea.Model, tea.Cmd) {
	// Trigger background worker (non-blocking).
	select {
	case h.statusTrigger <- struct{}{}:
	default: // worker busy, skip
	}

	// Wake anything whose snooze has expired. Self-throttled, and it rebuilds
	// the tree itself when something changed — so it runs before the
	// unconditional rebuild below rather than after, and the woken rows are
	// already un-dimmed on this frame.
	//
	// Then park sessions under an "until I wake it" snooze that have since come
	// to rest, on the same throttle; nil when there's nothing to suspend.
	var parkCmd tea.Cmd
	if h.snoozeSweepDue(time.Now()) {
		h.wakeSnoozed()
		parkCmd = h.parkSnoozedNow(nil)
	}

	h.rebuildFlatItems()
	h.refreshTips(!h.modalOpen())

	// Daily-active heartbeat: no-op until the calendar day rolls over (or the
	// client is disabled), so this is cheap to call every tick. Keeps DAU
	// accurate for instances left running for days without a restart.
	analytics.Heartbeat()

	// Age out the What's New badge against its 7-day window: recompute each tick
	// so a highlighted release that crosses the boundary while fleet keeps
	// running flips hasUnseenWhatsNew back to false. Without this the badge (and
	// its 60ms shimmer loop) would never retire on a long-lived instance — the
	// verdict is otherwise only sampled at load time (Init / explicit opens).
	h.recomputeWhatsNew()
	// Preview is now handled by the faster previewTick, no need to fetch here.
	// Re-arm the badge shimmer if it should be running but isn't (e.g. it
	// stopped while a modal was open, and the modal has since closed).
	return h, tea.Batch(h.tick(), h.ensureWhatsNewShimmer(), h.maybeRecapNewWeek(time.Now()), parkCmd)
}

// bootstrapRepoSet returns the union of repo roots derived from sessions and
// the user's pinned-repo set — i.e. every repo the sidebar will display on
// the first non-splash frame. Output order is non-deterministic; the
// bootstrap fan-out treats it as a set.
func (h *Home) bootstrapRepoSet() []string {
	seen := make(map[string]bool)
	var repos []string
	for _, s := range h.sessions {
		root := session.GetRepoRoot(s.ProjectPath)
		if !seen[root] {
			seen[root] = true
			repos = append(repos, root)
		}
	}
	for repo := range h.pinnedRepos {
		if !seen[repo] {
			seen[repo] = true
			repos = append(repos, repo)
		}
	}
	return repos
}

// allExpandKeys returns every fold key the sidebar could render right now —
// session groups, origins and checkouts — derived from sessions + pinned repos
// + pending workspaces (the same sources BuildFlatItems consumes). Used by
// Expand All / Collapse All so they can force-write every entry to a known
// value — IsExpanded defaults missing keys to true, which means iterating only
// the existing map entries would leave un-toggled groups in the wrong state.
//
// Keys are scoped by the session group each row renders in (scopedKey), so a
// grouped session contributes its group's key and the group-scoped origin and
// checkout keys rather than the top-level ones.
func (h *Home) allExpandKeys() []string {
	seen := make(map[string]bool)
	var keys []string
	add := func(key string) {
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}

	originFor := func(repo string) string {
		info := h.gitInfo()[repo]
		if info != nil && info.OriginKey != "" {
			return info.OriginKey
		}
		return "local:" + filepath.Base(repo)
	}
	addTree := func(group, repo string) {
		if repo == "" {
			return
		}
		if group != "" {
			add(GroupExpandKey(group))
		}
		add(scopedKey(group, repo))
		add(scopedKey(group, OriginExpandKey(originFor(repo))))
	}

	for _, s := range h.sessions {
		addTree(h.effectiveGroup(s), session.GetRepoRoot(s.ProjectPath))
	}
	for repo := range h.pinnedRepos {
		addTree("", repo)
	}
	for _, pw := range h.pendingWorkspaces {
		if pw == nil {
			continue
		}
		group := pw.GroupID
		if h.groupByID(group) == nil {
			group = ""
		}
		addTree(group, pw.RepoPath)
	}
	return keys
}

// bootstrapGitInfo fans out git+PR refresh across `repos` with high
// parallelism (8 workers — these calls are network-bound) and a 6-second
// wall-clock deadline. Goroutines that finish after the deadline still
// write their result to the cache; the next refresh tick will pick them
// up. Returns bootstrapDoneMsg as soon as every goroutine finishes OR
// the deadline elapses.
func (h *Home) bootstrapGitInfo(repos []string) tea.Cmd {
	return func() tea.Msg {
		const maxParallel = 8
		const deadline = 6 * time.Second

		h.bootstrapResolved.Store(0)
		h.refreshAllGitAndPR(repos, maxParallel, deadline, &h.bootstrapResolved)
		return bootstrapDoneMsg{}
	}
}

// bootProgress reports how much of the bootstrap has resolved, in [0,1].
// Reads an atomic counter that bootstrapGitInfo's per-repo goroutines bump
// as they finish — NOT len(gitInfoCache), which can be non-zero from the
// SQLite PR-cache hydration in loadSessionsMsg (the bar would otherwise
// start at 100% on a warm-cache launch).
//
// Returns 0 before bootstrapRepos has been initialized — there's a one-frame
// window between the first paint and loadSessionsMsg arriving where the
// splash renders without yet knowing the repo count. The empty-fleet path
// keeps the splash up (bar at 0, spinner animating) through the Claude-history
// scan and reveals the launchpad when discoveryMsg lands — one transition, no
// splash → scanning → list flicker.
func (h *Home) bootProgress() float64 {
	if h.bootstrapRepos <= 0 {
		return 0
	}
	resolved := int(h.bootstrapResolved.Load())
	if resolved > h.bootstrapRepos {
		resolved = h.bootstrapRepos
	}
	return float64(resolved) / float64(h.bootstrapRepos)
}

// splashTick schedules the next splash frame (~20ms cadence).
//
// Four times the rate of the shutdown overlay's otherwise-identical tick, and
// that asymmetry is the point: the shine sweeping the wordmark is the only
// thing here that moves continuously, and frame rate is the only currency that
// buys it speed without cost. At a fixed rate a faster sweep must jump further
// per frame, which is paid for by widening the glint until it reads as a glow
// rather than a line — so each speed-up came as a rate bump instead, and the
// bar got narrower each time rather than broader. The spinner and the label are
// held to their original cadence by dividing this counter down at the call site
// (see RenderSplash), so only the shine spends the extra frames.
//
// 50fps is affordable here and was measured, not assumed: RenderSplash costs
// ~284us, so the splash burns ~1.4% of one core while it is up — for one to
// three seconds, on a screen with nothing else competing for the loop. The
// drawer slide already animates at 45fps.
func (h *Home) splashTick() tea.Cmd {
	if FreezeAnim {
		return nil
	}
	return tea.Tick(20*time.Millisecond, func(t time.Time) tea.Msg {
		return splashFrameMsg(t)
	})
}

// statusWorker runs in its own goroutine, performing all blocking I/O
// (tmux, git, gh) outside the Bubble Tea Update() loop.
func (h *Home) statusWorker() {
	// Dev-only watchdog: auto-dumps goroutine stacks if this worker ever stops
	// completing cycles. Gated to `make run` (version=="dev") builds — it's a
	// debugging aid, not something to run on user machines.
	if h.version == "dev" {
		go h.workerWatchdog()
	}

	ticker := time.NewTicker(activeStatusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.statusTrigger:
		case <-ticker.C:
		}

		h.statusWorkerCycle()
	}
}

// syncHookStatuses reads the latest hook statuses from the HookWatcher and applies
// them to the given sessions. Caller must ensure thread-safe access to sessions.
// Returns the IDs of sessions whose hook meaningfully changed (new status or timestamp);
// callers can forward these to priorityStatusUpdates for immediate UpdateStatus().
//
// resolveRotation must be true ONLY on the worker goroutine: a foreign/rotated
// session id triggers blocking transcript I/O (rotation detection), which must
// never run on the Bubble Tea Update() loop. UI-path callers pass false; the
// worker adopts a rotation within one fast cycle (~500ms).
func (h *Home) syncHookStatuses(sessions []*session.Session, resolveRotation bool) []string {
	if h.hookWatcher == nil {
		return nil
	}
	var changed []string
	for _, s := range sessions {
		hs := h.hookWatcher.GetStatus(s.ID)
		if hs != nil {
			oldClaudeSessionID := s.ClaudeSessionID
			oldFirstPrompt := s.FirstPrompt
			oldPromptCount := s.PromptCount
			if s.UpdateHookStatus(&session.HookStatus{
				Status:    hs.Status,
				SessionID: hs.SessionID,
				UpdatedAt: hs.UpdatedAt,
				// AgentPID is what lets ownership ask "is the conversation that owns
				// this session still running?" — the only question that releases a
				// neg-cached rotation. Dropping it here (this is the sole production
				// caller of UpdateHookStatus) leaves both sides of that comparison at
				// 0, so conversationSucceeds answers "unknown" forever and the
				// process-based recovery never fires. The ownership tests inject
				// AgentPID straight into UpdateHookStatus, so they stay green while
				// production runs blind — hence TestSyncHookStatusesPropagatesAgentPID.
				AgentPID:    hs.AgentPID,
				UserPrompt:  hs.UserPrompt,
				PromptCount: hs.PromptCount,
				// SessionEnd's reason, which is what lets session_errored separate a
				// /clear or /logout rotation from a session that actually died.
				Reason:          hs.Reason,
				PromptSessionID: hs.PromptSessionID,
			}, resolveRotation) {
				changed = append(changed, s.ID)
			}
			// Persist new Claude session ID if it changed.
			if s.ClaudeSessionID != oldClaudeSessionID && s.ClaudeSessionID != "" {
				if err := h.storage.UpdateClaudeSessionID(s.ID, s.ClaudeSessionID); err != nil {
					debuglog.Logger.Error("storage: UpdateClaudeSessionID", "id", s.ID, "err", err)
				}
				// Every id a session has had is kept, so the transcript written
				// before a /clear still counts.
				h.noteStatsSessions(s)
			}
			// Persist prompt changes. Re-titling on later prompts is driven by
			// Claude's own ai-title (read from the JSONL in the worker cycle),
			// not by re-running the heuristic per prompt.
			if s.PromptCount != oldPromptCount {
				h.markSessionAccessed(s)
				if err := h.storage.UpdatePromptCount(s.ID, s.PromptCount); err != nil {
					debuglog.Logger.Error("storage: UpdatePromptCount", "id", s.ID, "err", err)
				}
			}
			if s.FirstPrompt != "" && s.FirstPrompt != oldFirstPrompt {
				if err := h.storage.UpdateFirstPrompt(s.ID, s.FirstPrompt); err != nil {
					debuglog.Logger.Error("storage: UpdateFirstPrompt", "id", s.ID, "err", err)
				}
			}
		}
	}
	return changed
}

// updateAndPersistStatus runs a full UpdateStatus() on the session and persists
// the result to storage if the status changed. Called from the worker goroutine.
// Returns true if the status changed (so callers can repaint just the sessions
// that flipped).
func (h *Home) updateAndPersistStatus(s *session.Session) bool {
	oldStatus := s.GetStatus()
	// A session whose tmux vanished may have been suspended or relaunched by
	// another process (`fleet suspend`, `fleet restart`) rather than have died.
	// Check its row BEFORE UpdateStatus: that reads a missing tmux session as a
	// crash and acts on it at once — a crash dump, a session_errored event — and
	// the persist below would then erase the other process's record of what it
	// did, within one fast pass and well before the external sweep could see it.
	// Only on the way into error: a session already there has had its dump.
	if oldStatus != session.StatusError && oldStatus != session.StatusSuspended &&
		!s.Relaunching() && !s.IsAlive() && h.adoptExternalLaunch(s) {
		return true
	}
	s.UpdateStatus()
	newStatus := s.GetStatus()
	if oldStatus != newStatus {
		// The same check for a death the liveness probe above didn't see yet: too
		// late to spare the dump, still in time to spare the row.
		if newStatus == session.StatusError && h.adoptExternalLaunch(s) {
			return true
		}
		switch newStatus {
		case session.StatusError:
			// The same move session_errored reports: not a session already in
			// error, and not one still starting, whose launch reports its own
			// failure (internal/session, newFailure).
			if oldStatus != session.StatusError && oldStatus != session.StatusStarting {
				h.trace(traceSessionError)
			}
		case session.StatusWaiting:
			h.traceOnce(traceSessionWaiting)
		}
		if err := h.storage.UpdateStatus(s.ID, string(newStatus)); err != nil {
			debuglog.Logger.Error("storage: UpdateStatus", "id", s.ID, "status", newStatus, "err", err)
		}
		h.recordStatus(s.ID, oldStatus, newStatus)
		return true
	}
	return false
}

// enqueuePriorityUpdates pushes session IDs into the worker's priority queue
// and kicks the worker to drain them immediately. Safe to call from any goroutine.
func (h *Home) enqueuePriorityUpdates(ids []string) {
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		select {
		case h.priorityStatusUpdates <- id:
		default:
			// Queue full — next worker cycle's round-robin will still catch it.
		}
	}
	select {
	case h.statusTrigger <- struct{}{}:
	default:
	}
}

// heavyCycleDue reports whether the worker should run its heavy ~2s pass this
// cycle. A zero lastHeavy (fresh worker) is always due, so the first cycle runs
// full init.
func heavyCycleDue(lastHeavy, now time.Time) bool {
	return now.Sub(lastHeavy) >= tickInterval
}

// fastPassSessions returns the active sessions the ~500ms fast pass should
// pane-recheck — Running/Waiting/Starting — skipping any already handled by the
// priority queue this cycle. These states transition via pane content (no hook
// fires when a permission is approved), so they must not wait for the 2s
// round-robin. Idle/Finished/Error stay on the round-robin; their →running
// transitions ride the hook priority queue.
func fastPassSessions(sessions []*session.Session, processed map[string]bool) []*session.Session {
	var active []*session.Session
	for _, s := range sessions {
		if processed[s.ID] {
			continue
		}
		switch s.GetStatus() {
		case session.StatusRunning, session.StatusWaiting, session.StatusStarting:
			active = append(active, s)
		}
	}
	return active
}

// roundRobinBatch returns up to `budget` sessions not already handled this cycle,
// scanning forward from `start` (wrapping), and the cursor to resume from next
// cycle. The cursor advances only past sessions actually examined — not by a
// fixed window — so when the list is dominated by active (already-processed)
// sessions the scan still reaches the idle/finished sessions instead of stepping
// over them and starving them of their periodic pane re-check.
func roundRobinBatch(sessions []*session.Session, processed map[string]bool, start, budget int) (picked []*session.Session, next int) {
	n := len(sessions)
	if n == 0 {
		return nil, start
	}
	examined := 0
	for examined < n && len(picked) < budget {
		idx := (start + examined) % n
		examined++
		if s := sessions[idx]; !processed[s.ID] {
			picked = append(picked, s)
		}
	}
	return picked, (start + examined) % n
}

// seedActiveCaptures captures every given session's pane in one batched tmux
// call and seeds each session's capture cache, collapsing N per-session
// capture-pane shell-outs into a single invocation on the hot ~500ms fast path.
// Sessions the batch omits keep a cold cache and capture individually inside
// UpdateStatus, so coverage is never lost — only the batch speedup.
func (h *Home) seedActiveCaptures(active []*session.Session) {
	if len(active) < 2 {
		return // a single session saves nothing over its own direct capture
	}
	byName := make(map[string]*session.Session, len(active))
	names := make([]string, 0, len(active))
	for _, s := range active {
		ts := s.GetTmuxSession()
		if ts == nil {
			continue
		}
		byName[ts.Name] = s
		names = append(names, ts.Name)
	}
	for name, content := range tmux.BatchCapturePanes(names) {
		if s := byName[name]; s != nil {
			if ts := s.GetTmuxSession(); ts != nil {
				ts.SeedCapture(content)
			}
		}
	}
}

func (h *Home) statusWorkerCycle() {
	// Liveness stamps for the snapshot + watchdog. Registered first so it runs
	// LAST (after the recover below), recording completion even if the body
	// panics. A healthy worker refreshes lastWorkerCycleNano every ~500ms; a
	// stale value is the wedge signal.
	h.workerCycleStartNano.Store(time.Now().UnixNano())
	defer func() {
		h.lastWorkerCycleNano.Store(time.Now().UnixNano())
		h.workerCycleStartNano.Store(0)
	}()

	// Recover from panics to keep the worker alive.
	defer func() {
		if r := recover(); r != nil {
			debuglog.Logger.Error("statusWorkerCycle panic recovered", "panic", r)
		}
	}()

	// Heavy work (full round-robin over idle sessions, git/PR fan-out,
	// auto-naming, full status-bar repaint) runs at most every tickInterval.
	// The fast path (priority hook updates + active-session pane re-checks)
	// runs every invocation (~activeStatusInterval) so waiting<->running flips
	// — which fire no Claude hook on permission approval — surface within
	// ~500ms instead of starving on the 2s round-robin.
	heavy := heavyCycleDue(h.lastHeavyCycleAt, time.Now())
	if heavy {
		h.lastHeavyCycleAt = time.Now()
	}

	// Take a snapshot of sessions + shells under lock.
	h.workerMu.Lock()
	sessions := make([]*session.Session, len(h.sessions))
	copy(sessions, h.sessions)
	shells := make([]*shell.Shell, len(h.shells))
	copy(shells, h.shells)
	h.workerMu.Unlock()

	if len(sessions) == 0 && len(shells) == 0 {
		// Adoption is the one thing that must still run on an empty fleet: it is
		// how a session created by another process first appears, and an empty
		// sidebar is the likeliest place to be driving from the shell. Every
		// other pass below has nothing to work on.
		if heavy {
			h.maybeSyncExternalSessions(sessions)
		}
		return
	}

	// Refresh the tmux activity + pane-dead cache every cycle. This is a single
	// `tmux list-panes -a` call — O(1) in session count, not O(N) — and feeds
	// Exists/GetActivity/IsPaneDead for every session, so per-session
	// UpdateStatus calls below never shell out for those. It also keeps the
	// 3s/10s running/finished hold heuristics fresh on the fast (~500ms) path;
	// gating it to the 2s heavy cadence would let them read activity up to ~2s
	// stale, shrinking the 3s hold to ~1s and flipping busy sessions to finished
	// prematurely.
	tmux.RefreshSessionCache()

	// Refresh shell statuses from the just-updated cache (cache-only reads,
	// plus one bounded PaneDeadInfo on an exited pane). Shells aren't in
	// h.sessions, so they get their own pass.
	for _, sh := range shells {
		sh.RefreshStatus()
	}

	// Label each shell with the latest command it ran. One `ps` call resolves
	// every shell's foreground child process from its cached pane pid; a shell
	// at a prompt has no child, so its last command persists. Heavy cadence
	// only — a tab label doesn't need sub-second freshness.
	if heavy && len(shells) > 0 {
		byPID := make(map[int]*shell.Shell, len(shells))
		pids := make([]int, 0, len(shells))
		for _, sh := range shells {
			if pid := tmux.PanePID(sh.TmuxName()); pid > 0 {
				byPID[pid] = sh
				pids = append(pids, pid)
			}
		}
		for pid, cmd := range proc.ForegroundCommands(pids) {
			byPID[pid].SetLastCommand(cmd)
		}
	}

	// 3. Sync hook status (fast: in-memory map lookups; worker may resolve a
	// session-id rotation here — off the UI loop, so its transcript I/O is safe).
	//
	// The returned IDs MUST be carried into this cycle's priority set, and the merge
	// below stays adjacent to this call on purpose. syncHookStatuses diffs against
	// the session's in-memory hook state and then overwrites it, so a transition is
	// consume-once: whichever caller syncs first eats it. During an attach tea.Exec
	// suspends the Update loop, so hookChangedMsg never runs and this worker call is
	// always the first to observe — dropping the result here left the session on the
	// round-robin (≈26s at 65 sessions), and the post-detach catch-up sync in
	// statusUpdateMsg found nothing left to enqueue.
	//
	// Nothing may come between the consume and the merge: the cycle's defer recover()
	// swallows a panic from anything in between (step 3b reads transcripts and writes
	// SQLite), and the transitions this call already ate would be gone for good —
	// the same failure reached a different way.
	hookChanged := h.syncHookStatuses(sessions, true)
	priorityIDs := make(map[string]bool, len(hookChanged))
	for _, id := range hookChanged {
		priorityIDs[id] = true
	}

	// 3b. Auto-name: generate title for ONE session per cycle (heavy cadence).
	// Priority: manual (R key) > the agent's own title (Claude custom-title, then
	// ai-title; Codex `/rename`) > last prompt heuristic.
	if heavy && h.cfg.IsAutoNameEnabled() {
		for _, s := range sessions {
			if s.ManuallyRenamed {
				continue
			}

			// Re-read the agent's own title (Claude's JSONL, Codex's state DB, Copilot's workspace.yaml). A
			// freshly-created session with no title yet is polled every cycle so
			// it adopts its ai-title promptly; otherwise (already titled, or old
			// enough that its transcript is large) we re-check ~every 30s to
			// follow custom-title/ai-title/`/rename` drift without re-scanning a
			// growing file each tick.
			recheck := agentNameRecheckInterval
			if s.AgentSessionName == "" && time.Since(s.CreatedAt) < agentNameFreshPollWindow {
				recheck = 0
			}
			if s.ClaudeSessionID != "" && time.Since(s.AgentNameLastChecked) >= recheck {
				s.AgentNameLastChecked = time.Now()
				name := session.ReadAgentSessionName(s.Agent, s.ClaudeSessionID, s.ProjectPath)
				if name != "" && name != s.AgentSessionName {
					s.AgentSessionName = name
					s.Title = name
					if err := h.storage.UpdateTitle(s.ID, name); err != nil {
						debuglog.Logger.Error("storage: UpdateTitle (agent name)", "id", s.ID, "err", err)
					}
					s.TitleGenerated = true
					if err := h.storage.MarkTitleGenerated(s.ID); err != nil {
						debuglog.Logger.Error("storage: MarkTitleGenerated", "id", s.ID, "err", err)
					}
				}
			}
			if s.AgentSessionName != "" {
				continue
			}

			// Fallback: prompt-based title heuristic.
			if s.FirstPrompt != "" && !s.TitleGenerated {
				title := naming.GenerateTitle(s.FirstPrompt)
				if title != "" && title != s.Title {
					s.Title = title
					if err := h.storage.UpdateTitle(s.ID, title); err != nil {
						debuglog.Logger.Error("storage: UpdateTitle (auto-name)", "id", s.ID, "err", err)
					}
				}
				s.TitleGenerated = true
				if err := h.storage.MarkTitleGenerated(s.ID); err != nil {
					debuglog.Logger.Error("storage: MarkTitleGenerated", "id", s.ID, "err", err)
				}
				break // one per cycle
			}
		}
	}

	// 4. Priority updates first — sessions whose hook just changed, seeded above
	// from this cycle's own sync and topped up here from the UI path's queue.
	// These bypass round-robin so the UI reflects fresh hook status within
	// ~100ms of the hook firing (vs. up to (N/statusRoundRobin)*tickInterval seconds).
drainPriority:
	for {
		select {
		case id := <-h.priorityStatusUpdates:
			priorityIDs[id] = true
		default:
			break drainPriority
		}
	}
	processed := make(map[string]bool, len(priorityIDs))
	// Sessions whose status flipped on the fast (non-heavy) path; their tmux
	// status bars are repainted immediately below so the in-pane pill tracks
	// the sidebar within ~500ms instead of lagging until the next heavy cycle.
	var changedBars []*session.Session
	prio := make([]*session.Session, 0, len(priorityIDs))
	for _, s := range sessions {
		if priorityIDs[s.ID] {
			prio = append(prio, s)
		}
	}
	// Batch-capture their panes in one tmux call, exactly as the fast pass does
	// below. This loop marks them processed and fastPassSessions skips processed,
	// so without this they never reach that batch and each shells out to its own
	// capture-pane inside UpdateStatus — captureCacheTTL (400ms) is already stale
	// against the ~500ms cycle. That cost scales with hook bursts, not session
	// count: the startup pass (loadExisting seeds every session's hook file before
	// the first cycle, so every session reports changed) or Reload All Sessions
	// would fork one capture-pane per session, serially, inside a single cycle.
	h.seedActiveCaptures(prio)
	for _, s := range prio {
		if h.updateAndPersistStatus(s) {
			changedBars = append(changedBars, s)
		}
		processed[s.ID] = true
	}

	// Fast active-session pass (every cycle): re-check Running/Waiting/Starting
	// sessions. These transition via pane content (no hook fires when the user
	// approves a permission), so without this they'd only refresh on the ~2s
	// round-robin — up to ceil(N/statusRoundRobin)*tickInterval behind at high
	// session counts (≈18s at N=43). Idle/finished stay on the round-robin
	// below; their important transitions (→running) ride the hook priority queue.
	// Batch-capture the active sessions' panes in a single tmux invocation and
	// seed each capture cache, so the per-session UpdateStatus calls below read
	// warm caches instead of each shelling out to capture-pane. Sessions the
	// batch misses (a dead pane aborts the chain) keep a cold cache and fall
	// back to a live capture inside UpdateStatus.
	//
	// While attached the fast pass rides the heavy cadence instead (2s, not
	// 500ms). The sidebar isn't on screen — tea.Exec owns the terminal — and
	// each pass is a capture-pane of every active pane against the same tmux
	// server that is relaying the attached session's output. Hook-driven
	// changes still take the priority path above every cycle, and detach
	// triggers an immediate full cycle, so nothing on screen is staler.
	var active []*session.Session
	if heavy || !h.isAttaching.Load() {
		active = fastPassSessions(sessions, processed)
	}
	h.seedActiveCaptures(active)
	for _, s := range active {
		if h.updateAndPersistStatus(s) {
			changedBars = append(changedBars, s)
		}
		processed[s.ID] = true
	}

	// Everything below is heavy work — only on the ~2s cadence. On fast cycles
	// repaint just the status bars whose session flipped, then bail.
	// refreshTmuxStatusBars is cache-guarded, so the next heavy cycle's full
	// repaint won't redundantly re-apply these.
	if !heavy {
		if len(changedBars) > 0 {
			h.refreshTmuxStatusBars(changedBars)
		}
		return
	}

	// 5. Round-robin status updates (pane capture — blocking) over the sessions
	// not already handled this cycle, capped at statusRoundRobin real updates.
	batch, next := roundRobinBatch(sessions, processed, h.statusRRIndex, statusRoundRobin)
	for _, s := range batch {
		h.updateAndPersistStatus(s)
	}
	h.statusRRIndex = next

	// 5b. Memory-pressure idle-session sweep — hibernate the most-idle sessions
	// when the system is under memory pressure, so a full fleet can't OOM-kill the
	// shared tmux server. Self-throttled to a slow cadence; probes sysctl (blocking)
	// which is why it lives here on the worker, not the Update loop.
	h.maybeSuspendIdleSessions(sessions)

	// 5c. Adopt sessions another fleet process created (e.g. `fleet worktree`
	// from a shell) and drop ones it removed (`fleet remove`) since the last
	// sweep. Self-throttled; reads SQLite, which is why it lives here rather
	// than on the Update loop. Also called on the empty-fleet early-return path
	// above — the throttle makes that safe.
	h.maybeSyncExternalSessions(sessions)

	// 5d. Re-point Claude's, Copilot's and Antigravity's hooks if the command they name has been
	// deleted. Self-throttled; stats a file and may rewrite settings.json, which is why it
	// lives here rather than on the Update loop.
	h.maybeRepairClaudeHooks()

	// 5. Git+PR refresh used to run here, inline. It now lives on its own
	// goroutine (gitWorker) — see the comment there for why sharing this
	// one was a bug.

	// 6. Repaint tmux status bars for sessions whose state changed since the
	// last cycle. Sessions whose status + theme key matches the last applied
	// value are skipped — a single tmux set-option round-trip is fast but
	// running it for 100 idle sessions every 2s is wasteful.
	h.refreshTmuxStatusBars(sessions)
}

// gitWorker refreshes per-repo git + PR state on its own goroutine and cadence.
//
// This is deliberately NOT part of statusWorkerCycle. The fan-out is unbounded:
// N repos at 4-wide, each costing a serial git refresh plus up to two 15s `gh`
// calls, and every result has to reach the Update loop. Sharing a goroutine
// with the ~500ms fast pass meant a slow fan-out starved the active-session
// pane re-checks — and a permission grant fires no hook, so waiting→running is
// pane-only. A 16-minute cycle once froze every session's status for its whole
// duration.
// startAccountWorker launches the quota poller, at most once per process.
//
// Called from both reveal paths, because there are two and they do not overlap:
// a fleet with any pinned repo or session boots through bootstrapDoneMsg, and an
// empty one through discoveryMsg. It used to be started only from the latter —
// so for everyone with a repo, which is everyone who would configure a second
// account, accountUsage stayed empty for the whole process lifetime. Usage.Known
// was false everywhere, which is not a small degradation: the header readout
// rendered nothing, least_used silently collapsed into configured order,
// ErrNotLoggedIn was never observed so dropLoggedOut never fired, and the heal
// on restart could never see a spent or logged-out pin. The quota half of the
// feature simply did not run.
//
// The Once, not a boolean, because the two paths are not provably exclusive and
// two pollers would double the `security` and HTTP traffic and race on
// writeAccountUsage.
func (h *Home) startAccountWorker() {
	h.accountWorkerOnce.Do(func() {
		// Its own goroutine for the same reason gitWorker has one: the poll
		// shells out to `security` and then makes an HTTP call, per account,
		// sequentially. On the status worker several accounts falling due in one
		// cycle could stall status detection for the whole fleet.
		go h.accountWorker()
	})
}

// accountWorker refreshes Claude account quota on its own cadence.
//
// Deliberately not on the status worker. maybePollAccountUsage reads a Keychain
// item via `security` and then calls the usage endpoint, once per account, in
// sequence — so a slow endpoint with several accounts due could hold up session
// status detection, hook processing and pane refresh for the entire fleet. That
// is the exact failure the gitWorker split was created to avoid for git and gh.
//
// The poll is self-throttled to MinPollInterval per account, so this ticking at
// the normal cadence costs nothing on the cycles where nothing is due.
func (h *Home) accountWorker() {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					debuglog.Logger.Error("accountWorker panic recovered", "panic", r)
				}
			}()
			h.maybePollAccountUsage()
		}()
	}
}

func (h *Home) gitWorker() {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.gitTrigger:
		case <-ticker.C:
		}

		h.gitWorkerCycle()
	}
}

// triggerGitRefresh asks gitWorker for an out-of-band cycle. Non-blocking: the
// channel is buffered(1), so a pending request coalesces with this one.
func (h *Home) triggerGitRefresh() {
	// Set before the send: the cycle the trigger wakes must see it. A trigger
	// that coalesces with a pending one still leaves the flag set.
	h.gitForceNext.Store(true)
	select {
	case h.gitTrigger <- struct{}{}:
	default:
	}
}

func (h *Home) gitWorkerCycle() {
	// Liveness stamps for the watchdog, mirroring statusWorkerCycle. Registered
	// first so the deferred completion stamp runs last.
	h.gitCycleStartNano.Store(time.Now().UnixNano())
	defer func() {
		h.lastGitCycleNano.Store(time.Now().UnixNano())
		h.gitCycleStartNano.Store(0)
	}()

	defer func() {
		if r := recover(); r != nil {
			debuglog.Logger.Error("gitWorkerCycle panic recovered", "panic", r)
		}
	}()

	// Nothing to refresh for while attached: tea.Exec has taken over the
	// terminal, View() renders blank, and the detach path (statusUpdateMsg)
	// rebuilds the sidebar wholesale anyway. Skipping also keeps the fan-out
	// away from a Tea loop that is not draining messages.
	if h.isAttaching.Load() {
		return
	}

	h.workerMu.Lock()
	sessions := make([]*session.Session, len(h.sessions))
	copy(sessions, h.sessions)
	h.workerMu.Unlock()

	if len(sessions) == 0 {
		return
	}

	// Stamp `repoLastHotAt` so the TTL classifier (next call) can see who's
	// active right now. A repo is "hot" if any of its sessions is currently
	// Running — checked every cycle, cheap. repoLastHotAt is only ever touched
	// from this cycle and from bootstrap; gitWorker starts on bootstrapDoneMsg,
	// so the two never run concurrently and no lock is needed.
	now := time.Now()
	for _, s := range sessions {
		if s.GetStatus() == session.StatusRunning {
			h.repoLastHotAt[session.GetRepoRoot(s.ProjectPath)] = now
		}
	}

	// Only the repos whose cadence is due (see git_cadence.go): every 2s while
	// a session is active, 30s at rest, 5 min with no live process. An explicit
	// trigger (detach, checkout, create) forces a full pass.
	force := h.gitForceNext.Swap(false)
	samples := make([]repoSample, 0, len(sessions))
	for _, s := range sessions {
		samples = append(samples, repoSample{repo: session.GetRepoRoot(s.ProjectPath), status: s.GetStatus()})
	}
	repos := gitRefreshTargets(samples, h.gitInfo(), h.repoLastHotAt, now, force)

	// Fan out bounded to 4 concurrent goroutines so subprocess load stays flat.
	// PR refresh respects the per-repo TTL gate (60s hot / 2 min cold) inside
	// the goroutine, and can only run for a repo whose git refresh is due.
	h.refreshAllGitAndPR(repos, 4, 0, nil)
}

// workerStallThreshold is how long the status worker may go without completing a
// cycle before the dev-only watchdog treats it as wedged and dumps goroutine
// stacks. It must clear the worst-case *bounded* cycle so a merely-slow run
// doesn't false-fire: a single repo's git refresh is serial (~40s of 8s
// timeouts) and GetPRForBranch chains two gh calls — `gh pr view` (15s) plus
// the `gh api graphql` thread-count query (15s) ≈ 30s — so one repo can
// legitimately take ~70s even fanned out 4-wide. 90s sits above that, firing
// only when a call ignores its deadline or a real deadlock occurs.
const workerStallThreshold = 90 * time.Second

// attachAdjustedStall converts a raw since-last-cycle latency into one that
// excludes the current attach window.
//
// An attach suspends the Tea loop, and both workers deliberately skip sends (and
// gitWorker skips its whole cycle) while it lasts — so latency measured across
// one says nothing about a wedge. Skipping the check outright was the first
// attempt and it was wrong in the other direction: a genuine wedge starting
// mid-attach went uncaptured, which is exactly the freeze this watchdog is for.
// Subtracting the window keeps both properties.
func attachAdjustedStall(stalledFor time.Duration, attachStart int64, now time.Time) time.Duration {
	if attachStart == 0 {
		return stalledFor
	}
	attached := now.Sub(time.Unix(0, attachStart))
	if attached <= 0 {
		return stalledFor
	}
	if attached >= stalledFor {
		return 0
	}
	return stalledFor - attached
}

// workerWatchdog auto-captures a goroutine dump when either worker stops
// completing cycles — the failure mode where status (or branch/dirty/PR) freezes
// while the UI stays responsive, because a worker waits synchronously on
// blocking I/O. Launched only on dev (`make run`) builds.
func (h *Home) workerWatchdog() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	// One episode stamp per watched worker: the stamp is frozen while wedged, so
	// dump once and wait for it to advance (worker recovered) before re-arming.
	dumpedFor := map[string]int64{}
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
		}

		now := time.Now()
		attachStart := h.attachStartedAt.Load()

		// Both workers are watched. The git+PR fan-out — the blocking work this
		// watchdog was written for — now lives on gitWorker, so watching only
		// statusWorker would report healthy through a permanent git wedge.
		for _, w := range []struct {
			name  string
			last  int64
			start int64
		}{
			{"status", h.lastWorkerCycleNano.Load(), h.workerCycleStartNano.Load()},
			{"git", h.lastGitCycleNano.Load(), h.gitCycleStartNano.Load()},
		} {
			// Normally measure the stall from the last completed cycle. Before the
			// first cycle ever completes (last==0), fall back to the in-flight
			// cycle's start so a wedge on the very first cycle is still caught.
			episode := w.last
			var stalledFor time.Duration
			switch {
			case w.last != 0:
				stalledFor = now.Sub(time.Unix(0, w.last))
			case w.start != 0:
				episode = w.start
				stalledFor = now.Sub(time.Unix(0, w.start))
			default:
				continue // worker hasn't started a cycle yet
			}
			if attachAdjustedStall(stalledFor, attachStart, now) < workerStallThreshold {
				continue
			}
			if episode == dumpedFor[w.name] {
				continue
			}
			dumpedFor[w.name] = episode

			var cycleStart time.Time
			if w.start != 0 {
				cycleStart = time.Unix(0, w.start)
			}
			dir := writeWorkerStallDump(stalledFor, cycleStart)
			debuglog.Logger.Warn("worker stalled — goroutine dump written",
				"worker", w.name, "stalled_for", stalledFor.Round(time.Millisecond), "dir", dir)
		}
	}
}

// workerHeartbeat snapshots the status worker's liveness stamps for a status
// snapshot. Reads lock-free atomics, safe from any goroutine.
func (h *Home) workerHeartbeat() workerHeartbeat {
	var hb workerHeartbeat
	if n := h.lastWorkerCycleNano.Load(); n != 0 {
		hb.LastCycleAt = time.Unix(0, n)
	}
	if n := h.workerCycleStartNano.Load(); n != 0 {
		hb.CycleStartAt = time.Unix(0, n)
	}
	if n := h.lastGitCycleNano.Load(); n != 0 {
		hb.LastGitCycleAt = time.Unix(0, n)
	}
	if n := h.gitCycleStartNano.Load(); n != 0 {
		hb.GitCycleStartAt = time.Unix(0, n)
	}
	return hb
}

// statusBarApplicable reports whether a session has a tmux session to paint.
// A suspended session's tmux was killed on purpose, and an errored one whose
// tmux is gone has nothing to paint either; applying to them failed with
// "exit status 1" for every such session on every launch (20 at once with 16
// suspended + 4 errored). An unknown cache (worker not caught up) still
// applies — a failed attempt costs one log line, a skipped one a stale bar.
func statusBarApplicable(st session.Status, exists, known bool) bool {
	if st == session.StatusSuspended {
		return false
	}
	return exists || !known
}

// statusBarKey covers every input to ApplyStatusBar, and nothing else. A
// branch switch / PR refresh / auto-rename changes DisplayName/Origin/Branch/
// PRSummary/Path, so those are in it. The session's status is deliberately
// NOT: no status-bar option renders it, and keying on it re-ran 13 tmux
// set-options — redrawing the attached client's status line and pane border —
// on every running/finished flip, mid-stream, for nothing.
//
// Two inputs stand in for "this is a new tmux session", the job status used to
// do by accident. Session.Start paints a plain bar, and the themed one must land
// after it: panePID changes with every new pane process, and `starting` flips
// once per launch, so a themed apply that lost the race to Start's plain one is
// repainted when the session leaves starting — without re-keying on every
// running/waiting/finished flip after that.
func statusBarKey(themeKey string, panePID int, starting bool, opts tmux.StatusBarOpts) string {
	return strings.Join([]string{
		themeKey, strconv.Itoa(panePID), strconv.FormatBool(starting),
		opts.DisplayName, opts.Origin, opts.Branch, opts.PRSummary, opts.PRColor, opts.Path,
	}, "\x00")
}

// refreshTmuxStatusBars re-applies the theme + session info on every session's
// tmux chrome whose inputs have changed since the last refresh.
// Called from the status worker, so map access is single-threaded — no lock.
func (h *Home) refreshTmuxStatusBars(sessions []*session.Session) {
	if len(sessions) == 0 {
		return
	}
	themeKey := colorHex(ColorBg) + colorHex(ColorAccent) // any theme-change invalidates the cache
	gitSnap := h.gitInfo()

	for _, s := range sessions {
		if s == nil {
			continue
		}
		tmuxS := s.GetTmuxSession()
		if tmuxS == nil {
			continue
		}
		exists, known := tmuxS.ExistsCached()
		if !statusBarApplicable(s.GetStatus(), exists, known) {
			// Forget the key, so the bar is painted afresh once the session is
			// back (resume / restart create a new tmux session with none).
			delete(h.lastTmuxStatusBar, s.ID)
			continue
		}
		opts := h.buildTmuxStatusBarOpts(s, gitSnap[session.GetRepoRoot(s.ProjectPath)])
		key := statusBarKey(themeKey, tmux.PanePID(tmuxS.Name), s.GetStatus() == session.StatusStarting, opts)
		if last, ok := h.lastTmuxStatusBar[s.ID]; ok && last == key {
			continue
		}
		// Apply in a fresh goroutine so a slow tmux server can't stall the
		// worker cycle. Each session is its own goroutine; tmux serialises
		// set-option per server, so concurrent calls just queue.
		go tmuxS.ApplyStatusBar(opts)
		h.lastTmuxStatusBar[s.ID] = key
	}
}

// buildTmuxStatusBarOpts converts the live theme + repo state into the
// tmux-agnostic struct ApplyStatusBar consumes. The chrome inside the pane
// surfaces only info you can't see from inside the tool — origin, branch,
// PR status, path — so you stay oriented without detaching.
func (h *Home) buildTmuxStatusBarOpts(s *session.Session, info *git.RepoInfo) tmux.StatusBarOpts {
	branch := ""
	origin := ""
	prSummary := ""
	prColor := colorHex(ColorTextDim)
	if info != nil {
		branch = info.Branch
		origin = strings.TrimPrefix(info.OriginKey, "local:")
		if info.PR != nil {
			if txt := previewPRSummary(info.PR); txt != "" {
				prSummary = txt
				// Reuse the sidebar/preview badge color logic so draft, merged,
				// fail, approved, and pending stay consistent across the UI.
				if fg := prBadgeStyle(info.PR).GetForeground(); fg != nil {
					prColor = colorHex(fg)
				}
			}
		}
	}
	return tmux.StatusBarOpts{
		StripBg:     colorHex(ColorBorder),
		StripFg:     colorHex(ColorText),
		Dim:         colorHex(ColorTextDim),
		BorderColor: colorHex(ColorBorder),
		AccentColor: colorHex(ColorAccent),
		Origin:      origin,
		PRSummary:   prSummary,
		PRColor:     prColor,
		DisplayName: s.Title,
		Branch:      branch,
		Path:        shortenPath(s.ProjectPath),
		DetachHint:  "ctrl+q detach",
	}
}

// refreshAllGitAndPR runs the per-repo git+PR refresh across `repos` with
// bounded parallelism, optionally capped by a wall-clock deadline.
//
// Mirrors the lock-and-merge pattern from the original round-robin step 5b:
// each goroutine reads any cached PR forward, writes the merged result back
// atomically under workerMu.
//
//   - maxParallel <= 0 collapses to 1 (no fan-out).
//   - deadline <= 0 waits for every goroutine to finish.
//   - deadline > 0 returns early when it elapses; in-flight goroutines keep
//     running and their results land in the cache when they finish — the
//     next refresh tick picks them up via rebuildFlatItems.
func (h *Home) refreshAllGitAndPR(repos []string, maxParallel int, deadline time.Duration, progress *atomic.Int32) {
	if len(repos) == 0 {
		return
	}
	if maxParallel < 1 {
		maxParallel = 1
	}
	cycleStart := time.Now()
	var prFetches atomic.Int32
	var rateLimitedHits atomic.Int32

	// Precompute per-repo TTL once so the per-repo goroutines don't all
	// hammer repoLastHotAt. The map is only ever touched from the
	// bootstrap or worker cycle that called us — both single-goroutine.
	// Bootstrap and any cycle where `repoLastHotAt` is empty produce
	// all-cold TTLs; that's fine — bootstrap honors carried-forward
	// LastPRRefresh values from the persisted cache the same way.
	repoTTL := make(map[string]time.Duration, len(repos))
	for _, r := range repos {
		repoTTL[r] = h.repoTTLFor(r, cycleStart)
	}

	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	// Move dispatch into the gated goroutine so the deadline preempts BOTH
	// the per-repo wait AND the dispatch loop. Otherwise, with many repos
	// and slow gh calls, the for-loop sits on `sem <- struct{}{}` for the
	// entire batch and the deadline select below never runs — the splash
	// hangs past the intended 6s cutoff. Goroutines spawned before the
	// deadline keep running; their results land in the cache and the
	// steady-state worker carries them forward.
	dispatchAndWait := func() {
		for _, repo := range repos {
			wg.Add(1)
			sem <- struct{}{}
			go func(r string) {
				defer wg.Done()
				defer func() { <-sem }()
				if progress != nil {
					defer progress.Add(1)
				}
				defer func() {
					if pErr := recover(); pErr != nil {
						debuglog.Logger.Error("bootstrap: panic in repo goroutine", "repo", r, "panic", fmt.Sprintf("%v", pErr), "stack", string(debug.Stack()))
					}
				}()
				prev := h.gitInfo()[r]
				info := git.RefreshGitInfo(r)

				// Carry PR + last-refresh stamp forward from the cache, but
				// ONLY if the cached row's branch matches what RefreshGitInfo
				// just observed. A branch switch (interactive or external)
				// invalidates the cached PR for that checkout — better to
				// re-fetch than show a badge for the wrong branch.
				//
				// `LastPRRefresh` must be preserved even when `old.PR == nil`,
				// because a recent "no PR for this branch" result is still a
				// completed check that resets the TTL. Otherwise repos with
				// no open PR re-fetch on every 2s tick → blows the gh rate
				// limit the moment we fan out across all repos in parallel.
				// Carry-forward PR data is now a lock-free atomic load —
				// h.gitInfo() returns an immutable map snapshot.
				if prev != nil && prev.Branch == info.Branch {
					info.PR = prev.PR
					info.LastPRRefresh = prev.LastPRRefresh
					info.PRRateLimitedAt = prev.PRRateLimitedAt
				}

				ttl := repoTTL[r]
				if ttl == 0 {
					ttl = prTTLHot
				}
				if h.ghAvailable && shouldRefreshPR(info, ttl) {
					prFetches.Add(1)
					git.RefreshPRInfo(info, r, workspace.IgnorePatterns(r))
					if !info.PRRateLimitedAt.IsZero() && time.Since(info.PRRateLimitedAt) < time.Second {
						rateLimitedHits.Add(1)
					}
				}

				// Publish the result by writing the cache directly. It is a
				// lock-free COW swap, safe from any goroutine, and it makes
				// the data live immediately for View and for the next cycle's
				// carry-forward read.
				//
				// This must NOT go through h.send. Bubble Tea's msgs channel
				// is UNBUFFERED (v2 tea.go: `msgs: make(chan Msg)`) and Send
				// is a bare rendezvous with no deadline — while tea.Exec has
				// the loop suspended for an attach, nothing drains it. Sending
				// here parked one goroutine per repo for the whole attach,
				// each holding a semaphore slot, wedging the fan-out until
				// detach. Compare inside the mutation so the before/after read
				// is atomic with the write.
				var structural bool
				h.writeGitInfo(func(next map[string]*git.RepoInfo) bool {
					structural = structuralGitChange(next[r], info)
					next[r] = info
					return true
				})

				// Persist to SQLite so the next launch can carry this forward
				// instead of re-firing gh. Storage method logs errors itself;
				// a failed write doesn't affect the in-memory cache.
				//
				// Ordered BEFORE the send deliberately: the send can still park
				// on a suspended loop (see below), and a fleet killed during a
				// long attach would otherwise lose these rows and re-fire gh for
				// every repo on the next launch.
				//
				// Only when the row actually changed (prCacheRowChanged): writing
				// every repo every cycle kept SQLite's one write lock busy.
				// A failed write is remembered in prCacheUnsaved and retried on
				// the repo's next refresh: the in-memory cache already holds the
				// new value, so prCacheRowChanged alone would never see it again.
				_, unsaved := h.prCacheUnsaved.Load(r)
				if unsaved || prCacheRowChanged(prev, info) {
					err := h.storage.SavePRCacheRow(&session.PRCacheRow{
						RepoPath:        r,
						Branch:          info.Branch,
						OriginKey:       info.OriginKey,
						PR:              info.PR,
						LastPRRefresh:   info.LastPRRefresh,
						PRRateLimitedAt: info.PRRateLimitedAt,
					})
					if err != nil {
						h.prCacheUnsaved.Store(r, struct{}{})
					} else {
						h.prCacheUnsaved.Delete(r)
					}
				}

				// Update still owns the sidebar rebuild. The message carries no
				// data — the cache write above already published it — so if this
				// is dropped or delayed the cost is a late repaint, never stale
				// state. Skipped while attached: the sidebar isn't on screen, and
				// the detach path rebuilds it wholesale.
				//
				// This check-then-send is not atomic: an attach starting between
				// the Load and the Send parks this goroutine until detach. That
				// window is left open on purpose — closing it needs a different
				// transport than program.Send, and the cost is now bounded to
				// this decoupled worker (status detection is unaffected) with the
				// hint droppable by construction.
				if !h.isAttaching.Load() {
					h.send(gitRepaintMsg{structural: structural})
				}
			}(repo)
		}
		wg.Wait()
	}

	if deadline <= 0 {
		dispatchAndWait()
	} else {
		done := make(chan struct{})
		go func() {
			dispatchAndWait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(deadline):
		}
	}

	// One-line cycle summary at DEBUG. Off by default — set FLEET_DEBUG=1
	// to surface it. Helps diagnose "PR badges missing" without grepping
	// per-repo lines.
	rl := rateLimitedHits.Load()
	debuglog.Logger.Debug("git+PR refresh cycle",
		"repos", len(repos),
		"pr_fetches", prFetches.Load(),
		"rate_limited", rl,
		"duration_ms", time.Since(cycleStart).Milliseconds(),
	)
	if rl > 0 {
		h.maybeWarnRateLimited()
	}
}

// shouldRefreshPR decides whether the worker should call gh for this repo
// this cycle. Returns false when we're in the rate-limit back-off window —
// otherwise compares LastPRRefresh against the supplied `ttl` (which the
// caller picks based on per-repo hotness).
func shouldRefreshPR(info *git.RepoInfo, ttl time.Duration) bool {
	if !info.PRRateLimitedAt.IsZero() && time.Since(info.PRRateLimitedAt) < prRateLimitedFor {
		return false
	}
	if info.LastPRRefresh.IsZero() {
		return true
	}
	return time.Since(info.LastPRRefresh) > ttl
}

// maybeWarnRateLimited emits a single WARN line per cooldown window when
// any repo in the last cycle was rate-limited by gh. Without the throttle
// every 2s tick would re-warn until the hourly reset.
func (h *Home) maybeWarnRateLimited() {
	const cooldown = 5 * time.Minute
	// lastRateLimitWarn is only touched from background workers (status
	// cycle + bootstrap) that never run concurrently. No lock needed.
	last := h.lastRateLimitWarn
	now := time.Now()
	if !last.IsZero() && now.Sub(last) < cooldown {
		return
	}
	h.lastRateLimitWarn = now
	debuglog.Logger.Warn("gh rate-limited — PR badges paused; resets hourly. Run: gh api rate_limit --jq .resources.graphql")
}

func (h *Home) resolveCurrentRepo() string {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return ""
	}
	item := h.flatItems[h.cursor]
	if item.IsRepoHeader {
		return item.RepoPath
	}
	if item.Session != nil {
		return session.GetRepoRoot(item.Session.ProjectPath)
	}
	return ""
}

// resolveWorktreeBaseRepo resolves the repo a new worktree should be based on for
// the current cursor. It extends resolveCurrentRepo with origin-header support:
// an origin header carries no RepoPath (it stands for the whole group), so it
// resolves to a checkout of that origin group instead. fetchWorkspaceListForRepo
// then normalizes the result to the main worktree, so a worktree checkout still
// yields correct sibling naming.
func (h *Home) resolveWorktreeBaseRepo() string {
	if h.cursor >= 0 && h.cursor < len(h.flatItems) {
		if item := h.flatItems[h.cursor]; item.IsOriginHeader {
			return h.originBaseRepo(item.OriginKey)
		}
	}
	return h.resolveCurrentRepo()
}

// originBaseRepo returns a checkout to base a new worktree on for an origin
// group, preferring the main clone over a linked worktree (both resolve to the
// same main worktree, but the main clone is the more stable pick). Returns "" if
// the origin has no known checkouts. Works even when the origin is collapsed —
// checkoutsForOrigin scans sessions/pinned/pending, not just visible rows.
func (h *Home) originBaseRepo(origin string) string {
	checkouts := h.checkoutsForOrigin(origin)
	if len(checkouts) == 0 {
		return ""
	}
	// checkoutsForOrigin gathers pinnedRepos via map iteration, so sort the fresh
	// slice for a stable pick when an origin has multiple non-worktree checkouts.
	sort.Strings(checkouts)
	_, isWorktreeOf := h.originResolvers()
	for _, repo := range checkouts {
		if !isWorktreeOf(repo) {
			return repo
		}
	}
	return checkouts[0]
}

// drawerScopeRepo returns the repo the terminal drawer is scoped to: frozen to
// drawerRepo while open (set when the drawer was opened), else the repo under
// the cursor (used by createShell before the drawer opens).
func (h *Home) drawerScopeRepo() string {
	if h.drawerMode != drawerHidden && h.drawerRepo != "" {
		return h.drawerRepo
	}
	return h.resolveCurrentRepo()
}

// shellsForActiveRepo returns the drawer's shells for its current scope repo,
// in creation order. The drawer only ever shows one repo's shells at a time.
func (h *Home) shellsForActiveRepo() []*shell.Shell {
	repo := h.drawerScopeRepo()
	if repo == "" {
		return nil
	}
	out := make([]*shell.Shell, 0, len(h.shells))
	for _, sh := range h.shells {
		if sh.RepoPath == repo {
			out = append(out, sh)
		}
	}
	return out
}

func (h *Home) fetchBranchList(repoPath string) tea.Cmd {
	return func() tea.Msg {
		branches, err := git.ListBranches(repoPath)
		isDirty := git.HasUncommittedChanges(repoPath)
		userEmail := git.GetUserEmail(repoPath)
		return branchListMsg{branches: branches, repoPath: repoPath, isDirty: isDirty, userEmail: userEmail, err: err}
	}
}

func (h *Home) fetchWorkspaceListForRepo(repoPath string) tea.Cmd {
	return func() tea.Msg {
		provider := workspace.ResolveProvider(repoPath)
		// For the built-in git provider, resolve to the main worktree: a new
		// worktree is a sibling of the main repo, so its name must derive from the
		// main repo — not from whichever linked worktree is currently selected,
		// else names snowball (issue #168). Custom shell providers own their own
		// naming and run relative to the selected repo, so leave them untouched.
		var originKey string
		var defaultBranch string
		var branches []git.BranchInfo
		if !provider.IsCustom() {
			repoPath = git.GetMainWorktreePath(repoPath)
			// Placement too: the provider was resolved from the selected
			// checkout, but .fleet.local.json usually lives only in the main one.
			provider = workspace.ProviderPlacedFrom(provider, repoPath)
			// The normalized main-clone path may not be a tracked gitInfoCache key
			// (origin with only a worktree tracked), which would misgroup the
			// Creating… phantom under a spurious local:<dir> header. Resolve the
			// origin here (worker goroutine, blocking git is fine) so the handler
			// can seed the cache.
			originKey = git.GetOriginKey(repoPath)
			// These two are read only by the worktree dialog, and the custom
			// path never reaches it — workspaceListMsg's handler returns straight
			// to createWorkspaceDialog. Outside the guard they were two
			// subprocesses the user waited on behind the spinner on every `w`,
			// against a directory a shell provider need not even keep in git.
			defaultBranch = git.GetDefaultBranch(repoPath)
			// Allowed to fail quietly, unlike the worktree list: no branches
			// simply means the Base branch field has no suggestions, never a
			// dialog that refuses to open. ListBranches already returns nil on
			// error, so the failure needs no separate handling.
			branches, _ = git.ListBranches(repoPath)
		}
		workspaces, err := provider.List(repoPath)
		// Resolved here, on the worker goroutine, so the dialog never touches the
		// filesystem from Update(). Empty when nothing is connected or the repo
		// names no team and no project, which makes every ticket surface in the
		// dialog inert — those are the two gates, and both must hold, per
		// provider.
		bound := ticketing.For(repoPath)
		return workspaceListMsg{
			workspaces: workspaces, provider: provider, repoPath: repoPath,
			defaultBranch: defaultBranch, originKey: originKey,
			bound: bound, branches: branches, err: err,
		}
	}
}

// copyClaudeSettingsFile copies .claude/settings.local.json from srcRepo to dstRepo.
func copyClaudeSettingsFile(srcRepo, dstRepo string) {
	srcFile := filepath.Join(srcRepo, ".claude", "settings.local.json")
	data, err := os.ReadFile(srcFile)
	if err != nil {
		return // source doesn't exist, nothing to copy
	}
	dstDir := filepath.Join(dstRepo, ".claude")
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		debuglog.Logger.Error("copyClaudeSettings: failed to create .claude dir", "dst", dstDir, "err", err)
		return
	}
	if err := os.WriteFile(filepath.Join(dstDir, "settings.local.json"), data, 0600); err != nil {
		debuglog.Logger.Error("copyClaudeSettings: failed to write settings file", "dst", dstRepo, "err", err)
	}
}

func (h *Home) fetchPreview(s *session.Session) tea.Cmd {
	id := s.ID
	ts := s.GetTmuxSession()
	return func() tea.Msg {
		content, _ := ts.CapturePane()
		return previewMsg{sessionID: id, content: content}
	}
}

// fetchPreviewForSelected returns a tea.Cmd that fetches the preview for the
// currently selected session, or nil if no live session is selected.
func (h *Home) fetchPreviewForSelected() tea.Cmd {
	sel := h.selectedSession()
	if sel == nil {
		return nil
	}
	// Cache-only, and optimistic on a miss: every j/k lands here, so resolving an
	// unknown would fork `tmux has-session` on the Update goroutine once per
	// arrow key. The returned Cmd does its work off this goroutine anyway, and a
	// preview fetched for a session that turns out to be dead costs nothing.
	if alive, known := sel.IsAliveCached(); known && !alive {
		return nil
	}
	return h.fetchPreview(sel)
}

// --- Rendering helpers ---

func (h *Home) renderHeader() string {
	logo := lipgloss.NewStyle().Foreground(ColorBrand).Bold(true).Render("❯_")
	title := logo + " " + TitleStyle.Render("fleet")

	breadcrumb := h.cursorBreadcrumb(nil)

	left := title
	if breadcrumb != "" {
		sep := lipgloss.NewStyle().Foreground(ColorTextDim).Render("  ›  ")
		left += sep + breadcrumb
	}

	// Status counts moved to the Sessions panel's top-right border.
	return HeaderBarStyle.Render(left)
}

// cursorBarContext maps the cursor's flatItem to a BarContext so the footer
// can show only the relevant subset of keys.
func (h *Home) cursorBarContext() BarContext {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return BarContextEmpty
	}
	item := h.flatItems[h.cursor]
	switch {
	case item.IsGroupHeader:
		return BarContextGroup
	case item.IsOriginHeader:
		return BarContextOrigin
	case item.IsCheckoutHeader:
		return BarContextCheckout
	case item.Session != nil:
		return BarContextSession
	default:
		return BarContextEmpty
	}
}

// cursorBreadcrumb returns "origin › checkout › session-title" for the row
// currently under the cursor. Empty string if there's no useful path (boot,
// empty fleet). Honours bg so it inlays into the header surface cleanly.
func (h *Home) cursorBreadcrumb(bg color.Color) string {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return ""
	}
	item := h.flatItems[h.cursor]
	if item.IsSpacer {
		return ""
	}
	segStyle := lipgloss.NewStyle().Foreground(ColorText).Background(bg)
	dimSeg := lipgloss.NewStyle().Foreground(ColorTextDim).Background(bg)
	sep := dimSeg.Render(" › ")

	var parts []string
	if item.GroupID != "" {
		// Inside a session group the group is the outermost container, and
		// the only thing on the row that says why it sits apart from its repo.
		label := item.GroupLabel
		if label == "" {
			if g := h.groupByID(item.GroupID); g != nil {
				label = h.groupLabel(g)
			}
		}
		// By display width, never bytes: a ticket-prefixed label carries "·"
		// (two bytes), and a byte cut can split it into invalid UTF-8.
		label = ansi.Truncate(label, 30, "…")
		parts = append(parts, segStyle.Render(label))
	}
	if item.OriginKey != "" {
		// Show the full origin (e.g. "brizzai/fleet") so the breadcrumb
		// names both the owner AND the repo, not just the repo. Local
		// repos use the bare folder basename after stripping "local:".
		origin := item.OriginKey
		if rest, ok := strings.CutPrefix(origin, "local:"); ok {
			origin = rest
		}
		parts = append(parts, segStyle.Render(origin))
	}

	if item.RepoPath != "" && !item.IsOriginHeader {
		branch := ""
		if info := h.gitInfo()[item.RepoPath]; info != nil {
			branch = info.Branch
		}
		if branch == "" {
			branch = filepath.Base(item.RepoPath)
		}
		if idx := strings.LastIndex(branch, "/"); idx != -1 {
			branch = branch[idx+1:]
		}
		parts = append(parts, segStyle.Render(branch))
	}

	if item.Session != nil {
		title := item.Session.Title
		if len(title) > 40 {
			title = title[:39] + "…"
		}
		parts = append(parts, segStyle.Bold(true).Render(title))
	}

	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, sep)
}

// statusCountsLine renders the global session-status pill embedded in the
// Sessions panel's top border. Uses the same glyph language as the per-row
// origin/checkout pills (renderStatusSummary) so the visual language stays
// consistent across the sidebar. Idle keeps its "N idle" text — knowing the
// total fleet size is useful info, but it doesn't deserve a glyph.
func (h *Home) statusCountsLine(bg color.Color) string {
	counts := make(map[session.Status]int)
	for _, s := range h.sessions {
		// Muted sessions are absent from the attention glyphs here for the
		// same reason they're absent from the per-header pills — otherwise the
		// global line contradicts the sidebar it sits above. Snooze gets no
		// counter of its own: it is a sidebar-only signal by design.
		//
		// Read from the map rebuildFlatItems stamped rather than calling
		// snoozeState again: the precedence rule lives in exactly one place, and
		// this runs on every View frame.
		if h.snoozeMuted[s.ID] {
			continue
		}
		counts[s.GetStatus()]++
	}
	summary := renderStatusSummaryOpts(counts, true)
	idleN := counts[session.StatusIdle]
	if summary == "" && idleN == 0 {
		return ""
	}
	if idleN == 0 {
		return summary
	}
	idleText := lipgloss.NewStyle().Foreground(ColorTextDim).Render(fmt.Sprintf("%d idle", idleN))
	if summary == "" {
		return idleText
	}
	sep := lipgloss.NewStyle().Foreground(ColorTextDim).Render(" · ")
	return summary + sep + idleText
}

func (h *Home) renderHelpBar() string {
	// When the terminal drawer owns the keyboard, the help bar shows its keys.
	if h.drawerHasFocus() {
		return h.renderDrawerHelpBar()
	}
	contextKeys, globalKeys := HelpBarBindingsFor(h.cursorBarContext(), h.cfg.GetEnterMode())

	var parts []string
	for _, kd := range contextKeys {
		parts = append(parts, HelpKeyStyle.Render(kd.Key)+" "+HelpDescStyle.Render(kd.Desc))
	}
	sep := HelpSepStyle.Render(" │ ")
	left := strings.Join(parts, "  ")

	var gparts []string
	for _, kd := range globalKeys {
		gparts = append(gparts, HelpKeyStyle.Render(kd.Key)+" "+HelpDescStyle.Render(kd.Desc))
	}
	right := strings.Join(gparts, "  ")

	// Leading \n: end the panel's last row and place the hotkey row on the
	// next line. Without it the keys would be appended to the bottom border
	// of the Sessions panel.
	return "\n " + left + sep + right
}

// renderDrawerHelpBar shows the drawer's Ctrl-chord key hints in the footer.
func (h *Home) renderDrawerHelpBar() string {
	pairs := [][2]string{
		{"keys", "→ shell"}, {"⌃T", "new"}, {"⌃W", "close"},
		{"⌃PgUp/Dn", "tab"}, {"⌃G", "full"}, {"`", "close drawer"},
	}
	var parts []string
	for _, p := range pairs {
		parts = append(parts, HelpKeyStyle.Render(p[0])+" "+HelpDescStyle.Render(p[1]))
	}
	return "\n " + strings.Join(parts, "  ")
}

func (h *Home) layoutMode() string {
	if h.width < layoutBreakpointSingle {
		return "single"
	}
	if h.width < layoutBreakpointDual {
		return "stacked"
	}
	return "dual"
}

// bindCurrentSessionToSlot persists the selected session under the given slot,
// replacing any prior binding for either the slot or the session. Re-binding
// the same session to its existing slot toggles the binding off (unbind).
func (h *Home) bindCurrentSessionToSlot(slot int) {
	s := h.selectedSession()
	if s == nil {
		h.setInfo("select a session first")
		return
	}
	if existing, ok := h.slotBindings[slot]; ok && existing == s.ID {
		h.unbindSlot(slot)
		return
	}
	if err := h.storage.BindSlot(slot, s.ID); err != nil {
		h.setError("slot_bind_failed", fmt.Errorf("bind slot: %w", err))
		return
	}
	for k, v := range h.slotBindings {
		if v == s.ID {
			delete(h.slotBindings, k)
		}
	}
	h.slotBindings[slot] = s.ID
	h.logAction("bind slot", fmt.Sprintf("%d → %s", slot, s.Title), true)
	h.setInfo(fmt.Sprintf("Slot %d → %s", slot, s.Title))
	h.sidebarDirty = true
}

// unbindSlot clears the given slot's binding, if any.
func (h *Home) unbindSlot(slot int) {
	id, ok := h.slotBindings[slot]
	if !ok {
		h.setInfo(fmt.Sprintf("Slot %d already unbound", slot))
		return
	}
	title := id
	if s, ok := h.sessionByID[id]; ok {
		title = s.Title
	}
	if err := h.storage.UnbindSlot(slot); err != nil {
		h.setError("slot_unbind_failed", fmt.Errorf("unbind slot: %w", err))
		return
	}
	delete(h.slotBindings, slot)
	if h.lastSlotTapSlot == slot {
		h.lastSlotTapSlot = -1
	}
	h.logAction("unbind slot", fmt.Sprintf("%d (was %s)", slot, title), true)
	h.setInfo(fmt.Sprintf("Slot %d cleared", slot))
	h.sidebarDirty = true
}

// jumpToSlot moves the cursor to the session bound at the given slot.
// A second press of the same slot within 400ms also attaches.
func (h *Home) jumpToSlot(slot int) (tea.Model, tea.Cmd) {
	sessID, ok := h.slotBindings[slot]
	if !ok {
		h.setInfo(fmt.Sprintf("Slot %d unbound", slot))
		return h, nil
	}
	s, ok := h.sessionByID[sessID]
	if !ok {
		delete(h.slotBindings, slot)
		_ = h.storage.UnbindSlot(slot)
		h.setError("slot_stale", fmt.Errorf("slot %d was stale, cleared", slot))
		return h, nil
	}

	// Reveal the session: expand both its origin group and its checkout if
	// collapsed, so a bound session folded away under either header still
	// becomes visible and selectable. (Expanding only the checkout left a
	// collapsed origin hiding the row — it then read as "hidden by filter".)
	moved := h.targetForCursor() != contextMenuTarget{sessionID: sessID} // before the rebuild shifts rows
	h.revealSession(s)
	h.rebuildFlatItems()

	idx := -1
	for i, item := range h.flatItems {
		if !item.IsRepoHeader && item.Session != nil && item.Session.ID == sessID {
			idx = i
			break
		}
	}
	if idx < 0 {
		// Likely hidden by an active filter.
		h.setInfo(fmt.Sprintf("Slot %d hidden by filter", slot))
		return h, nil
	}

	isDoubleTap := h.lastSlotTapSlot == slot &&
		time.Since(h.lastSlotTapAt) < 400*time.Millisecond
	if !isDoubleTap { // the double-tap is an attach, counted as one
		h.recordStatsJump(stats.ActionSlotJump, fmt.Sprintf("%s:%d", stats.ActionSlotJump, slot), moved)
	}
	h.cursor = idx
	h.syncViewport()
	if isDoubleTap {
		h.lastSlotTapSlot = -1
		h.logAction("attach via slot", fmt.Sprintf("%d", slot), true)
		// A suspended session has no live tmux — attachSelected() would no-op
		// silently. Wake it the same way Enter does.
		if s.GetStatus() == session.StatusSuspended {
			return h, h.resumeSelected(s)
		}
		return h, h.attachSelected()
	}
	h.lastSlotTapSlot = slot
	h.lastSlotTapAt = time.Now()
	return h, h.fetchPreviewForSelected()
}

func (h *Home) selectedSession() *session.Session {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) || h.flatItems[h.cursor].IsRepoHeader {
		return nil
	}
	return h.flatItems[h.cursor].Session
}

func (h *Home) selectedPreview() (*session.Session, string) {
	s := h.selectedSession()
	if s == nil {
		return nil, ""
	}
	content := h.previewCache[s.ID]
	return s, content
}

// repoInfoFromSnap returns repo info for the selected session using a snapshot
// of gitInfoCache. Safe to call from View() without holding workerMu.
func (h *Home) repoInfoFromSnap(snap map[string]*git.RepoInfo) *git.RepoInfo {
	s := h.selectedSession()
	if s == nil {
		return nil
	}
	return snap[session.GetRepoRoot(s.ProjectPath)]
}

// --- Internal helpers ---

// originResolvers builds the origin/worktree lookup closures from the
// immutable git/PR snapshot. h.gitInfo() is a lock-free atomic load — writers
// always publish a fresh map, so the entries can't shift underneath us. Shared
// by rebuildFlatItems and the jump tree so both group identically.
func (h *Home) originResolvers() (OriginOf, IsWorktreeOf) {
	snap := h.gitInfo()
	originSnap := make(map[string]string, len(snap))
	worktreeSnap := make(map[string]bool, len(snap))
	for k, v := range snap {
		if v == nil {
			continue
		}
		if v.OriginKey != "" {
			originSnap[k] = v.OriginKey
		}
		if v.IsWorktreeRepo {
			worktreeSnap[k] = true
		}
	}
	originOf := func(repoRoot string) string {
		if key, ok := originSnap[repoRoot]; ok {
			return key
		}
		return "local:" + filepath.Base(repoRoot)
	}
	isWorktreeOf := func(repoRoot string) bool {
		return worktreeSnap[repoRoot]
	}
	return originOf, isWorktreeOf
}

func (h *Home) rebuildFlatItems() {
	originOf, isWorktreeOf := h.originResolvers()
	now := time.Now()
	h.flatItems = BuildFlatItems(h.sessions, h.pendingWorkspaces, h.sidebarGroups(), h.repoExpanded, h.filterText, h.pinnedRepos, h.failedWorktreeRemovals, h.groupSnooze, now, originOf, isWorktreeOf)

	// Resolve the attention-mute for EVERY session, not just the visible ones,
	// so callers that count the whole fleet (statusCountsLine) read the same
	// answer the sidebar rows do rather than re-deriving the precedence rule.
	// Deliberately not read off flatItems: that omits children of collapsed
	// groups, and the global pill is fleet-wide by design.
	//
	// Resolving here rather than at each call site also moves the work from
	// per-View-frame to per-rebuild — statusCountsLine runs on every frame,
	// including the ~60ms What's New shimmer tick, and originResolvers() takes
	// the gitInfo lock and builds three maps each time.
	muted := make(map[string]bool, len(h.sessions))
	known := h.knownGroups()
	for _, s := range h.sessions {
		repo := session.GetRepoRoot(s.ProjectPath)
		if snoozeState(s, sessionGroupOf(s, known), originOf(repo), repo, h.groupSnooze, now).Muted {
			muted[s.ID] = true
		}
	}
	h.snoozeMuted = muted

	h.sidebarDirty = true
}

// structuralGitChange reports whether a per-repo git refresh changed a field
// that BuildFlatItems groups or sorts on (origin identity or the worktree
// flag). Branch, dirty, and PR changes are render-only — they don't reshape the
// sidebar tree — so they don't warrant a flat-item rebuild. A nil on either
// side (first sighting of a repo, or a missing result) is treated as structural
// so the initial grouping always lands.
func structuralGitChange(prev, next *git.RepoInfo) bool {
	if prev == nil || next == nil {
		return true
	}
	return prev.OriginKey != next.OriginKey || prev.IsWorktreeRepo != next.IsWorktreeRepo
}

// originOf maps a repo root to its stable origin key, falling back to
// "local:<basename>" for repos whose RepoInfo hasn't been refreshed yet.
// Lock-free read from the atomic gitInfo snapshot.
func (h *Home) originOf(repoRoot string) string {
	return originOfIn(h.gitInfo(), repoRoot)
}

// originOfIn resolves against a caller-supplied snapshot. Callers that make one
// decision out of several lookups must use this with a single h.gitInfo() load:
// the git+PR fan-out swaps the map from its own goroutine, so two loads can
// straddle a refresh and disagree.
func originOfIn(m map[string]*git.RepoInfo, repoRoot string) string {
	if info := m[repoRoot]; info != nil && info.OriginKey != "" {
		return info.OriginKey
	}
	return "local:" + filepath.Base(repoRoot)
}

// revealCheckout expands both header levels that contain a checkout — the origin
// group and the checkout itself — so a row inside them becomes visible in the
// flat tree. The two levels collapse independently (see IsExpanded /
// OriginExpandKey), so revealing a row means expanding both keys. Callers must
// rebuildFlatItems afterward.
//
// A checkout can also render inside session groups (wherever a grouped session
// lives in it), so every such copy is revealed too: a caller looking for "the
// header of this repo" finds one whichever tree holds it.
func (h *Home) revealCheckout(repo string) {
	h.repoExpanded[OriginExpandKey(h.originOf(repo))] = true
	h.repoExpanded[repo] = true
	known := h.knownGroups()
	for _, s := range h.sessions {
		if g := sessionGroupOf(s, known); g != "" && session.GetRepoRoot(s.ProjectPath) == repo {
			h.revealSession(s)
		}
	}
}

func (h *Home) removePendingWorkspace(id string) {
	for i, pw := range h.pendingWorkspaces {
		if pw.ID == id {
			h.pendingWorkspaces = append(h.pendingWorkspaces[:i], h.pendingWorkspaces[i+1:]...)
			return
		}
	}
}

func (h *Home) rebuildSessionMap() {
	h.sessionByID = make(map[string]*session.Session, len(h.sessions))
	for _, s := range h.sessions {
		h.sessionByID[s.ID] = s
	}
}

// sidebarListHeight returns the height of the sidebar panel in the current
// layout — i.e. the value View() passes to RenderSidebar as `height`, before
// chrome rows (title + underline) and scroll indicators are subtracted.
// Stacked mode gives the sidebar ~55% of the content area; single/dual give
// it the full content area. Mirrors the arithmetic in View() (app.go:794+).
func (h *Home) sidebarListHeight() int {
	contentHeight := h.height - 1 - h.footerHeight()
	if contentHeight < 1 {
		contentHeight = 1
	}
	if h.layoutMode() == "stacked" {
		sh := (contentHeight * 55) / 100
		if sh < 3 {
			sh = 3
		}
		return sh
	}
	return contentHeight
}

// contextMenuAnchor returns where the context-menu dropdown should hang: its
// left edge, the screen row of the sidebar cursor, and the first row it must stay
// clear of (the top of the footer).
//
// The sidebar's first content row is always y=2: renderBody spends row 0 on the
// header and row 1 on the panel's top border, in every layout mode. RenderSidebar
// then spends one more row on a "… N more above" indicator whenever it's scrolled.
func (h *Home) contextMenuAnchor() (int, int, int) {
	const indent = 3 // nudge the box into the sidebar, off the border
	above := 0
	if h.viewOffset > 0 {
		above = 1
	}
	rowY := sidebarContentTop + above + (h.cursor - h.viewOffset)
	return indent, rowY, h.height - h.footerHeight()
}

// footerHeight returns the number of rows reserved at the bottom of the screen
// below the panel area. The default help bar takes 1 row, but focus mode and
// the filter overlay both render a border-rule plus a content line — 2 rows.
// Sizing the panel area against the wrong footer height is what makes the
// body overflow `h.height` by one row in those modes.
func (h *Home) footerHeight() int {
	if h.focusMode || h.filterActive || h.filterText != "" {
		return focusFilterFooterRows
	}
	return helpBarHeight
}

// sidebarMinVisibleRows is the conservative lower bound on visible session rows
// in the sidebar — it assumes both scroll indicators are drawn, so the value
// holds even mid-scroll. Used by syncViewport to anchor the cursor before
// RenderSidebar (sidebar.go) decides which indicators to draw.
// Subtracts panel chrome (title + underline = 2) and reserves 2 rows for the
// indicators RenderSidebar may add at top/bottom.
func (h *Home) sidebarMinVisibleRows() int {
	v := h.sidebarListHeight() - 4
	if v < 1 {
		v = 1
	}
	return v
}

// sidebarPanelRows is the actual sidebar panel height in rows, before any
// scroll indicators are drawn. Used as the PgUp/PgDn page step so a single
// page-jump moves a full panel; syncViewport handles anchoring if the target
// would otherwise sit on an indicator row.
func (h *Home) sidebarPanelRows() int {
	v := h.sidebarListHeight() - 2
	if v < 1 {
		v = 1
	}
	return v
}

func (h *Home) syncViewport() {
	if len(h.flatItems) == 0 {
		return
	}
	// Ensure cursor is within bounds.
	if h.cursor < 0 {
		h.cursor = 0
	}
	if h.cursor >= len(h.flatItems) {
		h.cursor = len(h.flatItems) - 1
	}
	contentHeight := h.sidebarMinVisibleRows()
	prevOffset := h.viewOffset
	// Scroll to keep cursor visible.
	if h.cursor < h.viewOffset {
		h.viewOffset = h.cursor
	}
	if h.cursor >= h.viewOffset+contentHeight {
		h.viewOffset = h.cursor - contentHeight + 1
	}
	if h.viewOffset != prevOffset {
		h.renderStats.RecordViewportDrift()
	}
}

func (h *Home) loadSessions() tea.Msg {
	rows, err := h.storage.LoadSessions()
	if err != nil {
		debuglog.Logger.Error("failed to load sessions from database", "err", err)
		return loadSessionsMsg{err: err}
	}

	sessions := make([]*session.Session, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, session.FromRow(row))
	}

	// Demo mode: only show sessions under the specified path prefix.
	if prefix := os.Getenv("FLEET_DEMO_PREFIX"); prefix != "" {
		filtered := make([]*session.Session, 0, len(sessions))
		for _, s := range sessions {
			if strings.HasPrefix(s.ProjectPath, prefix) {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}

	slotBindings, err := h.storage.LoadSlotBindings()
	if err != nil {
		debuglog.Logger.Error("failed to load slot bindings", "err", err)
		slotBindings = map[int]string{}
	}

	// A failure only costs the sections: every session then renders under its
	// origin, as a dangling group id always does.
	groups, err := h.storage.LoadGroups()
	if err != nil {
		debuglog.Logger.Error("failed to load session groups", "err", err)
	}

	// Load + reconnect shells (drawer terminals). No liveness check — the
	// worker derives status from tmux; a dead shell renders as exited.
	shellRows, err := h.storage.LoadShells()
	if err != nil {
		debuglog.Logger.Error("failed to load shells", "err", err)
	}
	shells := make([]*shell.Shell, 0, len(shellRows))
	for _, row := range shellRows {
		shells = append(shells, shell.FromRow(row))
	}

	// These block but run in the tea.Cmd goroutine, not Update().
	configDir := hooks.GetClaudeConfigDir()
	hooks.InjectClaudeHooks(configDir)
	// Install Codex hooks too, but only if Codex is present — never create
	// ~/.codex for users who don't have it.
	if _, err := exec.LookPath("codex"); err == nil {
		hooks.InjectCodexHooks(hooks.GetCodexConfigDir())
	}
	// Install the OpenCode status plugin, but only if OpenCode is present —
	// never create ~/.config/opencode for users who don't have it.
	if _, err := exec.LookPath("opencode"); err == nil {
		if _, err := hooks.InjectOpenCodePlugin(hooks.GetOpenCodeConfigDir()); err != nil {
			debuglog.Logger.Error("opencode plugin inject failed", "err", err)
		}
	}
	// Copilot hooks, same gating — never create ~/.copilot for users without it.
	if _, err := exec.LookPath("copilot"); err == nil {
		if _, err := hooks.InjectCopilotHooks(hooks.GetCopilotConfigDir()); err != nil {
			debuglog.Logger.Error("copilot hook inject failed", "err", err)
		}
		go diagnostics.WarmCopilotVersion() // for bug reports; slow on first run
	}
	// Antigravity hooks, same gating — never create ~/.gemini for users without it.
	if _, err := exec.LookPath(agent.Antigravity.Binary()); err == nil {
		if _, err := hooks.InjectAntigravityHooks(hooks.GetAntigravityConfigDir()); err != nil {
			debuglog.Logger.Error("antigravity hook inject failed", "err", err)
		}
		go diagnostics.WarmAntigravityVersion() // for bug reports
	}
	// Route tmux copy-mode selections to the system clipboard (pbcopy on
	// macOS; wl-copy/xclip/xsel on Linux), so drag/click-to-copy works on
	// terminals that block OSC 52 (iTerm2 default) or don't support it (Apple
	// Terminal). Runs here for users with existing sessions; Start covers
	// fresh installs once a server exists.
	tmux.EnsureCopyCommand()
	// Let extended keys (Shift+Enter et al.) through to panes, so an agent that
	// asks for them can tell Shift+Enter from Enter — the outer terminal still
	// has to honor them. Runs here for users with existing sessions; Start
	// covers fresh installs once a server exists. Sessions already running when
	// this flips may need a restart before it takes.
	tmux.EnsureExtendedKeys()
	// Let agents' OSC 8 links through to the outer terminal (Cmd+click).
	// Same split as above: here for existing servers, Start for fresh ones.
	tmux.EnsureHyperlinks()
	chrome.InstallNativeMessagingHost()
	ghAvailable := github.IsGHAvailable()

	// Check the default agent's CLI — `a` launches it — not Claude's, or a
	// Copilot-, Codex-, OpenCode- or Antigravity-only user is told on every launch that they
	// can't create sessions.
	var warning string
	def := agent.Parse(h.cfg.GetDefaultAgent())
	if _, err := exec.LookPath(def.Binary()); err != nil {
		warning = def.MissingBinaryMessage()
	}

	// Load persisted PR cache. A failure here is non-fatal — the bootstrap
	// will just re-fetch from gh as usual.
	prCache, err := h.storage.LoadPRCache()
	if err != nil {
		debuglog.Logger.Error("failed to load PR cache", "err", err)
		prCache = nil
	}

	return loadSessionsMsg{
		sessions:     sessions,
		shells:       shells,
		slotBindings: slotBindings,
		ghAvailable:  ghAvailable,
		warning:      warning,
		prCache:      prCache,
		groups:       groups,
	}
}

// setError reports a real failure: an error toast, an errorHistory entry (which
// bug reports carry) and an error_occurred tagged with category. Guidance such as
// "no PR for this branch" is not a failure — it goes through setInfo, which does
// none of those.
//
// category is a snake_case enum written here at the call site, and it is the ONLY
// thing about the error that analytics sees. It used to be derived from the
// message — the text before the first ':', kept when it read as fleet's own prose
// — which had to refuse anything carrying a digit or a punctuation mark, since a
// path, a branch name or a wrapped git error is made of exactly those. That
// refusal was doing its job: it also swallowed most real failures into "other",
// because fleet's messages say `restart failed: %w` and `slot %d was stale`, so a
// user's whole first-day error history could read "other" and say nothing about
// what they hit. A literal at the call site is both accurate and safe by
// construction — no error text reaches the backend by any route, so the privacy
// line no longer rests on a regex being strict enough, and rewording a message
// can't silently retag it.
//
// The category is a parameter rather than a defaulted second helper so the
// compiler asks for it: a variant taking only the error would be the "other" this
// replaced, quietly reachable again.
//
// Keep the categories stable: they are what a funnel is grouped by, so renaming
// one splits its history in two.
func (h *Home) setError(category string, err error) {
	h.err = err
	h.errTime = time.Now()
	if err != nil {
		h.trace(traceToastError)
		h.errorHistory.Add(err.Error())
		h.toasts.Add(ToastError, err.Error())
		analytics.Track(analytics.EventErrorOccurred, map[string]interface{}{
			"category": category,
		})
	}
}

// openBugReport shows the report dialog and, when a session is under the
// cursor, freezes its status evidence in the same breath.
//
// The capture fires at the keypress rather than at submit because status is a
// moving target: by the time someone has typed a description, the session may
// have self-corrected, and re-reading it then would capture a state nobody is
// complaining about. The Cmd keeps the blocking tmux I/O off the Update loop,
// the same way the `D` key's capture does.
//
// It captures in memory only (persist=false). This fires on every `!` press,
// before a report kind is even chosen, so persisting would litter
// ~/.config/fleet/snapshots/ with cancelled dialogs and feature requests — and
// would put a full-process goroutine dump on a hot key. The filed issue is
// unaffected: its body is built from the returned values, not read off disk.
func (h *Home) openBugReport() (tea.Model, tea.Cmd) {
	h.logAction("open bug report", "", true)
	s := h.selectedSession()
	h.bugReport.Show(h.version, len(h.sessions), h.errorHistory, h.actionLog,
		h.width, h.height, &h.renderStats, time.Since(h.startTime), s)
	analytics.Track(analytics.EventBugReportOpened, nil)

	if s == nil {
		return h, nil
	}
	hb := h.workerHeartbeat()
	return h, func() tea.Msg {
		return reportSnapshotMsg{snap: captureStatusSnapshot(s, s.ID, hb, false, false)}
	}
}

func (h *Home) setInfo(msg string) {
	h.infoMsg = msg
	h.infoTime = time.Now()
	h.toasts.Add(ToastInfo, msg)
}

// contextMenuTarget identifies the sidebar row a context menu was opened on.
//
// The menu's entries all resolve their subject from h.cursor at dispatch time, so
// the cursor must still be on that row when the pick lands. Keys can't move it
// (routeToModal feeds them to the menu), but *messages* can: handleSessionCreate
// and the workspace-create handler both auto-select the row they just made, and
// rebuildFlatItems runs on the tick. Since workspace creation is non-blocking by
// design, a session created while the menu is open would slide the cursor onto a
// different row — and `d` would then confirm deleting a session the menu never
// named. Capturing the row's identity lets dispatch re-find it (§ focusContextMenuTarget).
type contextMenuTarget struct {
	sessionID string // session rows
	repoPath  string // checkout headers
	originKey string // origin headers
	// groupID scopes a checkout or origin header to the session group it
	// renders in (the same checkout can appear inside a group and at the top
	// level); on its own, with groupHeader, it names a group's header.
	groupID     string
	groupHeader bool
	// pendingID identifies a "Creating…" phantom row. The context menu never
	// sets it — a phantom has no actions — but cursor preservation needs it:
	// handleWorkspaceCreate auto-selects the phantom, so without this case the
	// cursor sits on an unfindable row for the whole of a worktree create and
	// silently drifts if anything is inserted above it.
	pendingID string
}

// find returns the index of the target's row in items, or -1 if it's gone.
func (t contextMenuTarget) find(items []SidebarItem) int {
	for i, item := range items {
		switch {
		case t.sessionID != "":
			if item.Session != nil && item.Session.ID == t.sessionID {
				return i
			}
		case t.groupHeader:
			if item.IsGroupHeader && item.GroupID == t.groupID {
				return i
			}
		case t.repoPath != "":
			if item.IsCheckoutHeader && item.RepoPath == t.repoPath && item.GroupID == t.groupID {
				return i
			}
		case t.originKey != "":
			if item.IsOriginHeader && item.OriginKey == t.originKey && item.GroupID == t.groupID {
				return i
			}
		case t.pendingID != "":
			if item.Pending != nil && item.Pending.ID == t.pendingID {
				return i
			}
		}
	}
	return -1
}

// targetForCursor captures the identity of the row under the cursor.
func (h *Home) targetForCursor() contextMenuTarget {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return contextMenuTarget{}
	}
	item := h.flatItems[h.cursor]
	switch {
	case item.IsGroupHeader:
		return contextMenuTarget{groupID: item.GroupID, groupHeader: true}
	case item.IsOriginHeader:
		return contextMenuTarget{originKey: item.OriginKey, groupID: item.GroupID}
	case item.IsCheckoutHeader:
		return contextMenuTarget{repoPath: item.RepoPath, groupID: item.GroupID}
	case item.Session != nil:
		return contextMenuTarget{sessionID: item.Session.ID}
	case item.Pending != nil:
		return contextMenuTarget{pendingID: item.Pending.ID}
	}
	return contextMenuTarget{}
}

// focusContextMenuTarget re-points the cursor at the row the menu was opened on,
// so a pick always acts on the row the menu's title named — even if an async
// rebuild moved the cursor while the menu was up. Reports false when the row is
// gone (deleted from under the menu), in which case the caller must not dispatch.
func (h *Home) focusContextMenuTarget() bool {
	idx := h.contextMenuTarget.find(h.flatItems)
	if idx < 0 {
		return false
	}
	if idx != h.cursor {
		h.cursor = idx
		h.syncViewport()
	}
	return true
}

// buildContextMenuItems returns the title and action rows for the row under the
// cursor. Every ID is a dispatchCommand id, so the menu adds no behavior of its
// own — it only decides what applies here and what's currently reachable.
//
// Disabled rows still ship: they carry a Note saying why, so the menu teaches the
// action exists (e.g. fork-to-worktree is Claude-only) instead of hiding it.
// Returns no items for BarContextEmpty, which makes `.` a no-op on spacers,
// pending rows, and an empty fleet.
func (h *Home) buildContextMenuItems() (string, []ContextMenuItem) {
	switch h.cursorBarContext() {
	case BarContextSession:
		return h.sessionContextMenu()
	case BarContextCheckout:
		return h.checkoutContextMenu()
	case BarContextOrigin:
		return h.originContextMenu()
	case BarContextGroup:
		return h.groupContextMenu()
	default:
		return "", nil
	}
}

// hasPRForCursor reports whether the cursor's repo has a PR URL cached, which is
// the same condition openPRInBrowser enforces.
func (h *Home) hasPRForCursor() bool {
	repo := h.resolveCurrentRepo()
	if repo == "" {
		return false
	}
	info := h.gitInfo()[repo]
	return info != nil && info.PR != nil && info.PR.URL != ""
}

func (h *Home) sessionContextMenu() (string, []ContextMenuItem) {
	s := h.selectedSession()
	if s == nil {
		return "", nil
	}
	status := s.GetStatus()
	resumable := s.GetClaudeSessionID() != ""

	// In split mode handleKey swaps Enter↔Tab, so the menu has to follow or it
	// would print the wrong key next to the action.
	enterKey, tabKey := "⏎", "⇥"
	if h.cfg.GetEnterMode() == "split" {
		enterKey, tabKey = "⇥", "⏎"
	}

	// A suspended session has no tmux to attach to — it has to be restarted with
	// --resume first, so the primary action changes shape.
	//
	// Its shortcut is a literal Enter, NOT enterKey: handleKey's suspended check
	// sits inside `case "enter"` *above* the split-mode branch (it "overrides split
	// mode"), so Enter resumes in both modes. Advertising ⇥ in split mode would
	// point at `attachSelected()`, which has no live tmux to attach to.
	open := ContextMenuItem{ID: "attach", Label: "Attach", Shortcut: enterKey, Enabled: true}
	if status == session.StatusSuspended {
		open = ContextMenuItem{ID: "resume", Label: "Resume Session", Shortcut: "⏎", Enabled: true}
	}

	// Every guard below is a conjunction, so the dim note has to switch on which
	// clause actually failed. A note that names the wrong reason is worse than
	// none — it contradicts the status the sidebar is showing right next to it.
	approve := ContextMenuItem{ID: "approve", Label: "Quick Approve", Shortcut: "Y", Key: "Y"}
	switch {
	case status != session.StatusWaiting:
		approve.Note = "not waiting"
	case !s.IsAlive():
		approve.Note = "session not running"
	default:
		approve.Enabled = true
	}

	unread := ContextMenuItem{ID: "mark_unread", Label: "Mark as Unread", Shortcut: "m", Key: "m"}
	switch {
	case status != session.StatusIdle:
		unread.Note = "idle only"
	case s.GetHookStatus() == "":
		unread.Note = "hasn't run yet"
	default:
		unread.Enabled = true
	}

	fork := ContextMenuItem{ID: "fork", Label: "Fork Session", Shortcut: "f", Key: "f"}
	switch {
	case !s.Agent.SupportsFork():
		fork.Note = s.Agent.DisplayName() + " can't fork"
	case !resumable:
		fork.Note = "no session id yet"
	default:
		fork.Enabled = true
	}

	forkWorktree := ContextMenuItem{ID: "fork_worktree", Label: "Fork to Worktree", Shortcut: "F", Key: "F"}
	switch {
	case s.Agent != agent.Claude:
		forkWorktree.Note = "Claude only"
	case !resumable:
		forkWorktree.Note = "no session id yet" // same reason the `fork` row gives
	default:
		forkWorktree.Enabled = true
	}

	// Each clause names the reason it actually failed — a constant note here
	// would contradict the account the readout shows on the same screen.
	suspend := ContextMenuItem{ID: "suspend_session", Label: "Suspend Session"}
	switch {
	case status == session.StatusSuspended:
		suspend.Note = "already suspended"
	case status != session.StatusIdle && status != session.StatusFinished:
		suspend.Note = "idle or finished only"
	case !resumable:
		suspend.Note = "no session id yet"
	default:
		suspend.Enabled = true
	}

	// Each clause names the reason it actually failed. "Claude only" on a Codex
	// row is true; showing it on a Claude session with one subscription would
	// contradict the account this very session is running on.
	moveAccount := ContextMenuItem{ID: "move_account", Label: "Move to Account…", Shortcut: "@", Key: "@"}
	switch {
	case s.Agent != agent.Claude:
		moveAccount.Note = "Claude only"
	case h.accounts.Len() < 2:
		moveAccount.Note = "only one account"
	default:
		moveAccount.Enabled = true
	}

	items := []ContextMenuItem{
		open,
		{ID: "focus", Label: "Focus Preview", Shortcut: tabKey, Key: "tab", Enabled: true},
		approve,
		{ID: "restart", Label: "Restart", Shortcut: "r", Key: "r", Enabled: true},
		moveAccount,
		{ID: "rename", Label: "Rename", Shortcut: "R", Key: "R", Enabled: true},
		{ID: "move_group", Label: "Move to Group…", Enabled: true},
		unread,
		{ID: "editor", Label: "Open in Editor", Shortcut: "e", Key: "e", Enabled: true},
		{
			ID: "open_pr", Label: "Open PR", Shortcut: "p", Key: "p",
			Enabled: h.hasPRForCursor(),
			Note:    "no PR",
		},
		{
			ID: "copy_pr_link", Label: "Copy PR Link", Shortcut: "⌃P", Key: "ctrl+p",
			Enabled: h.hasPRForCursor(),
			Note:    "no PR",
		},
		fork,
		forkWorktree,
		suspend,
		h.snoozeMenuItem(),
		{ID: "new_worktree", Label: "New Worktree Session", Shortcut: "w", Key: "w", Enabled: true},
		{ID: "delete_at_cursor", Label: "Delete Session", Shortcut: "d", Key: "d", Enabled: true},
	}
	return "session: " + s.Title, items
}

func (h *Home) checkoutContextMenu() (string, []ContextMenuItem) {
	item := h.flatItems[h.cursor]
	repo := item.RepoPath

	expand := "Expand"
	if item.Expanded {
		expand = "Collapse"
	}

	// The delete label has to name what actually happens, which is the same
	// three-way branch confirmDeleteHeader takes. The title names the same kind,
	// so the menu can't call a row a repo while offering to remove a worktree.
	kind, deleteLabel := "repo", "Forget Repo"
	outside := h.countUsesOutsideScope(repo, item.GroupID)
	switch {
	case outside > 0:
		// Another tree still uses this checkout, so the header's delete only
		// reaches its own rows (confirmDeleteHeader's first case).
		deleteLabel = "Delete Sessions Here"
		if h.repoIsWorktree(repo) {
			kind = "worktree"
		}
	case h.repoIsWorktree(repo) || h.failedWorktreeRemovals[repo]:
		kind, deleteLabel = "worktree", "Remove Worktree"
	case item.GroupID != "":
		// Inside a group the repo stays pinned: the delete reaches only the
		// sessions this group holds here (confirmDeleteHeader's scoped case).
		deleteLabel = "Delete Sessions Here"
	case len(h.sessionsInScope(repo, item.GroupID)) == 0:
		deleteLabel = "Unpin Repo"
	}

	items := []ContextMenuItem{
		{ID: "toggle_group", Label: expand, Shortcut: "⏎", Enabled: true},
		{ID: "new_session", Label: "New Session", Shortcut: "a", Key: "a", Enabled: true},
		{ID: "new_session_pick", Label: "New Session (Pick Agent)", Shortcut: "A", Key: "A", Enabled: true},
		{ID: "new_worktree", Label: "New Worktree Session", Shortcut: "w", Key: "w", Enabled: true},
		{ID: "branch", Label: "Switch Branch", Shortcut: "b", Key: "b", Enabled: true},
		{
			ID: "open_pr", Label: "Open PR", Shortcut: "p", Key: "p",
			Enabled: h.hasPRForCursor(),
			Note:    "no PR",
		},
		{
			ID: "copy_pr_link", Label: "Copy PR Link", Shortcut: "⌃P", Key: "ctrl+p",
			Enabled: h.hasPRForCursor(),
			Note:    "no PR",
		},
		h.snoozeMenuItem(),
		{ID: "delete_at_cursor", Label: deleteLabel, Shortcut: "d", Key: "d", Enabled: true},
	}
	return kind + ": " + filepath.Base(repo), items
}

func (h *Home) originContextMenu() (string, []ContextMenuItem) {
	item := h.flatItems[h.cursor]

	expand := "Expand"
	if item.Expanded {
		expand = "Collapse"
	}

	// Each clause carries its own note: a constant one would tell a user with no
	// accounts configured that they have "only one", which is a false claim about
	// their setup sitting next to the dialog that would disprove it.
	//
	// The origin clause runs first because the restricted lookup below needs the
	// key it checks for.
	allowed := ContextMenuItem{ID: "allowed_accounts", Label: "Allowed Accounts…"}
	restricted := len(h.cfg.GetAllowedAccounts(OriginExpandKey(item.OriginKey))) > 0
	switch {
	case item.OriginKey == "":
		allowed.Note = "no origin"
	case h.accounts.Len() == 0: // nil-safe
		// No trap to escape here: resolveAccount short-circuits to the ambient
		// login before it ever consults an allowlist, so nothing is refused.
		allowed.Note = "no accounts configured"
	case h.accounts.Len() == 1 && !restricted:
		// Restricting an origin to the only account there is says nothing, and
		// would quietly become a rule the moment a second account was added.
		//
		// Gated on !restricted because this guard has to let a rule *out* as well
		// as keep one from forming. Removing an account never prunes the
		// allowlists naming it, so dropping to one account can leave an origin
		// pointing at an account that no longer exists — which resolveAccount
		// answers by refusing every new session there. Dimming the row then would
		// leave hand-editing config.json as the only escape, which is the exact
		// thing this dialog exists to stop being necessary.
		allowed.Note = "only one account"
	default:
		allowed.Enabled = true
	}

	// Inside a session group the delete reaches only that group's sessions
	// (confirmDeleteOrigin's scoped wording), not the whole origin.
	deleteLabel := "Forget Origin Group"
	if item.GroupID != "" {
		deleteLabel = "Delete Sessions Here"
	}

	items := []ContextMenuItem{
		{ID: "toggle_group", Label: expand, Shortcut: "⏎", Enabled: true},
		{ID: "new_worktree", Label: "New Worktree Session", Shortcut: "w", Key: "w", Enabled: true},
		allowed,
		h.snoozeMenuItem(),
		{ID: "delete_at_cursor", Label: deleteLabel, Shortcut: "d", Key: "d", Enabled: true},
	}
	return "origin: " + item.OriginLabel, items
}

// openAllowedAccounts edits the account policy for the origin under the cursor.
//
// Origin-scoped and nothing else: the config key is per-origin, so offering this
// from a session or worktree row would put an origin-wide rule behind a control
// that looks like it acts on the row you are standing on.
func (h *Home) openAllowedAccounts() {
	if h.cursor < 0 || h.cursor >= len(h.flatItems) {
		return
	}
	item := h.flatItems[h.cursor]
	if !item.IsOriginHeader || item.OriginKey == "" || h.accounts.Len() == 0 {
		return
	}
	// Mirrors originContextMenu's guard exactly, so a lit row can never dead-click
	// and a dimmed one can never be reached another way: one account is too few to
	// write a rule with, but not too few to clear a stale one that is currently
	// refusing every session at this origin.
	stored := h.cfg.GetAllowedAccounts(OriginExpandKey(item.OriginKey))
	if h.accounts.Len() == 1 && len(stored) == 0 {
		return
	}

	usage := h.accountUsageSnapshot()
	rows := make([]allowedAccountRow, 0, h.accounts.Len())
	for _, a := range h.accounts.List() {
		rows = append(rows, allowedAccountRow{email: a.Email, label: a.Name(), usage: usage[a.Email]})
	}

	h.allowedAccounts.SetAnchor(h.contextMenuAnchor())
	h.allowedAccounts.Show(item.OriginKey, item.OriginLabel, rows, stored)
}

// allowedSummary phrases a saved policy the way the user chose it. An empty list
// is the absence of a restriction, never "0 accounts".
func allowedSummary(emails []string) string {
	if len(emails) == 0 {
		return "all accounts allowed"
	}
	if len(emails) == 1 {
		return "1 account allowed"
	}
	return fmt.Sprintf("%d accounts allowed", len(emails))
}

// buildPaletteItems returns all palette rows: built-in commands plus every
// repo/worktree currently in the sidebar (matched by name, branch, or path).
func (h *Home) buildPaletteItems() []PaletteItem {
	commands := []PaletteItem{
		{Kind: PaletteKindCommand, ID: "attach", Name: "Attach Session", Shortcut: "Enter"},
		{Kind: PaletteKindCommand, ID: "focus", Name: "Focus Preview", Shortcut: "Tab"},
		{Kind: PaletteKindCommand, ID: "jump_next", Name: "Jump to Next Waiting", Shortcut: "Space"},
		{Kind: PaletteKindCommand, ID: "jump_next_pr", Name: "Jump to Next PR Needing Attention", Shortcut: "P"},
		{Kind: PaletteKindCommand, ID: "new_session", Name: "New Session", Shortcut: "a"},
		{Kind: PaletteKindCommand, ID: "new_session_pick", Name: "New Session (Pick Agent)", Shortcut: "A"},
		{Kind: PaletteKindCommand, ID: "manage_accounts", Name: "Manage Claude Accounts"},
		{Kind: PaletteKindCommand, ID: "move_account", Name: "Move Session to Account…", Shortcut: "@"},
		{Kind: PaletteKindCommand, ID: "set_default_account", Name: "Set Default Account…"},
		{Kind: PaletteKindCommand, ID: "connect_linear", Name: "Connect Linear"},
		{Kind: PaletteKindCommand, ID: "connect_jira", Name: "Connect Jira"},
		{Kind: PaletteKindCommand, ID: "my_tickets", Name: "My Tickets", Shortcut: "t"},
		{Kind: PaletteKindCommand, ID: "new_repo", Name: "New Session (Any Repo)", Shortcut: "n"},
		{Kind: PaletteKindCommand, ID: "new_worktree", Name: "New Worktree Session", Shortcut: "w"},
		{Kind: PaletteKindCommand, ID: "fork", Name: "Fork Session", Shortcut: "f"},
		{Kind: PaletteKindCommand, ID: "fork_worktree", Name: "Fork to Worktree", Shortcut: "F"},
		{Kind: PaletteKindCommand, ID: "delete", Name: "Delete (session / repo / worktree)", Shortcut: "d"},
		{Kind: PaletteKindCommand, ID: "restart", Name: "Restart Session", Shortcut: "r"},
		{Kind: PaletteKindCommand, ID: "rename", Name: "Rename Session", Shortcut: "R"},
		{Kind: PaletteKindCommand, ID: "editor", Name: "Open in Editor", Shortcut: "e"},
		{Kind: PaletteKindCommand, ID: "open_pr", Name: "Open PR", Shortcut: "p"},
		{Kind: PaletteKindCommand, ID: "copy_pr_link", Name: "Copy PR Link", Shortcut: "⌃P"},
		{Kind: PaletteKindCommand, ID: "approve", Name: "Quick Approve", Shortcut: "Y"},
		{Kind: PaletteKindCommand, ID: "branch", Name: "Switch Branch", Shortcut: "b"},
		{Kind: PaletteKindCommand, ID: "filter", Name: "Filter Sessions", Shortcut: "/"},
		{Kind: PaletteKindCommand, ID: "settings", Name: "Settings", Shortcut: "S"},
		{Kind: PaletteKindCommand, ID: "bug_report", Name: "Bug Report", Shortcut: "!"},
		{Kind: PaletteKindCommand, ID: "help", Name: "Help", Shortcut: "?"},
		{Kind: PaletteKindCommand, ID: "whats_new", Name: "What's New", Shortcut: "Shift+W"},
		{Kind: PaletteKindCommand, ID: "release_notes", Name: "Release Notes"},
		{Kind: PaletteKindCommand, ID: "stats", Name: "Your Stats", Shortcut: "i"},
		{Kind: PaletteKindCommand, ID: "stats_recap", Name: "Your Week (Recap)"},
		{Kind: PaletteKindCommand, ID: "reload_all", Name: "Reload All Sessions"},
		{Kind: PaletteKindCommand, ID: "frost_gate", Name: frost.Gate().Label, Haystack: frost.Gate().Label + " " + frost.Gate().Keywords, Hidden: true},
		{Kind: PaletteKindCommand, ID: "suspend_session", Name: "Suspend This Session"},
		{Kind: PaletteKindCommand, ID: "suspend_now", Name: "Suspend Idle Sessions Now"},
		{Kind: PaletteKindCommand, ID: "mark_all_read", Name: "Mark All as Read"},
		{Kind: PaletteKindCommand, ID: "mark_unread", Name: "Mark as Unread", Shortcut: "m"},
		{Kind: PaletteKindCommand, ID: "snooze", Name: "Snooze (Session / Repo / Worktree)", Shortcut: "z"},
		{Kind: PaletteKindCommand, ID: "unsnooze", Name: "Wake Now (Clear Snooze)", Shortcut: "z"},
		{Kind: PaletteKindCommand, ID: "expand_all", Name: "Expand All Repos"},
		{Kind: PaletteKindCommand, ID: "collapse_all", Name: "Collapse All Repos"},
		{Kind: PaletteKindCommand, ID: "quit", Name: "Quit", Shortcut: "⌃C"},
	}
	// Surfaced only while a macOS-protected folder is blocking tmux, so it's the
	// fix the tcc-blocked tip points to without cluttering the palette otherwise.
	if h.anyTCCBlocked() {
		commands = append(commands, PaletteItem{Kind: PaletteKindCommand, ID: "open_fda", Name: "Open Full Disk Access Settings"})
	}
	for i := range commands {
		if commands[i].Haystack == "" {
			commands[i].Haystack = commands[i].Name
		}
	}

	// Lock-free read of the immutable git/PR snapshot.
	gitSnap := h.gitInfo()

	// Build the place list from the unfiltered repo universe — the sidebar
	// filter shouldn't strip repos from the palette (it's a global navigator).
	repoSet := make(map[string]bool)
	for repo := range session.GroupByRepo(h.sessions) {
		repoSet[repo] = true
	}
	for repo := range h.pinnedRepos {
		repoSet[repo] = true
	}
	for _, pw := range h.pendingWorkspaces {
		if pw != nil && pw.RepoPath != "" {
			repoSet[pw.RepoPath] = true
		}
	}
	repos := make([]string, 0, len(repoSet))
	for repo := range repoSet {
		if repo == "" {
			continue
		}
		repos = append(repos, repo)
	}
	sort.Strings(repos)

	places := make([]PaletteItem, 0, len(repos))
	for _, repo := range repos {
		kind := PaletteKindRepo
		branch := ""
		if info := gitSnap[repo]; info != nil {
			if info.IsWorktreeRepo {
				kind = PaletteKindWorktree
			}
			branch = info.Branch
		}

		name := filepath.Base(repo)
		places = append(places, PaletteItem{
			Kind:     kind,
			ID:       repo,
			Name:     name,
			Detail:   branch,
			Haystack: name + " " + branch,
		})
	}

	return append(commands, places...)
}

// dispatchPaletteSelection routes a palette pick to either a command or a
// place (repo/worktree).
func (h *Home) dispatchPaletteSelection(msg commandPaletteMsg) (tea.Model, tea.Cmd) {
	h.pushRecentPaletteID(msg.id)
	switch msg.kind {
	case PaletteKindTicket:
		return h.openTicketFromPalette(msg.id)
	case PaletteKindRepo, PaletteKindWorktree:
		h.logAction("palette jump", msg.id, true)
		return h.jumpToRepoHeader(msg.id)
	default:
		h.logAction("command: "+msg.id, "", true)
		return h.dispatchCommand(msg.id)
	}
}

// pushRecentPaletteID prepends id to the recent list, dedupes, and trims to a cap.
func (h *Home) pushRecentPaletteID(id string) {
	const cap = 8
	out := make([]string, 0, cap)
	out = append(out, id)
	for _, prev := range h.recentPaletteIDs {
		if prev == id {
			continue
		}
		out = append(out, prev)
		if len(out) == cap {
			break
		}
	}
	h.recentPaletteIDs = out
}

// jumpToRepoHeader moves the cursor to the given repo header in the sidebar,
// expanding the group if collapsed. Mirrors jumpToSlot's pattern.
func (h *Home) jumpToRepoHeader(repoPath string) (tea.Model, tea.Cmd) {
	// Expand both header levels (origin group + checkout) so the header is visible
	// even when its origin group is collapsed.
	h.revealCheckout(repoPath)
	h.rebuildFlatItems()
	idx := -1
	for i, item := range h.flatItems {
		if item.IsRepoHeader && item.RepoPath == repoPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		h.setInfo("Repo hidden by filter")
		return h, nil
	}
	h.cursor = idx
	h.syncViewport()
	return h, h.fetchPreviewForSelected()
}

// dispatchCommand executes a command selected from the palette.
func (h *Home) dispatchCommand(id string) (tea.Model, tea.Cmd) {
	// The group picker's rows carry a group id, so they can't be case
	// literals; every other id below is one.
	if gid, ok := strings.CutPrefix(id, moveToGroupPrefix); ok {
		h.moveSessionToGroup(gid)
		return h, h.fetchPreviewForSelected()
	}
	switch id {
	case "attach":
		if s := h.selectedSession(); s != nil {
			h.logAction("attach session", s.Title, true)
			analytics.Track(analytics.EventSessionAttached, map[string]interface{}{"agent": string(s.Agent)})
			if analytics.MarkOnboardingMilestone(analytics.MilestoneFirstAttach) {
				analytics.Track(analytics.EventOnboardingFirstAttach, map[string]interface{}{
					"seconds_since_install": int(analytics.SecondsSinceInstall()),
				})
			}
		}
		return h, h.attachSelected()
	case "focus":
		return h, h.enterFocusMode()
	case "snooze":
		sc, ok := h.snoozeScopeAtCursor()
		if !ok {
			return h, nil
		}
		// Remember which row the picker speaks for, and re-anchor from the
		// cursor: reached via `z` or the palette no menu was ever opened, so
		// the stored target and anchor would be stale.
		h.contextMenuTarget = h.targetForCursor()
		h.snoozeDialog.SetAnchor(h.contextMenuAnchor())
		h.snoozeDialog.Show("Snooze " + sc.label)
		return h, nil
	case "unsnooze":
		sc, ok := h.snoozeScopeAtCursor()
		if !ok || !h.snoozed(sc) {
			return h, nil
		}
		h.clearSnooze(sc)
		return h, nil
	case "jump_next":
		h.jumpToNextAttentionSession()
		analytics.Track(analytics.EventSpaceJump, nil)
		return h, h.fetchPreviewForSelected()
	case "jump_next_pr":
		h.jumpToNextAttentionPR()
		analytics.Track(analytics.EventPRJump, nil)
		return h, h.fetchPreviewForSelected()
	case "new_session":
		h.beginCreate()
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			h.newDialog.Show()
			return h, nil
		}
		h.logAction("create session", repoPath, true)
		return h.handleSessionCreate(sessionCreateMsg{
			path:  repoPath,
			title: filepath.Base(repoPath),
		})
	case "new_session_pick":
		h.beginCreate()
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			h.newDialog.Show()
			return h, nil
		}
		h.sessionCreateDialog.Show(repoPath, filepath.Base(repoPath), agent.Parse(h.cfg.GetDefaultAgent()), h.sessionCreateAccountRows(repoPath))
		return h, nil
	case "manage_accounts":
		return h, h.openAccountsDialog()

	case "my_tickets":
		if !ticketing.Available() {
			h.setInfo("No ticket tracker connected — Ctrl+K → Connect Linear or Connect Jira")
			return h, nil
		}
		h.commandPalette.ShowOnTab(h.buildPaletteItems(), h.recentPaletteIDs, PaletteTabTickets)
		return h, h.maybeLoadPaletteTickets()
	case "connect_jira":
		h.logAction("connect jira", "", true)
		// Shares tipConnectTicketsID with Connect Linear: the tip offers both,
		// so either one being used is the tip having done its job.
		h.cfg.NoteFeatureUsed(tipConnectTicketsID, tipLearnedThreshold)
		h.connectJira.Show()
		return h, nil

	case "frost_gate":
		h.gate.Show()
		return h, nil
	case "connect_linear":
		h.logAction("connect linear", "", true)
		// Opening the dialog is the feature the tip teaches, so this is where
		// it retires — reaching the dialog is the whole ask, whether or not the
		// user goes on to paste a key today.
		h.cfg.NoteFeatureUsed(tipConnectTicketsID, tipLearnedThreshold)
		h.connectLinear.Show()
		return h, nil
	case "new_repo":
		h.beginCreate()
		h.newDialog.Show()
		return h, nil
	case "new_worktree":
		h.beginCreate()
		repoPath := h.resolveWorktreeBaseRepo()
		if repoPath == "" {
			h.setInfo("no repo selected")
			return h, nil
		}
		h.worktreeDialog.ShowLoading()
		return h, tea.Batch(h.fetchWorkspaceListForRepo(repoPath), spinnerTickCmd)
	case "fork":
		return h, h.forkSelected()
	case "fork_worktree":
		return h, h.forkToWorktreeSelected()
	case "delete", "delete_at_cursor":
		// One delete, scope follows the cursor — the same code the `d` key runs.
		// Keeping a second, header-blind delete here would silently miss any future
		// guard added to deleteAtCursor (and no-op outright on a header).
		return h, h.deleteAtCursor()
	case "toggle_group":
		h.toggleRepoGroup()
		return h, nil
	case "resume":
		// A suspended session's tmux is gone, so "attach" would fail — it has to be
		// restarted with --resume first.
		s := h.selectedSession()
		if s == nil {
			return h, nil
		}
		return h, h.resumeSelected(s)
	case "restart":
		return h, h.confirmRestartSelected()
	case "move_account":
		return h, h.openAccountPickerForKey()
	case "set_default_account":
		h.openDefaultAccountPicker()
		return h, nil
	case "allowed_accounts":
		h.openAllowedAccounts()
		return h, nil
	case "suspend_session":
		return h, h.suspendSelected()
	case "suspend_now":
		return h, h.suspendIdleNow()
	case "rename":
		return h, h.renameSelected()
	case "move_group":
		h.openGroupPicker()
		return h, nil
	case "move_to_new_group":
		if s := h.selectedSession(); s != nil {
			h.renameDialog.ShowNewGroup(s.ID)
		}
		return h, nil
	case "remove_from_group":
		h.moveSessionToGroup("")
		return h, h.fetchPreviewForSelected()
	case "ungroup":
		h.ungroupAtCursor()
		return h, h.fetchPreviewForSelected()
	case "editor":
		if s := h.selectedSession(); s != nil {
			h.logAction("open editor", fmt.Sprintf("%q at %s", h.cfg.GetEditor(), s.ProjectPath), true)
			analytics.Track(analytics.EventEditorOpened, map[string]interface{}{"editor": editorName(h.cfg.GetEditor())})
		}
		return h, h.openEditorSelected()
	case "open_pr":
		h.logAction("open PR", "", true)
		analytics.Track(analytics.EventPROpened, nil)
		return h, h.openPRInBrowser()
	case "copy_pr_link":
		h.logAction("copy PR link", "", true)
		analytics.Track(analytics.EventPRLinkCopied, nil)
		return h, h.copyPRLink()
	case "approve":
		if s := h.selectedSession(); s != nil {
			h.logAction("quick approve", s.Title, true)
			analytics.Track(analytics.EventQuickApprove, nil)
		}
		return h, h.quickApproveSelected()
	case "branch":
		repoPath := h.resolveCurrentRepo()
		if repoPath == "" {
			return h, nil
		}
		h.branchDialog.ShowLoading()
		return h, tea.Batch(h.fetchBranchList(repoPath), spinnerTickCmd)
	case "filter":
		h.filterActive = true
		h.filterInput.Focus()
		analytics.Track(analytics.EventFilterUsed, nil)
		return h, nil
	case "settings":
		h.settingsDialog.Show()
		analytics.Track(analytics.EventSettingsOpened, nil)
		return h, nil
	case "bug_report":
		return h.openBugReport()
	case "help":
		h.helpOverlay.Show()
		h.recordStats(stats.ActionHelpOpen)
		return h, nil
	case "stats":
		return h, h.openStats()
	case "stats_recap":
		return h, h.openRecap()
	case "whats_new":
		return h.openReleaseNotes(true)
	case "release_notes":
		return h.openReleaseNotes(false)
	case "reload_all":
		analytics.Track(analytics.EventReloadAll, nil)
		return h, h.reloadAll()
	case "open_fda":
		h.logAction("open full disk access", "", true)
		return h, openFullDiskAccessSettings()
	case "mark_all_read":
		analytics.Track(analytics.EventMarkAllRead, nil)
		h.markAllAsRead()
		return h, nil
	case "mark_unread":
		h.markUnreadSelected()
		return h, nil
	case "expand_all":
		for _, key := range h.allExpandKeys() {
			h.setExpanded(key, true)
		}
		h.rebuildFlatItems()
		h.syncViewport()
		return h, nil
	case "collapse_all":
		// Snapshot the repo under the cursor so we can land on its
		// header after the rebuild hides everything else.
		var snapRepo string
		if h.cursor >= 0 && h.cursor < len(h.flatItems) {
			snapRepo = h.flatItems[h.cursor].RepoPath
		}
		// Force-write every origin + checkout key to false. We can't
		// rely on iterating h.repoExpanded — IsExpanded defaults missing
		// keys to true, so untouched groups would stay open.
		for _, key := range h.allExpandKeys() {
			h.setExpanded(key, false)
		}
		h.rebuildFlatItems()
		h.cursor = 0
		for i, item := range h.flatItems {
			if item.IsRepoHeader && item.RepoPath == snapRepo {
				h.cursor = i
				break
			}
		}
		h.syncViewport()
		return h, nil
	case "quit":
		return h, h.beginQuit("command-palette")
	}
	return h, nil
}

// releaseNotesLoadedMsg carries the async result of loading the changelog.
type releaseNotesLoadedMsg struct {
	releases []releasenotes.Release
	err      error
}

// loadReleaseNotes fetches (or reads the cached) GitHub releases off the Update
// goroutine and delivers them via releaseNotesLoadedMsg.
func (h *Home) loadReleaseNotes() tea.Cmd {
	return func() tea.Msg {
		rs, err := releasenotes.Load()
		return releaseNotesLoadedMsg{releases: rs, err: err}
	}
}

// openReleaseNotes opens the changelog dialog (full or the What's New reel) and
// marks everything through the newest release as seen so the badge clears. Wired
// to both the `W` key and the palette commands.
func (h *Home) openReleaseNotes(whatsNew bool) (tea.Model, tea.Cmd) {
	h.logAction("open release notes", "", true)
	if whatsNew {
		h.releaseNotes.ShowWhatsNew(h.version)
	} else {
		h.releaseNotes.Show(h.version)
	}
	if v := h.newestKnownVersion(); v != "" {
		h.cfg.MarkReleaseNotesSeen(v)
	}
	h.hasUnseenWhatsNew = false
	h.whatsNewShimmering = false
	return h, h.loadReleaseNotes()
}

// newestKnownVersion returns the version of the newest cached release ("" if
// none loaded). cachedReleases is sorted newest-first.
func (h *Home) newestKnownVersion() string {
	if len(h.cachedReleases) > 0 {
		return h.cachedReleases[0].Version
	}
	return ""
}

// recomputeWhatsNew refreshes hasUnseenWhatsNew from the cached releases and the
// stored seen version, using isUnseenHighlight — the seen-aware, badge-only
// predicate. The reel filters by isRecentHighlight (window only) instead, so the
// badge clears once seen while the reel stays re-viewable.
func (h *Home) recomputeWhatsNew() {
	seen := releasenotes.NormalizeVersion(h.cfg.GetReleaseNotesSeenVersion())
	h.hasUnseenWhatsNew = false
	for _, r := range h.cachedReleases {
		if isUnseenHighlight(r, seen) {
			h.hasUnseenWhatsNew = true
			return
		}
	}
}

// ensureWhatsNewShimmer starts the badge shimmer loop if the badge is visible
// and the loop isn't already running; returns nil otherwise. Safe to call every
// tick — the whatsNewShimmering latch keeps only one loop alive.
func (h *Home) ensureWhatsNewShimmer() tea.Cmd {
	if h.hasUnseenWhatsNew && !h.whatsNewShimmering {
		h.whatsNewShimmering = true
		return whatsNewTickCmd()
	}
	return nil
}

// reloadAll restarts all dead/error sessions concurrently.
func (h *Home) reloadAll() tea.Cmd {
	type target struct {
		session *session.Session
		title   string
	}
	var targets []target
	for _, s := range h.sessions {
		status := s.GetStatus()
		// Skip active/healthy sessions — never kill running Claude work or idle
		// sessions. Suspended sessions are intentionally parked: reviving them
		// here would defeat the memory relief, so leave them for lazy resume.
		if status == session.StatusRunning || status == session.StatusWaiting ||
			status == session.StatusStarting || status == session.StatusFinished ||
			status == session.StatusIdle || status == session.StatusSuspended {
			continue
		}
		targets = append(targets, target{session: s, title: s.Title})
	}

	if len(targets) == 0 {
		h.setInfo("All sessions healthy — nothing to reload")
		return nil
	}

	skipped := len(h.sessions) - len(targets)
	debuglog.Logger.Info("reload all", "eligible", len(targets), "skipped", skipped)

	return func() tea.Msg {
		var (
			mu     sync.Mutex
			errors []string
			wg     sync.WaitGroup
		)

		for _, t := range targets {
			wg.Add(1)
			go func(s *session.Session, title string) {
				defer wg.Done()
				var err error
				if s.IsAlive() && !s.GetTmuxSession().IsPaneDead() {
					err = s.RespawnClaude()
				} else {
					err = s.Restart()
				}
				if err != nil {
					mu.Lock()
					errors = append(errors, title)
					mu.Unlock()
					debuglog.Logger.Error("reload all: restart failed", "title", title, "err", err)
				}
			}(t.session, t.title)
		}

		wg.Wait()

		return reloadAllResultMsg{
			restarted: len(targets) - len(errors),
			skipped:   skipped,
			errors:    errors,
		}
	}
}

// markAllAsRead acknowledges all finished sessions, transitioning them to idle.
func (h *Home) markAllAsRead() {
	var count int
	for _, s := range h.sessions {
		if s.GetStatus() != session.StatusFinished {
			continue
		}
		s.Acknowledge()
		if err := h.storage.SetAcknowledged(s.ID, true); err != nil {
			debuglog.Logger.Error("storage: SetAcknowledged", "id", s.ID, "err", err)
		}
		count++
	}
	if count == 0 {
		h.setInfo("No finished sessions")
		return
	}
	h.rebuildFlatItems()
	h.setInfo(fmt.Sprintf("Marked %d sessions as read", count))
}

// markUnreadSelected flags the selected idle session as unread (Idle → Finished),
// the single-session inverse of markAllAsRead.
func (h *Home) markUnreadSelected() {
	s := h.selectedSession()
	if s == nil {
		return
	}
	if s.GetStatus() != session.StatusIdle {
		h.setInfo("Only idle sessions can be marked unread")
		return
	}
	// A session that never fired a hook (e.g. a freshly created Codex/OpenCode
	// session sitting at its prompt) would be flipped straight back to idle by the
	// worker's no-hook path, so the mark wouldn't stick. Only sessions with hook
	// state settle to Finished from Acknowledged=false.
	if s.GetHookStatus() == "" {
		h.setInfo("Session hasn't run yet — nothing to mark unread")
		return
	}
	analytics.Track(analytics.EventMarkUnread, nil)
	// Counted here, past the guards, not in flagUnread: snooze expiry flips
	// sessions through it too, and that isn't the user pressing m.
	h.recordStats(stats.ActionMarkUnread)
	h.flagUnread(s)
	h.rebuildFlatItems()
	h.setInfo("Marked as unread")
}

// flagUnread flips an idle session back to finished and persists both halves.
// Shared by the `m` key and a lapsed snooze (expireSessionSnooze).
func (h *Home) flagUnread(s *session.Session) {
	prev := s.GetStatus()
	s.MarkUnread()
	h.recordStatus(s.ID, prev, s.GetStatus())
	if err := h.storage.UpdateStatus(s.ID, string(session.StatusFinished)); err != nil {
		debuglog.Logger.Error("storage: UpdateStatus", "id", s.ID, "err", err)
	}
	if err := h.storage.SetAcknowledged(s.ID, false); err != nil {
		debuglog.Logger.Error("storage: SetAcknowledged", "id", s.ID, "err", err)
	}
}

// ensureExactHeight pads or truncates content to exactly n lines.
func ensureExactHeight(content string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	for len(lines) < n {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// ensureExactWidth pads or truncates each line to exactly the given visual width.
func ensureExactWidth(content string, width int) string {
	if width <= 0 {
		return content
	}
	lines := strings.Split(content, "\n")
	result := make([]string, len(lines))
	for i, line := range lines {
		w := lipgloss.Width(line)
		if w == width {
			result[i] = line
		} else if w < width {
			result[i] = line + strings.Repeat(" ", width-w)
		} else {
			truncated := lipgloss.NewStyle().MaxWidth(width).Render(line)
			tw := lipgloss.Width(truncated)
			if tw < width {
				truncated += strings.Repeat(" ", width-tw)
			}
			result[i] = truncated
		}
	}
	return strings.Join(result, "\n")
}
