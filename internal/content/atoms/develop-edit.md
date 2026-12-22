---
id: develop-edit
priority: 0
phases: [develop-edit]
title: "Edit a Mate's code"
---

### Edit the code

Work in your dev copy, the Draft's running copy: edit its checkout, run its commands with `zcp run <copy> <command>` and its git with `zcp git <copy> <command>`, and look at each page you change at its Draft address. Commit and push as you go: a push moves nothing.

Once the requested work is done, commit, push, open its change and hand the Draft over in one go: `zerops_workflow action="describe-change" handover=true service="<copy>" parts="<parts>" expectedHead=<the commit you pushed> try=[{setup, path, caption} of each page to open] description="…"`. The description is whole each time, with what the Draft already did. Without `handover` it is a working note and moves nothing.

When a check or build of record fails, read `zerops_check_log`, fix it in the same Draft, then commit, push and hand over again with `handoverScope=repair`: a failed build runs again only on the next handover.
