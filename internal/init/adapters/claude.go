package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/content"
)

const (
	// DefaultVSCodeWorkDir is the in-container workspace path Claude
	// Code's VS Code extension treats as the project root.
	DefaultVSCodeWorkDir = "/var/www"

	bootstrapExtName = "zcp-bootstrap"
	bootstrapExtID   = "zerops.zcp-bootstrap"

	// BootstrapExtVersion is the zcp-bootstrap extension's version. It
	// must match the "version" field in the vscode-bootstrap-package.json
	// template (TestBootstrapExtVersion_ParityWithManifest pins the two
	// together) — code-server's extensions.json index, not the on-disk
	// package.json, is what code-server consults to decide whether an
	// extension needs reloading, so a drift between the two can leave a
	// stale extension.js loaded indefinitely.
	BootstrapExtVersion = "0.1.39"
)

// DefaultCommandRunner shells out to the named binary. Production
// adapters use this; tests substitute a recorder.
func DefaultCommandRunner(name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// DefaultCommandOutput runs the named binary and returns its captured
// stdout. Used by adapters that parse command output (Codex version
// probe, future Gemini version probe).
func DefaultCommandOutput(name string, args ...string) ([]byte, error) {
	return exec.CommandContext(context.Background(), name, args...).Output()
}

// DefaultLookPath delegates to exec.LookPath. Used by adapters that
// probe binary presence to drive Detect().
func DefaultLookPath(name string) (string, error) {
	return exec.LookPath(name)
}

// Claude implements Adapter for the Anthropic Claude Code CLI + its
// VS Code extension. The container template pre-installs both; this
// adapter writes the per-user configs they need to start without
// first-run friction.
type Claude struct{}

// NewClaude returns a zero-value Claude adapter. Claude carries no
// instance state — all environment knobs (HOME, VSCode dir, command
// runner) live on Env.
func NewClaude() Claude { return Claude{} }

// Name returns "claude-code" — the canonical value used in container
// provisioning YAML's ZCP_AGENT_TYPE env var.
func (Claude) Name() string { return "claude-code" }

// Detect for Claude is always true: today's Zerops dev container
// template installs Claude unconditionally, and the existing pinning
// tests (TestContainerSteps_ClaudeConfigs_*) run without a real
// `claude` binary in PATH. A future enhancement could probe `which
// claude` once the platform supports skipping Claude install; that's
// behind a deliberate flag (not a breaking change for today's users).
func (Claude) Detect(_ Env) bool { return true }

// Validate has no version-gated features today. Returns ok.
func (Claude) Validate(_ Env) ([]string, error) { return nil, nil }

// ContainerInit brings zcp's entries into ~/.claude.json and
// ~/.claude/settings.json and, when ZCP_VSCODE=true, code-server's settings,
// the VS Code Claude extension and the zcp-bootstrap extension. A person and
// Claude Code itself save these files too: what is not zcp's stays, and a file
// that cannot be read keeps no other from its entries.
func (c Claude) ContainerInit(env Env) error {
	err := configureClaude(env)
	if os.Getenv("ZCP_VSCODE") == "true" {
		err = errors.Join(err, configureVSCode(env))
	}
	return err
}

// configureClaude edits zcp's entries in ~/.claude.json:
//
//   - mcpServers.zerops — always set
//   - projects[VSCodeWorkDir] — trust and onboarding always accepted; the rest
//     of an entry only where Claude Code has not written it
//   - customApiKeyResponses — set while ANTHROPIC_API_KEY is in the environment,
//     deleted while it is not (ZCP owns the field)
//   - theme, hasCompletedOnboarding — set until the onboarding is done, then
//     left alone: Claude Code moves the theme to settings.json, and a theme put
//     back here would write this file at every start
//
// Without them the Claude CLI prompts for trust and onboarding on its first
// interactive launch, and the VS Code Claude extension shows a
// subscription/API-key screen over the bootstrap.
func configureClaude(env Env) error {
	vsDir := env.VSCodeWorkDir
	if vsDir == "" {
		vsDir = DefaultVSCodeWorkDir
	}
	err := EditJSONFile(filepath.Join(env.Home, ".claude.json"), func(data map[string]any) error {
		tmpl, err := content.GetTemplate("claude.json")
		if err != nil {
			return err
		}
		base, err := decodeObject([]byte(tmpl))
		if err != nil {
			return fmt.Errorf("parse claude.json template: %w", err)
		}
		if _, done := data["hasCompletedOnboarding"]; !done {
			fillMissing(data, base)
		}
		if err := upsertClaudeServer(data); err != nil {
			return err
		}
		project := objectAt(data, "projects", vsDir)
		project["hasTrustDialogAccepted"] = true
		project["hasCompletedProjectOnboarding"] = true
		fillMissing(project, claudeProjectEntry())

		key := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
		if key == "" {
			delete(data, "customApiKeyResponses")
			return nil
		}
		data["customApiKeyResponses"] = map[string]any{
			"approved": []string{key[max(0, len(key)-20):]},
			"rejected": []string{},
		}
		return nil
	})
	return errors.Join(err, configureClaudeSettings(env))
}

// upsertClaudeServer sets zcp's MCP server in a ~/.claude.json, beside any
// other server there.
func upsertClaudeServer(data map[string]any) error {
	tmpl, err := content.GetTemplate("mcp-config.json")
	if err != nil {
		return err
	}
	mcp, err := decodeObject([]byte(tmpl))
	if err != nil {
		return fmt.Errorf("parse mcp-config.json template: %w", err)
	}
	maps.Copy(objectAt(data, "mcpServers"), objectAt(mcp, "mcpServers"))
	return nil
}

// configureClaudeSettings brings zcp's entries into ~/.claude/settings.json where
// the person has none: the template's, and a Mate's skillOverrides by skill. Only
// the renderer (tui) is always the template's: the sign-in that Zerops drives in
// the terminal reads the classic screen. What an older start left there is taken
// away once, because a person can choose the same value later: the effortLevel
// "max" that zcp once set, and outside a Mate its skillOverrides.
func configureClaudeSettings(env Env) error {
	own, err := renderClaudeSettings(env.RT.MateEnabled)
	if err != nil {
		return err
	}
	oldEffort, skillLines := env.once("claude-old-effort"), env.once("claude-skill-lines")
	if err := skillLines.reopenInMate(env); err != nil {
		return err
	}
	takeEffort, takeSkills := oldEffort.open(), skillLines.open()
	err = editSettings(filepath.Join(env.Home, ".claude", "settings.json"), own, func(data, own map[string]any) {
		if takeEffort && data["effortLevel"] == "max" {
			delete(data, "effortLevel")
		}
		skills := objectAt(data, "skillOverrides")
		if zcps, ok := own["skillOverrides"].(map[string]any); ok {
			fillMissing(skills, zcps)
		} else if takeSkills {
			maps.DeleteFunc(skills, func(name string, value any) bool { return value == any(mateSkillOverrides[name]) })
		}
		fillMissing(data, own)
		data["tui"] = own["tui"]
		data["skillOverrides"] = skills
		if len(skills) == 0 {
			delete(data, "skillOverrides")
		}
	})
	if err != nil {
		return err
	}
	return errors.Join(oldEffort.done(), skillLines.doneOutsideMate(env))
}

// mateSkillOverrides is how a Mate's Claude Code lists the skills it brings
// itself: its bundled ones and the anthropic-skills a Claude account adds.
// Every conversation starts with that list, so a skill a Mate rarely needs is
// listed by its name alone, and one that drives a device or a connector no Mate
// container has is off.
//
// A skill missing here keeps its description. claude-api needs its own: by name
// alone Haiku never opened it and answered from memory. Claude Code drops the
// whole map on one value it does not know.
var mateSkillOverrides = map[string]string{
	"claude-approvals":         "name-only",
	"code-review":              "name-only",
	"eval-builder":             "name-only",
	"fewer-permission-prompts": "name-only",
	"keybindings-help":         "name-only",
	"loop":                     "name-only",
	"plugin-authoring":         "name-only",
	"run":                      "name-only",
	"schedule":                 "name-only",
	"simplify":                 "name-only",
	"update-config":            "name-only",
	"workflow-authoring":       "name-only",

	"anthropic-skills:deep-research": "name-only",
	"anthropic-skills:docs":          "name-only",
	"anthropic-skills:import-memory": "name-only",
	"anthropic-skills:morning":       "name-only",
	"anthropic-skills:skill-creator": "name-only",

	"anthropic-skills:android-widget-builder": "off",
	"anthropic-skills:built-in-browser":       "off",
	"anthropic-skills:chrome-browser":         "off",
	"anthropic-skills:computer-use":           "off",
	"anthropic-skills:google-workspace":       "off",
	"anthropic-skills:iphone-widget-builder":  "off",
}

// renderClaudeSettings returns zcp's part of ~/.claude/settings.json: the
// claude-settings.json template verbatim, plus mateSkillOverrides in a Mate.
func renderClaudeSettings(mateEnabled bool) (string, error) {
	tmpl, err := content.GetTemplate("claude-settings.json")
	if err != nil {
		return "", fmt.Errorf("claude settings template: %w", err)
	}
	if !mateEnabled {
		return tmpl, nil
	}
	overrides, err := json.Marshal(mateSkillOverrides)
	if err != nil {
		return "", fmt.Errorf("claude skill overrides: %w", err)
	}
	return appendJSONMember(tmpl, `"skillOverrides": `+string(overrides))
}

// RefreshServer upserts only zcp's MCP server entry in ~/.claude.json, for a
// running Mate, and adds a missing skillOverrides: the project entry, the
// API-key approval and the rest of settings.json are the container start's,
// since Claude Code and its person change them at run time.
func (Claude) RefreshServer(env Env) error {
	return errors.Join(EditJSONFile(filepath.Join(env.Home, ".claude.json"), upsertClaudeServer), addSkillOverrides(env))
}

// addSkillOverrides gives a running Mate mateSkillOverrides when its
// settings.json has none yet, so its next conversation starts with the short
// list without a container restart. A list already there stays: a person may
// have changed it.
func addSkillOverrides(env Env) error {
	if !env.RT.MateEnabled {
		return nil
	}
	path := filepath.Join(env.Home, ".claude", "settings.json")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil // the container start writes it whole
	}
	return EditJSONFile(path, func(settings map[string]any) error {
		if !HasPath(settings, "skillOverrides") {
			settings["skillOverrides"] = mateSkillOverrides
		}
		return nil
	})
}

// claudeProjectEntry returns the per-project entry Claude Code writes
// after the user accepts the trust dialog and finishes onboarding. The
// shape matches what a real interactive first-run produces, so the VS
// Code Claude extension sees a "settled" project rather than a fresh
// one and skips its own onboarding gating.
func claudeProjectEntry() map[string]any {
	return map[string]any{
		"allowedTools":                            []string{},
		"mcpContextUris":                          []string{},
		"mcpServers":                              map[string]any{},
		"enabledMcpjsonServers":                   []string{},
		"disabledMcpjsonServers":                  []string{},
		"hasTrustDialogAccepted":                  true,
		"projectOnboardingSeenCount":              0,
		"hasClaudeMdExternalIncludesApproved":     false,
		"hasClaudeMdExternalIncludesWarningShown": false,
		"lastGracefulShutdown":                    true,
		"hasCompletedProjectOnboarding":           true,
	}
}

// configureVSCode brings zcp's entries into code-server's user settings and
// terminal config, and installs the Claude Code extension + the zcp-bootstrap
// companion that auto-opens Claude Code as a tab on workspace start. Only called
// when ZCP_VSCODE=true.
//
// Both files start as zcp's templates and are the person's from then on: VS Code
// deletes the key of a setting a person resets, so a key that is missing later
// is a choice. Only git.enabled stays zcp's (mateGitSetting): off in a Mate, and
// taken away once after the Mate is turned off. A file that cannot be edited, one
// with comments among them, stays as it is with a warning.
func configureVSCode(env Env) error {
	vsDir := env.VSCodeWorkDir
	if vsDir == "" {
		vsDir = DefaultVSCodeWorkDir
	}

	settings, err := renderVSCodeSettings(env.RT.MateEnabled)
	if err != nil {
		return err
	}
	terminals, err := content.GetTemplate("vscode-terminals.json")
	if err != nil {
		return err
	}
	settingsPath := filepath.Join(env.Home, ".local", "share", "code-server", "User", "settings.json")
	gitSwitch := env.once("editor-git-switch")
	gitErr := gitSwitch.reopenInMate(env)
	takeGit := gitSwitch.open()
	gitErr = errors.Join(gitErr, editSettings(settingsPath, settings, func(data, own map[string]any) {
		startWith(data, own)
		if takeGit && data["git.enabled"] == false {
			delete(data, "git.enabled")
		}
		if off, mate := own["git.enabled"]; mate {
			data["git.enabled"] = off
		}
	}))
	if gitErr == nil {
		gitErr = gitSwitch.doneOutsideMate(env)
	}
	if err := errors.Join(
		gitErr,
		editSettings(filepath.Join(vsDir, ".vscode", "terminals.json"), terminals, startWith),
	); err != nil {
		fmt.Fprintf(os.Stderr, "    (warning: VS Code settings not updated: %v)\n", err)
	}

	run := env.CommandRunner
	if run == nil {
		run = DefaultCommandRunner
	}

	// Install Claude Code extension (idempotent — skips if already installed).
	fmt.Fprintln(os.Stderr, "    installing claude-code extension...")
	if err := run("code-server", "--install-extension", "Anthropic.claude-code"); err != nil {
		// Non-fatal: extension install failure should not block init.
		fmt.Fprintf(os.Stderr, "    (warning: extension install failed: %v)\n", err)
	}

	// Install zcp-bootstrap (file-based; runs after Anthropic install so
	// the CLI's index update lands first and we extend it without racing).
	// The bootstrap extension reads ZCP_AGENTS live from the zembed env
	// store at runtime (no baked config), so init only installs the template.
	fmt.Fprintln(os.Stderr, "    installing zcp-bootstrap extension...")
	if err := installBootstrapExtension(env.Home); err != nil {
		fmt.Fprintf(os.Stderr, "    (warning: bootstrap install failed: %v)\n", err)
	}

	// Install the Managed Data (Zerops Studio) extension into code-server so a
	// plain `zcp init` at container boot lands the data cockpit alongside the
	// bootstrap. Non-fatal — a failure here must not block Claude/VS Code init.
	fmt.Fprintln(os.Stderr, "    installing managed-data extension...")
	if err := InstallStudioExtensionContainer(env.Home); err != nil {
		fmt.Fprintf(os.Stderr, "    (warning: managed-data install failed: %v)\n", err)
	}

	return nil
}

// mateGitSetting turns off code-server's built-in Git in a Mate container.
// There the workspace is /var/www and every dev service is sshfs-mounted as
// /var/www/<host>, so the Git extension's scan opens each mount as a
// repository and runs `git status` and friends on it: a second git client on
// the dev repository's .git, one that also runs that repository's hooks and
// core.fsmonitor command inside the zcp container. A Mate's git runs in the
// dev service itself (docs/spec-mate.md §6).
//
// `git.enabled: false` is the one user setting that stops it on every path:
// the extension then never builds its repository model (never even locates
// the git binary), and its openRepository refuses. `git.autoRepositoryDetection:
// false` stops only the scans — a mount opened as a workspace folder, or
// through the extension API, still gets `git status`. In a Mate container the
// mounts are the only repositories code-server's workspace holds, so nothing
// else is lost. Verified against VS Code's bundled Git extension: release/1.129
// (code-server 4.129.0, see trusted_domains.go) and 1.144.
const mateGitSetting = `"git.enabled": false`

// renderVSCodeSettings returns code-server's user settings: the
// vscode-settings.json template verbatim, plus mateGitSetting when
// ZCP_MATE_ENABLED is on. Outside a Mate configureVSCode takes that setting out
// once — the OFF direction of the mate gate (docs/spec-mate.md §2.0). Changing the user
// settings needs no BootstrapExtVersion bump: they are not part of an
// extension.
func renderVSCodeSettings(mateEnabled bool) (string, error) {
	tmpl, err := content.GetTemplate("vscode-settings.json")
	if err != nil {
		return "", fmt.Errorf("vscode settings template: %w", err)
	}
	if !mateEnabled {
		return tmpl, nil
	}
	return appendJSONMember(tmpl, mateGitSetting)
}

// appendJSONMember inserts member as the last member of the JSON object obj,
// keeping obj's own text (order, indentation, trailing newline) untouched.
func appendJSONMember(obj, member string) (string, error) {
	end := strings.LastIndex(obj, "}")
	if end < 0 {
		return "", fmt.Errorf("settings template: no closing brace")
	}
	body := strings.TrimRight(obj[:end], " \t\r\n")
	sep := ","
	if strings.HasSuffix(body, "{") {
		sep = ""
	}
	out := body + sep + "\n  " + member + "\n" + obj[end:]
	if !json.Valid([]byte(out)) {
		return "", fmt.Errorf("settings template: not a JSON object after adding %s", member)
	}
	return out, nil
}

// bootstrapExtDirName returns the version-qualified directory name for
// the zcp-bootstrap extension (e.g. "zcp-bootstrap-0.1.9"). Each version
// gets its own immutable directory so an upgrade never overwrites files
// a running extension host may still have open; see installBootstrapExtension.
func bootstrapExtDirName() string {
	return bootstrapExtName + "-" + BootstrapExtVersion
}

// installBootstrapExtension renders the zcp-bootstrap extension files
// into a version-qualified directory (extensions/zcp-bootstrap-<version>)
// and registers it in the user-extensions index. Installs are versioned
// and immutable: the complete file tree is written to the new version's
// directory BEFORE the index is touched, and older versioned directories
// — including a legacy unversioned "zcp-bootstrap" dir from a pre-P0
// install — are never deleted, since a running extension host may still
// be serving files out of them. Re-running zcp init against an
// already-current install is a no-op (no file is written) when the
// index already points at this version's directory and that directory
// exists on disk.
func installBootstrapExtension(home string) error {
	extensionsDir := filepath.Join(home, ".local", "share", "code-server", "extensions")
	indexPath := filepath.Join(extensionsDir, "extensions.json")
	extDir := filepath.Join(extensionsDir, bootstrapExtDirName())

	entries, err := readExtensionsIndex(indexPath)
	if err != nil {
		return err
	}
	if bootstrapUpToDate(entries, extDir) {
		return nil
	}

	if err := EnsureDir(extDir); err != nil {
		return fmt.Errorf("bootstrap dir: %w", err)
	}
	if err := writeTemplateFile("vscode-bootstrap-package.json", filepath.Join(extDir, "package.json")); err != nil {
		return fmt.Errorf("write bootstrap package.json: %w", err)
	}
	if err := writeTemplateFile("vscode-bootstrap-extension.js", filepath.Join(extDir, "extension.js")); err != nil {
		return fmt.Errorf("write bootstrap extension.js: %w", err)
	}
	if err := writeBootstrapStartupConfig(filepath.Join(extDir, "startup.json"), os.Getenv("zeropsSubdomain")); err != nil {
		return fmt.Errorf("write bootstrap startup config: %w", err)
	}
	// Activity-bar icon (Zerops mark) for the launcher view container.
	if err := writeTemplateFile("vscode-bootstrap-logo.svg", filepath.Join(extDir, "logo.svg")); err != nil {
		return fmt.Errorf("write bootstrap logo.svg: %w", err)
	}
	// Agent panel / receiver — dark until the zerops.panel command runs;
	// see docs/spec-welcome-mode.md §1. welcome.js is required lazily by
	// extension.js's command handler, welcome.html is read at open() time —
	// both must ship as siblings of extension.js in the same versioned dir.
	if err := writeTemplateFile("vscode-bootstrap-welcome.js", filepath.Join(extDir, "welcome.js")); err != nil {
		return fmt.Errorf("write bootstrap welcome.js: %w", err)
	}
	if err := writeTemplateFile("vscode-bootstrap-welcome.html", filepath.Join(extDir, "welcome.html")); err != nil {
		return fmt.Errorf("write bootstrap welcome.html: %w", err)
	}

	// Register the versioned dir via the shared helper (also used by Studio);
	// the write is atomic and preserves the other extensions' index entries.
	if err := upsertExtensionsIndex(indexPath, bootstrapExtID, BootstrapExtVersion, bootstrapExtDirName(), extDir); err != nil {
		return fmt.Errorf("update extensions index: %w", err)
	}
	fmt.Fprintf(os.Stderr, "    → zcp-bootstrap %s installed — reload the code-server window to activate\n", BootstrapExtVersion)
	return nil
}

// bootstrapAgentFirst derives the extension startup policy during zcp init
// from the container's `zeropsSubdomain`: a parseable HTTP(S) URL whose host
// is not app.zerops.io enables agent-first mode; the app.zerops.io host and
// unusable values preserve the historical launcher/restored-editor policy.
// This is the ONLY decision point — there is no runtime override from the
// embedding GUI's origin: every embedder, including the production
// app.zerops.io dashboard, goes agent-first once this policy is true
// (docs/spec-welcome-mode.md §1.2).
func bootstrapAgentFirst(zeropsSubdomain string) bool {
	u, err := url.Parse(strings.TrimSpace(zeropsSubdomain))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	isHTTP := strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
	if !isHTTP {
		return false
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") != "app.zerops.io"
}

func writeBootstrapStartupConfig(path, zeropsSubdomain string) error {
	config := struct {
		AgentFirst bool `json:"agentFirst"`
	}{
		AgentFirst: bootstrapAgentFirst(zeropsSubdomain),
	}
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal startup config: %w", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil { //nolint:gosec // extension policy contains no secret
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// bootstrapUpToDate reports whether entries already contains a
// zcp-bootstrap entry pinned to BootstrapExtVersion AND extDir (that
// version's directory) exists on disk. Both must hold: an index entry
// alone doesn't prove the files are actually there (e.g. extDir
// manually removed after a prior successful install).
func bootstrapUpToDate(entries []map[string]any, extDir string) bool {
	for _, e := range entries {
		if extensionEntryID(e) != bootstrapExtID {
			continue
		}
		if v, _ := e["version"].(string); v != BootstrapExtVersion {
			return false
		}
		_, statErr := os.Stat(extDir)
		return statErr == nil
	}
	return false
}

// readExtensionsIndex loads code-server's user-extension index. A
// missing file is not an error — a fresh container has no extensions
// installed yet — and reads back as a nil (empty) slice.
func readExtensionsIndex(indexPath string) ([]map[string]any, error) {
	raw, err := os.ReadFile(indexPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", indexPath, err)
	}
	entries, err := decodeJSON[[]map[string]any](raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", indexPath, err)
	}
	return entries, nil
}

// upsertExtensionsIndex idempotently registers a ZCP-owned extension
// (identified by extID) in code-server's user-extension index, using the
// code-server entry shape (location.{$mid,fsPath,external,path,scheme} +
// metadata). relativeLocation is the extension's dir name under the
// extensions root — version-stamped for both the bootstrap and Studio,
// so an upgrade lands a new entry pointing at a new dir and never touches
// the old one on disk.
//
// Other entries are round-tripped through []map[string]any so unknown
// fields they carry (e.g. custom metadata written by `code-server
// --install-extension`) survive the rewrite. On re-runs the entry's own
// installedTimestamp and place are preserved — without that, every retry of
// `zcp init` would churn it. A pre-existing index that is not a valid JSON
// array is left untouched (parse error returned, no write).
func upsertExtensionsIndex(indexPath, extID, extVersion, relativeLocation, extDir string) error {
	return editFile(indexPath, content.RewriteManagedFile, func(raw []byte) (*[]map[string]any, error) {
		entries, err := decodeJSON[[]map[string]any](raw)
		return &entries, err
	}, encodeJSON, func(entries *[]map[string]any) error {
		installed := time.Now().UnixMilli()
		own := func(e map[string]any) bool { return extensionEntryID(e) == extID }
		at := slices.IndexFunc(*entries, own)
		if at < 0 {
			at = len(*entries)
		} else if was := extensionEntryTimestamp((*entries)[at]); was != 0 {
			installed = was
		}
		*entries = slices.Insert(slices.DeleteFunc(*entries, own), at, map[string]any{
			"identifier": map[string]any{"id": extID},
			"version":    extVersion,
			"location": map[string]any{
				"$mid":     1,
				"fsPath":   extDir,
				"external": "file://" + extDir,
				"path":     extDir,
				"scheme":   "file",
			},
			"relativeLocation": relativeLocation,
			"metadata": map[string]any{
				"installedTimestamp": installed,
				"pinned":             true,
				"source":             "vsix",
			},
		})
		return nil
	})
}

// extensionEntryID extracts identifier.id from a generic extensions.json
// entry, returning "" if the field is missing or malformed.
func extensionEntryID(e map[string]any) string {
	id, ok := e["identifier"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := id["id"].(string)
	return s
}

// extensionEntryTimestamp extracts metadata.installedTimestamp, 0 for none.
func extensionEntryTimestamp(e map[string]any) int64 {
	md, ok := e["metadata"].(map[string]any)
	if !ok {
		return 0
	}
	at, _ := md["installedTimestamp"].(json.Number)
	ms, _ := at.Int64()
	return ms
}

// writeTemplateFile fetches a named template from internal/content and
// writes it verbatim to path, creating parent dirs as needed. Used for
// wholly-ZCP-managed files where no merge is required.
//
// Adapter-local helper — avoids importing init package (which would
// create a cycle init → adapters → init). content/ is fine to import
// since the dependency layer is content/ ← init/adapters/.
func writeTemplateFile(templateName, path string) error {
	tmpl, err := content.GetTemplate(templateName)
	if err != nil {
		return err
	}
	if err := EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(tmpl), 0o644) //nolint:gosec // G306: extension files need to be readable
}
