// Package init implements the zcp init subcommand.
// It generates project configuration files for Zerops + Claude Code integration.
// All operations are idempotent: a re-run sets zcp's own entries again and leaves
// a person's.
package init

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/init/adapters"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	// Shell-comment markers used in files where "#" starts a comment (~/.ssh/config, ~/.zshenv).
	shellMarkerBegin = "# ZCP:BEGIN"
	shellMarkerEnd   = "# ZCP:END"
	// HTML-comment markers used in files rendered as markdown (e.g. CLAUDE.md).
	// Invisible in rendered output but work as text markers for upsert.
	mdMarkerBegin = "<!-- ZCP:BEGIN -->"
	mdMarkerEnd   = "<!-- ZCP:END -->"
)

// step is a named, idempotent init operation. The runtime.Info argument
// lets steps that need env-aware behaviour (currently CLAUDE.md render)
// pick the right shape; steps that don't simply ignore it.
type step struct {
	name string
	fn   func(string, runtime.Info) error
	// degraded names what stops working when this step fails. A non-empty
	// value marks the step BEST-EFFORT: the failure is reported and init
	// carries on. An empty value marks it REQUIRED — the failure aborts
	// init with a non-zero exit.
	//
	// The split exists because `zcp init` is a run.init command at
	// container boot: a non-zero exit fails the whole service start. A step
	// that only sets up convenience (a discovery directory, a shell alias,
	// an editor config) must never take the container down with it — the
	// more so because several of them write into paths other tools own,
	// where ZCP can find an entry it did not create and cannot repair.
	// Stating the cost here is the price of the tolerance: a best-effort
	// step must say what the operator loses.
	degraded string
}

// Option configures Run and RunSSHFS.
type Option func(*options)

// options are what the command layer hands init.
type options struct {
	leaseCheck   LeaseCheck
	envAdmission EnvAdmission
	// loaderBorn: this zcp init installed the release loader (crossing.Birth), whose first run has not
	// written state.json yet; the Mate step treats the loader as the owner all the same.
	loaderBorn bool
	// loaderBirthFailed: this init's install of the release loader failed; the Mate step leaves the
	// container unborn (no unit of today's), so the next container start births it again.
	loaderBirthFailed bool
}

// WithLoaderBirthFailed says this init's install of the release loader failed (review 12-13: the Mate
// step then made today's unit, and the container was never born).
func WithLoaderBirthFailed() Option {
	return func(o *options) { o.loaderBirthFailed = true }
}

// WithLoaderBorn says this init installed the release loader into a container with no Mate yet
// (section 8): its Mate step creates no unit of today's and installs nothing, as on a crossed one.
func WithLoaderBorn() Option {
	return func(o *options) { o.loaderBorn = true }
}

func buildOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Run executes the init subcommand, generating configuration files in baseDir.
// All steps are idempotent: a re-run sets zcp's own entries again and leaves a
// person's.
func Run(baseDir string, rt runtime.Info, opts ...Option) error {
	o := buildOptions(opts)
	// Ensure HOME is set — many tools (git, ssh) need it but Zerops
	// containers may start with HOME="" or HOME="/".
	if home := os.Getenv("HOME"); home == "" || home == "/" {
		_ = os.Setenv("HOME", runtime.HomeDir())
	}

	// Shared steps (both local and container). Only the agent context is
	// required — it IS what `zcp init` delivers; everything else degrades
	// (see step.degraded).
	steps := []step{
		{"Skill roots", generateSkillRoots, "installed skills under that root are not discovered by agent sessions"},
		{"Agent context (AGENTS.md + CLAUDE.md)", generateAgentContext, ""},
		{"Permissions", generateSettingsLocal, "the agent prompts for permissions ZCP would have pre-approved"},
		{"Shell aliases", generateAliases, "the zcp shell aliases are missing"},
		{"Guided skill", generateGuidedSkill, "guided mode has no skill to route into"},
		{"Trusted domains (code-server)", generateTrustedDomains, "code-server asks for confirmation on links to zerops.io"},
	}
	if rt.InContainer {
		// Container: SSH config + per-agent adapter dispatch.
		steps = append(steps, step{"SSH config", generateSSHConfig, "SSH into project services needs a hand-written config entry"})
		steps = append(steps, step{"Agents' shell", generateAgentsShell, "zsh drops an agent's whole command when a pattern in it matches no file"})
		// A redeploy replaces the container: the lease aliases and mounts
		// are gone while the records and reservations live on. This is the
		// boot step that runs (`zcp init sshfs` is not in the boot
		// sequence), so it puts them back — a mount only once the lease's
		// orchestrator vouches for its container (docs/spec-workflows.md §8
		// DP-2).
		steps = append(steps, step{"Dev-pool leases", o.restoreLeaseStep, "leased pool containers stay without their ssh alias and mount; zerops_lease action=status reports them unmounted"})
		steps = append(steps, step{"Agent adapters", runContainerAdapters, "agent configuration remains incomplete"})
	} else {
		// Local: project-scoped .mcp.json (carries ZCP_API_KEY per-project).
		// Required: it is the local deliverable, and a local init is not a
		// run.init command, so failing loudly costs no container start.
		steps = append(steps, step{"MCP config", generateMCPConfig, ""})
		steps = append(steps, step{"Cursor project config", generateCursorProjectConfig, "Cursor does not pick up the Zerops MCP server"})
	}
	// A Mate's steps that need its owner's key are `zcp mate configure`'s;
	// a container started without the key runs them once the key arrives
	// (docs/spec-mate.md §2.1).
	if rt.InContainer && rt.MateEnabled {
		steps = append(steps, step{"Mate configuration (zcp mate configure)", o.configureStep, "run `zcp mate configure` once the cause is fixed"})
	}
	// The Mate step runs last, after container adapters, so its start sees
	// every preceding init step. Register it only when there is a Mate to
	// enable or an existing unit to remove under a now-off flag.
	if owned := o.loaderBorn || loaderOwns(); rt.InContainer && !o.loaderBirthFailed && (rt.MateEnabled || mateUnitFileExists() || updaterInstalled() || owned) {
		reconcile := func(_ string, rt runtime.Info) error { return reconcileMateAs(rt, owned) }
		steps = append(steps, step{"Zerops Mate (mate)", reconcile, "this container stays as it is rather than reaching the state ZCP_MATE_ENABLED asks for — either nothing answers under " + mate.BasePath + "/, or a unit that should be gone is still registered"})
	}

	for _, s := range steps {
		fmt.Fprintf(os.Stderr, "  → %s\n", s.name)
		err := s.fn(baseDir, rt)
		if err == nil {
			continue
		}
		if s.degraded == "" {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		fmt.Fprintf(os.Stderr, "  ! %s: %v\n    (continuing — %s)\n", s.name, err, s.degraded)
	}

	if rt.InContainer {
		// Records that this run reached the end of its step list — not that
		// every step succeeded. nginx serves the file's body verbatim at
		// {BasePath}/healthz, which is how a client tells "still initializing" from
		// "broken" before it holds any credential, and how it sees that a
		// restart re-initialized the container (initAt moves).
		//
		// mate-only: the marker exists solely to be served as a readiness body
		// for the mate client, so a container with the flag off must not write
		// one — there is no mate client for it to answer.
		//
		// Best-effort: a write failure only means the route under-reports, and
		// is never a reason to fail a container start. Derived from baseDir
		// rather than the absolute mate.InitMarkerPath so a test never touches
		// the real /var/www; the two agree because `zcp init` always runs with
		// baseDir "." from a /var/www cwd in production.
		if rt.MateEnabled {
			if err := writeInitCompleteMarker(baseDir); err != nil {
				fmt.Fprintf(os.Stderr, "  ! init-complete marker: %v\n    (continuing — %s/healthz will report this container as uninitialized)\n", err, mate.BasePath)
			}
		}
	}

	fmt.Fprintln(os.Stderr, "  ✓ Init complete")
	return nil
}

// writeInitCompleteMarker writes the JSON body nginx serves at
// {mate.BasePath}/healthz.
func writeInitCompleteMarker(baseDir string) error {
	path := filepath.Join(baseDir, filepath.FromSlash(mate.InitMarkerRelPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	body, err := json.Marshal(struct {
		InitComplete bool   `json:"initComplete"`
		InitAt       string `json:"initAt"`
	}{true, time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return fmt.Errorf("marshal marker: %w", err)
	}
	// 0644: nginx's worker reads this on every readiness request. It carries no
	// secret — two booleans and a timestamp.
	if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil { //nolint:gosec // G306: nginx serves this file
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// generateAgentContext writes the env-rendered AGENTS.md (canonical
// body, ZCP-managed marker section) and CLAUDE.md (thin @AGENTS.md
// wrapper for Claude Code's @-include syntax).
//
// AGENTS.md is the cross-tool canonical context file (Codex, Cursor,
// Gemini, Antigravity, and ~17 other agents read it natively).
// CLAUDE.md exists separately because Claude Code reads only CLAUDE.md;
// the wrapper's @AGENTS.md include pulls the canonical body into
// Claude's system prompt.
//
// Both files: re-runs replace only the marked section, preserving any
// content outside the markers (user prose, REFLOG entries bootstrap
// appends to AGENTS.md).
//
// If both names lead to one file, only the rules are written: the include
// would replace them.
func generateAgentContext(baseDir string, rt runtime.Info) error {
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return fmt.Errorf("mkdir baseDir: %w", err)
	}

	// In a Mate zcp's text is its own file and AGENTS.md and CLAUDE.md are
	// the person's: created with their one line, or moved off the managed
	// block once (content.RefreshMateInstructions).
	if content.UsesMateRules(rt) {
		if _, _, _, err := content.RefreshMateInstructions(baseDir, rt, content.GuidedEnabled(baseDir), workspaceRepos(baseDir, rt), false); err != nil {
			return fmt.Errorf("write zcp's rules: %w", err)
		}
		return nil
	}

	// Guided is a local per-project preference (.zcp marker), not runtime
	// detection — read it here and pass into the renderer.
	agentsBody, err := content.BuildAgentsMD(rt, content.GuidedEnabled(baseDir))
	if err != nil {
		return err
	}
	agentsPath := filepath.Join(baseDir, "AGENTS.md")
	if err := writeManagedSection(agentsPath, agentsBody); err != nil {
		return fmt.Errorf("write AGENTS.md: %w", err)
	}

	claudePath := filepath.Join(baseDir, "CLAUDE.md")
	if content.OneFile(agentsPath, claudePath) {
		return nil
	}
	if err := writeManagedSection(claudePath, content.BuildClaudeWrapper(rt, workspaceRepos(baseDir, rt))); err != nil {
		return fmt.Errorf("write CLAUDE.md: %w", err)
	}

	return nil
}

// workspaceRepos is the repositories CLAUDE.md imports (workflow.WorkspaceRepos
// over baseDir's pair records), read only where the wrapper renders them. The
// agent context is the step zcp init must deliver, so a record it cannot read
// costs the imports — each repository's CLAUDE.md then loads on demand, as
// before — and never the step: the failure is printed and init carries on.
func workspaceRepos(baseDir string, rt runtime.Info) []string {
	if !content.WorkspaceImports(rt) {
		return nil
	}
	repos, err := workflow.WorkspaceRepos(filepath.Join(baseDir, ".zcp", "state"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "  ! CLAUDE.md repository imports: %v\n    (continuing — each repository's CLAUDE.md loads only once the agent reads a file in it)\n", err)
		return nil
	}
	return repos
}

// writeManagedSection puts zcp's block into the markdown file at path and keeps
// everything outside it. Without a whole block (content.MarkerBlock) the new one
// goes on top, above all of the old text: a damaged block then stays below it as
// dead text, because nothing tells where the person's lines begin.
func writeManagedSection(path, body string) error {
	block := mdMarkerBegin + "\n" + strings.TrimRight(body, "\n") + "\n" + mdMarkerEnd + "\n"
	return content.RewriteManagedFile(path, func(old []byte) ([]byte, error) {
		text := string(old)
		if from, to, ok := content.MarkerBlock(text, mdMarkerBegin, mdMarkerEnd); ok {
			return []byte(text[:from] + block + text[to:]), nil
		}
		if text == "" {
			return []byte(block), nil
		}
		return []byte(block + "\n" + text), nil
	})
}

// skillRootsRel are the two project-local agent-discovery roots every
// installed skill (community pack or guided) materializes under. Both must
// exist unconditionally — even with no skill installed — because Claude
// Code and Codex each watch their own root via native filesystem discovery
// and only pick up a directory that already existed at session start; a
// root created only as a side effect of the first installed skill would
// require restarting an already-running session. Spec: spec-skill-packs.md
// §2.
var skillRootsRel = []string{
	filepath.Join(".agents", "skills"),
	filepath.Join(".claude", "skills"),
}

// generateSkillRoots ensures both skillRootsRel directories exist.
// MkdirAll is a no-op on an already-existing directory and never touches
// its contents, so this is safe to run on every `zcp init`, idempotently,
// regardless of guided mode or any installed skill pack.
//
// Both roots are attempted and their failures joined: `.agents` and
// `.claude` are owned by different tools, so one being unusable says
// nothing about the other. The step is best-effort (see step.degraded) —
// an unusable root costs skill discovery under it, which is exactly the
// case spec-skill-packs.md §2 already sends to a new agent session.
func generateSkillRoots(baseDir string, _ runtime.Info) error {
	var errs []error
	for _, rel := range skillRootsRel {
		if err := adapters.EnsureDir(filepath.Join(baseDir, rel)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// generateGuidedSkill materializes the guided-skill SUBTREE (the router
// SKILL.md plus the phases/*.md progressive-disclosure files) into EVERY
// agent-discovery root, to match the local guided preference (.zcp marker,
// the source of truth):
//   - guided enabled (and not authoring): write the whole embedded subtree.
//   - guided off: remove it, so a plain `zcp init` leaves a clean tree.
//   - authoring: leave the maintainer's tree untouched (guided is user-only).
//
// Every root gets the same tree because guided is agent-neutral — an agent
// that discovers skills under .agents/skills/ must find what Claude Code
// finds under .claude/skills/ (content.GuidedSkillDirsRel owns the list).
//
// Each directory is reset (RemoveAll) before each write so a re-init after a
// binary upgrade drops phase files that were removed from the embed — the
// materialized tree always matches this build, never accumulates orphans.
//
// Spec: docs/spec-guided-mode.md.
func generateGuidedSkill(baseDir string, rt runtime.Info) error {
	if rt.Authoring {
		return nil
	}
	dirs := make([]string, 0, len(content.GuidedSkillDirsRel))
	for _, rel := range content.GuidedSkillDirsRel {
		dir := filepath.Join(baseDir, filepath.FromSlash(rel))
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("reset guided skill dir %s: %w", rel, err)
		}
		dirs = append(dirs, dir)
	}
	if !content.GuidedEnabled(baseDir) {
		return nil
	}
	files, err := content.ReadGuidedSkillTree()
	if err != nil {
		return fmt.Errorf("read guided skill tree: %w", err)
	}
	for _, dir := range dirs {
		for _, f := range files {
			p := filepath.Join(dir, filepath.FromSlash(f.RelPath))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return fmt.Errorf("mkdir guided skill subdir: %w", err)
			}
			if err := os.WriteFile(p, []byte(f.Content), 0o644); err != nil { //nolint:gosec // G306: skill content the agent reads
				return fmt.Errorf("write guided skill file %s: %w", f.RelPath, err)
			}
		}
	}
	return nil
}

// parseMCPConfigTemplate parses the mcp-config.json template and returns
// its mcpServers map as key -> entry (command/args). This is the single
// parse site for the canonical MCP server key(s), pinned by
// content.TestMCPServerNameCanonical — every writer of a "zerops" MCP
// server entry (generateMCPConfig, generateCursorProjectConfig) derives
// its key + entry from here rather than hardcoding a second literal.
func parseMCPConfigTemplate() (map[string]map[string]any, error) {
	tmpl, err := content.GetTemplate("mcp-config.json")
	if err != nil {
		return nil, err
	}
	var base map[string]any
	if err := json.Unmarshal([]byte(tmpl), &base); err != nil {
		return nil, fmt.Errorf("parse mcp-config.json template: %w", err)
	}
	servers, ok := base["mcpServers"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mcp-config.json template: mcpServers not a map")
	}
	out := make(map[string]map[string]any, len(servers))
	for key, entry := range servers {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("mcp-config.json template: server %q not a map", key)
		}
		out[key] = entryMap
	}
	return out, nil
}

// ensureObjectShape returns an error when data[key] is present, non-null,
// and not a JSON object. ZCP writes through these nodes; the merge
// helpers treat a wrong-type node as "missing" and would silently
// replace it (user data loss). Posture matches malformed JSON: abort,
// never rewrite unexpected shapes. Absent/null is fine — helpers create
// the node.
func ensureObjectShape(file string, data map[string]any, key string) error {
	v, ok := data[key]
	if !ok || v == nil {
		return nil
	}
	if _, isMap := v.(map[string]any); !isMap {
		return fmt.Errorf("%s: %q is %T, expected a JSON object — fix or remove it (zcp never rewrites unexpected shapes)", file, key, v)
	}
	return nil
}

// ensureArraySlotShape returns an error when parent[key] — a slot ZCP
// appends array entries into — is present with a shape the normalizer
// can't preserve faithfully: absent/null/array pass through, a scalar
// string is tolerated (AppendIfMissingString wraps it, intent
// preserved), anything else (object, number, bool) would be wrapped
// into a schema-invalid array — abort instead.
func ensureArraySlotShape(file string, parent map[string]any, key string) error {
	v, ok := parent[key]
	if !ok || v == nil {
		return nil
	}
	switch v.(type) {
	case []any, string:
		return nil
	default:
		return fmt.Errorf("%s: %q is %T, expected a JSON array — fix or remove it (zcp never rewrites unexpected shapes)", file, key, v)
	}
}

// generateMCPConfig upserts the ZCP-owned zerops server entry into the
// project-scope .mcp.json, merge-aware. ZCP owns mcpServers.zerops
// {command,args} — reasserted from the mcp-config.json template every
// init (single owner, pinned by content.TestMCPServerNameCanonical).
// Everything else is user-owned and survives re-init: extra keys inside
// the zerops entry (env.ZCP_API_KEY is the documented per-project key
// location build-integration reads), other mcpServers entries, and
// top-level fields. Malformed JSON aborts — the broken bytes may still
// hold the user's key, so they are never silently overwritten.
func generateMCPConfig(baseDir string, _ runtime.Info) error {
	servers, err := parseMCPConfigTemplate()
	if err != nil {
		return err
	}

	path := filepath.Join(baseDir, ".mcp.json")
	return adapters.EditSecretJSONFile(path, func(data map[string]any) error {
		if err := ensureObjectShape(path, data, "mcpServers"); err != nil {
			return err
		}
		for key, entryMap := range servers {
			adapters.ShallowMergeAtPath(data, entryMap, "mcpServers", key)
		}
		return nil
	})
}

// generateCursorProjectConfig writes project-scope Cursor IDE/CLI
// permission + registration files, merge-aware and idempotent. Local mode
// only, like generateMCPConfig: a container's Cursor CLI is Grok Build's
// unified binary, which reads the zerops server from ~/.grok/config.toml
// (the Grok adapter) and none of these files.
//
//  1. .cursor/cli.json — upserts "Mcp(<key>:*)" into permissions.allow so
//     cursor-agent's per-tool-call gate pre-approves zerops_* tools. The
//     write always carries at least this one allow entry, so the
//     permissions block is never empty — an empty/partial project
//     permissions block is a documented Cursor merge bug that overrides
//     the user's global allowlist.
//  2. .cursor/permissions.json — upserts "<key>:*" into mcpAllowlist
//     (Cursor IDE's separate permission surface; user-scope + project-
//     scope arrays are concatenated by Cursor, no override trap here).
//  3. .cursor/mcp.json — registers the zerops server for the project.
//
// <key> and the mcp.json entry's command/args are derived from the
// mcp-config.json template via parseMCPConfigTemplate — never a second
// hardcoded "zerops" literal for the server identity.
//
// Malformed existing JSON, or a node of another type where ZCP writes (the merge
// helpers would replace it: ensureObjectShape, ensureArraySlotShape), aborts
// before the first of the three is written.
func generateCursorProjectConfig(baseDir string, _ runtime.Info) error {
	servers, err := parseMCPConfigTemplate()
	if err != nil {
		return err
	}
	cliPath := filepath.Join(baseDir, ".cursor", "cli.json")
	permPath := filepath.Join(baseDir, ".cursor", "permissions.json")
	mcpPath := filepath.Join(baseDir, ".cursor", "mcp.json")
	files := []struct {
		path string
		edit func(data map[string]any) error
	}{
		{cliPath, func(data map[string]any) error {
			if err := ensurePermissionShape(cliPath, data, "allow", "deny"); err != nil {
				return err
			}
			// permissions.deny is REQUIRED by Cursor's cli.json schema —
			// live-verified 2026-07-03 (binary 2026.07.01-41b2de7): a cli.json
			// without the key fails schema validation and cursor-agent refuses
			// to start in the workspace entirely (even --version exits 1). ZCP
			// owns no deny entries; the key is materialized empty and existing
			// user entries are preserved.
			adapters.EnsureArrayAt(data, "permissions", "deny")
			for key := range servers {
				adapters.EnsureArrayContains(data, fmt.Sprintf("Mcp(%s:*)", key), "permissions", "allow")
			}
			return nil
		}},
		{permPath, func(data map[string]any) error {
			if err := ensureArraySlotShape(permPath, data, "mcpAllowlist"); err != nil {
				return err
			}
			for key := range servers {
				adapters.EnsureArrayContains(data, fmt.Sprintf("%s:*", key), "mcpAllowlist")
			}
			return nil
		}},
		{mcpPath, func(data map[string]any) error {
			if err := ensureObjectShape(mcpPath, data, "mcpServers"); err != nil {
				return err
			}
			for key, entry := range servers {
				adapters.ShallowMergeAtPath(data, map[string]any{
					"type":    "stdio",
					"command": entry["command"],
					"args":    entry["args"],
				}, "mcpServers", key)
			}
			return nil
		}},
	}
	for _, f := range files {
		data, err := adapters.LoadJSONFile(f.path)
		if err != nil {
			return err
		}
		if err := f.edit(data); err != nil {
			return err
		}
	}
	for _, f := range files {
		write := adapters.EditJSONFile
		if f.path == mcpPath { // Its zerops entry can hold ZCP_API_KEY, as .mcp.json's can.
			write = adapters.EditSecretJSONFile
		}
		if err := write(f.path, f.edit); err != nil {
			return err
		}
	}
	return nil
}

// ensurePermissionShape is ensureObjectShape for data's permissions and
// ensureArraySlotShape for each of the lists in it.
func ensurePermissionShape(file string, data map[string]any, lists ...string) error {
	if err := ensureObjectShape(file, data, "permissions"); err != nil {
		return err
	}
	perms, _ := data["permissions"].(map[string]any)
	for _, list := range lists {
		if err := ensureArraySlotShape(file, perms, list); err != nil {
			return err
		}
	}
	return nil
}

// generateSettingsLocal adds zcp's permissions to .claude/settings.local.json.
// Claude Code saves a person's "always allow" and their own settings there too,
// so the rest stays; a file of another shape aborts, as in generateMCPConfig.
func generateSettingsLocal(baseDir string, _ runtime.Info) error {
	tmpl, err := content.GetTemplate("settings-local.json")
	if err != nil {
		return err
	}
	var own struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(tmpl), &own); err != nil {
		return fmt.Errorf("parse settings-local.json template: %w", err)
	}
	path := filepath.Join(baseDir, ".claude", "settings.local.json")
	return adapters.EditJSONFile(path, func(data map[string]any) error {
		if err := ensurePermissionShape(path, data, "allow"); err != nil {
			return err
		}
		for _, rule := range own.Permissions.Allow {
			adapters.EnsureArrayContains(data, rule, "permissions", "allow")
		}
		return nil
	})
}

func generateSSHConfig(_ string, _ runtime.Info) error {
	dir := filepath.Join(runtime.HomeDir(), ".ssh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return upsertTemplate(filepath.Join(dir, "config"), "ssh-config")
}

// generateAgentsShell writes zcp's section of ~/.zshenv. Claude Code and Codex
// start a new zsh for each command, and that zsh reads the file, so an open
// session has the section at its next command.
func generateAgentsShell(_ string, _ runtime.Info) error {
	return upsertTemplate(filepath.Join(runtime.HomeDir(), ".zshenv"), "zshenv")
}

// upsertTemplate writes a template as zcp's section of the file at path.
func upsertTemplate(path, template string) error {
	tmpl, err := content.GetTemplate(template)
	if err != nil {
		return err
	}
	block := shellMarkerBegin + "\n" + strings.TrimRight(tmpl, "\n") + "\n" + shellMarkerEnd + "\n"
	return upsertManagedSection(path, block, shellMarkerBegin, shellMarkerEnd)
}

// generateTrustedDomains merges the ZCP-managed domain allowlist into
// code-server's config.yaml (adapters.EnsureTrustedDomains) so links to
// zerops.io/docs/YouTube/GitHub open without the "Do you want to open the
// external website?" confirmation. A no-op on hosts without a code-server
// config directory (e.g. a plain laptop), so this step runs unconditionally
// for both local and container `zcp init`. Failures are cosmetic-only and
// carry no exit code — the step is registered best-effort (step.degraded),
// which is the one site that owns that tolerance for every step.
func generateTrustedDomains(_ string, _ runtime.Info) error {
	return adapters.EnsureTrustedDomains(runtime.HomeDir())
}

// upsertManagedSection puts block into the file at path in place of the managed
// one between beginMarker and endMarker (content.MarkerBlock), or at the end
// when there is none.
func upsertManagedSection(path, block, beginMarker, endMarker string) error {
	return content.RewriteManagedFile(path, func(old []byte) ([]byte, error) {
		text := string(old)
		if from, to, ok := content.MarkerBlock(text, beginMarker, endMarker); ok {
			return []byte(text[:from] + block + text[to:]), nil
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if text != "" {
			text += "\n"
		}
		return []byte(text + block), nil
	})
}

const shellAliasSourceLine = `# Zerops shell aliases
[ -f "$HOME/.config/zerops/aliases" ] && . "$HOME/.config/zerops/aliases"`

// shellRCFile defines a shell RC file to source aliases from.
type shellRCFile struct {
	name   string
	create bool // create if not exists (.bashrc: yes for compat, .zshrc: no)
}

// shellRCFiles lists shell RC files to patch with alias sourcing.
// .bashrc: always create (backwards compat).
// .zshrc: only patch if it exists (don't create on bash-only systems).
var shellRCFiles = []shellRCFile{
	{".bashrc", true},
	{".zshrc", false},
}

func generateAliases(_ string, _ runtime.Info) error {
	tmpl, err := content.GetTemplate("aliases")
	if err != nil {
		return err
	}
	home := runtime.HomeDir()

	// Write managed aliases file (overwritten each run).
	dir := filepath.Join(home, ".config", "zerops")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "aliases"), []byte(tmpl), 0644); err != nil { //nolint:gosec // G306: config files need to be readable
		return err
	}

	// Append source line to each shell RC file.
	for _, rc := range shellRCFiles {
		if err := patchShellRC(home, rc); err != nil {
			return err
		}
	}
	return nil
}

// patchShellRC appends the alias source line to a shell RC file if not already present.
func patchShellRC(home string, rc shellRCFile) error {
	rcPath := filepath.Join(home, rc.name)
	existing, err := os.ReadFile(rcPath)
	if err != nil {
		if os.IsNotExist(err) {
			if !rc.create {
				return nil // shell not installed, skip
			}
			// Create the file (backwards compat for .bashrc).
		} else {
			return fmt.Errorf("read %s: %w", rc.name, err)
		}
	}
	if strings.Contains(string(existing), ".config/zerops/aliases") {
		return nil // already sourced
	}
	flags := os.O_APPEND | os.O_WRONLY
	if rc.create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(rcPath, flags, 0644)
	if err != nil {
		if !rc.create && os.IsNotExist(err) {
			return nil // race: file deleted between ReadFile and OpenFile
		}
		return fmt.Errorf("open %s: %w", rc.name, err)
	}
	defer f.Close()
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		if _, err := f.WriteString("\n"); err != nil {
			return err
		}
	}
	if _, err := f.WriteString("\n" + shellAliasSourceLine + "\n"); err != nil {
		return err
	}
	return nil
}
