---
id: bootstrap-classic-plan-containers
priority: 3
phases: [bootstrap-active]
routes: [classic]
steps: [discover]
mate: [in]
title: "Classic bootstrap — plan for two containers"
---

**Plan for two containers.** Every part runs in two or more containers, from its
first Preview on, and a deploy replaces them all: what must last or be shared
lives in the database or Object Storage, never in the app's memory or on its
disk. Take the simplest way that does it, with no part or service more than this:

- files people upload: `{"hostname": "storage", "type": "object-storage", "resolution": "CREATE"}`
  in `dependencies`;
- sign-ins, counters, who is online, what may happen only once: rows in the
  database;
- what appears at once on everybody's screen: PostgreSQL's LISTEN/NOTIFY, on
  port `5432`, never `6432` (another database: `valkey:single@9.0`).

A part two of which cannot run at once, or that the person wants in one, gets
one: the line above its setup in zerops.yaml says why.
