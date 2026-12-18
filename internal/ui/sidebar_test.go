package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/github"
	"github.com/brizzai/fleet/internal/session"
)

func TestBuildFlatItems_OriginGrouping(t *testing.T) {
	// Two repos that share a github origin (e.g. main + worktree),
	// plus a no-remote repo that lands under its own local: origin.
	s1 := session.NewSession("s1", "/tmp/repo-main")
	s2 := session.NewSession("s2", "/tmp/repo-worktree")
	s3 := session.NewSession("s3", "/tmp/scratchpad")
	originOf := func(repoRoot string) string {
		switch repoRoot {
		case "/tmp/repo-main", "/tmp/repo-worktree":
			return "github.com/acme/repo"
		case "/tmp/scratchpad":
			return "local:scratchpad"
		}
		return ""
	}
	expanded := map[string]bool{}
	items := BuildFlatItems(
		[]*session.Session{s1, s2, s3},
		nil,
		nil,
		expanded,
		"",
		nil,
		nil,
		nil,
		time.Time{},
		originOf,
		nil,
	)

	// Expect: acme-origin header, two checkouts (with one session each),
	// then scratchpad origin + checkout + session.
	wantOriginLabels := []string{"repo", "scratchpad"}
	gotOrigins := []string{}
	for _, it := range items {
		if it.IsOriginHeader {
			gotOrigins = append(gotOrigins, it.OriginLabel)
		}
	}
	if len(gotOrigins) != len(wantOriginLabels) {
		t.Fatalf("origin count = %d (%v), want %d (%v)", len(gotOrigins), gotOrigins, len(wantOriginLabels), wantOriginLabels)
	}
	for i, want := range wantOriginLabels {
		if gotOrigins[i] != want {
			t.Errorf("origin[%d] = %q, want %q", i, gotOrigins[i], want)
		}
	}

	// First origin should report 2 sessions across its two checkouts.
	for _, it := range items {
		if it.IsOriginHeader && it.OriginLabel == "repo" && it.SessionCount != 2 {
			t.Errorf("acme origin SessionCount = %d, want 2", it.SessionCount)
		}
	}

	// Both checkouts under the github origin should be present.
	checkoutPaths := map[string]bool{}
	for _, it := range items {
		if it.IsCheckoutHeader && it.OriginKey == "github.com/acme/repo" {
			checkoutPaths[it.RepoPath] = true
		}
	}
	if !checkoutPaths["/tmp/repo-main"] || !checkoutPaths["/tmp/repo-worktree"] {
		t.Errorf("expected both repo checkouts under acme origin, got %v", checkoutPaths)
	}
}

func TestIsExpanded_DefaultsToExpanded(t *testing.T) {
	m := map[string]bool{}
	if !IsExpanded(m, "missing") {
		t.Errorf("IsExpanded on missing key = false, want true (default expanded)")
	}
	m["explicit-false"] = false
	if IsExpanded(m, "explicit-false") {
		t.Errorf("IsExpanded on explicit-false key = true, want false")
	}
	m["explicit-true"] = true
	if !IsExpanded(m, "explicit-true") {
		t.Errorf("IsExpanded on explicit-true key = false, want true")
	}
}

func TestLabelForOrigin(t *testing.T) {
	cases := map[string]string{
		"github.com/acme/repo": "repo",
		"local:scratchpad":     "scratchpad",
		"gitlab.com/org/proj":  "proj",
		"singleword":           "singleword",
	}
	for in, want := range cases {
		if got := labelForOrigin(in); got != want {
			t.Errorf("labelForOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderSessionItem_AgentGlyph(t *testing.T) {
	cases := []struct {
		name      string
		agentType agent.Type
		want      string
		notWant   string
	}{
		{"claude", agent.Claude, claudeGlyph, codexGlyph},
		{"codex", agent.Codex, codexGlyph, claudeGlyph},
		{"opencode", agent.OpenCode, opencodeGlyph, claudeGlyph},
		{"copilot", agent.Copilot, copilotGlyph, claudeGlyph},
		{"antigravity", agent.Antigravity, antigravityGlyph, claudeGlyph},
		// Empty agent (legacy sessions) falls back to Claude.
		{"empty falls back to claude", "", claudeGlyph, codexGlyph},
	}
	for _, tc := range cases {
		for _, selected := range []bool{false, true} {
			s := session.NewSession("a title", "/tmp/repo")
			s.Agent = tc.agentType
			out := renderSessionItem(SidebarItem{Session: s}, 40, selected, -1)
			if !strings.Contains(out, tc.want) {
				t.Errorf("%s (selected=%v): output missing %q glyph: %q", tc.name, selected, tc.want, out)
			}
			if strings.Contains(out, tc.notWant) {
				t.Errorf("%s (selected=%v): output unexpectedly contains %q glyph: %q", tc.name, selected, tc.notWant, out)
			}
		}
	}
}

func TestPRBadge_WaitingOnCIVsReview(t *testing.T) {
	cases := []struct {
		name string
		pr   *github.PR
		want string
	}{
		{"CI running", &github.PR{Number: 1, State: "OPEN", CIStatus: "PENDING"}, "#1 ◔"},
		{"awaiting review", &github.PR{Number: 2, State: "OPEN", CIStatus: "SUCCESS", ReviewDecision: "REVIEW_REQUIRED"}, "#2 ⌕"},
		{"both", &github.PR{Number: 3, State: "OPEN", CIStatus: "PENDING", ReviewDecision: "REVIEW_REQUIRED"}, "#3 ◔⌕"},
		{"approved, CI running", &github.PR{Number: 4, State: "OPEN", CIStatus: "PENDING", ReviewDecision: "APPROVED"}, "#4 ◔"},
		// A problem outranks a wait: only the thing to fix is shown.
		{"CI failed, awaiting review", &github.PR{Number: 5, State: "OPEN", CIStatus: "FAILURE", ReviewDecision: "REVIEW_REQUIRED"}, "#5 ✕"},
		{"threads, CI running", &github.PR{Number: 6, State: "OPEN", CIStatus: "PENDING", UnresolvedThreads: 1}, "#6 ↩"},
	}
	for _, tc := range cases {
		if got := prBadgeText(tc.pr); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Approved with CI green is not enough: GitHub can still refuse the merge
// (an approval-policy bot, CODEOWNERS, a strict base). The badge must not say
// ready then — it drops to the pending tier, and the P jump (which reads
// prVerdict) must not treat it as a green target.
func TestPRBadge_MergeBlockedIsNotReady(t *testing.T) {
	for _, state := range []string{"BLOCKED", "BEHIND"} {
		pr := &github.PR{Number: 8487, State: "OPEN", ReviewDecision: "APPROVED", CIStatus: "SUCCESS", MergeStateStatus: state}
		if got := prBadgeText(pr); got != "#8487" {
			t.Errorf("%s: badge = %q, want %q (no ✓)", state, got, "#8487")
		}
		if got := prVerdict(pr); got != prBadgePending {
			t.Errorf("%s: verdict = %v, want prBadgePending", state, got)
		}
		if got := prBadgeStyle(pr).GetForeground(); got != PRPendingStyle.GetForeground() {
			t.Errorf("%s: badge color = %v, want PRPendingStyle, not green", state, got)
		}
	}
	clean := &github.PR{Number: 1, State: "OPEN", ReviewDecision: "APPROVED", CIStatus: "SUCCESS", MergeStateStatus: "CLEAN"}
	if got := prBadgeText(clean); got != "#1 ✓" {
		t.Errorf("clean: badge = %q, want %q", got, "#1 ✓")
	}
	if got := prVerdict(clean); got != prBadgeReady {
		t.Errorf("clean: verdict = %v, want prBadgeReady", got)
	}
}

func TestPRBadge_Draft(t *testing.T) {
	draft := &github.PR{Number: 133, State: "OPEN", IsDraft: true}
	if got := prBadgeText(draft); got != "◌ #133" {
		t.Errorf("draft badge: got %q, want %q", got, "◌ #133")
	}
	if got := prBadgeStyle(draft).GetForeground(); got != PRDraftStyle.GetForeground() {
		t.Errorf("draft badge color = %v, want PRDraftStyle (dim)", got)
	}

	// CI failure still surfaces on a draft; review/approval glyphs do not.
	draftFail := &github.PR{Number: 135, State: "OPEN", IsDraft: true, CIStatus: "FAILURE"}
	if got := prBadgeText(draftFail); got != "◌ #135 ✕" {
		t.Errorf("failing-draft badge: got %q, want %q", got, "◌ #135 ✕")
	}

	// Approval on a draft is ignored — no ✓, stays gray.
	draftApproved := &github.PR{Number: 137, State: "OPEN", IsDraft: true, ReviewDecision: "APPROVED", CIStatus: "SUCCESS"}
	if got := prBadgeText(draftApproved); got != "◌ #137" {
		t.Errorf("approved-draft badge: got %q, want %q", got, "◌ #137")
	}
	if got := prBadgeStyle(draftApproved).GetForeground(); got != PRDraftStyle.GetForeground() {
		t.Errorf("approved-draft badge color = %v, want PRDraftStyle (dim), not green", got)
	}
}

// ✎ marks a session with unsent text in its box; a session without one renders
// exactly as before, and the marker never pushes the row past its width.
func TestRenderSessionItem_DraftMarker(t *testing.T) {
	const width = 44
	long := "a really quite long session title that will certainly need truncating"
	for _, selected := range []bool{false, true} {
		plain := session.NewSession(long, "/tmp/w")
		plain.SetStatus(session.StatusIdle)
		drafted := session.NewSession(long, "/tmp/w")
		drafted.SetStatus(session.StatusIdle)
		drafted.SetInputDraft(true)

		a := renderSessionItem(SidebarItem{Session: plain}, width, selected, 2)
		b := renderSessionItem(SidebarItem{Session: drafted}, width, selected, 2)
		if strings.Contains(a, DraftGlyph) {
			t.Errorf("selected=%v: no draft, yet the row carries %s: %q", selected, DraftGlyph, a)
		}
		if !strings.Contains(b, DraftGlyph) {
			t.Errorf("selected=%v: draft present but the row has no %s: %q", selected, DraftGlyph, b)
		}
		if !selected && ansi.StringWidth(b) > width {
			t.Errorf("draft row is %d cells, over the %d budget: %q", ansi.StringWidth(b), width, b)
		}
		if w := ansi.StringWidth(DraftGlyph); w != 1 {
			t.Errorf("%s is %d cells wide; the alignment budget assumes 1", DraftGlyph, w)
		}
	}
}
