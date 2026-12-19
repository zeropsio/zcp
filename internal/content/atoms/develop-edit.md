---
id: develop-edit
priority: 0
phases: [develop-edit]
title: "Edit a Mate's code"
---

### Edit the code

Work in the selected dev copy, the Draft's running copy, and look at each edit at its Draft address. Commit and push as you go: a push moves nothing. Once the requested work is done, commit, push, open its change and hand the Draft over in one go (`describe-change` with `handover=true`); a describe-change without `handover` is a working note and moves nothing. When a check or build of record fails, read `zerops_check_log`, fix it in the same Draft, then commit, push and hand over again with `handoverScope=repair`: a failed build runs again only on the next handover.
