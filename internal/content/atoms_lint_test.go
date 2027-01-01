package content

import (
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zeropsio/zcp/internal/testrace"
)

// TestAtomAuthoringLint proves the atom corpus is free of authoring-
// contract violations: no spec-ID citations, no handler-behavior verbs,
// no invisible-state field names, no plan-doc cross-references, and no
// axis K/L/M/N drift (spec §11.5/§11.6). Part of the atom authoring
// contract — atoms describe observable response/envelope state, not
// developer taxonomy or handler internals.
//
// Failure messages are grouped by atom file and name the category,
// pattern, 1-indexed line number, and matching snippet. An intentional
// exception can be added to atomLintAllowlist (cross-axis) or one of
// the per-axis allowlists in atoms_lint_seed_allowlist.go with a
// documented rationale.
// witness: internal/content/atoms_lint.go | (?-i:Open [Dd]raft)| →
// witness: internal/content/atoms_lint.go | \bAccept\b| →
func TestAtomAuthoringLint_ALPresses_ChangeActionsKeepTheirHome(t *testing.T) {
	t.Parallel()
	if testrace.Enabled {
		t.Skip("a repository scan: T1 runs it without -race, which checks nothing here (testrace)")
	}

	for _, tc := range []struct {
		dir, file, line, want string
	}{
		{dir: "playbooks", file: "draft.md", line: "Press add to your app.", want: "retired-press"},
		{dir: "playbooks", file: "draft.md", line: "Press Open draft.", want: "retired-press"},
		{dir: "playbooks", file: "draft.md", line: "Continue work in the open draft."},
		{dir: "playbooks", file: "draft.md", line: "The author's **Accept** puts the Draft on the Preview.", want: "accept-guidance"},
		{dir: "playbooks", file: "draft.md", line: "Ask them to press accept.", want: "accept-guidance"},
		{dir: "atoms", file: "develop-mate-accept.md", line: "Accept checks the work build already on the Preview."},
	} {
		t.Run(tc.line, func(t *testing.T) {
			t.Parallel()
			files := fstest.MapFS{tc.file: {Data: []byte("# Draft\n" + tc.line + "\n")}}
			found, err := lintEmbeddedPresses(files, ".", tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(found) != 0 {
					t.Errorf("got %+v, want no violation", found)
				}
			} else if len(found) != 1 || found[0].Category != tc.want || found[0].AtomFile != tc.dir+"/"+tc.file || found[0].Line != 2 {
				t.Errorf("got %+v, want %s at %s/%s:2", found, tc.want, tc.dir, tc.file)
			}
		})
	}

	violations, err := LintAtomCorpus(os.DirFS("../.."))
	if err != nil {
		t.Fatalf("LintAtomCorpus: %v", err)
	}
	if len(violations) == 0 {
		return
	}

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].AtomFile != violations[j].AtomFile {
			return violations[i].AtomFile < violations[j].AtomFile
		}
		return violations[i].Line < violations[j].Line
	})
	for _, v := range violations {
		t.Errorf(
			"authoring-contract violation — %s:%d [%s / %s]\n\t%s",
			v.AtomFile, v.Line, v.Category, v.Pattern, v.Snippet,
		)
	}
}

// TestAtomAuthoringLint_FiresOnKnownViolations is the lint engine's
// self-test: the regression-floor `TestAtomAuthoringLint` only proves
// the production corpus is clean, which silently passes if any rule has
// a typo / wrong char-class / wrong anchor (broken regex matches
// nothing → zero violations → green).
//
// This test constructs one synthetic atom per rule that should trip
// exactly that rule. If any rule stops firing, this test catches it
// before the broken pattern ships.
//
// Categories covered:
//   - regex rules: spec-id, handler-behavior-*, invisible-state, plan-doc
//   - axis-l: env-only title qualifier (HARD-FORBID)
//   - axis-k: abstraction-leak candidate (marker convention)
//   - axis-m: terminology-drift candidate (marker convention)
//   - axis-n: universal-atom env leak (marker convention)
//
// Table-driven; every new lint rule adds one row, lowering maintidx —
// splitting by category would scatter the contract enumeration.
//
//nolint:maintidx
func TestAtomAuthoringLint_FiresOnKnownViolations(t *testing.T) {
	t.Parallel()

	const fmHeader = "---\nphases: [idle]\n---\n"

	tests := []struct {
		name        string
		frontmatter string
		body        string
		wantCat     string
		wantPattern string // substring match — full pattern names include token suffixes
	}{
		// regex rules ----------------------------------------------------
		{
			name:        "spec-id-DM",
			body:        "The deploy mode invariant DM-2 means source IS target.\n",
			wantPattern: "spec-id",
			wantCat:     "spec-id",
		},
		{
			name:        "spec-id-INV",
			body:        "See INV-42 for the load-bearing assertion.\n",
			wantPattern: "spec-id",
			wantCat:     "spec-id",
		},
		{
			name:        "handler-behavior-handler",
			body:        "The deploy handler automatically enables the subdomain.\n",
			wantPattern: "handler-behavior-handler",
			wantCat:     "handler-behavior",
		},
		{
			name:        "handler-behavior-tool-auto",
			body:        "The tool will auto-enable the route on first call.\n",
			wantPattern: "handler-behavior-tool-auto",
			wantCat:     "handler-behavior",
		},
		{
			name:        "handler-behavior-zcp",
			body:        "ZCP writes the meta file on success.\n",
			wantPattern: "handler-behavior-zcp",
			wantCat:     "handler-behavior",
		},
		{
			name:        "invisible-state",
			body:        "FirstDeployedAt is stamped after the first deploy.\n",
			wantPattern: "invisible-state",
			wantCat:     "invisible-state",
		},
		{
			name:        "plan-doc",
			body:        "See plans/instruction-delivery-rewrite.md for context.\n",
			wantPattern: "plan-doc",
			wantCat:     "plan-doc",
		},
		// drift detectors for env-var audit 2026-05-15 -------------------
		{
			name:        "factual-drift-connection-string",
			body:        "Databases expose connectionString — prefer it over assembling the URL.\n",
			wantPattern: "env-vars-prefer-connection-string",
			wantCat:     "factual-drift",
		},
		{
			name:        "factual-drift-empty-string-symptom",
			body:        "The self-ref resolves to an empty string at runtime.\n",
			wantPattern: "env-shadow-empty-string-symptom",
			wantCat:     "factual-drift",
		},
		{
			name:        "toolsearch-select-bare-prefix",
			body:        "ToolSearch query=\"select:zerops_workflow,zerops_deploy\"\n",
			wantPattern: "toolsearch-select-missing-mcp-prefix",
			wantCat:     "tool-call-shape",
		},
		{
			name:        "dev-server-call-without-hostname",
			body:        "Then run `zerops_dev_server action=start name=<part>`.\n",
			wantPattern: "dev-server-call-missing-hostname",
			wantCat:     "tool-call-shape",
		},
		{
			name:        "dev-server-call-without-action-or-hostname",
			body:        "Start it with `zerops_dev_server name=<part>`.\n",
			wantPattern: "dev-server-call-missing-hostname",
			wantCat:     "tool-call-shape",
		},
		// zerops_origin is named in the form it is called in: its action
		// first, one it takes. A bare name says nothing of how to call it,
		// and a call without a known action is refused as pasted.
		{
			name:        "origin-named-without-its-call",
			body:        "Given its address, ask first with `zerops_origin` if you have it.\n",
			wantPattern: "origin-call-without-action",
			wantCat:     "tool-call-shape",
		},
		{
			name:        "origin-call-without-action",
			body:        "Ask with `zerops_origin url=\"<its address>\" repo=\"appdev\"`.\n",
			wantPattern: "origin-call-without-action",
			wantCat:     "tool-call-shape",
		},
		{
			name:        "origin-call-with-an-action-it-does-not-take",
			body:        "Connect it with `zerops_origin action=\"connect\" url=\"<its address>\"`.\n",
			wantPattern: "origin-call-without-action",
			wantCat:     "tool-call-shape",
		},
		// An imported history becomes main as it is: atoms never join it to
		// a repository's initial commit.
		{
			name:        "unrelated-histories-joined",
			body:        "Then `git merge --allow-unrelated-histories origin/main` onto it.\n",
			wantPattern: "unrelated-histories-joined",
			wantCat:     "git-history",
		},
		// axis-L (HARD-FORBID env-only title qualifiers) -----------------
		{
			name:        "axis-l-title-em-dash-container",
			frontmatter: "---\nphases: [idle]\ntitle: \"Push-Dev Deploy Strategy — container\"\n---\n",
			body:        "Body without violations.\n",
			wantPattern: "title-env-only-qualifier",
			wantCat:     "axis-l",
		},
		{
			name:        "axis-l-title-paren-local",
			frontmatter: "---\nphases: [idle]\ntitle: \"Push-dev iteration cycle (local)\"\n---\n",
			body:        "Body without violations.\n",
			wantPattern: "title-env-only-qualifier",
			wantCat:     "axis-l",
		},
		{
			name:        "axis-l-heading-em-dash-container-env",
			frontmatter: "---\nphases: [idle]\n---\n",
			body:        "### Setup — container env\n",
			wantPattern: "heading-env-only-qualifier",
			wantCat:     "axis-l",
		},
		{
			name:        "axis-l-heading-plus-paired-env",
			frontmatter: "---\nphases: [idle]\n---\n",
			body:        "### Closing the task — local + push-git\n",
			wantPattern: "heading-env-only-qualifier",
			wantCat:     "axis-l",
		},
		// axis-K (abstraction leak) --------------------------------------
		{
			name:        "axis-k-do-not-use",
			body:        "Do NOT use the dev server in local mode.\n",
			wantPattern: "leak-candidate:do not use",
			wantCat:     "axis-k",
		},
		{
			name:        "axis-k-no-sshfs",
			body:        "There is no SSHFS in local mode.\n",
			wantPattern: "leak-candidate:no sshfs",
			wantCat:     "axis-k",
		},
		{
			name:        "axis-k-container-only",
			body:        "That mount is container-only.\n",
			wantPattern: "leak-candidate:container-only",
			wantCat:     "axis-k",
		},
		// axis-M (terminology drift) -------------------------------------
		{
			name:        "axis-m-the-platform",
			body:        "The platform routes traffic via subdomain.\n",
			wantPattern: "drift:the platform",
			wantCat:     "axis-m",
		},
		{
			name:        "axis-m-the-tool",
			body:        "Use the tool to verify the deploy.\n",
			wantPattern: "drift:the tool",
			wantCat:     "axis-m",
		},
		{
			name:        "axis-m-the-agent",
			body:        "The agent reads the envelope.\n",
			wantPattern: "drift:the agent",
			wantCat:     "axis-m",
		},
		// axis-N (universal-atom env leak) -------------------------------
		{
			name:        "axis-n-locally-universal",
			frontmatter: fmHeader, // no environments axis → universal
			body:        "Edit files locally and run the build.\n",
			wantPattern: "leak-candidate:locally",
			wantCat:     "axis-n",
		},
		{
			name:        "axis-n-sshfs-universal",
			frontmatter: fmHeader,
			body:        "Files live on the SSHFS mount.\n",
			wantPattern: "leak-candidate:sshfs",
			wantCat:     "axis-n",
		},
		{
			name:        "axis-n-var-www-universal",
			frontmatter: fmHeader,
			body:        "The runtime path is /var/www/{hostname}.\n",
			wantPattern: "leak-candidate:/var/www/",
			wantCat:     "axis-n",
		},
		// axis-o (state-declarative-leak) — Phase 4 of atom-corpus-verification
		{
			name:        "axis-o-already-running",
			frontmatter: fmHeader,
			body:        "The dev process is already running on the dev container.\n",
			wantPattern: "leak-candidate:is already running",
			wantCat:     "axis-o",
		},
		{
			name:        "axis-o-every-service-active",
			frontmatter: fmHeader,
			body:        "Every service is ACTIVE before deploy.\n",
			wantPattern: "leak-candidate:every service",
			wantCat:     "axis-o",
		},
		{
			name:        "axis-o-tree-empty",
			frontmatter: fmHeader,
			body:        "The working tree is empty until deploy lands.\n",
			wantPattern: "leak-candidate:tree is empty",
			wantCat:     "axis-o",
		},
		{
			name:        "axis-o-landed-and-verified",
			frontmatter: fmHeader,
			body:        "The first deploy landed and verified successfully.\n",
			wantPattern: "leak-candidate:landed and verified",
			wantCat:     "axis-o",
		},
		{
			name:        "axis-o-bootstrap-does-not-ship",
			frontmatter: fmHeader,
			body:        "Bootstrap does NOT ship a stub for recipe routes.\n",
			wantPattern: "leak-candidate:bootstrap does not ship",
			wantCat:     "axis-o",
		},
		// stale-action / stale-strategy (drift after vocabulary refactors) ---
		{
			name:        "stale-action-strategy",
			frontmatter: fmHeader,
			body:        "Run zerops_workflow action=\"strategy\" strategies={\"app\":\"push-dev\"}.\n",
			wantPattern: "stale-workflow-action",
			wantCat:     "stale-action",
		},
		{
			name:        "stale-strategy-push-dev",
			frontmatter: fmHeader,
			body:        "Use zerops_deploy strategy=\"push-dev\" to ship the tree.\n",
			wantPattern: "stale-deploy-strategy",
			wantCat:     "stale-strategy",
		},
		// axis-hot-shell (raw shell backgrounding patterns — C5 closure) ----
		{
			name:        "axis-hot-shell-nohup",
			frontmatter: fmHeader,
			body:        "Run nohup npm run dev > /tmp/log 2>&1 &\n",
			wantPattern: "leak-candidate:nohup",
			wantCat:     "axis-hot-shell",
		},
		{
			name:        "axis-hot-shell-disown",
			frontmatter: fmHeader,
			body:        "Run npm run dev & disown to detach.\n",
			wantPattern: "leak-candidate:disown",
			wantCat:     "axis-hot-shell",
		},
		{
			name:        "axis-hot-shell-trailing-amp",
			frontmatter: fmHeader,
			body:        "ssh host 'npm run dev > /tmp/x.log 2>&1 &'\n",
			wantPattern: "leak-candidate:",
			wantCat:     "axis-hot-shell",
		},
		// axis-r (atom-id forward-reference in body prose) — A1-2 ledger.
		// Test fixtures are saved as <name>-fixture.md; atom-id is the
		// basename, so body must reference `<name>-fixture` to self-match.
		{
			name:        "axis-r-self-reference",
			frontmatter: fmHeader,
			body:        "See `axis-r-self-reference-fixture` for the canonical answer.\n",
			wantPattern: "atom-id-in-body:axis-r-self-reference-fixture",
			wantCat:     "axis-r",
		},
		// status-token (B8) — a phantom status string the platform never returns.
		{
			name:        "status-token-phantom",
			body:        "Runtime services may appear as `NOT_YET_DEPLOYED` — that is expected.\n",
			wantPattern: "phantom-status:NOT_YET_DEPLOYED",
			wantCat:     "status-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fm := tt.frontmatter
			if fm == "" {
				fm = fmHeader
			}
			atom := AtomFile{
				Name:    tt.name + "-fixture.md",
				Content: fm + tt.body,
			}
			violations := lintAtomCorpus([]AtomFile{atom})
			if len(violations) == 0 {
				t.Fatalf("expected rule %q (cat %q) to fire on fixture %q, got zero violations",
					tt.wantPattern, tt.wantCat, tt.body)
			}
			var sawTarget bool
			for _, v := range violations {
				if v.Category == tt.wantCat && strings.Contains(v.Pattern, tt.wantPattern) {
					sawTarget = true
					break
				}
			}
			if !sawTarget {
				t.Errorf("rule %q (cat %q) did not fire on fixture %q; got violations: %+v",
					tt.wantPattern, tt.wantCat, tt.body, violations)
			}
		})
	}
}

// TestAtomAuthoringLint_OverrideAdviceRequiresDeployHistoryNone pins R3
// (spec-workflows.md §8): any atom whose body names override=true (or
// override: true) must declare deployHistory:[none], so override-first
// advice can never render on a service with deploy history. Table: a
// passing atom (declares deployHistory:[none]) and a failing fixture
// (mentions override=true with no deployHistory axis at all).
func TestAtomAuthoringLint_OverrideAdviceRequiresDeployHistoryNone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		frontmatter string
		body        string
		wantFires   bool
	}{
		{
			name:        "passing-atom-declares-deployHistory-none",
			frontmatter: "---\nphases: [develop-active]\ndeployHistory: [none]\n---\n",
			body:        "Re-import with `zerops_import override=true` for this never-deployed shape.\n",
			wantFires:   false,
		},
		{
			name:        "failing-fixture-no-deployHistory-axis",
			frontmatter: "---\nphases: [develop-active]\n---\n",
			body:        "Re-import with `zerops_import override=true`.\n",
			wantFires:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			atom := AtomFile{
				Name:    tt.name + "-fixture.md",
				Content: tt.frontmatter + tt.body,
			}
			violations := lintAtomCorpus([]AtomFile{atom})
			var fired bool
			for _, v := range violations {
				if v.Category == "override-scope" {
					fired = true
				}
			}
			if fired != tt.wantFires {
				t.Errorf("override-scope rule: got fired=%v, want %v; violations=%+v", fired, tt.wantFires, violations)
			}
		})
	}
}

// TestStatusTokenLint_NoFalsePositives pins the discriminator (B8): real
// platform statuses and env-var / config identifiers must NOT be flagged — only
// status-SHAPED tokens that aren't real statuses are. Without this the lint
// would flag READY_TO_DEPLOY (real, but absent from the SDK enum) or `APP_KEY`
// (an env var, not a status).
func TestStatusTokenLint_NoFalsePositives(t *testing.T) {
	t.Parallel()
	const fm = "---\nphases: [idle]\n---\n"
	clean := "Services sit at `RUNNING` / `ACTIVE`; stage waits at `READY_TO_DEPLOY`; " +
		"a build can be `BUILD_FAILED` or `DEPLOY_FAILED` or `PREPARING_RUNTIME_FAILED`; " +
		"transitional `CREATING` / `STARTING`. Set `APP_KEY`, `GIT_TOKEN`, `NODE_ENV`, `DATABASE_URL`.\n"
	for _, v := range lintAtomCorpus([]AtomFile{{Name: "clean-status-fixture.md", Content: fm + clean}}) {
		if v.Category == "status-token" {
			t.Errorf("false positive on clean status/env fixture: %+v", v)
		}
	}
}

// witness: internal/content/atoms_lint.go | \brm\s+ → \brmdir\s+
func TestAtomAuthoringLint_ALHistory_RecoveryKeepsGitMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		line   string
		reject bool
	}{
		{`ssh <host> "sudo rm -rf /var/www/.git"`, true},
		{"rm -r .git/", true},
		{"rm -f .gitignore", false},
		{"git stash list", false},
	} {
		t.Run(tc.line, func(t *testing.T) {
			t.Parallel()
			atom := AtomFile{Name: "recovery.md", Content: "---\nphases: [idle]\n---\n" + tc.line}
			got := regexLintRules(buildAtomLintCtx(atom))
			if (len(got) > 0) != tc.reject {
				t.Errorf("violations %v, want rejection %t", got, tc.reject)
			}
		})
	}
}

// TestAtomAuthoringLint_CleanFixtureYieldsZero proves a fixture that
// intentionally avoids every forbidden pattern produces zero violations.
// Counterpoint to FiresOnKnownViolations: it asserts the engine does NOT
// spuriously match clean prose.
func TestAtomAuthoringLint_CleanFixtureYieldsZero(t *testing.T) {
	t.Parallel()

	atom := AtomFile{
		Name: "clean-fixture.md",
		Content: "---\nphases: [idle]\nenvironments: [container, local]\ntitle: \"Clean fixture\"\n---\n" +
			"You observe the project state and choose the next action.\n" +
			"Service status transitions from PENDING to RUNNING after the first deploy.\n" +
			"Use zerops_workflow action=start to begin a develop session.\n" +
			"Start it with `zerops_dev_server action=start hostname=\"appdev\" name=\"web\"`; `zerops_dev_server action=start` names the action.\n" +
			"Ask with `zerops_origin action=\"request\" url=\"<its address>\" repo=\"appdev\" why=\"<one line>\"`, or take it back with `zerops_origin action=\"withdraw\" url=\"<its address>\"`.\n",
	}
	violations := lintAtomCorpus([]AtomFile{atom})
	if len(violations) != 0 {
		t.Errorf("clean fixture produced %d violations: %+v", len(violations), violations)
	}
}

// TestAtomAuthoringLint_MultipleRulesOnOneAtom proves one atom can trip
// multiple rules independently — the rule engine doesn't short-circuit
// after the first match. Two rules on one line, plus a third on a
// separate line.
func TestAtomAuthoringLint_MultipleRulesOnOneAtom(t *testing.T) {
	t.Parallel()

	atom := AtomFile{
		Name: "multi-rule-fixture.md",
		Content: "---\nphases: [idle]\n---\n" +
			// One line, two rules: spec-id (DM-2) + handler-behavior-handler.
			"The handler automatically applies DM-2.\n" +
			// Separate line: plan-doc cross-ref.
			"See plans/test.md.\n",
	}
	violations := lintAtomCorpus([]AtomFile{atom})

	wantPatterns := map[string]bool{
		"spec-id":                  false,
		"handler-behavior-handler": false,
		"plan-doc":                 false,
	}
	for _, v := range violations {
		if _, ok := wantPatterns[v.Pattern]; ok {
			wantPatterns[v.Pattern] = true
		}
	}
	for pat, fired := range wantPatterns {
		if !fired {
			t.Errorf("expected rule %q to fire on multi-rule fixture; violations: %+v",
				pat, violations)
		}
	}
}

// TestAtomAuthoringLint_MarkersSuppressAxes proves the inline marker
// convention works for axes K, M, and N: a `<!-- axis-X-keep -->`
// comment on the same line, the previous non-blank line, or the next
// non-blank line suppresses the lint hit. Axis L is HARD-FORBID and
// SHOULD NOT respect markers — the L sub-test asserts that.
func TestAtomAuthoringLint_MarkersSuppressAxes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		body      string
		wantClean bool // true = expect zero violations
	}{
		{
			name:      "axis-k-same-line-keep",
			body:      "Do NOT use that tool. <!-- axis-k-keep: signal-#3 -->\n",
			wantClean: true,
		},
		{
			name:      "axis-k-previous-line-keep",
			body:      "<!-- axis-k-keep: signal-#1 -->\nDo NOT run git init.\n",
			wantClean: true,
		},
		{
			name:      "axis-k-next-line-keep",
			body:      "Do NOT run git init.\n<!-- axis-k-keep: signal-#1 -->\n",
			wantClean: true,
		},
		{
			name:      "axis-k-drop-marker-also-suppresses",
			body:      "Do NOT run git init. <!-- axis-k-drop -->\n",
			wantClean: true,
		},
		{
			name:      "axis-m-marker-suppresses",
			body:      "The agent reads the envelope. <!-- axis-m-keep -->\n",
			wantClean: true,
		},
		{
			name:      "axis-n-marker-suppresses",
			body:      "Edit files locally. <!-- axis-n-keep -->\n",
			wantClean: true,
		},
		{
			name:      "axis-o-marker-suppresses",
			body:      "The dev process is already running. <!-- axis-o-keep -->\n",
			wantClean: true,
		},
		{
			name:      "axis-o-no-marker-fires",
			body:      "The dev process is already running across all envelopes.\n",
			wantClean: false,
		},
		{
			name:      "axis-r-marker-suppresses",
			body:      "See `axis-r-marker-suppresses-fixture` for context. <!-- axis-r-keep: recovery-chain -->\n",
			wantClean: true,
		},
		{
			name:      "axis-r-no-marker-fires",
			body:      "See `axis-r-no-marker-fires-fixture` for context.\n",
			wantClean: false,
		},
		{
			name:      "axis-r-non-atom-id-backticked-clean",
			body:      "Use `auto-complete` and `git-push` and `local-stage` — these are values, not atom-ids.\n",
			wantClean: true,
		},
		{
			name:      "axis-k-no-marker-fires",
			body:      "Do NOT use that tool.\n",
			wantClean: false,
		},
		{
			name: "axis-l-marker-DOES-NOT-suppress-hard-forbid",
			// Even with k/m/n markers nearby, axis-L doesn't honor them.
			// Heading must stay free of env-only qualifiers regardless.
			body:      "<!-- axis-k-keep -->\n### Setup — container\n<!-- axis-m-keep -->\n",
			wantClean: false, // axis-L doesn't honor any marker
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			atom := AtomFile{
				Name:    tt.name + "-fixture.md",
				Content: "---\nphases: [idle]\n---\n" + tt.body,
			}
			violations := lintAtomCorpus([]AtomFile{atom})
			if tt.wantClean && len(violations) > 0 {
				t.Errorf("expected zero violations (marker should suppress), got %d: %+v",
					len(violations), violations)
			}
			if !tt.wantClean && len(violations) == 0 {
				t.Errorf("expected at least one violation, got zero")
			}
		})
	}
}

// TestAtomAuthoringLint_PerEnvAtomExemptFromAxisN proves an atom whose
// `environments:` axis restricts to a single env (e.g. `[local]`) is
// exempt from axis-N (env-specific detail is on-axis there). Universal
// atoms (no `environments:` axis OR both values listed) DO get linted.
func TestAtomAuthoringLint_PerEnvAtomExemptFromAxisN(t *testing.T) {
	t.Parallel()

	body := "Edit files locally and run the build.\n"

	tests := []struct {
		name      string
		envAxis   string
		wantClean bool
	}{
		{
			name:      "no-environments-axis-is-universal",
			envAxis:   "",
			wantClean: false, // universal → axis-N fires
		},
		{
			name:      "both-envs-listed-is-universal",
			envAxis:   "environments: [container, local]\n",
			wantClean: false, // universal → axis-N fires
		},
		{
			name:      "local-only-exempt",
			envAxis:   "environments: [local]\n",
			wantClean: true, // per-env atom → axis-N skips
		},
		{
			name:      "container-only-exempt",
			envAxis:   "environments: [container]\n",
			wantClean: true, // per-env atom → axis-N skips
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			atom := AtomFile{
				Name:    tt.name + "-fixture.md",
				Content: "---\nphases: [idle]\n" + tt.envAxis + "---\n" + body,
			}
			violations := lintAtomCorpus([]AtomFile{atom})
			gotAxisN := false
			for _, v := range violations {
				if v.Category == "axis-n" {
					gotAxisN = true
					break
				}
			}
			if tt.wantClean && gotAxisN {
				t.Errorf("expected no axis-n violation, got: %+v", violations)
			}
			if !tt.wantClean && !gotAxisN {
				t.Errorf("expected axis-n violation, got: %+v", violations)
			}
		})
	}
}

// TestStripAxisMarkers proves marker comments are removed from rendered
// atom bodies — agents never see `<!-- axis-{k,m,n}-... -->` metadata.
// Marker-only lines collapse entirely; inline markers consume their
// leading whitespace so prose flow is preserved.
func TestStripAxisMarkers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "no-markers-passthrough",
			in:   "Some prose.\n\nMore prose.",
			want: "Some prose.\n\nMore prose.",
		},
		{
			name: "inline-trailing-marker",
			in:   "Do NOT run git init. <!-- axis-k-keep: signal-#1 -->",
			want: "Do NOT run git init.",
		},
		{
			name: "marker-only-line-dropped",
			in:   "Above.\n<!-- axis-k-keep -->\nBelow.",
			want: "Above.\nBelow.",
		},
		{
			name: "drop-marker-also-stripped",
			in:   "Phrase. <!-- axis-n-drop -->",
			want: "Phrase.",
		},
		{
			name: "multiple-markers-stripped",
			in:   "First. <!-- axis-k-keep --> Then more. <!-- axis-m-keep -->",
			want: "First. Then more.",
		},
		{
			name: "all-three-axes-supported",
			in:   "<!-- axis-k-keep -->\n<!-- axis-m-keep -->\n<!-- axis-n-keep -->\nProse line.",
			want: "Prose line.",
		},
		{
			name: "axis-r-keep-stripped",
			in:   "Recovery via `setup-foo`. <!-- axis-r-keep: recovery -->",
			want: "Recovery via `setup-foo`.",
		},
		{
			name: "axis-r-only-line-dropped",
			in:   "Above.\n<!-- axis-r-keep: recovery -->\nBelow.",
			want: "Above.\nBelow.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := StripAxisMarkers(tt.in)
			if got != tt.want {
				t.Errorf("StripAxisMarkers mismatch\n  in:   %q\n  got:  %q\n  want: %q",
					tt.in, got, tt.want)
			}
		})
	}
}

// witness: internal/content/atoms_lint.go | (?:as the work grows| → (?:
func TestAtomAuthoringLint_ALContract_MateTextKeepsTheChangeContract(t *testing.T) {
	t.Parallel()

	mate := "---\nid: x\nmate: [in]\n---\n"
	for _, tc := range []struct {
		name, file, head, line string
		want                   bool
	}{
		{name: "a note while the work grows", file: "atoms/x.md", line: "Keep a working note as the work grows.", want: true},
		{name: "opening at the first push", file: "atoms/x.md", line: "Commit and push once there is something to see and open its change.", want: true},
		{name: "a stage deploy in a playbook", file: "playbooks/x.md", line: "Deploy it with `zerops_deploy sourceService=\"<dev>\" targetService=\"<stage>\"`.", want: true},
		{name: "tests in the turn in a Mate atom", file: "atoms/x.md", head: mate, line: "Build it with TDD.", want: true},
		{name: "a stage deploy outside a Mate", file: "atoms/x.md", line: "Promote with `zerops_deploy sourceService=\"<dev>\" targetService=\"<stage>\"`."},
		{name: "a handover once done", file: "atoms/x.md", head: mate, line: "Once the requested work is done, hand the Draft over."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found := lintChangePresses(tc.file, tc.head+tc.line+"\n", 1)
			got := slices.ContainsFunc(found, func(v AtomLintViolation) bool { return v.Category == "change-contract" })
			if got != tc.want {
				t.Errorf("%s: change-contract violation = %v, want %v (%+v)", tc.line, got, tc.want, found)
			}
		})
	}
}

// witness: internal/content/atoms_lint.go | reset\s+--hard → reset\s+--soft
func TestAtomAuthoringLint_ALReset_RejectsHardResets(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, line string
		want       bool
	}{
		{"replace local history", "git checkout main && git reset --hard origin/main", true},
		{"discard edits", "git reset --hard", true},
		{"fast forward", "git merge --ff-only --no-overwrite-ignore origin/main", false},
		{"unstage", "git reset -- file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found := lintChangePresses("atoms/x.md", tc.line+"\n", 1)
			got := slices.ContainsFunc(found, func(v AtomLintViolation) bool { return v.Category == "command-hard-reset" })
			if got != tc.want {
				t.Errorf("%s: hard reset violation = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// witness: internal/content/atoms_lint.go | push\b[^ → pusher\b[^
func TestAtomAuthoringLint_ALTags_RejectsAPushOfEveryTag(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, line string
		want       bool
	}{
		{"a new tag with every other", "`git tag v1.0.0 && git push --tags`", true},
		{"with the remote first", "git push origin --tags", true},
		{"one tag", "git tag -a v1.0.0 -m v1.0.0 abc && git push origin v1.0.0", false},
		{"a read of the tags", "git push origin main\ngit ls-remote --tags origin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found := lintChangePresses("atoms/x.md", tc.line+"\n", 1)
			got := slices.ContainsFunc(found, func(v AtomLintViolation) bool { return v.Category == "command-push-every-tag" })
			if got != tc.want {
				t.Errorf("%s: violation = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// witness: internal/content/atoms_lint.go | gh secret set|\bZEROPS_TOKEN → gh secret put|\bZEROPS_TOKEN
// witness: internal/content/atoms_lint.go | -[a-zA-Z]*E → -[a-zA-Z]*Q
// witness: internal/content/atoms_lint.go | (?:rg|grep) → (?:rgx|grepx)
// witness: internal/content/atoms_lint.go | sudo apt-get install\b → sudo apt-get add\b
func TestAtomAuthoringLint_ALCommands_ToldCommandsWork(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, line, want string
	}{
		{name: "zcp's key as a CI secret", line: `gh secret set CI_TOKEN -b "$ZCP_API_KEY" -R owner/repo`, want: "command-zcp-key-in-ci"},
		{name: "the CI token named as zcp's key", line: "`ZEROPS_TOKEN` is the same token as `ZCP_API_KEY`.", want: "command-zcp-key-in-ci"},
		{name: "a CI token of its own", line: `gh secret set ZEROPS_TOKEN -b "<the CI token the user provides>" -R owner/repo`},
		{name: "rg with grep's -E", line: `rg -nE 'process\.env' src/`, want: "command-rg-encoding"},
		{name: "a bar escaped in a search", line: `grep -rnE 'stripe\|openai' src/`, want: "command-escaped-bar"},
		{name: "a search that finds either", line: `zcp git api grep --untracked -nE 'stripe|openai'`},
		{name: "an apt install alone", line: "On Ubuntu run `sudo apt-get install -y zip`.", want: "command-apt-without-update"},
		{name: "an apt install after its update", line: "sudo apt-get update && sudo apt-get install -y zip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got string
			for _, v := range lintChangePresses("atoms/x.md", tc.line+"\n", 1) {
				got += v.Category
			}
			if got != tc.want {
				t.Errorf("%s: violations %q, want %q", tc.line, got, tc.want)
			}
		})
	}
}
