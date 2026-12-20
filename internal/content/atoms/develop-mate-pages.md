---
id: develop-mate-pages
priority: 2
phases: [develop-active, develop-edit]
mate: [in]
environments: [container]
title: "Pages a person opens"
---

### Pages

When your browser check shows a page a person would open (the app, an admin,
a tool), record it then: `zcp links set page <setup> <key> --path /… [--label …] [--purpose app|admin|tool|api] [--port N]`,
where `<setup>` is the zerops.yaml setup. When you know where the service
should open, `zcp links set usual <setup> <key>` (or `--nowhere`). Give the
app's own service a short name in the person's language with
`zcp links set name <setup> <name>`; a known tool or product keeps its own
name (Mailpit, Adminer, Grafana), never translated. Record only what your
browser check showed: a recipe's admin at `/app` (Medusa) or a mail UI on port
8025 (Mailpit) is a candidate to confirm, not a page. A person's choice gets
`--stated "<their instruction, short, no names>"`; never change or drop a
stated line on your own judgement. The file is saved with your work: the
Draft shows the pages after your next save, and tool results say them as a
`pages` line. The page this one result is about (a new page only this Draft has,
a deep link) goes in describe-change `try`, not in the file: its `setup` is a
`setup:` of zerops.yaml, as in the file, never a dev server's name, and its
caption one to three words naming the page (Sign-up), never a sentence of what
it shows; a page every Draft of the service has goes in the file. Asked for a link, run `zcp where` and answer as it says; never
write a host or build a URL.
