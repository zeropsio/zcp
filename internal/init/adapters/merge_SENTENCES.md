# Writing an agent's settings

- OF-SETTINGS — A save of an agent's settings keeps the file's mode and a link to it; a new file is 0644. Breaks: settings that hold a key become readable for everyone, or a person's link to a shared file becomes a file of its own.
- OF-MINE — A container's start sets zcp's entries in an agent's or the editor's settings and leaves every other key and list entry as it is: a person's servers, permissions, hooks, model, theme and per-project choices, and what Codex allowed for them in zcp's own table. Breaks: a server added with `claude mcp add` or an "always allow" is gone after the next restart.
- OF-CURRENT — A settings file that already holds zcp's entries is not written, whatever its layout. Breaks: each start races the agent's own save of the same file, and a person's TOML comments go.
- OF-MEANWHILE — A save that comes while zcp edits the file stays, and zcp's entry goes on top of it; while saves keep coming zcp gives up and the last one stands. Breaks: what an agent or a person saved in that moment is lost.
- OF-LAYOUT — A JSON settings file zcp writes is laid out for a person: two spaces a level, `&` and `<` as they were typed. Breaks: a person who opens it finds one long line, or their `a && b` rule as `a \u0026\u0026 b`.
- OF-BROKEN — A settings file zcp cannot read stays as it is, and every other file still gets zcp's entries, Codex its link to the rules. Breaks: a comment in one file costs the person that file, or leaves the agents without zcp's server.
