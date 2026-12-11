# Tools Antigravity loads at once (`always_load.go`)

- AL-1 — Every tool zcp's server lists in tools/list carries `_meta["antigravity/alwaysLoad"]: true`. Breaks: Antigravity reads each tool's schema file before its first use, a step the person sees on every new tool.
