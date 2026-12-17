---
id: develop-edit
priority: 0
phases: [develop-edit]
title: "Edit a Mate's code"
---

### Edit the code

Work in the selected dev copy, the Draft's running copy, and look at each edit at its Draft address. Commit and push once there is something to see and open its change; a describe-change without `handover` is a working note. Follow the copy's next step if work remains, and hand the Draft over (`handover=true`) when the requested work is done. When a check or build of record fails, read `zerops_check_log`, fix it in the same Draft, then commit, push and hand over again; to run a failed build again with no new commit use `action="retry-build"`.
