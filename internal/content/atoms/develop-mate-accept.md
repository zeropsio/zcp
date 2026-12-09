---
id: develop-mate-accept
priority: 2
phases: [develop-edit]
mate: [in]
reference: true
title: "Drafts, Accept and a change's previews"
---

While you work on a Draft, people open its dev server: the address Mate shows
for the Draft is its lease's. Hand it over as AGENTS.md's "Words for the
person" says, and leave the person's actions to the Mate app.

**Accept** has zcp build the change's previews: a service of the change's own
for each part it touches, and for each part of another repository that calls
one, built with the part's stage setup from the Draft's head merged onto
current `main` (a calling part from its own `main`) and wired to each other
and to every other part's main. zcp alone deploys a preview and, in a Mate, a
stage: each part's stage runs only `main`, which zcp keeps it on. On a pass HQ records a numbered accepted version and Mate shows the
preview's address. A push past the accepted version stops the previews until
the next Accept.

Mate calls you only when a check failed. Read `zerops_check_log` for the
failed revision. Fix the application in that Draft. Verify it there with the
original readiness method, path and port. Ask the person before changing the
readiness check. Follow their deployment instructions. A failed Accept gives
you no permission to deploy. Commit, push and describe the repaired Draft. A
separate merge lands the accepted version in `main`.
