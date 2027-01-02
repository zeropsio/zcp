---
id: develop-mate-pages
priority: 2
phases: [develop-active, develop-edit]
mate: [in]
environments: [container]
reference: true
title: "Pages: a service's name, the page it opens on and the pages people use"
---

### Pages

When your browser check shows a page a person would open (the app, an admin,
a tool), record it then: `zcp links set page <setup> <key> --path /… [--label …] [--purpose app|admin|tool|api] [--port N]`,
where `<setup>` is the zerops.yaml setup; a recipe's admin at `/app` (Medusa)
is a candidate to confirm, not a page. When you know where the service should
open, `zcp links set usual <setup> <key>` (or `--nowhere`). A name needs no
browser check: open-change asks for each app without one. A person's
choice gets `--stated "<their instruction, short, no names>"`; never change or
drop a stated line on your own judgement. The file is saved with your work,
and tool results say it as a `pages` line. The page this one result is about
(a new page only this Draft has, a deep link) goes in describe-change `try`,
not in the file: its `setup` is a `setup:` of zerops.yaml, as in the file,
never a dev server's name, and its caption one to three words naming the page
(Sign-up), never a sentence of what it shows; a page every Draft of the
service has goes in the file.
