package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brizzai/fleet/internal/analytics"
	"github.com/brizzai/fleet/internal/config"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/git"
	"github.com/brizzai/fleet/internal/migration"
	"github.com/brizzai/fleet/internal/perfwatch"
	"github.com/brizzai/fleet/internal/session"
	"github.com/brizzai/fleet/internal/termkeys"
	"github.com/brizzai/fleet/internal/ticket"
	"github.com/brizzai/fleet/internal/ticketing"
	"github.com/brizzai/fleet/internal/tmux"
	"github.com/brizzai/fleet/internal/ui"
	"github.com/brizzai/fleet/internal/update"
)

// version is set via -ldflags at build time. GoReleaser populates this automatically.
var version = "dev"

func init() {
	// Aliasing must happen before any subcommand runs: hook-handler subprocesses
	// inherited BRIZZCODE_INSTANCE_ID from the legacy TUI and need it visible
	// under FLEET_INSTANCE_ID. Cheap, env-only.
	migration.AliasLegacyEnv()
}

func main() {
	args := os.Args[1:]

	if len(args) == 0 {
		runTUI()
		return
	}

	// Chrome launches native messaging hosts with chrome-extension://... as the sole argument.
	// Detect this and route to chrome-host handler.
	if strings.HasPrefix(args[0], "chrome-extension://") {
		handleChromeHost()
		return
	}

	switch args[0] {
	case "add":
		runAdd(args[1:])
	case "list", "ls":
		runList()
	case "remove", "rm":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "Usage: fleet remove <session>")
			os.Exit(1)
		}
		runRemove(args[1])
	case "worktree", "wt":
		runWorktree(args[1:])
	case "send":
		runSend(args[1:])
	case "status", "st":
		runStatus(args[1:])
	case "read":
		runRead(args[1:])
	case "wait":
		runWait(args[1:])
	case "answer", "interrupt", "submit", "clear", "restart", "suspend", "resume":
		runVerb(args[0], args[1:])
	case "skill":
		runSkill(args[1:])
	case "hook-handler":
		handleHookHandler()
	case "chrome-host":
		handleChromeHost()
	case "hooks":
		handleHooksCmd(args[1:])
	case "update":
		runUpdate()
	case "version", "--version", "-v":
		fmt.Printf("fleet %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", args[0])
		printUsage()
		os.Exit(1)
	}
}

func runTUI() {
	// Run filesystem/tmux/hook migration before debuglog.Init creates ~/.config/fleet/.
	// migration.Run is a no-op after the first successful invocation.
	migration.Run()

	debuglog.Init()
	defer debuglog.Close()
	perfwatch.Init()
	debuglog.Logger.Info("fleet TUI starting", "version", version)

	// Bubble Tea prints loop/cmd panics to the terminal only, and a panic in
	// this goroutine outside p.Run() would never reach debug.log at all. Record
	// it before unwinding, then re-panic so the exit code and stack-to-terminal
	// behavior are unchanged.
	defer func() {
		if r := recover(); r != nil {
			debuglog.Logger.Error("fatal panic", "panic", r, "stack", string(debug.Stack()))
			panic(r)
		}
	}()

	cfg := config.Load()

	if err := tmux.IsTmuxAvailable(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		reportStartupFailure(cfg, "tmux_missing")
		os.Exit(1)
	}

	// One TUI per config dir. Taken before the auto-update, whose re-exec
	// closes the lock fd (Go opens files close-on-exec) so the updated binary
	// takes it afresh.
	lock := acquireInstanceLock()
	defer lock.Release()
	// After the lock, so a refused second TUI never binds the profiling port
	// (or reports "address in use" ahead of the real reason it's exiting).
	startPprofFromEnv()

	// Analytics is initialized inside the TUI, after the first-launch
	// consent prompt is answered. We still defer Shutdown unconditionally
	// because Shutdown is a no-op when Init was never called.
	defer analytics.Shutdown()

	// Auto-update: check for newer version on launch.
	if cfg.IsAutoUpdateEnabled() && version != "dev" && update.ShouldCheck() {
		debuglog.Logger.Info("checking for updates", "current", version)
		newVer, err := update.Update(version)
		// A package-managed install can never swap its own binary. That's a
		// permanent property of how fleet was installed, not a failure, so it
		// is not counted as an update error — otherwise every packaged Linux
		// install reports a broken updater once an hour, forever.
		skipped := errors.Is(err, update.ErrNotReplaceable)
		// Record update health for analytics. The updater runs before
		// analytics.Init (which waits on the consent prompt inside the TUI) and
		// re-execs on a successful update, so these events can't be sent now —
		// QueuePending parks them for FlushPending to emit after Init.
		if cfg.GetTelemetryMode() != config.TelemetryOff && !analytics.IsOptedOutByEnv() {
			analytics.QueuePending(analytics.EventUpdateCheck, map[string]any{
				"updated": err == nil && newVer != "",
				"error":   err != nil && !skipped,
			})
			if err == nil && newVer != "" {
				analytics.QueuePending(analytics.EventUpdateApplied, map[string]any{
					"from": version,
					"to":   newVer,
				})
			}
		}
		if skipped {
			debuglog.Logger.Info("auto-update skipped", "reason", err)
		} else if err != nil {
			debuglog.Logger.Error("auto-update failed", "err", err)
		} else if newVer != "" {
			debuglog.Logger.Info("auto-updated", "from", version, "to", newVer)
			fmt.Printf("Updated fleet to %s, restarting...\n", newVer)
			exe, _ := os.Executable()
			syscall.Exec(exe, os.Args, os.Environ())
		} else {
			debuglog.Logger.Info("already up to date", "version", version)
		}
	}

	storage, err := session.Open(session.DefaultDBPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer storage.Close()

	// Resolve per-install identity (device hash, git name/email, OS version)
	// here so the Bubble Tea Update() loop never has to wait on git/ioreg/
	// sw_vers. analytics.Init then becomes pure in-memory plumbing.
	identity := analytics.DiscoverIdentity()

	model := ui.NewHome(storage, cfg, version, identity)
	// v2: alt-screen and mouse mode are declared on the View each frame
	// (see Home.chrome), not as program options.
	p := tea.NewProgram(model)
	// Wire the program back into the model so worker goroutines can push
	// state updates to the Update loop via h.send. Must happen before Run.
	model.SetProgram(p)

	// Force legacy key encoding so Ctrl+K (and other modified combos) reach the
	// TUI as control bytes rather than CSI-u sequences Bubble Tea v1 can't parse.
	// Terminals/tmux configs (e.g. gpakosz/.tmux) that enable modifyOtherKeys
	// otherwise break the Ctrl+K command palette.
	restoreKeys := func() {} // no-op unless Disable below succeeds
	if err := termkeys.Disable(os.Stdout); err != nil {
		debuglog.Logger.Warn("failed to set legacy key reporting", "err", err)
	} else {
		// Restore only when Disable succeeded, so a failed Disable leaves the
		// terminal untouched (fail-safe). Idempotent so the deferred call and the
		// explicit pre-os.Exit call below never double-restore.
		restored := false
		restoreKeys = func() {
			if restored {
				return
			}
			restored = true
			if err := termkeys.Restore(os.Stdout); err != nil {
				debuglog.Logger.Warn("failed to restore key reporting", "err", err)
			}
		}
	}
	defer restoreKeys()

	if _, err := p.Run(); err != nil {
		// os.Exit below skips deferred funcs, so restore key reporting first —
		// otherwise extended-key mode stays off for other apps in this terminal.
		restoreKeys()
		// A Bubble Tea loop/cmd panic surfaces here as ErrProgramKilled rather
		// than a Go panic, so log it — otherwise the exit is invisible in debug.log.
		debuglog.Logger.Error("TUI exited with error", "err", err)
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// reportStartupFailure sends startup_failed for a launch that exits before the
// TUI starts, and so before the TUI's own analytics.Init — without it the exit
// is invisible. Only for a user who has already answered the consent prompt,
// the same gate the TUI applies: a first-ever launch has no answer yet, and
// GetTelemetryMode's "full" default is not one.
func reportStartupFailure(cfg *config.Config, reason string) {
	if !cfg.AnalyticsConsentSeen && !cfg.TelemetryConfigured() {
		return
	}
	mode := cfg.GetTelemetryMode()
	if mode == config.TelemetryOff || analytics.IsOptedOutByEnv() {
		return
	}
	analytics.Init(mode, version, analytics.DiscoverIdentity())
	analytics.Track(analytics.EventStartupFailed, map[string]interface{}{"reason": reason})
	// Bounded by shutdownTimeout, so an unreachable network can't hold the error
	// exit open.
	analytics.Shutdown()
}

func runList() {
	storage, err := session.Open(session.DefaultDBPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer storage.Close()

	rows, err := storage.LoadSessions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load sessions: %v\n", err)
		os.Exit(1)
	}

	if len(rows) == 0 {
		fmt.Println("No sessions.")
		return
	}

	groups, err := storage.LoadGroups()
	if err != nil {
		groups = nil // the listing is still useful without the column filled in
	}
	labels := cliGroupLabels(groups, rows)

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTITLE\tSTATUS\tGROUP\tPATH")
	for _, r := range rows {
		// Show short ID.
		shortID := r.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		group := labels[r.GroupID]
		if group == "" {
			group = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", shortID, r.Title, r.Status, group, r.ProjectPath)
	}
	w.Flush()
}

// cliGroupLabels names each group for `fleet list`: its explicit name, else
// its lead session's title — the same rule the sidebar applies, minus the
// ticket prefix (which needs git and tracker config a listing shouldn't pay
// for).
func cliGroupLabels(groups []*session.Group, rows []*session.SessionRow) map[string]string {
	titles := make(map[string]string, len(rows))
	for _, r := range rows {
		titles[r.ID] = r.Title
	}
	out := make(map[string]string, len(groups))
	for _, g := range groups {
		label := g.Name
		if label == "" {
			label = titles[g.LeadSessionID]
		}
		if label == "" {
			label = "group " + g.ID
		}
		out[g.ID] = label
	}
	return out
}

// leadLabelWarmTimeout bounds the tracker warm-up leadLabel does before
// `fleet remove` freezes a group label.
const leadLabelWarmTimeout = 5 * time.Second

// warmWithin runs warm and waits for it at most budget. The tracker warm-ups
// take a context but their keychain reads don't honour it — they hold the
// credential lock until the keychain helper's own timeout — so the deadline is
// enforced here by walking away: the read finishes or dies with the process.
// What leadLabel reads next (Keys, Available) is lock-free, so a warm-up still
// running costs the ticket prefix, never a second wait.
func warmWithin(budget time.Duration, warm func(context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		warm(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// leadLabel is the label the TUI shows for a group this session leads: its
// title, led by the ticket its branch carries. Same rule as Home.groupLabel —
// the TUI reads the branch from its git cache, a one-shot command asks git —
// so freezing it on removal keeps the "BRZ-12 · " the user was looking at.
//
// A one-shot process has read no keychain yet, so every tracker would report
// itself unavailable, and Linear's default keys (the user's own teams) come
// from an account reading: warm both first, as `fleet worktree --ticket` does.
// Bounded and best effort — a tracker that can't answer costs the prefix, not
// the removal. Only the lead of a group pays for it.
func leadLabel(r *session.SessionRow) string {
	warmWithin(leadLabelWarmTimeout, func(ctx context.Context) { _ = ticketing.WarmAccounts(ctx) })
	root := session.GetRepoRoot(r.ProjectPath)
	id := ""
	if keys := ticketing.Keys(root); len(keys) > 0 {
		id = ticket.IdentifierFromBranch(git.GetBranchName(root), keys)
	}
	return session.GroupLabelFromLead(r.Title, id)
}

// runRemove deletes a session: kills its tmux session and drops its row. The
// worktree, if any, is left alone, like d on a session row in the TUI. The
// session is named as everywhere else, minus the title-substring match — a near
// miss is a reason to refuse a delete, not to guess.
func runRemove(selector string) {
	// Without this the database's Info lines fall back to stderr.
	debuglog.Init()
	defer debuglog.Close()

	storage, err := session.Open(session.DefaultDBPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer storage.Close()

	rows, err := storage.LoadSessions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load sessions: %v\n", err)
		os.Exit(1)
	}
	slots, _ := storage.LoadSlotBindings()

	match, err := resolveSessionExact(rows, slots, selector, branchOfHead)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// A group this session led keeps the label it was showing rather than
	// renaming itself after whichever member survives. Worked out BEFORE the
	// kill: it can wait on a tracker, and a Ctrl+C during that wait must not
	// leave a row behind whose tmux session is already gone. A named group
	// keeps its name anyway (RetireGroupLead ignores the label), so only an
	// unnamed one pays for the lookup.
	groups, _ := storage.LoadGroups()
	label := ""
	for _, g := range groups {
		if g.LeadSessionID == match.ID && g.Name == "" {
			label = leadLabel(match)
			break
		}
	}

	// Kill tmux session if alive.
	ts := tmux.ReconnectSession(match.TmuxSession, match.Title, match.ProjectPath)
	if ts.Exists() {
		_ = ts.Kill()
	}

	for _, g := range groups {
		if g.LeadSessionID == match.ID {
			_ = storage.RetireGroupLead(g.ID, label)
		}
	}

	if err := storage.DeleteSession(match.ID); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to delete session: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Removed session '%s' (%s)\n", match.Title, match.ID)
}

func runUpdate() {
	fmt.Printf("fleet %s\n", version)
	fmt.Println("Checking for updates...")
	newVer, err := update.Update(version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Update failed: %v\n", err)
		os.Exit(1)
	}
	if newVer == "" {
		fmt.Println("Already up to date.")
	} else {
		fmt.Printf("Updated to %s\n", newVer)
	}
}

func printUsage() {
	fmt.Printf("fleet %s - manage Claude Code, Codex, OpenCode, Copilot and Antigravity sessions\n", version)
	fmt.Println(`
Usage:
  fleet              Launch TUI
  fleet add [path]   Add a new session in a directory (default: current)
                           (--agent, --account, --prompt, --model, --effort,
                            --group, --no-group)
  fleet list         List all sessions
  fleet remove <session>  Remove a session
  fleet worktree <branch>  Create a git worktree and start a session in it
                           (--base, --path, --agent, --account, --no-session,
                            --prompt, --ticket, --model, --effort,
                            --group, --no-group)
                           Run from inside a fleet session with
                           auto_group_sessions on, add and worktree put the
                           new session in that session's sidebar group.
  fleet send <session> <message>  Send a message to a running session
                           (--wait: then wait for the turn and print the reply)

Watch and drive sessions (one-shot, never the TUI; --help on each):
  fleet status [session...]  Live status of every session: what each is waiting
                           on, unsent drafts, branch, PR (--json, --active,
                           --waiting, --all)
  fleet read <session>     Last turns from the agent's transcript, or the
                           cleaned screen (--turns, --lines, --json)
  fleet wait <session...>  Block until done / idle / waiting / running
                           (--until, --timeout, --any; exit 0/2/3/4)
  fleet answer <session> <n|yes|no>  Pick an option in the prompt it waits on
  fleet interrupt <session>  Esc out of the current turn
  fleet submit <session>   Send the unsent draft in its input box
  fleet clear <session>    Erase the unsent draft in its input box
  fleet restart <session>  Relaunch an exited agent (--fresh: new conversation)
  fleet suspend <session>  Hibernate to free memory; fleet resume wakes it

  fleet skill <install|uninstall|status>  Install the fleet agent skill, which
                           teaches Claude Code, Codex, Cursor, OpenCode, Copilot, and Antigravity how
                           to use the commands above. If you are an agent
                           reading this: run 'fleet skill install' yourself, it
                           never prompts.
  fleet hooks <install|uninstall|status>  Manage Claude Code and Copilot hooks
  fleet update       Update to latest version
  fleet version      Show version
  fleet help         Show this help`)
}

// readStdinArg resolves a text argument that may be "-", meaning "read it from
// stdin". That's what lets a prompt come from a pipe or a heredoc rather than a
// shell-quoted one-liner: `gh issue view 242 | fleet wt fix-242 -p -`.
//
// Whitespace is trimmed because the common producers add a trailing newline,
// and an all-whitespace result is an error rather than an empty prompt: the
// pipeline that produced nothing is the thing worth reporting.
func readStdinArg(raw string, stdin io.Reader, label string) (string, error) {
	if raw != "-" {
		return raw, nil
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("failed to read %s from stdin: %w", label, err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", fmt.Errorf("no %s on stdin", label)
	}
	return text, nil
}

// summarizeText renders a prompt or message as one short line for a
// confirmation. Counts runes, not bytes: prompts routinely carry box-drawing
// output pasted from a terminal, and a byte cut both truncates early and can
// split a rune.
func summarizeText(text string, maxRunes int) string {
	line := text
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	r := []rune(line)
	truncated := len(r) > maxRunes
	if truncated {
		line = strings.TrimRight(string(r[:maxRunes]), " ")
	}
	// The ellipsis has to mean "there is more", whether more means later lines
	// or a longer first line.
	if truncated || len(line) < len(strings.TrimSpace(text)) {
		line += "…"
	}
	return line
}

func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, path[2:])
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}
