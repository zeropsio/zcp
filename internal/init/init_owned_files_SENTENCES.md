# Files a person owns under `zcp init`

- OF-KEEPS — Over AGENTS.md and CLAUDE.md in any state, a first `zcp init`, a second one and a server start leave the same: zcp's part is current, and the person's lines, the file's mode and its links are as they were. An init that cannot write one of them says so and leaves that one as it was. Breaks: a run of zcp drops a person's lines, opens a private file to everyone, or puts a file in place of a link.
- OF-ONEFILE — Where AGENTS.md and CLAUDE.md are two names of one file, it holds zcp's rules once, or in a Mate their pointer, and never the include of itself. Breaks: the include lands over the rules, and no agent gets them.
- OF-SSH — `zcp init` twice over ~/.ssh/config leaves the person's hosts, the file's mode and its link, also below a begin marker that lost its end. Breaks: the second start of a container drops a person's hosts.
- OF-LOCAL — `zcp init` adds zcp's permission to .claude/settings.local.json beside the person's own, once, and leaves a file it cannot read as it is. Breaks: every "always allow" a person gave Claude Code is gone after the next `zcp init`.
- OF-KEY — Outside a container, a .mcp.json or .cursor/mcp.json that `zcp init` creates is 0600, because a person keeps the project's ZCP_API_KEY in zcp's entry there; one that exists keeps its mode. Breaks: everyone on the computer reads the key.
