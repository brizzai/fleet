package ui

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/claudeaccount"
)

// sessionCreateMsg is sent when the user confirms creating a new session.
// An empty agent means "use the configured default" (resolved in handleSessionCreate).
// resumeClaudeID, when set, starts the session with `claude --resume <id>` so
// the user continues an existing conversation (e.g. one begun in plain Claude
// Code, surfaced by the launchpad) instead of a fresh one.
type sessionCreateMsg struct {
	path           string
	title          string
	workspaceName  string
	agent          agent.Type
	resumeClaudeID string
	// account is the Claude account (email) to authenticate as. Empty means
	// "let the configured strategy pick", resolved in handleSessionCreate.
	account string
	// prompt is the agent's first message, handed to Session.InitialPrompt so
	// the pane opens already working on it. Set by the ticket paths
	// (which point the agent at a materialized ticket and tell it to read
	// rather than start). Empty for every other creation path, which is the
	// long-standing behaviour.
	prompt string
	// group is the session group the new session joins. Unless groupSet, it is
	// taken from Home.createGroup — the group the cursor was in when the user
	// started this create — which is what lets a dialog emit this message
	// without knowing about groups at all. groupSet marks a decision already
	// made (a worktree create that finished after the cursor moved on).
	group    string
	groupSet bool
}

// forkSessionMsg is sent when the user forks an existing session.
// sourcePath is the parent's ProjectPath; for in-place forks (today's `f`)
// it equals path, and the JSONL copy is skipped. For fork-to-worktree
// (Shift+F) it differs from path and the parent's JSONL is staged in the
// destination's Claude project dir before the new session launches.
type forkSessionMsg struct {
	parentClaudeSessionID string
	staleClaudeSessionID  string // non-empty when parentClaudeSessionID replaced a frozen id (for diagnostics)
	sourceSessionID       string // fleet id of the session being forked (for diagnostics)
	sourceTitle           string // title of the session being forked (for diagnostics)
	sourcePath            string
	path                  string
	title                 string
	workspaceName         string
	agent                 agent.Type // inherited from the parent session
	accountSet            bool       // true when account was carried from the parent, even if empty
	// account is inherited from the parent session and must not be re-picked:
	// the fork resumes the parent's conversation, and that conversation's
	// prompt cache lives on the parent's account.
	//
	// accountSet distinguishes "the parent runs on the ambient login" from "no
	// account was carried". Both are the empty string, and treating the first as
	// the second re-picks an account for a fork whose conversation belongs to
	// the ambient login — it would then authenticate as someone else.
	account string
	// group is the parent's session group: a fork is more of the same work, so
	// it sits beside its parent.
	group string
}

// Claude-account management messages, emitted by AccountsDialog and handled in
// app.go. The dialog owns no storage of its own — every mutation round-trips
// through the store so the on-disk set and the config-dir resolver stay in step.
type (
	// accountLoginMsg asks fleet to open a pane where the user can /login
	// another subscription into a config directory of its own.
	accountLoginMsg struct{}
	// accountLoggedInMsg is the result: an account already carrying its real
	// email, organization and plan, because a completed login can be asked who
	// it is. Nothing needs validating afterwards.
	accountLoggedInMsg struct {
		account claudeaccount.Account
		err     error
	}
	accountRemoveMsg struct{ email string }
	// accountRenameMsg sets a display label, for anyone who prefers "work" to
	// an email address.
	accountRenameMsg struct {
		email string
		label string
	}
	accountReorderMsg struct {
		email string
		delta int
	}
	accountSetDefaultMsg struct{ email string }
	// accountStrategyMsg changes how new sessions are assigned an account. The
	// dialog picks the next value itself so its own row repaints on the same
	// frame as the keypress; the handler persists it.
	accountStrategyMsg struct{ strategy string }
)

// NewSessionDialog handles the new session creation flow with directory autocomplete.
type NewSessionDialog struct {
	pathInput        textinput.Model
	visible          bool
	width            int
	height           int
	err              string
	suggestions      []string
	suggestionCursor int
	lastInput        string // track input changes for recomputing suggestions
	// groupLabel names the session group the new session will join ("" =
	// none). Shown so creating inside a group is never a surprise.
	groupLabel string
}

// NewNewSessionDialog creates a new session dialog.
func NewNewSessionDialog() *NewSessionDialog {
	ti := NewTextInput()
	ti.Placeholder = "~/code/my-project"
	ti.CharLimit = 256
	ti.SetWidth(40)
	ti.Focus()

	return &NewSessionDialog{
		pathInput: ti,
	}
}

// Show makes the dialog visible.
func (d *NewSessionDialog) Show() {
	d.visible = true
	d.pathInput.SetValue("")
	d.err = ""
	d.suggestions = nil
	d.suggestionCursor = 0
	d.lastInput = ""
	d.pathInput.Focus()
}

// Hide hides the dialog.
func (d *NewSessionDialog) Hide() {
	d.visible = false
	d.pathInput.Blur()
}

// IsVisible returns whether the dialog is shown.
func (d *NewSessionDialog) IsVisible() bool {
	return d.visible
}

// SetSize updates the dialog dimensions.
func (d *NewSessionDialog) SetSize(width, height int) {
	d.width = width
	d.height = height
	inputWidth := width - 10
	if inputWidth > 60 {
		inputWidth = 60
	}
	if inputWidth < 20 {
		inputWidth = 20
	}
	d.pathInput.SetWidth(inputWidth)
}

// Update handles input events for the dialog.
func (d *NewSessionDialog) Update(msg tea.Msg) (*NewSessionDialog, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "enter":
			path := d.expandPath(d.pathInput.Value())
			if path == "" {
				d.err = "Path cannot be empty"
				return d, nil
			}

			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				d.err = "Directory does not exist"
				return d, nil
			}

			title := filepath.Base(path)
			d.Hide()
			return d, func() tea.Msg {
				return sessionCreateMsg{path: path, title: title}
			}

		case "esc":
			d.Hide()
			return d, nil

		case "tab":
			if len(d.suggestions) > 0 {
				d.pathInput.SetValue(d.suggestions[d.suggestionCursor] + "/")
				d.pathInput.CursorEnd()
				d.computeSuggestions()
			}
			return d, nil

		case "down":
			if len(d.suggestions) > 0 && d.suggestionCursor < len(d.suggestions)-1 {
				d.suggestionCursor++
			}
			return d, nil

		case "up":
			if len(d.suggestions) > 0 && d.suggestionCursor > 0 {
				d.suggestionCursor--
			}
			return d, nil
		}
	}

	var cmd tea.Cmd
	d.pathInput, cmd = d.pathInput.Update(msg)

	// Recompute suggestions when input changes.
	current := d.pathInput.Value()
	if current != d.lastInput {
		d.lastInput = current
		d.computeSuggestions()
	}

	return d, cmd
}

func (d *NewSessionDialog) computeSuggestions() {
	d.suggestions = nil
	d.suggestionCursor = 0

	raw := d.pathInput.Value()
	if raw == "" {
		return
	}

	expanded := d.expandPath(raw)

	// Check if the expanded path is itself a directory (user typed a complete path with trailing /).
	if info, err := os.Stat(expanded); err == nil && info.IsDir() && strings.HasSuffix(raw, "/") {
		// List children of this directory.
		entries, err := os.ReadDir(expanded)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			d.suggestions = append(d.suggestions, filepath.Join(expanded, entry.Name()))
			if len(d.suggestions) >= 5 {
				break
			}
		}
		d.shortenSuggestions()
		return
	}

	// Split into parent dir + prefix.
	parentDir := filepath.Dir(expanded)
	prefix := filepath.Base(expanded)

	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return
	}

	lowerPrefix := strings.ToLower(prefix)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(entry.Name()), lowerPrefix) {
			d.suggestions = append(d.suggestions, filepath.Join(parentDir, entry.Name()))
			if len(d.suggestions) >= 5 {
				break
			}
		}
	}
	d.shortenSuggestions()
}

// shortenSuggestions replaces home dir prefix with ~ for display.
func (d *NewSessionDialog) shortenSuggestions() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	for i, s := range d.suggestions {
		if strings.HasPrefix(s, home+"/") {
			d.suggestions[i] = "~" + s[len(home):]
		}
	}
}

// View renders the dialog.
// SetGroupLabel names the session group the next session joins ("" = none).
func (d *NewSessionDialog) SetGroupLabel(label string) { d.groupLabel = label }

// boxWidth is the dialog's outer width for the current terminal.
func (d *NewSessionDialog) boxWidth() int {
	return min(max(d.width-4, 30), 64)
}

func (d *NewSessionDialog) View() string {
	var b strings.Builder

	dialogWidth := d.boxWidth()
	title := TitleStyle.Render("New Session")
	b.WriteString(title)
	// DialogStyle spends 6 cells (border-inclusive width, padding 2 a side).
	b.WriteString(groupTitleSuffix("New Session", d.groupLabel, dialogWidth-6))
	b.WriteString("\n\n")
	b.WriteString(DimStyle.Render("Project directory:"))
	b.WriteString("\n")
	b.WriteString(d.pathInput.View())
	b.WriteString("\n")

	if len(d.suggestions) > 0 {
		b.WriteString("\n")
		for i, s := range d.suggestions {
			if i == d.suggestionCursor {
				b.WriteString(SelectionMarker(true).Render("▸ ") + SelectionPill(true).Render(s))
			} else {
				b.WriteString("  " + DimStyle.Render(s))
			}
			b.WriteString("\n")
		}
	}

	if d.err != "" {
		b.WriteString("\n")
		b.WriteString(ErrorStyle.Render("  " + d.err))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(DimStyle.Render("tab: complete  enter: create  esc: cancel"))

	// Center the dialog.
	box := DialogStyle.Width(dialogWidth).Render(b.String())

	// Center vertically and horizontally.
	return lipgloss.Place(d.width, d.height, lipgloss.Center, lipgloss.Center, box)
}

func (d *NewSessionDialog) expandPath(path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "~/") || path == "~" {
		home, _ := os.UserHomeDir()
		if path == "~" {
			return home
		}
		path = filepath.Join(home, path[2:])
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

// sessionRenameMsg is sent when the user confirms renaming a session.
type sessionRenameMsg struct {
	id       string
	newTitle string
}

// groupRenameMsg renames a session group; an empty name returns it to the
// label derived from its lead session.
type groupRenameMsg struct {
	id   string
	name string
}

// groupCreateMsg starts a new session group led by sessionID.
type groupCreateMsg struct {
	sessionID string
	name      string
}

// renameMode is what the rename dialog is naming.
type renameMode int

const (
	renameSession  renameMode = iota
	renameGroup               // an existing session group
	renameNewGroup            // a group about to be created for sessionID
)

// RenameDialog handles session rename flow, and names session groups — the
// same one-field prompt, so it is the same dialog.
type RenameDialog struct {
	titleInput textinput.Model
	visible    bool
	width      int
	height     int
	sessionID  string
	mode       renameMode
	groupID    string
}

// NewRenameDialog creates a new rename dialog.
func NewRenameDialog() *RenameDialog {
	ti := NewTextInput()
	ti.Placeholder = "session name"
	ti.CharLimit = 64
	ti.SetWidth(40)
	ti.Focus()

	return &RenameDialog{
		titleInput: ti,
	}
}

// Show makes the dialog visible, pre-filled with the current title.
func (d *RenameDialog) Show(sessionID, currentTitle string) {
	d.mode = renameSession
	d.titleInput.Placeholder = "session name"
	d.visible = true
	d.sessionID = sessionID
	d.titleInput.SetValue(currentTitle)
	d.titleInput.Focus()
	d.titleInput.CursorEnd()
}

// ShowGroup renames a session group, prefilled with its explicit name.
func (d *RenameDialog) ShowGroup(groupID, currentName string) {
	d.Show("", currentName)
	d.mode = renameGroup
	d.groupID = groupID
	d.titleInput.Placeholder = "blank = follow the lead session's title"
}

// ShowNewGroup names a new group the session sessionID will lead.
func (d *RenameDialog) ShowNewGroup(sessionID string) {
	d.Show(sessionID, "")
	d.mode = renameNewGroup
	d.titleInput.Placeholder = "blank = this session's title"
}

func (d *RenameDialog) Hide()           { d.visible = false; d.titleInput.Blur() }
func (d *RenameDialog) IsVisible() bool { return d.visible }
func (d *RenameDialog) SetSize(w, h int) {
	d.width = w
	d.height = h
	inputWidth := w - 10
	if inputWidth > 60 {
		inputWidth = 60
	}
	if inputWidth < 20 {
		inputWidth = 20
	}
	d.titleInput.SetWidth(inputWidth)
}

// Update handles input events for the rename dialog.
func (d *RenameDialog) Update(msg tea.Msg) (*RenameDialog, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "enter":
			newTitle := strings.TrimSpace(d.titleInput.Value())
			// A group's name may be blank — that is how it goes back to being
			// labelled from its lead — but a session's title may not.
			switch d.mode {
			case renameGroup:
				id := d.groupID
				d.Hide()
				return d, func() tea.Msg { return groupRenameMsg{id: id, name: newTitle} }
			case renameNewGroup:
				id := d.sessionID
				d.Hide()
				return d, func() tea.Msg { return groupCreateMsg{sessionID: id, name: newTitle} }
			}
			if newTitle == "" {
				return d, nil
			}
			id := d.sessionID
			d.Hide()
			return d, func() tea.Msg {
				return sessionRenameMsg{id: id, newTitle: newTitle}
			}
		case "esc":
			d.Hide()
			return d, nil
		}
	}

	var cmd tea.Cmd
	d.titleInput, cmd = d.titleInput.Update(msg)
	return d, cmd
}

// View renders the rename dialog.
func (d *RenameDialog) View() string {
	var b strings.Builder

	title, label := "Rename Session", "New title:"
	switch d.mode {
	case renameGroup:
		title, label = "Rename Group", "Group name:"
	case renameNewGroup:
		title, label = "New Group", "Group name:"
	}
	b.WriteString(TitleStyle.Render(title))
	b.WriteString("\n\n")
	b.WriteString(DimStyle.Render(label))
	b.WriteString("\n")
	b.WriteString(d.titleInput.View())
	b.WriteString("\n\n")
	hint := "enter: rename • esc: cancel"
	if d.mode == renameNewGroup {
		hint = "enter: create • esc: cancel"
	}
	b.WriteString(DimStyle.Render(hint))

	dialogWidth := d.width - 4
	if dialogWidth > 64 {
		dialogWidth = 64
	}
	if dialogWidth < 30 {
		dialogWidth = 30
	}

	box := DialogStyle.Width(dialogWidth).Render(b.String())
	return lipgloss.Place(d.width, d.height, lipgloss.Center, lipgloss.Center, box)
}

// ConfirmDialog handles confirmation prompts (e.g., delete session).
type ConfirmDialog struct {
	visible    bool
	width      int
	height     int
	onYes      func() tea.Msg
	dialogType string // "danger", "warning", "info"
	title      string
	subject    string
	details    []string

	// scanLine is an extra bullet populated asynchronously (e.g. the result of
	// a process scan that's too slow to run on the Update loop). scanGen guards
	// against a stale scan writing onto a later prompt: SetScan only applies
	// when its gen matches the gen recorded when the dialog was shown.
	scanLine string
	scanGen  int
	// scanPending holds y/Enter until the scan's result lands. Every scan today
	// guards a worktree removal (`git worktree remove --force`), and the scan
	// is where the live uncommitted-changes check rides: the cached dirty flag
	// can be minutes old for an idle repo, so confirming before the scan
	// answers could discard edits the dialog never warned about.
	scanPending bool

	// requireConfirm gates y/Enter behind an explicit checkbox the user must
	// tick first — a safety brake for the heaviest deletes (e.g. forgetting a
	// whole origin group). confirmChecked tracks the tick; confirmLabel is the
	// caption. Reset on every Show* so the gate never leaks across prompts.
	requireConfirm bool
	confirmChecked bool
	confirmLabel   string

	// yesOnly makes Enter inert so only an explicit `y` confirms — the default
	// answer is "no". Used when closing something that is still working: a
	// reflexive Enter must not stop it. Reset on every Show*.
	yesOnly bool
}

// NewConfirmDialog creates a new confirmation dialog.
func NewConfirmDialog() *ConfirmDialog {
	return &ConfirmDialog{}
}

// ShowDanger shows a danger-style confirmation dialog (red border).
func (d *ConfirmDialog) ShowDanger(title, subject string, details []string, onYes func() tea.Msg) {
	d.visible = true
	d.dialogType = "danger"
	d.title = title
	d.subject = subject
	d.details = details
	d.onYes = onYes
	d.scanLine = ""
	d.scanGen = 0 // 0 is unused (nextHolderScanGen yields ≥1); invalidates any in-flight scan
	d.scanPending = false
	d.resetCheckbox()
}

// ShowWarning shows a warning-style confirmation dialog (yellow border).
func (d *ConfirmDialog) ShowWarning(title, subject string, details []string, onYes func() tea.Msg) {
	d.visible = true
	d.dialogType = "warning"
	d.title = title
	d.subject = subject
	d.details = details
	d.onYes = onYes
	d.scanLine = ""
	d.scanGen = 0
	d.scanPending = false
	d.resetCheckbox()
}

// resetCheckbox clears the safety-checkbox gate. Called from every Show* so a
// prior prompt's checkbox state never carries into the next one.
func (d *ConfirmDialog) resetCheckbox() {
	d.requireConfirm = false
	d.confirmChecked = false
	d.confirmLabel = ""
	d.yesOnly = false
}

// RequireYes makes Enter inert so only `y` confirms (default is "no"). Chain
// it after a Show* call, like RequireCheckbox.
func (d *ConfirmDialog) RequireYes() { d.yesOnly = true }

// RequireCheckbox gates this prompt behind an explicit checkbox the user must
// tick (space) before y/Enter acts. Chain it after a Show* call, like StartScan.
func (d *ConfirmDialog) RequireCheckbox(label string) {
	d.requireConfirm = true
	d.confirmChecked = false
	d.confirmLabel = label
}

// StartScan records the generation for an in-flight async scan and shows a
// placeholder line. A subsequent SetScan with the same gen replaces it. Until
// it does, y/Enter is held (scanPending) — esc still cancels.
func (d *ConfirmDialog) StartScan(gen int, placeholder string) {
	d.scanGen = gen
	d.scanLine = placeholder
	d.scanPending = true
}

// SetScan replaces the async scan line, but only if the dialog is still showing
// the prompt that started this scan (gen match) — so a stale result from a
// dismissed dialog can't leak onto a later one.
func (d *ConfirmDialog) SetScan(gen int, line string) {
	if d.visible && gen == d.scanGen {
		d.scanLine = line
		d.scanPending = false
	}
}

// Show shows a basic info-style confirmation dialog (backward compatible).
func (d *ConfirmDialog) Show(message string, onYes func() tea.Msg) {
	d.visible = true
	d.dialogType = "info"
	d.title = message
	d.subject = ""
	d.details = nil
	d.onYes = onYes
	d.scanLine = ""
	d.scanGen = 0
	d.scanPending = false
	d.resetCheckbox()
}

func (d *ConfirmDialog) Hide()           { d.visible = false }
func (d *ConfirmDialog) IsVisible() bool { return d.visible }
func (d *ConfirmDialog) SetSize(w, h int) {
	d.width = w
	d.height = h
}

func (d *ConfirmDialog) Update(msg tea.Msg) (*ConfirmDialog, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		switch keyMsg.String() {
		case "space":
			if d.requireConfirm {
				d.confirmChecked = !d.confirmChecked
			}
			return d, nil
		case "y", "enter":
			if keyMsg.String() == "enter" && d.yesOnly {
				d.Hide() // default is "no": Enter declines, only an explicit y confirms
				return d, nil
			}
			if d.confirmLocked() {
				return d, nil // gated: tick the checkbox (space) first, or wait for the scan
			}
			d.Hide()
			if d.onYes != nil {
				return d, func() tea.Msg { return d.onYes() }
			}
			return d, nil
		case "n", "N", "esc":
			d.Hide()
			return d, nil
		}
	}
	return d, nil
}

// confirmLocked reports whether y/Enter is currently refused: the checkbox is
// unticked, or an async scan the confirm depends on hasn't answered yet. The
// key handler and the button's greyed look both read it, so the button never
// looks live while the key is dead.
func (d *ConfirmDialog) confirmLocked() bool {
	return (d.requireConfirm && !d.confirmChecked) || d.scanPending
}

func (d *ConfirmDialog) borderColor() color.Color {
	switch d.dialogType {
	case "danger":
		return ColorRed
	case "warning":
		return ColorYellow
	default:
		return ColorAccent
	}
}

func (d *ConfirmDialog) View() string {
	bc := d.borderColor()

	var b strings.Builder

	// Title with warning icon for danger.
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(bc)
	if d.dialogType == "danger" {
		b.WriteString(titleStyle.Render("⚠ " + d.title))
	} else {
		b.WriteString(titleStyle.Render(d.title))
	}

	// Subject (quoted session name).
	if d.subject != "" {
		b.WriteString("\n\n")
		b.WriteString(lipgloss.NewStyle().Bold(true).Foreground(ColorText).Render(fmt.Sprintf(`"%s"`, d.subject)))
	}

	// Detail bullets.
	if len(d.details) > 0 {
		b.WriteString("\n")
		for _, detail := range d.details {
			b.WriteString("\n")
			b.WriteString(DimStyle.Render("  • " + detail))
		}
	}

	// Async scan line (e.g. processes that will be terminated), filled in after
	// the dialog is shown.
	if d.scanLine != "" {
		if len(d.details) == 0 {
			b.WriteString("\n")
		}
		b.WriteString("\n")
		b.WriteString(DimStyle.Render("  • " + d.scanLine))
	}

	// Safety checkbox: a tick the user must set before the action unlocks.
	if d.requireConfirm {
		b.WriteString("\n\n")
		if d.confirmChecked {
			b.WriteString(lipgloss.NewStyle().Foreground(ColorAccent).Bold(true).Render("◉ " + d.confirmLabel))
		} else {
			b.WriteString(DimStyle.Render("○ "+d.confirmLabel) + DimStyle.Render("  (space to confirm)"))
		}
	}

	// Buttons.
	b.WriteString("\n\n")
	actionLabel := "y Confirm"
	if d.dialogType == "danger" {
		actionLabel = "y Delete"
	}
	// Grey the action while it's locked (checkbox unticked or scan pending).
	actionBg, actionFg := bc, ColorBg
	if d.confirmLocked() {
		actionBg, actionFg = ColorBorder, ColorTextDim
	}
	cancelLabel := "n Cancel"
	if d.yesOnly {
		cancelLabel = "n / Enter Cancel" // Enter is the default answer here: it declines
	}
	actionBtn := lipgloss.NewStyle().
		Background(actionBg).
		Foreground(actionFg).
		Bold(true).
		Padding(0, 1).
		Render(actionLabel)

	cancelBtn := lipgloss.NewStyle().
		Background(ColorBorder).
		Foreground(ColorText).
		Padding(0, 1).
		Render(cancelLabel)
	b.WriteString(actionBtn + "  " + cancelBtn)

	boxStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(bc).
		Padding(1, 2).
		Width(50)

	box := boxStyle.Render(b.String())
	return lipgloss.Place(d.width, d.height, lipgloss.Center, lipgloss.Center, box)
}
