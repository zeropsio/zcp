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

When the person wonders what Accept does, tell them in one plain sentence:
Accept builds a preview to try, and nothing reaches `main`, Stage or Production
before Merge. For a repository kept on GitHub, add that once the preview
passes, HQ puts the branch on GitHub and opens its pull request; while the
GitHub connection has stopped, the branch, its pull request and Merge wait
until someone restores it. One Draft can hold everything they want, a whole
site too.

**Accept** has zcp build the change's previews: a service of the change's own
for each part of every repository the change spans, and for each part of a
repository it leaves alone that calls one, built with the part's stage setup
from the Draft's head in that part's repository merged onto that
repository's current `main` (a calling part from its own `main`) and wired to
each other and to every other part's main. One Accept checks the parts of all
the change's repositories together; one Merge then lands its repositories in
order, a repository whose parts others call first. zcp alone deploys a preview and each part's main's preview (its stage
service), which runs only `main`. On a pass HQ records a numbered accepted version and Mate shows the
preview's address.

Nothing builds before Accept: a handover queues no build, and Accept's build
is the change's one check. At the handover, state the parts this Draft's
commits change: `parts="<part>,…"`, each by its main's preview hostname
(`apistage`); Accept builds those, with every part that calls them. Leave it
out and Accept builds every part of the change's repositories.
Accept skips parts whose pool or stage needs permission. If all parts wait,
the person can allow the services under **Needs you**.

Once the Accept's build passes and its previews answer, the Draft's dev
copies end: until then the person keeps the Draft's address to open. A copy
holding work of its own (uncommitted, unpushed, stashed, or an ignored data
file too large for zcp to keep) stays, also after the merge, until it holds none: the turn's first
lines name the files. Delete a generated one, or name its path under
`build.cache` in zerops.yaml. Work after a passed Accept takes a new dev copy: acquire the Draft's
branch again.
After a passing build, its push is newer work: it voids the Accept, stops the
previews, and the card opens your new copy until the next Accept builds it.

A failed Accept calls you: its dev copies stay, so fix what the failure
names in the Draft's dev copy (acquire the branch again when you hold none),
verify on the dev server, commit, push and hand over. The failure
keeps the Accept: your handover builds the repair with no new Accept, for the
same person, and describe-change's answer says so. A third failed build in a
row gives the change back to the person, and a person who sends it back ends
the kept Accept: then the handover waits for a new Accept. A handover of the
same revision builds nothing: a cause outside the repository is repaired
there, then handed over as an empty commit. An Accept that Zerops did not
answer ends `unavailable` and calls nobody: nothing of yours failed.

A clash with `main` of a handed-over Draft or an accepted change is yours: HQ
tells this Mate as soon as it finds it, with nobody pressing anything. In a
dev copy of its branch, or a new one where its copies ended, merge
`origin/main` in (never rebase), resolve it, verify, commit, push and hand
over: a Draft again, an accepted change with `handoverScope=repair`, which
builds again under the kept Accept. Until HQ tells you, change nothing for
the clash.
Where the two sides want different results for one thing (other words for
one heading, two behaviours of one button), not only edits on the same lines,
which one stands is the person's: ask them, naming both, before you resolve it.

**Tests.** A repository's full tests run in its own CI on the change's pull
request, not in the Draft and not in Accept's build: HQ reads the pull
request's checks, holds Merge while one fails and calls you with it. Leave
them to CI: looping them to green in the Draft only spends the person's turn.

When `main` moves, an accepted change keeps the preview Accept built: it still
counts and can merge. Where people set accepted changes to follow `main`, HQ
rebuilds each on the new one and Merge waits until that passes; a rebuild a
person stopped, or one that could not start, leaves the change behind main
(`main-moved`) for a person to update. A failed rebuild calls you the way a
failed Accept does, and your repair builds again the same way.

A Draft opens from its card in Mate, which wakes a sleeping dev pool and shows
the Draft at its own address. A change's previews sleep after an hour nobody
opened them and wake the same way. An asleep preview answers 502: that is
sleep, not a failure, and zcp alone starts and deploys it.

Mate calls you only when a check failed. Read `zerops_check_log` for the
failed revision, with `repo` naming the repository whose checks to read. Fix the application in a dev copy of that Draft's branch (acquire it
again when its copies ended). Verify it there with the
original readiness method, path and port. Ask the person before changing the
readiness check. Follow their deployment instructions. A failed Accept gives
you no permission to deploy. Commit, push and hand over the repaired Draft. A
separate merge lands the accepted version in `main`.
