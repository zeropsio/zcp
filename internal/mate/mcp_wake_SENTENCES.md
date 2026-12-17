# The Mate release that wakes an MCP card's conversation (`manifest.go`)

- MCP-WAKE-VERSION — A Mate wakes the conversation that proposed an MCP server only from `McpWakeMateVersion` on, a dev build cut from it included; an older or unreadable version does not. Breaks: an older Mate's agent is told to wait for a wake that never comes.
