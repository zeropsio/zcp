---
id: develop-stage-out-of-scope
priority: 1
phases: [develop-active, develop-closed-auto]
stageScope: [out-of-scope]
mate: [outside]
multiService: aggregate
title: "Stage left out of this session — the work ends at dev"
references-atoms: [develop-auto-close-semantics]
---

### The stage stays as it is this session

This develop session leaves the stage half of these pairs out of scope:

{services-list:- `{hostname}` — its stage `{stage-hostname}` stays as it is}

The work runs on the dev half alone: deploy it, start its dev server and
verify it. The session closes once the dev half is deployed and verified.

Leave the stage untouched: no deploy, cross-deploy or promotion onto it, and
no commit or push for it — putting work on the stage happens only when the
person asks for it.
<!-- axis-k-keep: signal-#1 — nothing reaches the stage or the repository unasked -->

When the dev half is verified, end by telling the person what runs there. Putting
the work on the stage and trying it at their preview is the next step they can ask for. If
they already asked for it, start a new develop session once this one closes —
with the dev half deployed, its stage is part of the work again.
