---
id: develop-mate-accept
priority: 2
phases: [develop-edit]
mate: [in]
reference: true
title: "Drafts and accepted versions on the Preview"
---

The Preview can run work built from a Draft and current `main`, or an accepted
version. Mate presents the available actions on the Draft. In your handover,
report what is ready and what already runs on the Preview. Leave the person's
actions to the Mate app.

**Accept** checks reachability when every part of the Preview still runs the
work build at the Draft's head and current `main`. Otherwise it builds the Draft
with current `main`. On a pass HQ records a numbered accepted version.

If Accept fails, read `zerops_check_log`, fix and verify the same Draft, then
commit, push and describe it again. A separate merge lands the accepted version
in `main`. A backstop builds `main` after an outside merge.
