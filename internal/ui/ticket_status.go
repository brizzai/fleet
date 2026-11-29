package ui

import (
	"context"
	"image/color"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/brizzai/fleet/internal/jira"
	"github.com/brizzai/fleet/internal/session"
	"github.com/brizzai/fleet/internal/ticket"
)

// ticketStatus is the Jira status of the ticket a checkout's branch names.
type ticketStatus struct {
	Key       string // identifier asked for, taken from the branch (never the one Jira returns, so a moved ticket still hits)
	Branch    string // branch the key came from; the chip hides when the checkout moves to another branch
	Name      string // Jira status name, "" until the first successful fetch
	Category  ticket.StateType
	Attempted time.Time // stamped on every attempt, success or not, so a failing key is not retried each cycle
}

const (
	ticketStatusTTL = 2 * time.Minute
	ticketChipMaxW  = 18
	// ticketChipLabelFloor keeps the branch (and so the ticket key) readable: the chip is dropped before the label gets shorter.
	ticketChipLabelFloor = 12
)

// ticketStatusSnap maps checkout path to its status. Immutable map swapped
// atomically (same copy-on-write rule as gitInfoCache) so the render thread
// reads it without a lock.
var ticketStatusSnap atomic.Pointer[map[string]ticketStatus]

// fetchJiraTicket is a var so tests can run the cycle without a network.
var fetchJiraTicket = jira.Fetch

func ticketStatusSnapshot() map[string]ticketStatus {
	if p := ticketStatusSnap.Load(); p != nil {
		return *p
	}
	return nil
}

// ticketStatusFor returns the status to draw for a checkout on branch, if known.
func ticketStatusFor(repo, branch string) (ticketStatus, bool) {
	st, ok := ticketStatusSnapshot()[repo]
	if !ok || st.Name == "" || st.Branch != branch {
		return ticketStatus{}, false
	}
	return st, true
}

// statusAbbrev shortens words common in Jira status names so the chip fits the
// narrow sidebar. Unknown statuses keep their words and are only truncated.
var statusAbbrev = strings.NewReplacer(
	"In Production", "Prod",
	"Ready for ", "Ready ",
	"Prioritization", "Prio",
	"Development", "Dev",
	"Pre-Release", "Pre-Rel",
	"Release", "Rel",
	"release", "Rel",
	"Production", "Prod",
	"Progress", "Prog",
	"Code review", "CR",
	"Code Review", "CR",
	"Blocked", "Blk",
)

func shortStatus(name string) string { return statusAbbrev.Replace(name) }

// statusColor picks the chip colour from the status name. Jira puts nearly every
// working status in one category, so the category cannot tell them apart. Blocked
// is checked before QA and pre-release before QA, so "QA-Blocked" is red and
// "Pre-Release QA" is orange. Anything unknown (To Do, Backlog, Ready ...) stays dim.
func statusColor(name string) color.Color {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "blocked"):
		return ColorRed
	case strings.Contains(n, "pre-release"), strings.Contains(n, "wait"):
		return ColorOrange
	case strings.Contains(n, "qa"):
		return ColorYellow
	case strings.Contains(n, "code review"):
		return ColorPurple
	case strings.Contains(n, "progress"):
		return ColorBlue
	case strings.Contains(n, "production"), strings.Contains(n, "done"):
		return ColorGreen
	}
	return ColorTextDim
}

// ticketChip renders the status chip, or "" when there is no room. room is the
// width left on the row once the other badges are placed.
func ticketChip(st ticketStatus, room int) string {
	w := min(ticketChipMaxW, room-ticketChipLabelFloor-2)
	if w < 4 {
		return ""
	}
	style := DimStyle.Foreground(statusColor(st.Name))
	// The angle marks make the chip easy to spot among branch names and badges.
	return "  " + style.Render("‹"+ansi.Truncate(shortStatus(st.Name), w-2, "…")+"›")
}

// ticketStatusWorker runs on its own goroutine, apart from gitWorker, so a slow
// Jira (10s timeout) cannot stall the dirty/PR refresh. One goroutine runs the
// cycles one after another, which is also the in-flight guard.
func (h *Home) ticketStatusWorker() {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
		}
		h.ticketStatusCycle()
	}
}

func (h *Home) ticketStatusCycle() {
	if !jira.Available() || h.isAttaching.Load() {
		return
	}
	h.workerMu.Lock()
	sessions := make([]*session.Session, len(h.sessions))
	copy(sessions, h.sessions)
	h.workerMu.Unlock()

	gitSnap := h.gitInfo()
	old := ticketStatusSnapshot()
	fallback := upperAll(h.cfg.JiraProjects)
	next := make(map[string]ticketStatus)
	pending := map[string][]string{} // ticket key -> checkouts waiting on a fetch

	for _, repo := range h.uniqueRepoPathsFromSessions(sessions) {
		info := gitSnap[repo]
		if info == nil || info.Branch == "" {
			continue
		}
		keys := jira.ProjectKeys(repo)
		if len(keys) == 0 {
			keys = fallback
		}
		key := ticket.IdentifierFromBranch(info.Branch, keys)
		if key == "" {
			continue
		}
		prev, had := old[repo]
		if !had || prev.Key != key {
			prev = ticketStatus{Key: key}
		}
		prev.Branch = info.Branch
		next[repo] = prev
		if !prev.Attempted.IsZero() && time.Since(prev.Attempted) < ticketStatusTTL {
			continue
		}
		pending[key] = append(pending[key], repo)
	}

	type result struct {
		t   ticket.Ticket
		err error
	}
	results := make(map[string]result, len(pending))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for key := range pending {
		wg.Add(1)
		sem <- struct{}{}
		go func(key string) {
			defer wg.Done()
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(h.ctx, ticket.MetaTimeout)
			defer cancel()
			t, err := fetchJiraTicket(ctx, key)
			mu.Lock()
			results[key] = result{t, err}
			mu.Unlock()
		}(key)
	}
	wg.Wait()

	now := time.Now()
	for key, repos := range pending {
		res := results[key]
		for _, repo := range repos {
			st := next[repo]
			st.Attempted = now
			if res.err == nil && res.t.StateName != "" {
				st.Name, st.Category = res.t.StateName, res.t.State
			}
			next[repo] = st
		}
	}
	ticketStatusSnap.Store(&next)
}

func upperAll(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.ToUpper(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}
