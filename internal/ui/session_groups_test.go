package ui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/brizzai/fleet/internal/session"
	"github.com/charmbracelet/x/ansi"
)

func localOrigin(repo string) string { return "local:" + filepath.Base(repo) }

func groupedSession(t *testing.T, title, path, group string) *session.Session {
	t.Helper()
	s := session.NewSession(title, path)
	s.SetGroupID(group)
	return s
}

// countSessionRows counts how many rows show session s.
func countSessionRows(items []SidebarItem, s *session.Session) int {
	n := 0
	for _, it := range items {
		if it.Session != nil && it.Session.ID == s.ID {
			n++
		}
	}
	return n
}

// A grouped session lives only in its group's section (one row per session),
// the group sits above a "repos" divider, and a pin whose only sessions are
// grouped doesn't come back at the top level as an empty ghost.
func TestBuildFlatItemsGroupsSessionsAboveTheRepos(t *testing.T) {
	lead := groupedSession(t, "lead", "/r/svc-a", "g1")
	child := groupedSession(t, "child", "/r/svc-b", "g1")
	loose := session.NewSession("loose", "/r/svc-a")
	pinned := map[string]bool{"/r/svc-a": true, "/r/svc-b": true, "/r/svc-c": true}

	items := BuildFlatItems([]*session.Session{lead, child, loose}, nil,
		[]SidebarGroup{{ID: "g1", Label: "BRZ-12 · fix login"}},
		map[string]bool{}, "", pinned, nil, nil, time.Time{}, localOrigin, nil)

	if !items[0].IsGroupHeader || items[0].GroupLabel != "BRZ-12 · fix login" || items[0].SessionCount != 2 {
		t.Fatalf("first row = %+v, want the group header holding 2 sessions", items[0])
	}
	for _, s := range []*session.Session{lead, child, loose} {
		if n := countSessionRows(items, s); n != 1 {
			t.Fatalf("%s renders %d times, want exactly once", s.Title, n)
		}
	}

	divider := -1
	for i, it := range items {
		if it.IsSpacer && it.Divider == "repos" {
			divider = i
		}
	}
	if divider < 0 {
		t.Fatal("no repos divider between the groups and the origin trees")
	}
	for i, it := range items {
		inGroup := i < divider
		if it.IsSpacer {
			continue
		}
		if inGroup && !it.IsGroupHeader && (it.GroupID != "g1" || it.Depth != 1) {
			t.Fatalf("row %d inside the group has GroupID=%q Depth=%d", i, it.GroupID, it.Depth)
		}
		if !inGroup && (it.GroupID != "" || it.Depth != 0) {
			t.Fatalf("top-level row %d carries GroupID=%q Depth=%d", i, it.GroupID, it.Depth)
		}
		if it.Session == lead || it.Session == child {
			if !inGroup {
				t.Fatalf("grouped session %s rendered at the top level", it.Session.Title)
			}
		}
	}

	var top []string
	for _, it := range items[divider:] {
		if it.IsCheckoutHeader {
			top = append(top, it.RepoPath)
		}
	}
	if strings.Join(top, ",") != "/r/svc-a,/r/svc-c" {
		t.Fatalf("top-level checkouts = %v, want svc-a (has an ungrouped session) and svc-c (pin), not the grouped-only svc-b", top)
	}
}

// With no groups the sidebar is exactly what it was: no divider, no depth.
func TestBuildFlatItemsWithoutGroupsIsUnchanged(t *testing.T) {
	// A dangling id (its group dissolved) renders at the top level too.
	s := groupedSession(t, "orphan", "/r/svc-a", "gone")
	items := BuildFlatItems([]*session.Session{s}, nil, nil, map[string]bool{}, "", nil, nil, nil, time.Time{}, localOrigin, nil)
	for _, it := range items {
		if it.IsGroupHeader || it.Divider != "" || it.Depth != 0 || it.GroupID != "" {
			t.Fatalf("ungrouped sidebar grew group structure: %+v", it)
		}
	}
	if countSessionRows(items, s) != 1 {
		t.Fatal("session with a dangling group id disappeared")
	}
}

// Folding a checkout inside a group must not fold the same checkout at the
// top level — the keys are scoped by group.
func TestGroupFoldKeysAreScoped(t *testing.T) {
	grouped := groupedSession(t, "grouped", "/r/svc-a", "g1")
	loose := session.NewSession("loose", "/r/svc-a")
	expanded := map[string]bool{scopedKey("g1", "/r/svc-a"): false}
	items := BuildFlatItems([]*session.Session{grouped, loose}, nil, []SidebarGroup{{ID: "g1", Label: "g"}},
		expanded, "", nil, nil, nil, time.Time{}, localOrigin, nil)
	if countSessionRows(items, grouped) != 0 {
		t.Fatal("folded checkout inside the group still shows its session")
	}
	if countSessionRows(items, loose) != 1 {
		t.Fatal("folding the group's copy of the checkout folded the top-level one too")
	}

	// And the group's own key folds the whole section.
	items = BuildFlatItems([]*session.Session{grouped}, nil, []SidebarGroup{{ID: "g1", Label: "g"}},
		map[string]bool{GroupExpandKey("g1"): false}, "", nil, nil, nil, time.Time{}, localOrigin, nil)
	if len(items) != 1 || !items[0].IsGroupHeader || items[0].Expanded {
		t.Fatalf("collapsed group rendered %d rows, want just its header", len(items))
	}
}

func TestGroupSnoozeMutesOnlyItsMembers(t *testing.T) {
	grouped := groupedSession(t, "grouped", "/r/svc-a", "g1")
	loose := session.NewSession("loose", "/r/svc-a")
	now := time.Now()
	snoozes := map[string]time.Time{GroupExpandKey("g1"): now.Add(time.Hour)}
	if !snoozeState(grouped, "g1", "local:svc-a", "/r/svc-a", snoozes, now).Muted {
		t.Fatal("group snooze didn't mute its member")
	}
	if snoozeState(loose, "", "local:svc-a", "/r/svc-a", snoozes, now).Muted {
		t.Fatal("group snooze muted a session outside the group")
	}
	// A checkout snoozed inside the group stays scoped there too.
	snoozes = map[string]time.Time{scopedKey("g1", "/r/svc-a"): now.Add(time.Hour)}
	if snoozeState(loose, "", "local:svc-a", "/r/svc-a", snoozes, now).Muted {
		t.Fatal("snoozing the group's copy of a checkout muted the top-level one")
	}
}

func TestIsCheckoutExpandKey(t *testing.T) {
	for key, want := range map[string]bool{
		"/r/svc-a":                     true,
		"origin:github.com/a/b":        false,
		"group:g1":                     false,
		"group:g1|/r/svc-a":            true,
		"group:g1|origin:local:svc-a":  false,
		scopedKey("g1", "/r/a|weird"):  true,
		scopedKey("", "origin:x"):      false,
		scopedKey("g1", "origin:a|b"):  false,
		scopedKey("g1", "/r/svc-b/x"):  true,
		GroupExpandKey("abc-12345678"): false,
	} {
		if got := isCheckoutExpandKey(key); got != want {
			t.Errorf("isCheckoutExpandKey(%q) = %v, want %v", key, got, want)
		}
	}
}

// The parent is a session this TUI already holds; a `fleet wt` child run from
// its pane moves it into a new group in SQLite. Adoption never revisits known
// rows, so the group sync is what moves it on screen.
func TestGroupSyncMovesAKnownParentIntoItsNewGroup(t *testing.T) {
	h := adoptTestHome(t)
	row := storeSession(t, h, "parent", "/tmp/grp-parent")
	h.handleAdoptSessions(adoptSessionsMsg{sessions: []*session.Session{session.FromRow(row)}})
	h.cursor = (contextMenuTarget{sessionID: row.ID}).find(h.flatItems)
	if h.cursor < 0 {
		t.Fatal("adopted parent not in the sidebar")
	}

	// What `fleet wt` does from inside the parent's pane.
	gid, created, ok, err := h.storage.JoinLeadGroup(row.ID, "", time.Now())
	if err != nil || !ok || !created {
		t.Fatalf("JoinLeadGroup: %v ok=%v created=%v", err, ok, created)
	}

	sync := func() groupSyncMsg {
		rows, _ := h.storage.LoadSessions()
		groups, _ := h.storage.LoadGroups()
		return groupSyncMsg{gen: h.groupGen.Load(), membership: session.SessionGroupIDs(rows), groups: groups}
	}

	// A reply read before a local change landed is dropped, not applied.
	stale := sync()
	h.markGroupsChanged()
	h.handleGroupSync(stale)
	if h.sessionByID[row.ID].GroupID() != "" {
		t.Fatal("a stale sync reply was applied")
	}

	h.handleGroupSync(sync())
	if got := h.sessionByID[row.ID].GroupID(); got != gid {
		t.Fatalf("parent group = %q, want %q", got, gid)
	}
	if len(h.flatItems) == 0 || !h.flatItems[0].IsGroupHeader || h.flatItems[0].GroupLabel != "parent" {
		t.Fatalf("sidebar doesn't lead with the parent's group: %+v", h.flatItems)
	}
	if got := h.flatItems[h.cursor]; got.Session == nil || got.Session.ID != row.ID {
		t.Fatalf("cursor didn't follow the parent into its group: %+v", got)
	}
}

func TestGroupLabelPrecedence(t *testing.T) {
	h := adoptTestHome(t)
	lead := session.NewSession("Fix the login flow", "/tmp/grp-label")
	h.sessions = []*session.Session{lead}
	h.rebuildSessionMap()

	if got := h.groupLabel(&session.Group{ID: "g", Name: "BRZ-12"}); got != "BRZ-12" {
		t.Fatalf("named group label = %q", got)
	}
	if got := h.groupLabel(&session.Group{ID: "g", LeadSessionID: lead.ID}); got != "Fix the login flow" {
		t.Fatalf("lead-derived label = %q", got)
	}
	lead.SetGroupID("g")
	if got := h.groupLabel(&session.Group{ID: "g"}); got != "group · 1 session" {
		t.Fatalf("leaderless label = %q", got)
	}
}

// A header delete never reaches past the tree it was pressed in: the top-level
// checkout header leaves the grouped session in the same checkout alone, and
// keeps the directory that session still runs in.
func TestHeaderDeleteStaysInItsScope(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now()}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}

	grouped := groupedSession(t, "grouped", "/tmp/grp-scope", "g1")
	loose := session.NewSession("loose", "/tmp/grp-scope")
	for _, s := range []*session.Session{grouped, loose} {
		if err := h.storage.SaveSession(s.ToRow()); err != nil {
			t.Fatal(err)
		}
	}
	h.sessions = []*session.Session{grouped, loose}
	h.rebuildSessionMap()

	h.deferDeleteRepo(repoDeleteMsg{repoPath: session.GetRepoRoot(loose.ProjectPath), destroyWorkspace: true, scope: ""})

	if _, ok := h.sessionByID[grouped.ID]; !ok {
		t.Fatal("top-level delete removed a grouped session")
	}
	if _, ok := h.sessionByID[loose.ID]; ok {
		t.Fatal("top-level delete left its own session")
	}
	if len(h.pendingDeletes) != 1 || h.pendingDeletes[0].DestroyWS {
		t.Fatalf("pending = %+v, want one delete that keeps the directory", h.pendingDeletes)
	}

	// Undo restores it, and the empty-group collector leaves a group alone
	// while an undoable delete still points at it.
	h.undoDelete()
	if _, ok := h.sessionByID[loose.ID]; !ok {
		t.Fatal("undo didn't restore the session")
	}
}

// A worktree being created from a checkout uses that directory until `git
// worktree add` returns. Its phantom renders in the group the new session will
// join, so a top-level delete of the checkout can't see it and must not remove
// the directory from under it. A phantom in the delete's own scope is visible
// under the header, so it doesn't hold the directory (unchanged behaviour).
func TestHeaderDeleteKeepsACheckoutAnotherScopeIsCreatingFrom(t *testing.T) {
	for _, tc := range []struct {
		name        string
		phantomIn   string
		wantDestroy bool
	}{
		{"phantom in another group", "g1", false},
		{"phantom in the same scope", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := adoptTestHome(t)
			g := &session.Group{ID: "g1", CreatedAt: time.Now()}
			if err := h.storage.CreateGroup(g); err != nil {
				t.Fatal(err)
			}
			h.sessionGroups = []*session.Group{g}

			loose := session.NewSession("loose", "/tmp/grp-pending")
			if err := h.storage.SaveSession(loose.ToRow()); err != nil {
				t.Fatal(err)
			}
			h.sessions = []*session.Session{loose}
			h.rebuildSessionMap()
			repo := session.GetRepoRoot(loose.ProjectPath)
			h.pendingWorkspaces = []*PendingWorkspace{{ID: "pending-1", Name: "feat", RepoPath: repo, GroupID: tc.phantomIn}}

			h.deferDeleteRepo(repoDeleteMsg{repoPath: repo, destroyWorkspace: true, scope: ""})

			if len(h.pendingDeletes) != 1 || h.pendingDeletes[0].DestroyWS != tc.wantDestroy {
				t.Fatalf("pending = %+v, want one delete with DestroyWS=%v", h.pendingDeletes, tc.wantDestroy)
			}
		})
	}
}

// The group delete force-removes its worktrees, and the cached dirty flag can be
// minutes old for an idle member — so, like the origin forget, its async scan
// must run a live `git status` and warn about what the cache missed.
func TestGroupDeleteScanChecksForUncommittedChangesLive(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now()}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}

	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "edit.txt"), []byte("unsaved work"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := groupedSession(t, "member", dir, "g1")
	h.sessions = []*session.Session{s}
	h.rebuildSessionMap()
	repo := session.GetRepoRoot(dir)
	// Removal goes ahead for a checkout flagged as a failed removal, which
	// stands in for "a worktree" without building a linked worktree here.
	h.failedWorktreeRemovals[repo] = true

	cmd := h.confirmDeleteGroup(SidebarItem{IsGroupHeader: true, GroupID: "g1", GroupLabel: "work"})
	if cmd == nil {
		t.Fatal("no scan started for a group that removes a worktree")
	}
	msg, ok := cmd().(worktreeHoldersScannedMsg)
	if !ok {
		t.Fatalf("scan returned %T", cmd())
	}
	if !strings.Contains(msg.dirtyPrefix, "Uncommitted changes") {
		t.Fatalf("live dirty check missing from the scan: %q", msg.dirtyPrefix)
	}
}

func TestEmptyGroupSurvivesItsUndoWindow(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now().Add(-time.Hour)}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}
	only := groupedSession(t, "only", "/tmp/grp-undo", "g1")
	if err := h.storage.SaveSession(only.ToRow()); err != nil {
		t.Fatal(err)
	}
	h.sessions = []*session.Session{only}
	h.rebuildSessionMap()

	h.deferDelete(sessionDeleteMsg{id: only.ID})
	h.collectEmptyGroups()
	if h.groupByID("g1") == nil {
		t.Fatal("group collected while its last member's delete was still undoable")
	}
	h.undoDelete()
	if got := h.sessionByID[only.ID]; got == nil || got.GroupID() != "g1" {
		t.Fatal("undo didn't restore the session into its group")
	}

	// Once nothing references it, it goes.
	h.deferDelete(sessionDeleteMsg{id: only.ID})
	h.pendingDeletes = nil
	h.collectEmptyGroups()
	if h.groupByID("g1") != nil {
		t.Fatal("empty group outlived its last member")
	}
}

// A group-scoped delete takes the checkout's rows out of the group, so the
// snooze the group kept for that checkout must go too — not linger to mute
// the next session it gets there. The top-level row's own snooze is untouched.
func TestGroupScopedDeleteForgetsItsScopedSnooze(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now()}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}
	grouped := groupedSession(t, "grouped", "/tmp/grp-snooze", "g1")
	if err := h.storage.SaveSession(grouped.ToRow()); err != nil {
		t.Fatal(err)
	}
	h.sessions = []*session.Session{grouped}
	h.rebuildSessionMap()
	repo := session.GetRepoRoot(grouped.ProjectPath)
	until := time.Now().Add(time.Hour)
	h.groupSnooze[scopedKey("g1", repo)] = until
	h.groupSnooze[repo] = until

	h.deferDeleteRepo(repoDeleteMsg{repoPath: repo, scope: "g1"})

	if _, ok := h.groupSnooze[scopedKey("g1", repo)]; ok {
		t.Fatal("the group's snooze for the deleted checkout outlived it")
	}
	if _, ok := h.groupSnooze[repo]; !ok {
		t.Fatal("a group-scoped delete cleared the top-level row's snooze")
	}
}

// The same holds however the checkout's last session leaves the group: deleted
// from its own row (whose delete carries no scope) or moved out. While another
// session of that checkout is still in the group, its snooze stays.
func TestScopedSnoozeGoesWithTheCheckoutsLastSession(t *testing.T) {
	setup := func(t *testing.T, n int) (*Home, []*session.Session, string) {
		h := adoptTestHome(t)
		g := &session.Group{ID: "g1", CreatedAt: time.Now()}
		if err := h.storage.CreateGroup(g); err != nil {
			t.Fatal(err)
		}
		h.sessionGroups = []*session.Group{g}
		var ss []*session.Session
		for i := 0; i < n; i++ {
			s := groupedSession(t, "member", "/tmp/grp-snooze-row", "g1")
			if err := h.storage.SaveSession(s.ToRow()); err != nil {
				t.Fatal(err)
			}
			ss = append(ss, s)
		}
		h.sessions = ss
		h.rebuildSessionMap()
		repo := session.GetRepoRoot(ss[0].ProjectPath)
		h.groupSnooze[scopedKey("g1", repo)] = time.Now().Add(time.Hour)
		return h, ss, repo
	}
	snoozed := func(h *Home, repo string) bool {
		_, ok := h.groupSnooze[scopedKey("g1", repo)]
		return ok
	}

	t.Run("row delete of the last one", func(t *testing.T) {
		h, ss, repo := setup(t, 1)
		h.deferDelete(sessionDeleteMsg{id: ss[0].ID})
		if snoozed(h, repo) {
			t.Fatal("the group's snooze outlived the checkout's last session in it")
		}
	})
	t.Run("row delete with one left", func(t *testing.T) {
		h, ss, repo := setup(t, 2)
		h.deferDelete(sessionDeleteMsg{id: ss[0].ID})
		if !snoozed(h, repo) {
			t.Fatal("cleared the snooze of a checkout still in the group")
		}
	})
	t.Run("moved out", func(t *testing.T) {
		h, ss, repo := setup(t, 1)
		h.rebuildFlatItems()
		h.cursor = (contextMenuTarget{sessionID: ss[0].ID}).find(h.flatItems)
		h.moveSessionToGroup("")
		if snoozed(h, repo) {
			t.Fatal("the group's snooze outlived the checkout moving out of it")
		}
	})
}

// A rebuild before the startup warm-up finishes memoizes a checkout's tracker
// keys as none. The warm-up finishing must drop that memo, or group headers go
// without their ticket prefix for the rest of the session.
func TestTicketWarmUpDropsMemoizedKeys(t *testing.T) {
	h := adoptTestHome(t)
	h.sessionGroups = []*session.Group{{ID: "g1"}}
	h.ticketKeysByRepo = map[string][]string{"/tmp/grp-keys": nil}

	h.Update(ticketsWarmedMsg{})

	if _, cached := h.ticketKeysByRepo["/tmp/grp-keys"]; cached {
		t.Fatal("keys memoized before the warm-up survived it")
	}
}

// The breadcrumb shortens a long group label; cutting it by bytes split the
// two-byte "·" a ticket-prefixed label carries into invalid UTF-8.
func TestBreadcrumbTruncatesGroupLabelByWidth(t *testing.T) {
	h := adoptTestHome(t)
	label := strings.Repeat("a", 27) + " · " + "investigation" // "·" is bytes 28-29: a cut at 29 splits it
	h.flatItems = []SidebarItem{{IsGroupHeader: true, GroupID: "g1", GroupLabel: label}}
	h.cursor = 0
	out := ansi.Strip(h.cursorBreadcrumb(nil))
	if !utf8.ValidString(out) {
		t.Fatalf("breadcrumb is not valid UTF-8: %q", out)
	}
	if !strings.Contains(out, "…") {
		t.Fatalf("long group label not shortened: %q", out)
	}
}

// Another process can move a session this TUI holds into a group (a child
// launch moves its parent), and memory hears of it only on the next sync. A
// delete in that gap must not undo into the old membership.
func TestUndoRestoresTheStoredGroup(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now()}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}
	parent := session.NewSession("parent", "/tmp/grp-undo-stale")
	h.sessions = []*session.Session{parent}
	h.rebuildSessionMap()
	// What the child's launch wrote; memory still says ungrouped.
	stored := parent.ToRow()
	stored.GroupID = "g1"
	if err := h.storage.SaveSession(stored); err != nil {
		t.Fatal(err)
	}

	h.deferDelete(sessionDeleteMsg{id: parent.ID})
	h.undoDelete()

	if got, ok := h.storedGroupID(parent.ID); !ok || got != "g1" {
		t.Fatalf("undo restored group %q (found=%v), want g1", got, ok)
	}
}

// The destroy is decided when the delete is queued, five seconds before it
// runs. A checkout something still uses by then stays on disk: a session row
// another fleet process wrote that this TUI hasn't adopted, or a worktree
// creation running from it.
func TestDeferredDestroyRechecksTheCheckout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *Home, dir string)
	}{
		{"an unadopted session row", func(h *Home, dir string) { storeSession(t, h, "cli child", dir) }},
		{"a worktree creation from it", func(h *Home, dir string) {
			h.pendingWorkspaces = []*PendingWorkspace{{ID: "pending-1", Name: "feat", RepoPath: session.GetRepoRoot(dir)}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := adoptTestHome(t)
			dir := t.TempDir()
			repo := session.GetRepoRoot(dir)
			tc.setup(h, dir)
			pd := PendingDelete{
				Nonce:         "n1",
				Session:       session.NewSession("deleted", dir),
				RepoPath:      repo,
				DestroyWS:     true,
				WorkspaceName: filepath.Base(dir),
			}
			h.pendingDeletes = []PendingDelete{pd}

			_, cmd := h.handlePendingDeleteExpire(pendingDeleteExpireMsg{nonce: "n1"})
			if cmd == nil {
				t.Fatal("no cleanup scheduled")
			}
			done, ok := cmd().(deleteCleanupDoneMsg)
			if !ok {
				t.Fatalf("cleanup returned %T", cmd())
			}
			if done.destroyAttempted {
				t.Fatal("removed a checkout that is still in use")
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("checkout gone: %v", err)
			}
		})
	}
}

// A create bound for a group has no row in it until it saves one: the
// collector must leave the group alone while the worktree is being made and
// while the session is starting, or that session launches ungrouped.
func TestEmptyGroupSurvivesACreateInFlight(t *testing.T) {
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now().Add(-time.Hour)}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}

	// The worktree is still being created.
	h.pendingWorkspaces = []*PendingWorkspace{{ID: "pending-1", Name: "feat", RepoPath: "/tmp/grp-inflight", GroupID: "g1"}}
	h.collectEmptyGroups()
	if h.groupByID("g1") == nil {
		t.Fatal("group collected under its Creating… phantom")
	}
	h.pendingWorkspaces = nil

	// The session is starting: dispatched, not yet saved. The command is
	// built but never run, so no tmux session is made.
	if cmd := h.startSessionCmd(sessionCreateMsg{title: "feat", path: "/tmp/grp-inflight", group: "g1", groupSet: true}); cmd == nil {
		t.Fatal("no start command")
	}
	h.collectEmptyGroups()
	if h.groupByID("g1") == nil {
		t.Fatal("group collected while a session bound for it was starting")
	}

	// The start fails: the hold ends with it, and the empty group goes.
	h.handleSessionCreateResult(sessionCreateResultMsg{err: errors.New("tmux refused"), group: "g1"})
	h.collectEmptyGroups()
	if h.groupByID("g1") != nil {
		t.Fatal("empty group outlived the failed start that held it")
	}
}

// Creation follows the cursor's group, and the captured group applies to
// exactly one create.
func TestCreateGroupIsConsumedOnce(t *testing.T) {
	h := adoptTestHome(t)
	h.sessionGroups = []*session.Group{{ID: "g1"}}
	h.flatItems = []SidebarItem{{IsRepoHeader: true, IsGroupHeader: true, GroupID: "g1", GroupLabel: "g"}}
	h.cursor = 0
	h.beginCreate()
	if got := h.takeCreateGroup(); got != "g1" {
		t.Fatalf("first create got %q, want g1", got)
	}
	if got := h.takeCreateGroup(); got != "" {
		t.Fatalf("second create got %q, want nothing", got)
	}
}

// Every row of the group header's menu and of the move picker must be handled
// by dispatchCommand, or it is a dead click.
func TestGroupMenusAreDispatchable(t *testing.T) {
	known := dispatchCommandIDs(t)
	h := menuHome(SidebarItem{IsRepoHeader: true, IsGroupHeader: true, GroupID: "g1", GroupLabel: "g"})
	_, items := h.buildContextMenuItems()
	if len(items) == 0 {
		t.Fatal("group header has no menu")
	}
	for _, it := range items {
		if !known[it.ID] {
			t.Errorf("group menu entry %q emits unhandled id %q", it.Label, it.ID)
		}
	}

	s := session.NewSession("s", "/tmp/grp-menu")
	h = menuHome(sessionRow(s), s)
	h.sessionGroups = []*session.Group{{ID: "g1", Name: "one"}}
	h.rebuildSessionMap()
	h.contextMenu = NewContextMenuDialog()
	h.openGroupPicker()
	for _, it := range h.contextMenu.items {
		if strings.HasPrefix(it.ID, moveToGroupPrefix) {
			continue // handled ahead of the switch, by prefix
		}
		if !known[it.ID] {
			t.Errorf("move picker entry %q emits unhandled id %q", it.Label, it.ID)
		}
	}
}

// Expand All / Collapse All force-write every key the sidebar could render.
// Inside a group those are the group's own key and the group-scoped origin and
// checkout keys — the top-level ones fold nothing there.
func TestAllExpandKeysReachIntoGroups(t *testing.T) {
	h := adoptTestHome(t)
	h.sessionGroups = []*session.Group{{ID: "g1"}}
	grouped := groupedSession(t, "grouped", "/tmp/grp-expand-a", "g1")
	loose := session.NewSession("loose", "/tmp/grp-expand-b")
	h.sessions = []*session.Session{grouped, loose}
	h.rebuildSessionMap()

	keys := map[string]bool{}
	for _, k := range h.allExpandKeys() {
		keys[k] = true
	}
	groupedRepo := session.GetRepoRoot(grouped.ProjectPath)
	looseRepo := session.GetRepoRoot(loose.ProjectPath)
	for _, want := range []string{
		GroupExpandKey("g1"),
		scopedKey("g1", groupedRepo),
		scopedKey("g1", OriginExpandKey(h.originOf(groupedRepo))),
		looseRepo,
		OriginExpandKey(h.originOf(looseRepo)),
	} {
		if !keys[want] {
			t.Errorf("allExpandKeys is missing %q (got %v)", want, keys)
		}
	}
	if keys[groupedRepo] {
		t.Errorf("a checkout that only renders inside a group got a top-level key")
	}
}

// At the narrowest supported layout the `n` dialog's title line, group label
// included, must stay inside the box rather than wrap past its edge.
// Both create dialogs name the group on their title line; neither may push
// that line past the box. At 49 columns the worktree dialog's title alone
// ("New Worktree — api-server") leaves 3 cells, and a label floored at 8
// wrapped the line into an unbudgeted extra row.
func TestCreateDialogGroupLabelFitsNarrowTerminals(t *testing.T) {
	const label = "BRZ-12 · Investigate the flaky login redirect across services"
	dialogs := map[string]func(w int) string{
		"new session": func(w int) string {
			d := NewNewSessionDialog()
			d.SetSize(w, 30)
			d.SetGroupLabel(label)
			d.Show()
			return d.View()
		},
		"worktree": func(w int) string {
			d := NewWorktreeDialog()
			d.SetSize(w, 40)
			d.Show(nil, nil, nil, "/p/api-server", "origin/master", nil, nil)
			d.SetGroupLabel(label)
			return d.View()
		},
	}
	for name, view := range dialogs {
		for _, w := range []int{49, 60, 80, 120} {
			out := view(w)
			for i, line := range strings.Split(out, "\n") {
				if got := ansi.StringWidth(line); got > w {
					t.Fatalf("%s, width %d: line %d is %d cells wide: %q", name, w, i, got, ansi.Strip(line))
				}
			}
			// The box wraps rather than overflows, so "fits" means the label is
			// truncated on the very line that names it: wrapped, its "…" lands
			// on the line below and this line stops mid-word.
			var labelLine string
			for _, line := range strings.Split(ansi.Strip(out), "\n") {
				if strings.Contains(line, "group: ") {
					labelLine = strings.TrimRight(strings.TrimRight(line, " "), "│")
				}
			}
			if labelLine == "" {
				t.Fatalf("%s, width %d: group label not shown", name, w)
			}
			if !strings.HasSuffix(strings.TrimSpace(labelLine), "…") {
				t.Fatalf("%s, width %d: the long group label wrapped instead of truncating: %q", name, w, labelLine)
			}
		}
	}
}

// A group label is a session title and runs long, so it is the part that gives
// way: on a collapsed group the pills are the only sign a member is waiting,
// and a snoozed group's countdown is its only deadline.
func TestGroupHeaderLabelLeavesRoomForPillsAndSnooze(t *testing.T) {
	long := "BRZ-12 · Investigate the flaky login redirect across all the services"
	items := map[string]SidebarItem{
		"pills": {IsGroupHeader: true, GroupLabel: long, SessionCount: 3,
			StatusCounts: map[session.Status]int{session.StatusError: 1, session.StatusWaiting: 2}},
		"snoozed": {IsGroupHeader: true, GroupLabel: long, SessionCount: 3,
			GroupSnooze: time.Now().Add(2 * time.Hour)},
	}
	for name, item := range items {
		// 22 is the narrowest the sidebar gets.
		for _, w := range []int{22, 26, 32, 40, 64} {
			for _, selected := range []bool{false, true} {
				line := ansi.Strip(renderGroupHeader(item, w, selected))
				if got := ansi.StringWidth(line); got > w {
					t.Fatalf("%s, width %d, selected=%v: %d cells wide: %q", name, w, selected, got, line)
				}
				want := "◐"
				if name == "snoozed" {
					want = SnoozeGlyph
				}
				if !strings.Contains(line, want) {
					t.Fatalf("%s, width %d, selected=%v: %q missing from %q", name, w, selected, want, line)
				}
			}
		}
	}
}

// groupHome is a Home holding one group g1 (created an hour ago, so the empty
// group collector may take it) and the given sessions, all in memory and in
// SQLite.
func groupHome(t *testing.T, sessions ...*session.Session) *Home {
	t.Helper()
	h := adoptTestHome(t)
	g := &session.Group{ID: "g1", CreatedAt: time.Now().Add(-time.Hour)}
	if len(sessions) > 0 && sessions[0].GroupID() == "g1" {
		g.LeadSessionID = sessions[0].ID
	}
	if err := h.storage.CreateGroup(g); err != nil {
		t.Fatal(err)
	}
	h.sessionGroups = []*session.Group{g}
	for _, s := range sessions {
		if err := h.storage.SaveSession(s.ToRow()); err != nil {
			t.Fatal(err)
		}
	}
	h.sessions = sessions
	h.rebuildSessionMap()
	h.rebuildFlatItems()
	return h
}

func cursorOn(t *testing.T, h *Home, match func(SidebarItem) bool) {
	t.Helper()
	for i, it := range h.flatItems {
		if match(it) {
			h.cursor = i
			return
		}
	}
	t.Fatal("no such row")
}

// Ungrouping the last group used to leave the cursor on the "repos" divider,
// where Enter, d and . do nothing. It follows a former member instead, and the
// Ungroup sticks: that member is marked never to be auto-grouped again.
func TestUngroupFollowsAFormerMember(t *testing.T) {
	member := groupedSession(t, "member", "/tmp/grp-ungroup-a", "g1")
	loose := session.NewSession("loose", "/tmp/grp-ungroup-b")
	h := groupHome(t, member, loose)
	cursorOn(t, h, func(it SidebarItem) bool { return it.IsGroupHeader })

	h.ungroupAtCursor()

	got := h.flatItems[h.cursor]
	if got.IsSpacer || got.Session == nil || got.Session.ID != member.ID {
		t.Fatalf("cursor on %+v, want the former member's row", got)
	}
	if !member.ToRow().NoAutoGroup {
		t.Fatal("Ungroup didn't mark its member in memory; the next save would clear it")
	}
}

func TestClampCursorStepsOffSpacers(t *testing.T) {
	h := &Home{flatItems: []SidebarItem{{IsGroupHeader: true}, {IsSpacer: true, Divider: "repos"}}, cursor: 1}
	h.clampCursor()
	if h.flatItems[h.cursor].IsSpacer {
		t.Fatal("left on the divider with only a row above it")
	}
	h.flatItems = []SidebarItem{{IsSpacer: true, Divider: "repos"}, {Session: session.NewSession("s", "/tmp/s")}}
	h.cursor = 0
	h.clampCursor()
	if h.cursor != 1 {
		t.Fatalf("cursor %d, want the row below the divider", h.cursor)
	}
}

// The undo window closes five seconds after the keypress, and the group it
// was keeping alive goes. The cursor must stay on the row it was on, or a key
// pressed just then lands on its neighbour.
func TestUndoExpiryKeepsTheCursorOnItsRow(t *testing.T) {
	only := groupedSession(t, "only", "/tmp/grp-expiry-a", "g1")
	other := session.NewSession("other", "/tmp/grp-expiry-b")
	h := groupHome(t, only, other)
	h.deferDelete(sessionDeleteMsg{id: only.ID})
	repo := session.GetRepoRoot(other.ProjectPath)
	cursorOn(t, h, func(it SidebarItem) bool { return it.IsCheckoutHeader && it.RepoPath == repo && it.GroupID == "" })
	want := h.flatItems[h.cursor]

	h.handlePendingDeleteExpire(pendingDeleteExpireMsg{nonce: h.pendingDeletes[0].Nonce})

	if h.groupByID("g1") != nil {
		t.Fatal("setup: the emptied group wasn't collected")
	}
	if got := h.flatItems[h.cursor]; !sameRow(got, want) {
		t.Fatalf("cursor moved to %+v, want %+v", got, want)
	}
}

// Deleting an unnamed group's lead freezes its label; undoing the delete must
// thaw it, so the label follows the lead's title again.
func TestUndoRestoresTheGroupsLead(t *testing.T) {
	lead := groupedSession(t, "lead", "/tmp/grp-lead-a", "g1")
	other := groupedSession(t, "other", "/tmp/grp-lead-b", "g1")
	h := groupHome(t, lead, other)

	h.deferDelete(sessionDeleteMsg{id: lead.ID})
	if g := h.groupByID("g1"); g.LeadSessionID != "" || g.Name == "" {
		t.Fatalf("setup: delete didn't retire the lead: %+v", g)
	}
	h.undoDelete()

	if g := h.groupByID("g1"); g.LeadSessionID != lead.ID || g.Name != "" {
		t.Fatalf("in memory after undo: %+v, want lead %s and no frozen name", g, lead.ID)
	}
	stored, _ := h.storage.LoadGroups()
	if len(stored) != 1 || stored[0].LeadSessionID != lead.ID || stored[0].Name != "" {
		t.Fatalf("in SQLite after undo: %+v", stored)
	}
}

// Undo said "Restored" into a collapsed group and left the row hidden.
func TestUndoRevealsTheRowInACollapsedGroup(t *testing.T) {
	member := groupedSession(t, "member", "/tmp/grp-reveal", "g1")
	other := groupedSession(t, "other", "/tmp/grp-reveal-b", "g1")
	h := groupHome(t, member, other)
	h.repoExpanded[GroupExpandKey("g1")] = false
	h.deferDelete(sessionDeleteMsg{id: member.ID})

	h.undoDelete()

	if it := h.flatItems[h.cursor]; it.Session == nil || it.Session.ID != member.ID {
		t.Fatalf("cursor on %+v, want the restored session's row", it)
	}
}

// Inside a group, a plain repo's header can hold nothing but a "Creating…"
// row. `d` there used to unpin the repo with no dialog, dropping it from the
// sidebar: the pin belongs to the repo, not to the group.
func TestScopedEmptyRepoHeaderDoesNotUnpin(t *testing.T) {
	h := groupHome(t)
	repo := "/tmp/grp-plain-repo"
	h.pinnedRepos[repo] = true
	h.pendingWorkspaces = []*PendingWorkspace{{ID: "pending-1", Name: "feat", RepoPath: repo, GroupID: "g1"}}

	h.confirmDeleteHeader(SidebarItem{IsCheckoutHeader: true, RepoPath: repo, GroupID: "g1"})

	if !h.pinnedRepos[repo] {
		t.Fatal("a group-scoped delete unpinned the repo")
	}
	if h.confirmDialog.IsVisible() {
		t.Fatal("offered to delete a header holding nothing")
	}
}

// Inside a group, `d` on a plain repo's header deletes that group's sessions
// there and keeps the repo pinned, so it must not say it removes the repo.
func TestScopedRepoHeaderDeleteSaysWhatItDoes(t *testing.T) {
	member := groupedSession(t, "member", "/tmp/grp-plain-words", "g1")
	h := groupHome(t, member)
	repo := session.GetRepoRoot(member.ProjectPath)

	h.confirmDeleteHeader(SidebarItem{IsCheckoutHeader: true, RepoPath: repo, GroupID: "g1"})

	if got := h.confirmDialog.title; got != "Delete sessions in this group?" {
		t.Fatalf("dialog title %q", got)
	}
}

// The sync sweep runs on the Update goroutine every 5s; collecting empty
// groups opens a write transaction, so it must only happen when one is empty.
func TestAnyGroupEmpty(t *testing.T) {
	groups := []*session.Group{{ID: "g1"}, {ID: "g2"}}
	if anyGroupEmpty(groups, map[string]string{"a": "g1", "b": "g2"}) {
		t.Fatal("reported an empty group when both have members")
	}
	if !anyGroupEmpty(groups, map[string]string{"a": "g1", "b": ""}) {
		t.Fatal("missed g2 having no member")
	}
}

// The group delete dialog says, per checkout, whether it is removed or kept
// and why, and it fits 80x24 with four checkouts.
func TestGroupDeleteDialogListsWhatGoesAndWhatStays(t *testing.T) {
	var ss []*session.Session
	for _, p := range []string{"/tmp/grp-del-billing-api-brz-12", "/tmp/grp-del-web-brz-12", "/tmp/grp-del-worker-brz-12", "/tmp/grp-del-a-checkout-with-a-very-long-name-brz-12"} {
		ss = append(ss, groupedSession(t, "s", p, "g1"))
	}
	shared := session.NewSession("outside", "/tmp/grp-del-web-brz-12")
	h := groupHome(t, append(ss, shared)...)
	for _, s := range ss {
		h.failedWorktreeRemovals[session.GetRepoRoot(s.ProjectPath)] = true // stands in for "a worktree"
	}
	h.width, h.height = 80, 24

	h.confirmDeleteGroup(SidebarItem{IsGroupHeader: true, GroupID: "g1", GroupLabel: "BRZ-12 · Fix login"})

	view := ansi.Strip(h.confirmDialog.View())
	for _, want := range []string{"Delete everything in this group?", "Anything used elsewhere is kept", "removes  ", "keeps    ", "(used elsewhere)", "Yes, delete these sessions and worktrees"} {
		if !strings.Contains(view, want) {
			t.Fatalf("dialog missing %q:\n%s", want, view)
		}
	}
	if n := strings.Count(view, "\n") + 1; n > 24 {
		t.Fatalf("dialog is %d rows, more than 80x24 holds:\n%s", n, view)
	}
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "removes") || strings.Contains(line, "keeps") {
			if !strings.HasSuffix(strings.TrimRight(line, " │"), ")") && !strings.Contains(line, "brz-12") {
				t.Fatalf("a path line wrapped: %q", line)
			}
		}
	}
}

// Inside a group, `d` on an origin header deletes only that group's sessions
// there — the repo stays pinned and keeps its other sessions — so neither the
// dialog nor the menu may promise to forget the whole origin. Outside a group
// the origin delete really does forget it, and keeps saying so.
func TestScopedOriginDeleteSaysWhatItDoes(t *testing.T) {
	member := groupedSession(t, "member", "/tmp/grp-origin-words", "g1")
	outside := session.NewSession("outside", "/tmp/grp-origin-words")
	h := groupHome(t, member, outside)
	repo := session.GetRepoRoot(member.ProjectPath)
	h.pinnedRepos[repo] = true
	origin := originOfIn(h.gitInfo(), repo)

	h.confirmDeleteOrigin(SidebarItem{IsOriginHeader: true, OriginKey: origin, GroupID: "g1"})
	view := ansi.Strip(h.confirmDialog.View())
	for _, want := range []string{"Delete sessions in this group?", "Deletes 1 session(s) here", "No directories removed — repo kept", "Yes, delete these sessions"} {
		if !strings.Contains(view, want) {
			t.Fatalf("scoped origin dialog missing %q:\n%s", want, view)
		}
	}
	for _, bad := range []string{"Forget entire origin", "un-tracked", "whole origin"} {
		if strings.Contains(view, bad) {
			t.Fatalf("scoped origin dialog still says %q:\n%s", bad, view)
		}
	}
	h.confirmDialog.Hide()

	h.confirmDeleteOrigin(SidebarItem{IsOriginHeader: true, OriginKey: origin})
	if got := h.confirmDialog.title; got != "Forget entire origin?" {
		t.Fatalf("top-level origin dialog title %q", got)
	}
	h.confirmDialog.Hide()

	labelAt := func(groupID string) string {
		for i, it := range h.flatItems {
			if it.IsOriginHeader && it.GroupID == groupID {
				h.cursor = i
				_, items := h.originContextMenu()
				for _, mi := range items {
					if mi.ID == "delete_at_cursor" {
						return mi.Label
					}
				}
			}
		}
		t.Fatalf("no origin header with group %q", groupID)
		return ""
	}
	if got := labelAt("g1"); got != "Delete Sessions Here" {
		t.Fatalf("menu inside the group says %q", got)
	}
	if got := labelAt(""); got != "Forget Origin Group" {
		t.Fatalf("menu at the top level says %q", got)
	}
}
