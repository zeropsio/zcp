---
id: develop-git-push-start-from-remote
priority: 1
phases: [develop-active]
gitPushStates: [configured]
closeDeployModes: [auto, unset]
modes: [standard, simple, local-stage, local-only]
multiService: aggregate
title: "Start from the remote — the working copy outlives the session"
references-atoms: [develop-git-push-delivery]
---
The repo is the source of truth here, and this working copy is not it. A container's `/var/www` survives every session: it can still be sitting on a topic branch that was merged and deleted weeks ago, or on a `main` that is behind by everything anyone else has landed since. Writing code on top of that produces a diff against the wrong base, and the mistake only surfaces at the push — as a conflict, or worse, as a silent revert of someone else's work.

Before the first edit, read the default branch with `git remote show origin` and check `git status --short --branch --ignored` on the push source. If HEAD is detached or you see staged, modified or untracked work, stop and report it. Leave ignored files in place.

In a Mate, run each command in the dev service with `zcp git <push-source-host> <git args>`, including `zcp git <push-source-host> remote show origin` and `zcp git <push-source-host> status --short --branch --ignored`.

Replace `<default-branch>` with the branch that origin reports. Stop at the first failure. If the local default branch is ahead or has diverged, or a file blocks the update, report the conflict. Never force the update.

```
ssh <push-source-host> "cd /var/www && git fetch origin && git checkout --no-overwrite-ignore '<default-branch>' -- && git merge-base --is-ancestor HEAD 'origin/<default-branch>' && git merge --ff-only --no-overwrite-ignore 'origin/<default-branch>'"
```

Where the remote later refuses the branch you push, the ref is protected: push a branch of your own and open a pull request, never ask for a fresh token. The transport classifier names that case directly when it happens.
