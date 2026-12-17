# Phase 5 — Review + verify

Goal: check the just-built slice before advancing. Review is yours (host subagents); the dev URL already serves it. Follow the handover for your environment below.

## Step 1 — review (read-only host subagents, parallel)

Dispatch read-only review passes on the slice's diff with your own subagent/Task tool — they inspect, they don't edit — covering three angles:

- **correctness** — the codebase-design seams held (repository, `owner_id` + server-side authorization, default-deny reads), no secret hardcoded, input validated, nothing written to runtime disk, the Preserve invariant still holds.
- **acceptance** — the slice's acceptance criteria are actually met (the demoable result exists, not just "tests pass"), and no PRD floor commitment was skipped.
- **looks-right** — render the dev URL and critique it against `SKILL.md`'s craft floor (kit used, not stock-default-gray; loading/empty/error states built; responsive + visible keyboard focus + reduced-motion; restrained motion; copy in the user's terms; a `brand` slice is distinctive, not interchangeable with the stock kit). Screenshot the primary flow + its empty/error states if you can; otherwise inspect the markup and say which you did.

Run them in parallel (independent perspectives). Ask for **max 3** actionable findings total, only if they block the next slice or violate a PRD floor. Fold real findings into a quick fix pass (another build-subagent turn) before moving on; drop noise.

Architecture red flags (catch, don't expand into a general audit) beyond the correctness pass above: cross-boundary imports not in the PRD, new "common domain" utilities, entity-shaped dumping grounds, async/webhook/job paths without retry/idempotency/status/log handling.

If the same test, verify failure, or review finding repeats twice, stop patching symptoms. Write the pattern in the receipt as event → pattern → boundary/seam → next change, then adjust the slice or PRD decision row before continuing.

## Step 2 — verify on the dev URL

The slice is already live on the dev runtime. Confirm it: `zerops_verify` probes the dev service for reachability + health, and the acceptance tests are green. Combined with a clean review, the slice is **verified** — a composite:

| Check | Owner | Mechanism |
|---|---|---|
| Acceptance met | you | the slice's tests went red→green |
| Code quality | you | the read-only review subagents |
| Reachable / healthy | ZCP | `zerops_verify` on the dev URL |
| Looks & feels right | you | rendering the dev URL against the design chapter + the floor (screenshot if you can) |

In a Mate the acceptance row is the repository's CI's on the pull request, run there and not in the turn; the composite is review + the Draft address + `zerops_verify`.

Surface the composite to the user. State it as the composite ("acceptance tests green + reviewed + the dev URL serves it + I checked it looks right"), never as a bare "verified" that implies test quality. In a Mate, describe the result in the person's words without naming a URL. `zerops_verify` proves reachability only — it is not a design or test guarantee.

**Delayed effects:** if the slice touched async work, cache, search indexing, webhook/email/notification, auth/session, or a migration, do not call it verified on the first HTTP response alone. Probe the delayed result explicitly after the expected delay: job result, notification record, searchable item, session behavior, migrated read path, or failure/status log. If there is no observable delayed path, add one before advancing.

## Step 3 — hand over the change or promote at a checkpoint

### In a Mate

Verify the slice at the Draft address in the selected dev copy. Commit and push it: a push moves nothing. After the last slice, open the change and hand it over once (`describe-change` with `handover=true`), following the Draft handover.

### Outside a Mate

A checkpoint deploy builds a preview with the build commands and startup health check production will use. Deploy before sharing a durable preview, before launch, or to prove the app builds from scratch.

Deploy with `zerops_deploy` in the develop work session. Then check the preview URL with `zerops_verify`. If the deploy fails, follow the tool's recovery guidance and redeploy through the same tool.

## Step 4 — narrate

In a Mate, follow the Draft handover and "Words for the person". Outside a Mate, use the preview address chosen above:

> "I built **[what it does, in their words]** — you can now **[concrete thing]**. Try **[one acceptance action]** and tell me only whether **[specific outcome]** matches your real workflow."

Outside a Mate, add: "Next I'll add **[the next slice, in their words]** unless that is off."

A reaction ("others should log in", "make it public") maps to a seam you built cheap to change (`phases/slices.md` codebase-design) → flip it, reload, re-narrate; update the PRD's inferred-assumptions if a veto changed a one-way call. In a Mate, advance to the next slice, and end the turn after the last slice's handover. Elsewhere, advance to the next slice (phase 4); read `zerops_workflow action="status"` to confirm where things stand.
