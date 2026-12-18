package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/claudeaccount"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/envflag"
)

// Telemetry modes. Full sends usage events tagged with the user's git
// name/email; Minimal ("Basic" in the UI) sends the same events anonymously,
// with no identity and no people profile; Off sends nothing.
const (
	TelemetryFull    = "full"
	TelemetryMinimal = "minimal"
	TelemetryOff     = "off"
)

// Session-suspend modes control how aggressively fleet hibernates idle sessions
// under system memory pressure (see GetSessionSuspendMode). Off disables it;
// Light is a critical-pressure safety net; Balanced and Aggressive shed idle
// sessions earlier. Default is Light.
const (
	SuspendOff        = "off"
	SuspendLight      = "light"
	SuspendBalanced   = "balanced"
	SuspendAggressive = "aggressive"
)

// Account-usage styles control the top-right per-account quota readout (see
// GetAccountUsageStyle). Split gives each window its own countdown
// ("12%(2h) 34%(4d)"); Grouped pools them ("12%/34% (2h/4d)"); Off hides the
// strip. Default is Split.
//
// The two visible styles are the same width by construction — four tokens plus
// five characters of glue either way — so this is a grouping preference, not a
// density ladder. Naming one of them "compact" would promise a width saving
// that does not exist.
//
// Deliberately a fixed shape rather than one the renderer picks: the readout
// used to rotate between the two windows on a timer and re-fit itself against
// whatever the breadcrumb left over, so a corner of the screen changed without
// anyone touching it.
const (
	AccountUsageSplit   = "split"
	AccountUsageGrouped = "grouped"
	AccountUsageOff     = "off"
)

// Config holds user-configurable settings.
type Config struct {
	TickIntervalSec    int    `json:"tick_interval_sec,omitempty"`
	DefaultProjectPath string `json:"default_project_path,omitempty"`
	Editor             string `json:"editor,omitempty"`
	Theme              string `json:"theme,omitempty"`
	AutoNameSessions   *bool  `json:"auto_name_sessions,omitempty"`
	AutoUpdate         *bool  `json:"auto_update,omitempty"`
	CopyClaudeSettings *bool  `json:"copy_claude_settings,omitempty"`
	// WorktreePath is where new worktrees go, as a template over {{repo}} and
	// {{name}} (see workspace.ResolveWorktreePath), e.g. "../{{repo}}.worktrees"
	// or "~/worktrees". Empty keeps the sibling layout ../{{repo}}-{{name}}.
	// A repo's .fleet.json / .fleet.local.json worktree_path overrides it.
	WorktreePath         string `json:"worktree_path,omitempty"`
	ConfirmBeforeRestart *bool  `json:"confirm_before_restart,omitempty"`
	// OriginDeleteRemovesWorktrees controls what forgetting a whole origin row
	// does to worktree directories on disk. Default true: each checkout follows
	// its own rule (worktrees get `git worktree remove`, the main repo's folder
	// is kept). False: nothing is removed from disk — every checkout is just
	// un-tracked.
	OriginDeleteRemovesWorktrees *bool `json:"origin_delete_removes_worktrees,omitempty"`
	// AutoGroupSessions lets a session started from inside another one — `fleet
	// wt`/`fleet add` run by an agent — join its parent's session group, pulling
	// the parent into a new group if it has none. Default false: grouping then
	// happens only when someone asks for it (`--group`, "Move to Group…"), so a
	// user who never wanted groups keeps the sidebar they had.
	AutoGroupSessions *bool  `json:"auto_group_sessions,omitempty"`
	EnterMode         string `json:"enter_mode,omitempty"`       // "attach" or "split"
	StatusIndicator   string `json:"status_indicator,omitempty"` // "icon" (default) or "bar"
	// TelemetryMode is the three-way telemetry preference: "full" (usage +
	// git name/email), "minimal" (the same usage, anonymously), or "off"
	// (nothing). Read via GetTelemetryMode, which migrates
	// the legacy Telemetry bool below when this is unset.
	TelemetryMode string `json:"telemetry_mode,omitempty"`
	// Telemetry is the legacy on/off flag, kept only for migration — new writes
	// go to TelemetryMode. See GetTelemetryMode.
	Telemetry    *bool  `json:"telemetry,omitempty"`
	DefaultAgent string `json:"default_agent,omitempty"` // "claude" or "codex"
	DrawerHeight int    `json:"drawer_height,omitempty"` // terminal-drawer body rows (default 12)
	// SessionSuspendMode controls auto-hibernation of idle sessions under memory
	// pressure: "off", "light" (default), "balanced", or "aggressive". Read via
	// GetSessionSuspendMode. See internal/ui suspend sweep.
	SessionSuspendMode string `json:"session_suspend_mode,omitempty"`

	// TicketStartState controls the one mutation fleet ever makes against a
	// ticket tracker: moving an issue to its first started state when a
	// worktree is created from it. Default true — creating a worktree from a
	// ticket is an unambiguous "I'm starting this", and without it the board
	// stays stale until the first push. Deliberately its own switch rather than
	// riding the read path: "fleet writes to my tracker" deserves its own
	// consent. Read via IsTicketStartStateEnabled.
	//
	// One switch for every tracker, not one per tracker: the consent it records
	// is "fleet may write to my board", which is not a thing anyone means
	// differently about Linear and Jira.
	TicketStartState *bool `json:"ticket_start_state,omitempty"`

	// LinearTicketStart is the pre-Jira name for TicketStartState, still read
	// so an existing config keeps working. Superseded rather than migrated:
	// rewriting a user's config file to rename a key they set deliberately is a
	// bigger intrusion than reading two names.
	LinearTicketStart *bool `json:"linear_ticket_start,omitempty"`

	// AccountStrategy picks which Claude account a new session runs under. The
	// values are claudeaccount.Strategies, resolved by claudeaccount.ParseStrategy
	// via GetAccountStrategy — deliberately not restated here, since a stale copy
	// of that list in this package is exactly what made one mode unreachable.
	// Accounts themselves live in accounts.json, not here — this file is
	// published in bug reports.
	AccountStrategy string `json:"account_strategy,omitempty"`
	// DefaultAccount is the account email used under the "manual" strategy.
	DefaultAccount string `json:"default_account,omitempty"`
	// AllowedAccounts restricts which accounts may be used under a given origin,
	// keyed the same way as collapsed_groups / snoozed_groups ("origin:<key>").
	// An absent or empty entry means every account is allowed, so the common
	// case configures nothing.
	AllowedAccounts map[string][]string `json:"allowed_accounts,omitempty"`

	// Sidebar display toggles. All default to true (on) via the *bool nil
	// pattern, so an unconfigured fleet renders the full vocabulary. Each is
	// surfaced in the Appearance category of the Settings dialog and drives a
	// package-level render flag in the ui package (see ApplyDisplayConfig).
	ShowAgentGlyphs *bool `json:"show_agent_glyphs,omitempty"` // per-session ✻/◇ agent sigil
	// ShowAccountUsage is the legacy on/off flag for the top-right quota
	// readout, kept only for migration — new writes go to AccountUsageStyle.
	// See GetAccountUsageStyle.
	ShowAccountUsage *bool `json:"show_account_usage,omitempty"`
	// AccountUsageStyle picks the shape of the top-right per-account quota
	// readout: "split", "grouped", or "off". Read via GetAccountUsageStyle,
	// which migrates the legacy ShowAccountUsage bool when this is unset.
	AccountUsageStyle  string `json:"account_usage_style,omitempty"`
	ShowStatusPills    *bool  `json:"show_status_pills,omitempty"`    // header "2● 1◐" status summary
	ShowPRBadges       *bool  `json:"show_pr_badges,omitempty"`       // "#123 ✓" PR badge on checkout headers
	ShowDirtyIndicator *bool  `json:"show_dirty_indicator,omitempty"` // "*" dirty-worktree marker
	ShowSlotBadges     *bool  `json:"show_slot_badges,omitempty"`     // "[N]" hotkey slot badge
	ShowHeaderCounts   *bool  `json:"show_header_counts,omitempty"`   // session count on origin/checkout headers
	// SessionLiveStats shows cost, idle time and account quota for the selected
	// session in the preview footer (default: true). Config-only on purpose: it is
	// a quiet detail line, not a sidebar column.
	SessionLiveStats *bool  `json:"session_live_stats,omitempty"`
	ChevronStyle     string `json:"chevron_style,omitempty"`   // "triangle" (default ▾▸) or "plusminus" (−+)
	SidebarDensity   string `json:"sidebar_density,omitempty"` // "normal" (default) or "compact" (no inter-group gap)

	// AnalyticsConsentSeen is true once the user has been shown the
	// first-launch consent prompt and answered it (either way). When false,
	// the TUI shows the prompt before initializing analytics.
	AnalyticsConsentSeen bool `json:"analytics_consent_seen,omitempty"`

	// DisplayOnboardingSeen is true once the user has been shown the
	// first-launch theme/onboarding screen (whether they picked a theme or
	// skipped). When false, the TUI shows it after the consent prompt.
	DisplayOnboardingSeen bool `json:"display_onboarding_seen,omitempty"`

	// ReleaseNotesSeenVersion is the newest release version the user has viewed
	// in the "What's New" reel (normalized, e.g. "2.15.0"). The top-right
	// What's New badge shows only while a newer highlighted release exists; on a
	// fresh install it's seeded to the running version so pre-existing releases
	// don't nag. See GetReleaseNotesSeenVersion / MarkReleaseNotesSeen.
	ReleaseNotesSeenVersion string `json:"release_notes_seen_version,omitempty"`

	// StatsRecapSeenWeek is the Monday (YYYY-MM-DD, local) of the last weekly
	// Stats recap the user has opened. The "Your week" badge shows only while
	// the last full week has a recap and differs from this. Not a Settings row.
	StatsRecapSeenWeek string `json:"stats_recap_seen_week,omitempty"`

	// SeenTips records IDs of one-time (tipOnce) contextual tips the user has
	// dismissed or that have timed out, so they never reappear. Recurring,
	// condition-driven tips are not stored here — they reset in-memory.
	SeenTips []string `json:"seen_tips,omitempty"`

	// FeatureUsage counts how many times the user has invoked a feature that a
	// contextual tip teaches (keyed by the tip's id). Once the count reaches the
	// tip's learned threshold the tip retires for good — the user has clearly
	// discovered the feature, so there's no point still teaching it. Counting
	// stops at the threshold, so this map only grows to a small bound.
	FeatureUsage map[string]int `json:"feature_usage,omitempty"`

	// loadedFromDisk records whether Load read an existing config file. It is
	// unexported (never serialized) and powers IsFirstRun: a brand-new install
	// has no config.json, so this is the one signal that doesn't depend on the
	// telemetry/consent path.
	loadedFromDisk bool

	// unknownKeys preserves any top-level JSON keys present on disk that this
	// binary's struct doesn't recognize — e.g. a field a newer fleet wrote that
	// an older binary would otherwise silently drop on the next Save. Captured
	// in Load, re-merged in Save. Unexported, so the struct path never
	// serializes it; it is re-injected manually by marshal.
	unknownKeys map[string]json.RawMessage
}

// IsFirstRun reports whether this is a genuinely fresh install — no config file
// existed when Load ran. Used to decide whether to show first-run experiences
// (e.g. theme onboarding) on launches that skip the consent prompt.
func (c *Config) IsFirstRun() bool { return !c.loadedFromDisk }

// GetDefaultAgent returns the default coding agent for new sessions (one of
// agent.All). The stored value is normalized (trimmed +
// lower-cased) so hand-edited configs like "Codex" or " codex " resolve
// correctly instead of silently falling back.
func (c *Config) GetDefaultAgent() string {
	if a := strings.TrimSpace(strings.ToLower(c.DefaultAgent)); agent.Known(a) {
		return a
	}
	return string(agent.Default)
}

// GetAccountStrategy returns the normalized Claude-account assignment strategy.
//
// Delegated to claudeaccount.ParseStrategy rather than switching here, which is
// what this used to do: the strategy set grew a member (the least-used split)
// and this copy did not, so it flattened every least-used value back to the
// legacy alias. That silently made one whole mode unreachable — the config
// round-trip lost it, the Settings cycler could never leave the value the alias
// mapped to, and the label reported a mode the user had not chosen.
//
// One list of strategies, one parser. Enumerating the values in a doc comment
// here is the same mistake in prose, so it doesn't.
func (c *Config) GetAccountStrategy() string {
	return claudeaccount.ParseStrategy(c.AccountStrategy)
}

// GetAllowedAccounts returns the account emails permitted under the given
// origin key. An empty result means unrestricted — the default for every origin.
func (c *Config) GetAllowedAccounts(originKey string) []string {
	if len(c.AllowedAccounts) == 0 {
		return nil
	}
	return c.AllowedAccounts[originKey]
}

// SetAllowedAccounts records which accounts may run under originKey and
// persists it.
//
// An empty list deletes the entry rather than storing one. Absent already means
// unrestricted, and that is exactly what "every account is allowed" is — so
// writing out an exhaustive list would be a different policy wearing the same
// face: the next account added would be silently locked out of this origin, with
// nothing on screen to say why. Deleting also lets omitempty drop the whole map
// back out of the file once the last restriction goes.
func (c *Config) SetAllowedAccounts(originKey string, emails []string) error {
	if len(emails) == 0 {
		delete(c.AllowedAccounts, originKey)
		if len(c.AllowedAccounts) == 0 {
			c.AllowedAccounts = nil
		}
	} else {
		if c.AllowedAccounts == nil {
			c.AllowedAccounts = make(map[string][]string, 1)
		}
		c.AllowedAccounts[originKey] = emails
	}
	if err := c.Save(); err != nil {
		debuglog.Logger.Error("config: save allowed accounts", "origin", originKey, "err", err)
		return err
	}
	return nil
}

// GetReleaseNotesSeenVersion returns the newest release version the user has
// viewed in the What's New reel ("" if never).
func (c *Config) GetReleaseNotesSeenVersion() string {
	return c.ReleaseNotesSeenVersion
}

// GetStatsRecapSeenWeek returns the Monday (YYYY-MM-DD) of the last weekly
// recap the user opened ("" if never).
func (c *Config) GetStatsRecapSeenWeek() string {
	return c.StatsRecapSeenWeek
}

// SetStatsRecapSeenWeek records the recap week the user has opened and
// persists it, so the "Your week" badge clears until the next week.
func (c *Config) SetStatsRecapSeenWeek(week string) {
	if week == "" || week == c.StatsRecapSeenWeek {
		return
	}
	c.StatsRecapSeenWeek = week
	if err := c.Save(); err != nil {
		debuglog.Logger.Error("config: save stats recap seen week", "week", week, "err", err)
	}
}

// MarkReleaseNotesSeen records the newest release version the user has viewed
// and persists it, so the What's New badge clears until a newer release ships.
func (c *Config) MarkReleaseNotesSeen(version string) {
	if version == "" || version == c.ReleaseNotesSeenVersion {
		return
	}
	c.ReleaseNotesSeenVersion = version
	if err := c.Save(); err != nil {
		debuglog.Logger.Error("config: save release notes seen", "version", version, "err", err)
	}
}

// IsTipSeen reports whether a one-time tip has been dismissed or has timed out.
func (c *Config) IsTipSeen(id string) bool {
	for _, s := range c.SeenTips {
		if s == id {
			return true
		}
	}
	return false
}

// FeatureUsageCount returns how many times the tip-taught feature keyed by id
// has been used (0 if never).
func (c *Config) FeatureUsageCount(id string) int {
	return c.FeatureUsage[id]
}

// NoteFeatureUsed records one use of a tip-taught feature and persists it, but
// only while the count is still below threshold. Once the tip is learned we
// stop counting, so this writes to disk at most `threshold` times per feature
// over the app's lifetime rather than on every keypress.
func (c *Config) NoteFeatureUsed(id string, threshold int) {
	if c.FeatureUsage[id] >= threshold {
		return
	}
	if c.FeatureUsage == nil {
		c.FeatureUsage = map[string]int{}
	}
	c.FeatureUsage[id]++
	if err := c.Save(); err != nil {
		debuglog.Logger.Error("config: save feature usage", "id", id, "err", err)
	}
}

// IsAutoNameEnabled returns whether auto-naming is enabled (default: true).
func (c *Config) IsAutoNameEnabled() bool {
	if c.AutoNameSessions == nil {
		return true
	}
	return *c.AutoNameSessions
}

// IsAutoUpdateEnabled returns whether auto-update is enabled (default: true).
// FLEET_AUTO_UPDATE_DISABLED takes precedence over the config file when truthy
// (1/true/yes/y/on) — useful for running a local dev build without the
// auto-updater overwriting it with the latest release.
func (c *Config) IsAutoUpdateEnabled() bool {
	if envflag.Set("FLEET_AUTO_UPDATE_DISABLED") {
		return false
	}
	if c.AutoUpdate == nil {
		return true
	}
	return *c.AutoUpdate
}

// DefaultConfigPath returns the default config file path.
func DefaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "fleet", "config.json")
}

// Load reads config from disk, returning defaults if missing.
func Load() *Config {
	cfg := &Config{
		TickIntervalSec: 2,
	}

	path := DefaultConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		debuglog.Logger.Info("config file not found, using defaults", "path", path)
		return cfg
	}
	cfg.loadedFromDisk = true

	if err := json.Unmarshal(data, cfg); err != nil {
		debuglog.Logger.Error("failed to parse config file", "path", path, "error", err)
	} else {
		cfg.unknownKeys = extractUnknownKeys(data)
		debuglog.Logger.Info("config loaded", "path", path)
	}

	// Enforce minimums.
	if cfg.TickIntervalSec < 1 {
		cfg.TickIntervalSec = 2
	}

	return cfg
}

// Save writes config to disk.
func (c *Config) Save() error {
	path := DefaultConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		debuglog.Logger.Error("failed to create config directory", "path", path, "error", err)
		return err
	}
	data, err := c.marshal()
	if err != nil {
		debuglog.Logger.Error("failed to marshal config", "error", err)
		return err
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		debuglog.Logger.Error("failed to write config file", "path", path, "error", err)
		return err
	}
	// Stamp every save with the build that wrote it (VCS revision, present even
	// for `go run`/`make run`) and the exact keys persisted. If a stale binary
	// ever drops a newer field, this line pins which build did it and when.
	debuglog.Logger.Info("config saved", "path", path, "build", buildID(), "keys", topLevelKeys(data))
	return nil
}

// marshal renders the config to indented JSON, re-merging any unknown keys
// captured at load time so fields written by a newer fleet survive a save by
// this binary. With no unknown keys (the common case) the output is byte-for-
// byte the struct's own ordered marshal; the merge path alphabetizes keys.
func (c *Config) marshal() ([]byte, error) {
	if len(c.unknownKeys) == 0 {
		return json.MarshalIndent(c, "", "  ")
	}
	base, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for k, v := range c.unknownKeys {
		if _, known := merged[k]; !known {
			merged[k] = v
		}
	}
	return json.MarshalIndent(merged, "", "  ")
}

// extractUnknownKeys returns the top-level keys in on-disk config JSON that this
// binary's Config struct doesn't define. Preserving them across a Save round-
// trip stops an older binary from silently dropping fields a newer one wrote.
func extractUnknownKeys(data []byte) map[string]json.RawMessage {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	known := knownConfigKeys()
	for k := range raw {
		if known[k] {
			delete(raw, k)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// knownConfigKeys is the set of JSON field names the Config struct defines,
// derived from its json tags so it never drifts as fields are added/removed.
func knownConfigKeys() map[string]bool {
	t := reflect.TypeFor[Config]()
	keys := make(map[string]bool, t.NumField())
	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		if name, _, _ := strings.Cut(tag, ","); name != "" {
			keys[name] = true
		}
	}
	return keys
}

// topLevelKeys returns the JSON object's top-level keys, sorted and comma-joined,
// for the save-log. Empty string if data isn't a JSON object.
func topLevelKeys(data []byte) string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return ""
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// buildID returns a short identifier for the running binary: the embedded VCS
// revision (Go embeds it for `go build`/`go run`, so it works under `make run`),
// suffixed "-dirty" when the working tree had uncommitted changes at build time.
// Falls back to "unknown" when no VCS info is embedded.
func buildID() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	var rev, mod string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			mod = s.Value
		}
	}
	if rev == "" {
		return "unknown"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if mod == "true" {
		rev += "-dirty"
	}
	return rev
}

// IsCopyClaudeSettingsEnabled returns whether to copy .claude/settings.local.json to new worktrees (default: true).
func (c *Config) IsCopyClaudeSettingsEnabled() bool {
	if c.CopyClaudeSettings == nil {
		return true
	}
	return *c.CopyClaudeSettings
}

// IsConfirmBeforeRestartEnabled returns whether to confirm before restarting a session (default: true).
func (c *Config) IsConfirmBeforeRestartEnabled() bool {
	if c.ConfirmBeforeRestart == nil {
		return true
	}
	return *c.ConfirmBeforeRestart
}

// IsTicketStartStateEnabled reports whether creating a worktree from a ticket
// also moves that ticket to its first started state (default: true).
//
// Only the create-from-ticket path consults this. A session opened later in a
// worktree that already exists never re-writes the state: by then a human may
// have moved the issue to In Review, and silently dragging it backwards is the
// worst thing this feature could do.
//
// The legacy linear_ticket_start is honoured when the current key is unset, so
// a user who turned this off before Jira existed does not silently get it back
// on — for either tracker.
func (c *Config) IsTicketStartStateEnabled() bool {
	if c.TicketStartState != nil {
		return *c.TicketStartState
	}
	return boolDefaultTrue(c.LinearTicketStart)
}

// GetOriginDeleteRemovesWorktrees reports whether forgetting an origin row also
// removes its worktree directories from disk (default: true).
func (c *Config) GetOriginDeleteRemovesWorktrees() bool {
	if c.OriginDeleteRemovesWorktrees == nil {
		return true
	}
	return *c.OriginDeleteRemovesWorktrees
}

// IsAutoGroupSessions reports whether a session started from inside another
// joins its parent's group on its own (default: false).
func (c *Config) IsAutoGroupSessions() bool {
	return c.AutoGroupSessions != nil && *c.AutoGroupSessions
}

// GetEnterMode returns the configured Enter key mode ("attach" or "split").
func (c *Config) GetEnterMode() string {
	if c.EnterMode == "split" {
		return "split"
	}
	return "attach"
}

// GetStatusIndicator returns the configured sidebar status style — "icon"
// (default, semantic circles) or "bar" (single colored vertical bar).
func (c *Config) GetStatusIndicator() string {
	if c.StatusIndicator == "bar" {
		return "bar"
	}
	return "icon"
}

// DrawerHeightMin/Max bound the terminal-drawer body height. The max mirrors the
// UI's hard body cap (ui.drawerMaxBodyRows) — the panels above always keep a few
// rows — so a larger drawer_height can never actually render; clamp it here so the
// config, settings, and rendered height all agree.
const (
	DrawerHeightMin     = 4
	DrawerHeightMax     = 14
	DrawerHeightDefault = 12
)

// GetDrawerHeight returns the terminal-drawer body height in rows (default 12
// when unset), clamped to [DrawerHeightMin, DrawerHeightMax].
func (c *Config) GetDrawerHeight() int {
	if c.DrawerHeight <= 0 {
		return DrawerHeightDefault
	}
	if c.DrawerHeight < DrawerHeightMin {
		return DrawerHeightMin
	}
	if c.DrawerHeight > DrawerHeightMax {
		return DrawerHeightMax
	}
	return c.DrawerHeight
}

// boolDefaultTrue resolves an optional bool flag, defaulting to true when unset.
func boolDefaultTrue(p *bool) bool {
	if p == nil {
		return true
	}
	return *p
}

// IsShowAgentGlyphs reports whether the per-session ✻/◇ agent sigil is shown (default: true).
func (c *Config) IsShowAgentGlyphs() bool { return boolDefaultTrue(c.ShowAgentGlyphs) }

// isValidAccountUsageStyle reports whether style is a documented readout style.
func isValidAccountUsageStyle(style string) bool {
	switch style {
	case AccountUsageSplit, AccountUsageGrouped, AccountUsageOff:
		return true
	default:
		return false
	}
}

// GetAccountUsageStyle returns the top-right quota readout's shape: "split",
// "grouped", or "off". Defaults to Split — the strip self-hides below two
// accounts, so the default costs a single-subscription user nothing.
//
// Precedence: a valid explicit style wins; otherwise the legacy
// ShowAccountUsage bool is migrated, and only its "false" carries information
// (someone who turned the strip off keeps it off — anything else was the
// default, not a choice). An unrecognized style falls back to Split rather than
// hiding: a typo should not silently remove a readout with no error anywhere.
func (c *Config) GetAccountUsageStyle() string {
	if isValidAccountUsageStyle(c.AccountUsageStyle) {
		return c.AccountUsageStyle
	}
	if c.ShowAccountUsage != nil && !*c.ShowAccountUsage {
		return AccountUsageOff
	}
	return AccountUsageSplit
}

// IsShowStatusPills reports whether header status-summary pills are shown (default: true).
func (c *Config) IsShowStatusPills() bool { return boolDefaultTrue(c.ShowStatusPills) }

// IsShowPRBadges reports whether PR badges are shown on checkout headers (default: true).
func (c *Config) IsShowPRBadges() bool { return boolDefaultTrue(c.ShowPRBadges) }

// IsShowDirtyIndicator reports whether the dirty "*" marker is shown (default: true).
func (c *Config) IsShowDirtyIndicator() bool { return boolDefaultTrue(c.ShowDirtyIndicator) }

// IsShowSlotBadges reports whether "[N]" hotkey slot badges are shown (default: true).
func (c *Config) IsShowSlotBadges() bool { return boolDefaultTrue(c.ShowSlotBadges) }

// IsSessionLiveStats reports whether the preview footer shows the selected
// session's cost, idle time and account quota (default: true).
func (c *Config) IsSessionLiveStats() bool { return boolDefaultTrue(c.SessionLiveStats) }

// IsShowHeaderCounts reports whether session counts are shown on headers (default: true).
func (c *Config) IsShowHeaderCounts() bool { return boolDefaultTrue(c.ShowHeaderCounts) }

// GetChevronStyle returns the configured header chevron style — "triangle"
// (default ▾▸) or "plusminus" (−+).
func (c *Config) GetChevronStyle() string {
	if c.ChevronStyle == "plusminus" {
		return "plusminus"
	}
	return "triangle"
}

// GetSidebarDensity returns the configured sidebar density — "normal" (default,
// a blank gap between origin groups) or "compact" (no gap).
func (c *Config) GetSidebarDensity() string {
	if c.SidebarDensity == "compact" {
		return "compact"
	}
	return "normal"
}

// isValidTelemetryMode reports whether mode is one of the documented telemetry
// modes. An unrecognized value (typo, corruption, or a mode written by a newer
// build) must not be treated as explicit consent.
func isValidTelemetryMode(mode string) bool {
	switch mode {
	case TelemetryFull, TelemetryMinimal, TelemetryOff:
		return true
	default:
		return false
	}
}

// GetTelemetryMode returns the telemetry mode: "full", "minimal", or "off".
// Precedence: a valid explicit TelemetryMode wins; otherwise the legacy
// Telemetry bool is migrated (true→full, false→minimal — a previously-declined
// user stays anonymous); otherwise the default is "full".
// A non-empty but unrecognized mode falls back to "minimal", never "full", so a
// corrupt/typo value can't silently grant identity-tagged telemetry. A
// brand-new install is shown the consent prompt before anything is sent, so
// these defaults only govern pre-answer and edge paths.
func (c *Config) GetTelemetryMode() string {
	if isValidTelemetryMode(c.TelemetryMode) {
		return c.TelemetryMode
	}
	if c.TelemetryMode != "" && c.Telemetry == nil {
		return TelemetryMinimal
	}
	if c.Telemetry != nil {
		if *c.Telemetry {
			return TelemetryFull
		}
		return TelemetryMinimal
	}
	return TelemetryFull
}

// isValidSuspendMode reports whether mode is a documented session-suspend mode.
func isValidSuspendMode(mode string) bool {
	switch mode {
	case SuspendOff, SuspendLight, SuspendBalanced, SuspendAggressive:
		return true
	default:
		return false
	}
}

// GetSessionSuspendMode returns the idle-session suspend aggressiveness:
// "off", "light", "balanced", or "aggressive". Defaults to "light" (a
// critical-memory-pressure safety net) when unset or invalid.
func (c *Config) GetSessionSuspendMode() string {
	if isValidSuspendMode(c.SessionSuspendMode) {
		return c.SessionSuspendMode
	}
	return SuspendLight
}

// TelemetryConfigured reports whether the user already has an explicit
// telemetry preference on disk (a valid mode field or the legacy bool). Used
// to skip the first-launch consent prompt for upgrading users. An invalid mode
// value does not count as configured, so consent still applies.
func (c *Config) TelemetryConfigured() bool {
	return isValidTelemetryMode(c.TelemetryMode) || c.Telemetry != nil
}

// GetEditor returns the configured editor, falling back to $EDITOR then "code".
func (c *Config) GetEditor() string {
	if c.Editor != "" {
		return c.Editor
	}
	if editor := os.Getenv("EDITOR"); editor != "" {
		return editor
	}
	return "code"
}
