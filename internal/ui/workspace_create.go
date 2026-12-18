package ui

import (
	"crypto/rand"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/brizzai/fleet/internal/ticket"
	"github.com/brizzai/fleet/internal/workspace"
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// PendingWorkspace represents an in-flight workspace creation shown as a phantom sidebar entry.
type PendingWorkspace struct {
	ID       string // unique ID for matching results back
	Name     string // display name
	RepoPath string // which repo group to show under
	// GroupID is the session group the session being created will join, so
	// the phantom renders in that group's section rather than at the top.
	GroupID string
	Frame   int // spinner animation frame counter
}

func generatePendingID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("pending-%x", b)
}

// Messages for workspace creation flow.
type (
	workspaceCreateMsg struct {
		name, branch, baseBranch string
		repoPath                 string
		provider                 workspace.Provider
		// ticket is the issue this branch name was derived from, nil when the
		// user typed a name. Carried rather than re-fetched: the dialog
		// already paid the round trip while the user was looking at the form,
		// and a second fetch can fail differently. It also carries which
		// tracker answered, which is what names the tracker in the status line
		// once the worktree exists and the repo path is out of scope.
		ticket *ticket.Ticket
	}
	workspaceCreateResultMsg struct {
		info      *workspace.WorkspaceInfo
		err       error
		pendingID string
		repoPath  string
		// ticket describes what was materialized into the new worktree, nil
		// when there was no ticket or nothing usable landed. ticketErr is
		// advisory only — the session always starts (see the closure in
		// app.go's workspaceCreateMsg handler).
		ticket    *ticket.Result
		ticketErr error
		// ticketTracker is the provider's display name, for the status line.
		ticketTracker string
	}
	// deleteCleanupDoneMsg fires when finalizeDelete's background cleanup
	// (tmux kill, hook removal, optional workspace destroy) completes. The
	// Update handler uses sessionID to drop the entry from finalizingDeletes;
	// workspaceErr surfaces destroy failures to the user. On failure, repoPath
	// + remainingHolders let the handler re-pin the worktree and name what's
	// still holding it (part B); on success they let it clear a prior failure.
	// destroyAttempted is true only when a worktree destroy actually ran, so the
	// handler can ignore the (always-set) repoPath on plain session deletes.
	deleteCleanupDoneMsg struct {
		sessionID        string
		workspaceErr     error
		repoPath         string
		workspaceName    string
		remainingHolders []string
		destroyAttempted bool
	}
)

// CreateWorkspaceDialog handles workspace creation input.
type CreateWorkspaceDialog struct {
	visible     bool
	width       int
	height      int
	nameInput   textinput.Model
	branchInput textinput.Model
	focusIndex  int // 0=name/branch, 1=branch (custom mode only)
	creating    bool
	err         string
	frame       int
	isNative    bool // true for git worktree (single field), false for custom shell
	repoPath    string
	provider    workspace.Provider
}

// NewCreateWorkspaceDialog creates a new create workspace dialog.
func NewCreateWorkspaceDialog() *CreateWorkspaceDialog {
	ni := NewTextInput()
	ni.Placeholder = "workspace name"
	ni.CharLimit = 64
	ni.SetWidth(40)
	ni.Focus()

	bi := NewTextInput()
	bi.Placeholder = "branch name"
	bi.CharLimit = 128
	bi.SetWidth(40)

	return &CreateWorkspaceDialog{
		nameInput:   ni,
		branchInput: bi,
	}
}

func (d *CreateWorkspaceDialog) Show(provider workspace.Provider, repoPath string) {
	d.visible = true
	d.creating = false
	d.err = ""
	d.provider = provider
	d.repoPath = repoPath
	d.isNative = !provider.IsCustom()

	if d.isNative {
		// Native git mode: single branch input.
		d.focusIndex = 0
		d.branchInput.SetValue("")
		d.branchInput.Placeholder = "branch name (e.g. feature/login)"
		d.branchInput.Focus()
		d.nameInput.Blur()
	} else {
		// Custom shell mode: name + branch inputs.
		d.focusIndex = 0
		d.nameInput.SetValue("")
		d.branchInput.SetValue("")
		d.branchInput.Placeholder = "branch (optional)"
		d.nameInput.Focus()
		d.branchInput.Blur()
	}
}

func (d *CreateWorkspaceDialog) Hide() {
	d.visible = false
	d.nameInput.Blur()
	d.branchInput.Blur()
}

func (d *CreateWorkspaceDialog) IsVisible() bool { return d.visible }

func (d *CreateWorkspaceDialog) SetSize(w, h int) {
	d.width = w
	d.height = h
}

// SetCreating sets the creating state (shows spinner).
func (d *CreateWorkspaceDialog) SetCreating(creating bool) {
	d.creating = creating
	d.frame = 0
}

// SetError sets an error message and re-enables inputs.
func (d *CreateWorkspaceDialog) SetError(err string) {
	d.err = err
	d.creating = false
}

func (d *CreateWorkspaceDialog) updateFocus() {
	if d.isNative {
		// Native mode only has branch input.
		d.branchInput.Focus()
		d.nameInput.Blur()
		return
	}
	if d.focusIndex == 0 {
		d.nameInput.Focus()
		d.branchInput.Blur()
	} else {
		d.nameInput.Blur()
		d.branchInput.Focus()
	}
}

// Update handles key events.
func (d *CreateWorkspaceDialog) Update(msg tea.Msg) (*CreateWorkspaceDialog, tea.Cmd) {
	keyMsg, isKey := msg.(tea.KeyMsg)

	if d.creating {
		// Only allow esc during creation; ignore everything else.
		if isKey && keyMsg.String() == "esc" {
			d.Hide()
		}
		return d, nil
	}

	// Non-key messages (notably tea.PasteMsg for cmd+v, which is not a KeyMsg
	// in Bubble Tea v2) still need to reach the focused text input.
	if !isKey {
		return d.routeToInput(msg)
	}

	switch keyMsg.String() {
	case "esc":
		d.Hide()
		repoPath := d.repoPath
		return d, func() tea.Msg { return showWorktreeDialogMsg{repoPath: repoPath} }
	case "tab", "down":
		if !d.isNative {
			d.focusIndex = (d.focusIndex + 1) % 2
			d.updateFocus()
		}
		return d, nil
	case "shift+tab", "up":
		if !d.isNative {
			d.focusIndex = (d.focusIndex + 1) % 2
			d.updateFocus()
		}
		return d, nil
	case "enter":
		if d.isNative {
			// Native git mode: branch is the only input.
			branch := strings.TrimSpace(d.branchInput.Value())
			if errMsg := workspace.ValidateBranchName(branch); errMsg != "" {
				d.err = errMsg
				return d, nil
			}
			d.err = ""
			name := workspace.SanitizeBranchName(branch)
			provider := d.provider
			repoPath := d.repoPath
			return d, func() tea.Msg {
				return workspaceCreateMsg{name: name, branch: branch, repoPath: repoPath, provider: provider}
			}
		}
		// Custom shell mode.
		name := strings.TrimSpace(d.nameInput.Value())
		if name == "" {
			d.err = "Name cannot be empty"
			return d, nil
		}
		d.err = ""
		branch := strings.TrimSpace(d.branchInput.Value())
		provider := d.provider
		repoPath := d.repoPath
		return d, func() tea.Msg {
			return workspaceCreateMsg{name: name, branch: branch, repoPath: repoPath, provider: provider}
		}
	}

	return d.routeToInput(msg)
}

// routeToInput forwards a message — a fall-through key, or a non-key msg like
// tea.PasteMsg (cmd+v) — to the focused text input, applying branch-name
// sanitization to the branch field.
func (d *CreateWorkspaceDialog) routeToInput(msg tea.Msg) (*CreateWorkspaceDialog, tea.Cmd) {
	var cmd tea.Cmd
	branchTouched := false
	if d.isNative {
		d.branchInput, cmd = d.branchInput.Update(msg)
		branchTouched = true
	} else if d.focusIndex == 0 {
		d.nameInput, cmd = d.nameInput.Update(msg)
	} else {
		d.branchInput, cmd = d.branchInput.Update(msg)
		branchTouched = true
	}
	if branchTouched {
		current := d.branchInput.Value()
		sanitized, newPos := workspace.SanitizeBranchInputWithCursor(current, d.branchInput.Position())
		if sanitized != current {
			d.branchInput.SetValue(sanitized)
			d.branchInput.SetCursor(newPos)
		}
	}
	return d, cmd
}

// View renders the create workspace dialog.
func (d *CreateWorkspaceDialog) View() string {
	var b strings.Builder

	b.WriteString(TitleStyle.Render("Create Workspace"))
	b.WriteString("\n\n")

	if d.creating {
		name := d.branchInput.Value()
		if !d.isNative {
			name = d.nameInput.Value()
		}
		spinner := spinnerFrames[d.frame%len(spinnerFrames)]
		b.WriteString(lipgloss.NewStyle().Foreground(ColorAccent).Render("  "+spinner) + " " + lipgloss.NewStyle().Foreground(ColorText).Render("Creating \""+name+"\"..."))
		b.WriteString("\n")
		if d.isNative {
			b.WriteString(DimStyle.Render("    Running git worktree add"))
		} else {
			b.WriteString(DimStyle.Render("    Running provider command"))
		}
		b.WriteString("\n\n")
		b.WriteString(DimStyle.Render("esc: cancel"))
		return d.wrapDialog(b.String())
	}

	if d.isNative {
		// Native git mode: single branch input with path preview.
		b.WriteString(DimStyle.Render("Branch:"))
		b.WriteString("\n")
		b.WriteString(d.branchInput.View())
		b.WriteString("\n")

		// Path preview.
		branch := strings.TrimSpace(d.branchInput.Value())
		if branch != "" {
			name := workspace.SanitizeBranchName(branch)
			b.WriteString(worktreePathPreviewLine(d.repoPath, d.provider, name))
			b.WriteString("\n")
		}
	} else {
		// Custom shell mode: name + branch inputs.
		b.WriteString(DimStyle.Render("Name:"))
		b.WriteString("\n")
		b.WriteString(d.nameInput.View())
		b.WriteString("\n\n")

		b.WriteString(DimStyle.Render("Branch (optional):"))
		b.WriteString("\n")
		b.WriteString(d.branchInput.View())
		b.WriteString("\n")
	}

	if d.err != "" {
		b.WriteString("\n")
		b.WriteString(ErrorStyle.Render("  " + d.err))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	if d.isNative {
		b.WriteString(DimStyle.Render("enter: create  esc: back"))
	} else {
		b.WriteString(DimStyle.Render("enter: create  tab: next  esc: back"))
	}

	return d.wrapDialog(b.String())
}

func (d *CreateWorkspaceDialog) wrapDialog(content string) string {
	dialogWidth := d.width - 4
	if dialogWidth > 64 {
		dialogWidth = 64
	}
	if dialogWidth < 30 {
		dialogWidth = 30
	}

	box := DialogStyle.Width(dialogWidth).Render(content)
	return lipgloss.Place(d.width, d.height, lipgloss.Center, lipgloss.Center, box)
}

// worktreePathPreviewLine is the "→ <path>" line under a creation dialog's
// branch field. When worktree_path is set anywhere it names the file it came
// from, since three places can set it and the preview is where someone asks
// why a worktree is about to land somewhere unexpected.
func worktreePathPreviewLine(repoPath string, p workspace.Provider, name string) string {
	line := "  → " + workspace.WorktreePathPreview(repoPath, workspace.ProviderPathTemplate(p), name)
	if src := workspace.ProviderPathSource(p); src != "" {
		line += "  (from " + src + ")"
	}
	return DimStyle.Render(line)
}
