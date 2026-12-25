---
id: idle/empty-mate
atomIds: [bootstrap-start-mate]
description: "Fresh Mate, no part of the app yet: the one call that starts it."
---
=== bootstrap-start-mate ===
### New parts start by one call

It opens the repository in HQ, creates each part's dev pool and stage with the
services they need, builds them and ends the bootstrap, in a minute or two. A
new app's start answers before that, with a checkout to write the app in:

```
zerops_workflow action="start" workflow="bootstrap" route="classic"
  intent="<the task in the person's words, with every address they gave>"
  repository="app" code="new"
  plan=[{"runtime": {"devHostname": "apppool", "type": "ubuntu/nodejs@24"},
         "dependencies": [{"hostname": "db", "type": "postgresql:single@18"}]}]
```

Plan it from the task and send it: never ask the person to confirm the plan, its
types or its names. The same call sent again goes on where it stopped.

- **Parts**: what runs on its own (a web, an API, a worker) is one part,
  `<part>pool`; its stage `<part>stage` comes with it. Take the fewest that do the
  task, all in one `repository`; another repository is a start of its own. A
  service the project has: `"resolution": "EXISTS"`.
- **`code`**: `"new"` when you write it; the repository's https address when the
  person named one the code comes from; the path of the git bundle, or of the zip
  with its `.git`, when they attached one: its history becomes the app's. Files
  without a history are `"new"`. Never put a person's code at a public link or
  in a public repository to bring it in.
- **Type**: `ubuntu/<runtime>@<version>`. Plain pages take `ubuntu/static@1.0`;
  pages a build makes take `ubuntu/nodejs@24` with `"stageType": "ubuntu/static@1.0"`;
  PHP takes `ubuntu/php-nginx@<version>`. A version Zerops lacks is refused with
  those it has.
- **Who calls it**: with several parts, or one beside a part that runs, each
  `runtime` says `publicAccess`, as its code shows: `"subdomain"` for a part a
  browser or anything outside calls (a page, an API the page's own script calls,
  a webhook), `"none"` for one only the other parts' servers call, and a worker.
  Where neither the code nor the person says it: `"none"`, and tell them.

Every part runs in two or more containers from its first Preview on, and a
deploy replaces them all: what must last or be shared lives in a service of
`dependencies`, never in the app's memory or on its disk. Take no part or
service more than this:

- files people upload: `{"hostname": "storage", "type": "object-storage"}`;
- sign-ins, counters, limits per minute, who is online or in a room,
  what may happen only once: rows in the database. An app that needs none takes
  `valkey:single@9.0` for them, even for a limit per minute alone;
- what appears at once on everybody's screen: PostgreSQL's LISTEN/NOTIFY, on
  port `5432`, never `6432` (another database: `valkey:single@9.0`);
- code the app does not write itself (snippets, submissions, an agent's tool
  calls): a Zerops Box, `{"hostname": "box", "type": "ubuntu/zbox@1"}`,
  in region prg1 only, never the app's own container. How the app calls it:
  `zerops_knowledge uri="zerops://themes/pools-and-box"`.

A part two of which cannot run at once, or that the person wants in one, gets
one: the line above its setup in zerops.yaml says why.

A service without a part (a database alone): `zerops_workflow action="start"
workflow="develop" intent="..."`, then `zerops_import`.
