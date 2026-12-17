---
id: develop-mate-accept
priority: 2
phases: [develop-edit]
mate: [in]
reference: true
title: "Drafts, Accept and a change's previews"
---

While you work on a Draft, people open its dev server: the address Mate shows
for the Draft is its lease's. Hand it over as your instructions' "Words for the
person" say, and leave the person's actions to the Mate app.

**Accept** has zcp build the change's previews: a service of the change's own
for each part of every repository the change spans, and for each part of a
repository it leaves alone that calls one, built with the part's stage setup
from the Draft's head in that part's repository merged onto that
repository's current `main` (a calling part from its own `main`) and wired to
each other and to every other part's main. One Accept checks the parts of all
the change's repositories together; one Merge then lands its repositories in
order, a repository whose parts others call first. zcp alone deploys a preview and, in a Mate, a
stage: each part's stage runs only `main`, which zcp keeps it on. On a pass HQ records a numbered accepted version and Mate shows the
preview's address. A push past the accepted version stops the previews until
the next Accept.

When this Draft's own commits change how a part builds or boots (its setup
in `zerops.yaml`, its `.deployignore`, or its dev server's port or sibling
wiring), the handover carries `builds="changed"`: HQ answers at once, Mate
shows the Draft checking, and zcp builds that part into the change's own
preview the way Accept will and checks its readiness and HTTP root. Do not
wait for it. Accept waits until the build passes. A failed build calls you the
way a failed Accept does: fix what it names, verify on the dev server, commit,
push and hand over again. When the Draft needs no change,
`zerops_workflow action="retry-build"` runs the failed build again without a
new commit; never hand over twice for it. Accept of that same revision reuses
the checked build. A code-only revision is built when it is accepted.

**Tests.** A repository's full tests run in its own CI on the change's pull
request, not in the Draft and not in Accept's build: HQ reads the pull
request's checks, holds Merge while one fails and calls you with it. Leave
them to CI: looping them to green in the Draft only spends the person's turn.

When `main` moves, HQ rebuilds an accepted change on the new `main` only when
its application keeps Previews on the latest main or a merge of it waits;
otherwise the change reads behind main (`main-moved`) until a person updates it,
and Merge waits until that rebuild passes. A failed rebuild calls you the way a
failed Accept does.

A change's previews sleep after an hour nobody opened them and start again when
someone opens them in Mate, which shows them waking; `zcp preview` wakes them
too. An asleep preview answers 502: that is sleep, not a failure, and zcp
alone starts and deploys it.

Mate calls you only when a check failed. Read `zerops_check_log` for the
failed revision, with `repo` naming the repository whose checks to read. Fix the application in that Draft. Verify it there with the
original readiness method, path and port. Ask the person before changing the
readiness check. Follow their deployment instructions. A failed Accept gives
you no permission to deploy. Commit, push and hand over the repaired Draft. A
separate merge lands the accepted version in `main`.
