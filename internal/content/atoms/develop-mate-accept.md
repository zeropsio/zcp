---
id: develop-mate-accept
priority: 2
phases: [develop-edit]
mate: [in]
reference: true
title: "Drafts and accepted versions on the Preview"
---

The Preview can run work built from a Draft and current `main`, or an accepted
version. Mate presents the available actions on the Draft. Hand it over as
AGENTS.md's "Words for the person" says, with what already runs on the Preview.
Leave the person's actions to the Mate app.

**Accept** checks reachability when every part of the Preview still runs the
work build at the Draft's head and current `main`. Otherwise it builds the Draft
with current `main`. On a pass HQ records a numbered accepted version.

If Accept fails, read `zerops_check_log` for the failed revision. Fix the
application in that Draft. Verify it there with the original readiness
method, path and port. Ask the person before changing the readiness check.
Follow their deployment instructions. A failed Accept gives you no permission
to deploy. Commit, push and describe the repaired Draft. A separate merge
lands the accepted version in `main`. A backstop builds `main` after an outside
merge.
