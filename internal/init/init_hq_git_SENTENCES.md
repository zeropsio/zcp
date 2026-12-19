# The Mate's own git answers its HQ (`init_hq_git.go`)

- INIT-HQ-GIT — A Mate's configuration gives its own git config the helper that asks zcp for HQ's credential, once however often it runs, so git in the Mate's shell reaches an HQ repository outside the dev copy too. Breaks: a clone of an HQ repository into any other directory — a go-live's into /tmp — asks for a password and fails.
