---
id: develop-hq-start-from-main
priority: 1
phases: [develop-active]
gitPushStates: [hq]
closeDeployModes: [auto, unset]
modes: [standard, simple, dev]
multiService: aggregate
title: "Code in this Mate's HQ — start from main, hand over a branch"
---
The repo is the source of truth here, and this working copy is not it. A container's `/var/www` survives every session: it can still be sitting on a topic branch that was merged and deleted weeks ago, or on a `main` that is behind by everything anyone else has landed since. Writing code on top of that produces a diff against the wrong base, and the mistake only surfaces at the push — as a conflict, or worse, as a silent revert of someone else's work.

Take `main` in before the first edit and start the work on a branch of your own cut from it; `main` itself is never pushed. Run every git command for it in its dev service with `zcp git <push-source-host> …`, never on the mounted checkout `/var/www/<push-source-host>`: git there and git in the dev service on one `.git` break it, and zcp answers the dev service's git for HQ and GitHub. After a command that changes files, re-read a file before editing it — the mount can show the old one for up to 20 s: <!-- axis-n-keep: a pair wired to HQ is a Mate's, always in a container -->

```
zcp git <push-source-host> fetch origin && zcp git <push-source-host> checkout main && zcp git <push-source-host> merge --ff-only origin/main && zcp git <push-source-host> checkout -b <your-branch>
```

One change per branch: carrying on an open change means its own branch (status lists each repository's open changes by number and branch). New work starts on a new branch cut as above and opens its change, unless your instructions' "What one change holds" adds it to an open change of yours. Where an HQ keeps one open change per repository, develop's start names the open one and says how to take its branch.

On the dev service, work that rule adds to your open change also spares a branch switch: its `/var/www` is what its dev server runs and what deploys read, so checking out another branch there changes what runs, and files that branch lacks disappear. To update another open change's branch — merge `main` in or make a fix that needs no run — use a worktree the dev service holds below `/tmp/wt-`:

```
zcp git <push-source-host> fetch origin
zcp git <push-source-host> worktree add --detach /tmp/wt-<branch> origin/<branch>
zcp git <push-source-host> -C /tmp/wt-<branch> merge origin/main
zcp git <push-source-host> -C /tmp/wt-<branch> push origin HEAD:<branch>
zcp git <push-source-host> worktree remove /tmp/wt-<branch>
```

Nothing runs or deploys from that worktree; remove it once pushed. Never base one draft on another.

A `main` that will not fast-forward carries local commits that never landed: put them on a branch of their own (`zcp git <push-source-host> branch <name>`), then `zcp git <push-source-host> reset --keep origin/main`, and say so rather than carrying them silently into new work. While `origin/main` holds only HQ's initial commit, a `main` sharing no history with it is the repository's first history instead: leave it as it is, cut your branch from it, push the branch and open its change — merged, HQ makes it `main`; never merge or rebase it onto that commit.

Hand the work over by plain git, never by a deploy: commit, push your branch, then open its change.

```
zcp git <push-source-host> add -A && zcp git <push-source-host> commit -m '<msg>'
zcp git <push-source-host> push origin <your-branch>
zerops_workflow action="open-change" service="<push-source-host>" title="<what it does>"
```

HQ refuses a push to `main`, a tag, or a branch another open change holds: push a branch of your own, never ask for a token.
