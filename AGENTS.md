# ZCP — Zerops Control Plane

Go MCP server and CLI for Zerops PaaS.

## Start here

Read the shared engineering rules before the first edit. They bind every change. The rules for tests, seams, patterns, documents and pipelines lie beside them at the same URL; the engineering rules name each and say when to read it.

```sh
curl --fail-early -fsSL 'https://raw.githubusercontent.com/zeropsio/mate/main/docs/engineering-rules.md'
```

Read `CLAUDE.local.md` when present. In a linked worktree, also check the main checkout (`git worktree list`).

1. From the worktree root, run `make setup` to check the tools it needs (Go and Python 3 for the gate, jq for the Claude Code hooks in `.claude/hooks/`) and configure the Git hooks. Run `make sync` and `go build -o bin/zcp ./cmd/zcp`.
2. Read the [owning docs](#where-knowledge-lives) and update them and the relevant test sentences with the change.
3. When a check needs a container, use your own [Mate test environment](README.md#test-a-container-build). See [Tests](#tests).
4. Commit the change. With permission to land on `main`, run `scripts/land`. Otherwise run `scripts/gate` before pushing a branch and open a pull request for a maintainer.
5. Maintainers run `make release` from `main`. See the [release procedure](README.md#release).
6. Before changing CI (`.github/workflows/`), the Zerops build (`zerops.yml`), `scripts/gate`, `scripts/land` or the release, read `zeropsio/mate:docs/pipeline-rules.md`. Here CI starts on `main`, pull requests, tags and manual dispatch, and its proofs name only those. The tools a contributor provides are listed in step 1; a release needs permission to push tags; secrets come from GitHub's own token or the repository's Actions secrets.

## Comments and texts

Follow this list for every comment, error, log line, command output, changelog entry and PR text you write or change, and read each one against it again before you finish. Do not copy the style of the lines around it, because much of the older text breaks these rules. Correct the text you touch and leave the rest.

- Write no comment by default. Add one when the code cannot show why (a constraint, a workaround, a surprising invariant) or when what it does is hard to read from the code.
- Keep a comment on a field, a constant or a line to two sentences. A comment on a function or a type may be longer when the reason needs it.
- Keep a sentence to about 20 words and say each fact once. Leave out what the name, the signature or the code already says.
- Use the name the code has: `StateDeleting`, not "a container on its way out".
- Use a verb that the subject can literally do. A container is removed, stopped or released; it does not land, settle or stand. An address returns a response; it does not name a release.
- Do not stack clauses, and keep the word "that": "a busy container that a rollout wants to replace", not "a container a rollout wants replaced but found busy".
- Put a condition first: "If the platform refuses the removal, …", not "A removal the platform refuses …".
- Describe the code as it is now, in the present tense and active voice. The reason for a change and what was there before belong in the commit message.
- An error says what failed, on which value, and what the person can do if there is something: `no release tag in the response from <url> (status 503)`.

## Where knowledge lives

- Behaviour → the unit's sentence in `*_SENTENCES.md` and its case. Mechanism → code.
- Platform facts → the [Zerops documentation](https://docs.zerops.io) or live. Recipe gotchas → `internal/knowledge/recipes/<slug>.md`. Universal mechanics → `internal/content/atoms/`.
- Before adding or editing a doc, read `zeropsio/mate:docs/doc-rules.md`. Use the homes below and keep scratch work in gitignored `plans/`.

Read the relevant home before editing.

- `docs/spec-workflows.md` — workflow contracts.
- `docs/spec-work-session.md` — PID work sessions.
- `docs/spec-knowledge-distribution.md` — atom authoring.
- `docs/spec-knowledge-architecture.md` — knowledge retrieval.
- `docs/spec-content-surfaces.md` — recipe quality and fact classification.
- `docs/spec-authoring-boundary.md` — maintainer tool access.
- `docs/spec-guided-mode.md` — guided mode integration.
- `docs/spec-architecture.md` — package dependency layers.
- `docs/spec-local-dev.md` — application development outside containers.
- `docs/spec-capture-inspector.md` — capture inspector trust boundary.
- `docs/spec-welcome-mode.md` — welcome flow and auth bridge.
- `docs/spec-scenarios.md` — walkthroughs and eval matrix.
- `docs/spec-testing-architecture.md` — test and eval placement.
- `docs/spec-eval-farm.md` — running evals remotely.
- `docs/schema-integration.md` — schema validation authority.
- `docs/spec-oss-port-flow.md` — foreign OSS porting.
- `docs/spec-dataconsole.md` — Data Console access.
- `docs/spec-dataconsole-testing.md` — Data Console verification.
- `docs/spec-onboarding.md` — Zerops onboarding.
- `docs/spec-skill-packs.md` — community skill packs.
- `docs/spec-env-handling.md` — local `.env` rendering.
- `docs/spec-zerops-env-lifecycle.md` — platform environment variables.
- `docs/telemetry-runbook.md` — operating telemetry.
- `docs/mate-contract.md` — the zcp↔Mate contract.
- `docs/spec-mate.md` — zcp's side of the Mate seam.
- `docs/spec-telemetry.md` — telemetry ingest trust.
- `schema.URLs` — ZCP_API_HOST-derived live schemas (`schema.CanonicalAPIHost` for dev); `internal/platform/errors.go` — error catalog.

## Architecture

L1 `platform/` → L2 `topology/` → L3 peers `workflow/` + `ops/` → L4 `cmd/`, `server/`, `tools/`. Type strings at entry boundaries; shared types start in topology, never workflow. Dependencies → `docs/spec-architecture.md`, `.golangci.yaml::depguard`, `internal/topology/architecture_test.go`.

## Tests

`scripts/gate` replays new witnesses, rejects new untagged cases outside units, runs T1 (`go run ./scripts/t1`) and lints the packages the change owns; a red one ends with why. Lint of every package, vet, every platform's build and govulncheck (`make vulncheck`: a reachable advisory or a new one fails it) run in CI on `main`; fix a red one forward. An ID in `*_SENTENCES.md` names one untagged `Test*` whose second `_` segment is the ID without hyphens, case-insensitive (`SV-READY` ↔ `TestStandupVerdict_SVReady_…`). The `Tests` workflow runs every other suite after each push to `main`, blocking no landing; a release of a commit waits for that commit's green `Tests` run; fix a red run forward. Run other tests locally only at a maintainer's request (`make test*`, `scripts/check-changed.sh --tests`).

Write table-driven `Test{Op}_{Scenario}_{Result}` cases and honor `testing.Short()` in long tests. Use `t.Parallel()` only with safe global state. `scripts/check-witness.go` checks witness lines and drop trailers for each commit (`.githooks/commit-msg`, with the unit IDs and whether each new witness's mutation compiles) and pushed ranges. While building, prove the one decision you changed with `go run scripts/check-witness.go replay <test file>:<line of its witness comment>`; without a line it proves every witness of the file. It reads the disk, committed or not, runs lab cases on their recordings and leaves no mutant in the build cache; use it instead of breaking the code by hand or with an `-overlay` of your own. New tool → also `annotations_test.go`.

Use `e2e/recordings/` for Zerops response shapes. Write recordings with `go test ./e2e -tags e2e -run TestRecord` and decode them via `internal/platform`'s RC-DECODE. The zcp↔Mate seam's live install case is `TestMateInstall_Release_Serves`.

What HQ answers a Mate's key is `internal/hq/hqtest/recordings/`: the answers HQ's own T1 writes that zcp reads (`zeropsio/mate-hq:docs/architecture/testing.md`, "Answers for zcp") and the codes and reasons HQ refuses with (`refusals.json`), copied at the HQ commit `.mate-hq-ref` pins. Move the pin with `go run ./scripts/sync-hq-recordings <mate-hq checkout> [<commit>]`, never by editing a copy (the pin lists each copy's sha256, which RA-DECODE checks). Cases read them through `hqtest.Change`, `hqtest.Standing`, `hqtest.Recipe` and `hqtest.Refusals`; `internal/hq`'s RA-DECODE decodes every answer strictly into zcp's types, and its RA-REASONS holds every code and reason zcp names to HQ's list.

What git answers the fake HQ lab (`internal/tools/hq_lab_test.go`) is `internal/tools/testdata/labgit/`, one recording per case (`lab_git_test.go`): replayed, a case starts no git and its fake HQ still judges every recorded git request. A case whose git steps changed fails naming the command; re-record it with `ZCP_LAB_GIT=record go test ./internal/tools -run '^<case>$'`. A lab case without its recording fails, in T1 and in a plain `go test`. `ZCP_LAB_GIT=live` is the seam check against real git, zcp's own git as the process production runs, outside CI.

The commit hook only checks gofmt of the staged files. `make check-changed` lints the packages that own the staged diff, by hand. Use `scripts/check-changed.sh --base <ref>` for a review range and `--plan` for its selection. `make lint-fast` and `make lint-local` lint all packages.

## Knowledge sync

- Recipes → `zcp sync pull recipes [<slug>]` → edit → `zcp sync push recipes <slug> [--dry-run]` → merge the PR → `zcp sync cache-clear [<slug>]` → pull. Use `zcp sync recipe {create-repo,push-app,publish,export}` for recipe repositories. Sync uses `.sync.yaml` and cache clearing reads `STRAPI_API_TOKEN` from `.env`.
- Docs pages → `zcp sync pull docs` from docs.zerops.io ([docs sync](README.md#docs-sync)). Edit them in `zeropsio/docs`.

## How to work

- Resolve agent-facing service hostnames to IDs internally; shell/SQL composition uses POSIX single-quoting via `shellQuote()`, never `fmt.Sprintf`.
- Errors: `fmt.Errorf("op: %w", err)`, never bare `return err`. Split by cohesion; never amend a commit; verify each refactor phase.
- Renames: search calls/types/strings/tests separately, no AST assumptions.
- No global mutable state (except `sync.Once` init); no `go.mod` replace directives; no `panic()` — return errors; use concrete known types. Never add parallel tests to global-state packages without thread safety; copy under mutex, release before I/O.
- Atoms: single-owner platform mechanics, no spec IDs/handler verbs/invisible fields/plan paths/env-only title qualifiers. Extend `internal/content/atoms_lint{,_axes}.go`, never per-topic atom tests (`TestAtomAuthoringLint`, `docs/spec-knowledge-distribution.md` §11).
- Recipe-specific findings → `internal/knowledge/recipes/<slug>.md`; `zcp sync push recipes <slug>`, never atoms/audits (`docs/spec-content-surfaces.md`).

## Traps

Read the home before new call sites:

- Authoring registers inside its gate; core/authoring dependencies use the allowlist (`docs/spec-authoring-boundary.md`, `TestAuthoringBoundary_*`).
- Guided state is local, never runtime.Info; exclude authoring (`docs/spec-guided-mode.md`, `TestBuildAgentsMD_AuthoringExcludesGuided`).
- GitPushState owns deploy delivery, not close mode (`docs/spec-workflows.md` §4.3/S5, `TestResolve_ConfiguredDrivesGitPushDelivery`).
- Self/cross deploy differ; DM-2 requires deployFiles=[.], no client stat-check (`docs/spec-workflows.md` §8 DM-1…DM-5).
- Runtime meta is pair-keyed via ManagedRuntimeIndex/FindServiceMeta, never hostname alone (`docs/spec-workflows.md` §8 E8).
- Non-idempotent APIs check REST state first (`ops.Subdomain`, `docs/spec-workflows.md` §8 O3); validation/classification/authority → `docs/schema-integration.md`.
- Production launch is pipeline-first; each launch stages its own secret, ZCP_LAUNCH_TOKEN_<ID8>, not ZEROPS_* (`docs/spec-workflows.md` §10/§10.2b/P-LP-14).
- Export uses live git remote, schema validation and type-variant HA, never mode: (`docs/spec-workflows.md` §9 E1-E6).
- Recover via action=status/envelope, errors stay leaf payloads (`docs/spec-workflows.md` P4).
- Searches lag writes; absence is not truth. Freshen by-ID/direct reads; HasDeployedCode requires active appVersion source from direct reads (`docs/spec-workflows.md` §3.5).
- Never gate corrective zerops_deploy; import override and DM-2 are hard gates (`TestDeployLocal_*Proceeds`, `TestImport_OverrideOnFailedRequiresAck`).
- Only ops.ProjectActivity/ops.IsProcessLive owns busy truth: live cancelable process, never appVersion phase/build presence; adopt freshens GetProcess (`TestProjectActivity`, `TestAdoptGate_*`).
- Never fabricate user credentials; surface missing/invalid contracts; only platform mints delegated launch tokens, never expose in response/state/audit (`TestConvertError_CredentialContract`).
- ensurePublicAccess owns access; DTO fields are not import intent; strip in prod (`docs/spec-workflows.md` §8 O3/E9, `TestEnsurePublicAccess_*`, `TestServiceEligible_*`, `TestBuildLaunchBundle_StripsSubdomainAccess`).
- Ingest clientIP uses authoritative X-Real-IP, never client XFF (`docs/spec-telemetry.md` §6, `TestClientIP_SpoofedXFF_Ignored`).
- Use workflow.IsOpen/DeriveCloseState, never raw ClosedAt emptiness (`TestNoRawClosedAtReads`).
- Repo identity/emission uses topology.CanonicalRepoURL; meta.RemoteURL and live origin reads are verbatim but credential-free (topology.RepoURLWithoutCredential), so echo them unredacted (`docs/spec-mate.md` §1.0, `TestCanonicalRepoURL*`).
- Wrap SSH errors via tools.withSSHStderr to preserve Output (`TestGitPushSetupContainer_ProbeFailure_SurfacesGitStderr`).
- Agent markdown uses zerops_knowledge uri=, never bare zerops:// or resources capability (`TestNoBareZeropsURIInAgentContent`, `TestServer_DoesNotAdvertiseResourcesCapability`).
- AGENTS.md templates fit the budget of `TestAgentsBudget_AB1_EveryRenderFitsTheBudget` (`internal/content/agents_budget_SENTENCES.md`); run it before adding template text.
- Markers use line-anchored content.IndexMarkerLine; damaged/absent blocks prepend without losing content (`TestNoRawMarkerMatching`, `TestInit_MidLine*`, `TestInit_Damaged*MD_NoDataLoss`).
- Init steps default fatal; non-deliverables register step.degraded, never repair environment-owned broken paths (`TestRun_SkillRoots_UnusableRoot_DegradesNotFatal`, `TestRun_RequiredStepFailure_Aborts`).
- Tool 2nd return stays nil; structuredContent strips guidance; use text envelopes (`docs/spec-mate.md` §1, `TestNoStructuredContentOnToolResults`).
- zcp runs in a Mate container (pooled or not), a classic dev service, standalone, under Claude Code or Codex, with strong and weak models: a change lists every environment it reaches and conditions each effect on what zcp detects (runtime.Info); every Mate effect is gated on runtime.Info.MateEnabled, OFF convergence included (`docs/spec-mate.md` §2.0, `TestRunNginx_MateDisabled_RendersNoMateSurface`, `TestRun_MateDisabled_NoUnitFile_NoOp`).
- Unknown mate serve flags are fatal; use LaunchEnvLines for settings older bundles lack (`docs/mate-contract.md` C-2, `TestServeArgv_FlagsAreContract1`, `TestStart_Mate_Argv`).
- A `zcp git` relay frame is answered only from zcp-side records and the call's own argv, never the dev checkout's config or ServiceMeta.RemoteURL; HQ mints for any repository the application mounts (`docs/spec-mate.md` §6.8, `TestBrokeredGit_Relay_RemoteAddedInCheckoutConfig_Declined`).
- A new zcp-devsup ctl verb or flag is a capability: send it only when `ctl version` lists it; a running supervisor can be older than its container's file, and its ctl fails on what it does not know (`TestDevServer_SupervisorWithoutEnvCapability_NotSentEnv`).
- JSON stdout only, debug stderr; cmd/ CLI exempt (`TestArchitecture_ARStdout_NoStdoutWriteOutsideTheJSONPath`).
- tools/eval/cmd call ops.*, never client ListServicesDirect/GetServiceEnv/GetProjectEnv (`TestArchitecture_ARClientCalls_ToolsEvalAndCmdReachZeropsThroughOps`).
- vscode-bootstrap template edits require BootstrapExtVersion bump (`TestBootstrapExtVersion_ParityWithManifest`).
- A held env key is updated in its row with its flag, never deleted and created again: a refused create would lose the value (`TestEnvWrite_EWRefused_TheValueTheKeyHadStays`). Every platform env write scrubs a refusal that echoes the secret, which the SDK does not (`TestCreateServiceEnvVar_SendsSensitiveInBody`, `TestEnvWrites_E23_ARefusalNeverShowsTheHiddenValue`).
- Data Console writes authorize caller X-Write-Token via safety.Policy.AuthorizeWrite, never read bearer/X-Confirm (`docs/spec-dataconsole.md` §5, `TestWriteToken_DualClient_CallerBound`).

## Maintenance

Keep knowledge routes and traps a contributor can hit before checks. Give each one line and cite its spec or test. Keep about 30 traps at most. A `docs/` line names no test, measurement, review reply or former behaviour. Remove stale and duplicate lines when editing.

Error codes → `internal/platform/errors.go`. Global state: `// non-parallel: <reason>` in the package seed test.
