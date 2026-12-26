---
id: setup-git-push-local
priority: 2
phases: [strategy-setup]
gitPushStates: [unconfigured, broken]
environments: [local]
title: "Configure git-push capability from the local machine"
references-fields: [ops.GitPushResult.Status, ops.DeployResult.Warnings, ops.DeployResult.FailureClassification]
coverageExempt: "local-mode git-push setup — strategy-setup/container-unconfigured is the canonical scenario; local variant covered by Phase 5 quarterly live-eval"
---
On a local workstation, ZCP delegates auth to your existing git setup — SSH keys, macOS Keychain, or the system credential helper your local git already uses. ZCP never reads or writes credentials. Token entry is NOT collected — local git already holds the user's credentials.

## Collect inputs (use `AskUserQuestion` when the harness exposes it)

The `git-push-setup` walkthrough response carries `inputsRequired` + `recommendedIntegration`; render them as a structured picker, not free-text questions. The inputs on local mode are: (1) **remote URL** (HTTPS or SSH form — whichever your local git can authenticate against), (2) **build integration** choice (`actions` recommended for GitHub remotes — zero manual Zerops dashboard step; `webhook` for GitLab and policy-constrained repos; `none` for external CI/CD).

## 1. Confirm git knows who to push as

Sanity-check your local git can reach the remote (`git ls-remote {repoUrl}` outside ZCP) — but note reachability is NOT push capability (ls-remote passes for read-only creds that can't push); the setup tool's probe verifies WRITE auth. If git prompts for a password or fails on auth here, fix that first (SSH key in agent, credential helper installed, or PAT in keychain) before calling the setup tool.

## 2. Verify + configure git-push capability in one call

```
zerops_workflow action="git-push-setup" service="{hostname}" \
  remoteUrl="{repoUrl}"
```

Probe-first: the handler runs a write-auth probe (`git push --dry-run` to a throwaway ref — non-mutating; falls back to read reachability only on a repo with no commit yet) from the workspace using your local credentials. **No project state is touched until the probe passes.** On success: `origin` is synced in the workspace's git config, `meta.GitPushState=configured` + `meta.RemoteURL` are stamped. On failure (`GIT_TOKEN_INVALID`): project state is left untouched — fix your local git auth and re-call.

## 3. Commit + first push

```
git -C {workingDir} add -A && git -C {workingDir} commit -m "initial commit"

zerops_deploy targetService="{hostname}" strategy="git-push" \
  branch="main"
```

The response's `status` confirms the push. On `failureClassification.category=network` check VPN / proxy / network reachability. On `category=credential`, fix git auth locally; ZCP can't help — it never sees the credential. The `remoteUrl` arg is optional after step 2 (stamped meta carries it).

Step 2's response also carries `remote.state` for the tracked ref (`empty|in-sync|ahead|behind|diverged|unrelated`); `ahead`, `diverged`, or `unrelated` means the FIRST push would be rejected non-fast-forward, and `remoteStateWarning` names three options (rebase / merge / replace-remote) and their exact commands up front — zcp never runs any of them on its own, so surface the choice to the user before pushing.
