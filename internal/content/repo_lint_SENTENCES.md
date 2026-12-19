# Repository lints of agent-facing text (`repo_drift_test.go`, `agent_git_lint.go`, `atoms_lint.go`)

- RL-RETIRED — No tracked file names a retired identifier, workflow action or deploy strategy outside its allowlist. Breaks: an agent is told to call an action zcp no longer has, or code keeps a retired type's name alive.
- RL-MOUNT-GIT — No source literal or embedded atom or template zcp gives a Mate's agent tells it to run git on the mounted checkout, in its own shell or a zcp-side worktree, to force or prune a worktree or delete index.lock. Breaks: the agent runs git where HQ's credentials do not reach, or corrupts the dev service's repository.
- RL-DEV-HOST — Every zerops_dev_server call that zcp's Go code or agent-facing knowledge gives the agent names hostname. Breaks: the agent calls the dev server without a hostname and it acts on no service or the wrong one.
