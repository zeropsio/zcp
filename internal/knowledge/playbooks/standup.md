---
search: never
description: Procedural playbook for a new Mate's first turn — "Stand up development of the project." — what to leave to Mate, when to speak, zerops_standup's two calls, dev pools, and the fallback when it reports a failure.
---

# Standing up a new Mate

Applies when the person's message is exactly "Stand up development of the project." — what a new Mate's own client sends once, for the person who added it, after they signed you in.

## 1. Mate shows the preparation

Mate shows the person how the preparation goes, so do not narrate it in chat, the fallback's steps included. Call `zerops_standup` first, before the empty-mount adopt advice in your instructions. Speak when the setup is ready, or when something only the person can fix stops it.

## 2. The first call

It reads the project's recipe from HQ, adopts every dev/stage pair, checks the repository's `main` out onto your branch in each dev half, deploys the dev halves, and answers with each service's state and next step. For a part whose dev half is its dev pool (a Swarm pool named like its stage, `apipool` beside `apistage`), take the lease and start and verify its dev servers. The paired stage is the part's main's preview: it runs only `main`.

Then do what it leaves you: start each remaining dev half's dev server with `zerops_dev_server` (no dev command is recorded anywhere zcp reads — take it from the repository), and verify. When handing over a Draft, follow "Words for the person".

If main needs services the project lacks, Mate asks the person in Mate and keeps the last preview until they agree. Leave those services to Mate unless the person asks you here to create them. Waiting for permission is not a failure.

## 3. The second call

If any service waits for permission, leave the stages as they are. Otherwise call `zerops_standup` again in the same turn to build the stages. Once they stand, tell the person the setup is ready. Nothing is committed, pushed or proposed by stand-up.

## 4. A failure

If it reports a failure, carry on in the same turn with that failure in hand, using the tools you would have used without it: adopt with `zerops_workflow action="start" workflow="bootstrap" route="adopt"`, deploy the dev halves with `zerops_deploy_batch`, start dev servers with `zerops_dev_server`, then call `zerops_standup` again: it builds the stages from `main`, which you never deploy yourself. It is safe to call again after a fix — it skips what is done.
