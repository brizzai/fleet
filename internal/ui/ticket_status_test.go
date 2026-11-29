package ui

import (
	"context"
	"errors"
	"image/color"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/brizzai/fleet/internal/config"
	"github.com/brizzai/fleet/internal/git"
	"github.com/brizzai/fleet/internal/session"
	"github.com/brizzai/fleet/internal/ticket"
)

func setTicketStatuses(t *testing.T, m map[string]ticketStatus) {
	t.Helper()
	ticketStatusSnap.Store(&m)
	t.Cleanup(func() { ticketStatusSnap.Store(nil) })
}

func TestCheckoutHeader_ShowsJiraStatusAndNoPill(t *testing.T) {
	setTicketStatuses(t, map[string]ticketStatus{
		"/r": {Key: "HL-1", Branch: "HL-1-fix", Name: "In Progress", Category: ticket.StateStarted},
	})
	item := SidebarItem{
		RepoPath:     "/r",
		StatusCounts: map[session.Status]int{session.StatusRunning: 2, session.StatusWaiting: 1},
	}
	row := ansi.Strip(renderCheckoutHeader(item, &git.RepoInfo{Branch: "HL-1-fix"}, 70, false))
	if !strings.Contains(row, "In Prog") {
		t.Errorf("row %q has no Jira status", row)
	}
	if strings.ContainsAny(row, "●◐✕") {
		t.Errorf("row %q still shows status dots", row)
	}
}

func TestCheckoutHeader_NoChipForOtherBranchOrNoStatus(t *testing.T) {
	setTicketStatuses(t, map[string]ticketStatus{
		"/r": {Key: "HL-1", Branch: "HL-1-fix", Name: "In Progress"},
		"/s": {Key: "HL-2", Branch: "HL-2-x"},
	})
	moved := ansi.Strip(renderCheckoutHeader(SidebarItem{RepoPath: "/r"}, &git.RepoInfo{Branch: "HL-9-other"}, 70, false))
	if strings.Contains(moved, "In Prog") {
		t.Errorf("chip shown for a different branch: %q", moved)
	}
	unfetched := ansi.Strip(renderCheckoutHeader(SidebarItem{RepoPath: "/s"}, &git.RepoInfo{Branch: "HL-2-x"}, 70, false))
	if strings.TrimSpace(unfetched) != "▾ HL-2-x" && !strings.HasSuffix(strings.TrimSpace(unfetched), "HL-2-x") {
		t.Errorf("row with no status fetched yet has extra text: %q", unfetched)
	}
}

func TestTicketChip_RoomRules(t *testing.T) {
	st := ticketStatus{Name: "Pre-Release Code review"}
	if got := ansi.Strip(ticketChip(st, 60)); got != "  <<Pre-Rel CR>>" {
		t.Errorf("long name is shortened, got %q", got)
	}
	long := ticketStatus{Name: "A Very Long Unknown Status Name"}
	if got := ansi.Strip(ticketChip(long, 60)); ansi.StringWidth(got) != ticketChipMaxW+2 {
		t.Errorf("unknown long name is capped at %d cells, got %q", ticketChipMaxW, got)
	}
	if got := ticketChip(st, ticketChipLabelFloor+5); got != "" {
		t.Errorf("too little room must drop the chip, got %q", got)
	}
}

func TestCheckoutHeader_LongBranchKeepsLabelFloor(t *testing.T) {
	setTicketStatuses(t, map[string]ticketStatus{
		"/r": {Key: "HL-1", Branch: "HL-1-a-very-long-branch-name-here", Name: "Pre-Release Code review"},
	})
	row := ansi.Strip(renderCheckoutHeader(SidebarItem{RepoPath: "/r"}, &git.RepoInfo{Branch: "HL-1-a-very-long-branch-name-here"}, 40, false))
	if w := ansi.StringWidth(row); w > 40 {
		t.Errorf("row is %d cells wide, over the 40 budget: %q", w, row)
	}
	if !strings.Contains(row, "HL-1-a-very-") {
		t.Errorf("label shorter than the floor: %q", row)
	}
}

func newTicketStatusHome(t *testing.T, repos map[string]string) *Home {
	t.Helper()
	t.Setenv("JIRA_SITE", "example.atlassian.net")
	t.Setenv("JIRA_EMAIL", "a@example.com")
	t.Setenv("JIRA_API_TOKEN", "x")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &Home{ctx: ctx, cancel: cancel, cfg: &config.Config{JiraProjects: []string{"hl"}}}
	info := map[string]*git.RepoInfo{}
	for path, branch := range repos {
		h.sessions = append(h.sessions, &session.Session{ProjectPath: path})
		info[path] = &git.RepoInfo{Branch: branch}
	}
	h.gitInfoCache.Store(&info)
	return h
}

func TestTicketStatusCycle_FetchesOncePerKeyAndGatesRetries(t *testing.T) {
	setTicketStatuses(t, nil)
	var calls atomic.Int32
	fail := atomic.Bool{}
	prev := fetchJiraTicket
	t.Cleanup(func() { fetchJiraTicket = prev })
	fetchJiraTicket = func(_ context.Context, id string) (ticket.Ticket, error) {
		calls.Add(1)
		if fail.Load() {
			return ticket.Ticket{}, errors.New("401")
		}
		return ticket.Ticket{Identifier: id, StateName: "Code review", State: ticket.StateStarted}, nil
	}
	// Two checkouts on the same ticket, one on a branch with no key.
	h := newTicketStatusHome(t, map[string]string{
		"/nonexistent/a": "HL-7-first",
		"/nonexistent/b": "alice/hl-7-second",
		"/nonexistent/c": "main",
	})

	h.ticketStatusCycle()
	if n := calls.Load(); n != 1 {
		t.Fatalf("one ticket on two checkouts must fetch once, got %d", n)
	}
	if st, ok := ticketStatusFor("/nonexistent/b", "alice/hl-7-second"); !ok || st.Name != "Code review" {
		t.Fatalf("checkout b status = %+v, %v", st, ok)
	}
	if _, ok := ticketStatusFor("/nonexistent/c", "main"); ok {
		t.Error("a branch with no key must show no status")
	}

	h.ticketStatusCycle()
	if n := calls.Load(); n != 1 {
		t.Errorf("a fresh status must not be fetched again inside the TTL, got %d calls", n)
	}

	// A failing Jira is retried once per TTL, not every cycle, and the last
	// known status stays visible.
	m := ticketStatusSnapshot()
	for k, v := range m {
		v.Attempted = time.Now().Add(-ticketStatusTTL - time.Second)
		m[k] = v
	}
	fail.Store(true)
	h.ticketStatusCycle()
	h.ticketStatusCycle()
	h.ticketStatusCycle()
	if n := calls.Load(); n != 2 {
		t.Errorf("failed fetch must be stamped and not retried each cycle, got %d calls", n)
	}
	if st, ok := ticketStatusFor("/nonexistent/a", "HL-7-first"); !ok || st.Name != "Code review" {
		t.Errorf("last known status must survive a failed fetch, got %+v, %v", st, ok)
	}
}

func TestShortStatus(t *testing.T) {
	cases := map[string]string{
		"In Progress":              "In Prog",
		"Code review":              "CR",
		"Pre-Release Code review":  "Pre-Rel CR",
		"Pre-Release QA":           "Pre-Rel QA",
		"QA-Blocked":               "QA-Blk",
		"Ready for Prioritization": "Ready Prio",
		"Ready for Development":    "Ready Dev",
		"In Production":            "Prod",
		"Wait new release":         "Wait new Rel",
		"QA":                       "QA",
		"Backlog":                  "Backlog",
	}
	for in, want := range cases {
		if got := shortStatus(in); got != want {
			t.Errorf("shortStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatusColor(t *testing.T) {
	cases := map[string]color.Color{
		"In Progress":              ColorBlue,
		"Code review":              ColorPurple,
		"QA":                       ColorYellow,
		"QA-Blocked":               ColorRed,
		"Pre-Release QA":           ColorOrange,
		"Pre-Release Code review":  ColorOrange,
		"Wait new release":         ColorOrange,
		"In Production":            ColorGreen,
		"Ready for Prioritization": ColorTextDim,
		"Backlog":                  ColorTextDim,
	}
	for name, want := range cases {
		if got := statusColor(name); got != want {
			t.Errorf("statusColor(%q) = %v, want %v", name, got, want)
		}
	}
}
