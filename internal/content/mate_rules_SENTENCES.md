# zcp's rules in a Mate

- MR-RULES — in a Mate zcp's instructions are its own file, `.zcp/AGENTS.zcp.md`, written whole (atomically) with the running zcp's text and one include per workspace repository relative to it. Breaks: zcp's rules drift from the running zcp, or a repository's instructions stop loading.
- MR-READONLY — the rules file is read-only (0444), so a write through a link to it is refused, and a refresh still replaces its text. Breaks: an agent edits the rules every other agent of the Mate reads, or the text stays an older release's.
- MR-MIGRATE — a Mate's AGENTS.md and CLAUDE.md still holding zcp's managed block get one line in its place (AGENTS.md the pointer that imports the rules file, CLAUDE.md the include of AGENTS.md), once, every line outside it kept. Breaks: an existing Mate keeps the old block, or loses the person's lines.
- MR-ONCE — a Mate's AGENTS.md or CLAUDE.md without the block is the person's and is never written; a missing one is created with its one line. Breaks: zcp rewrites a document people edit.
- MR-LINK — where a Mate's AGENTS.md is a link to a CLAUDE.md that is not there, however the link names it, the new CLAUDE.md gets the pointer to zcp's rules. Breaks: it gets the include of itself, and no agent reads zcp's rules.
- MR-SELF — where a Mate's AGENTS.md is a link to CLAUDE.md, a line there that includes AGENTS.md becomes the pointer to zcp's rules unless the file has it, and every other line stays. Breaks: the file includes itself, as an older zcp left it, and no agent of that Mate reads zcp's rules.
- MR-SAVED — the one migrating rewrite reads the file again before it replaces it and leaves it as saved when it changed meanwhile; the next start tries again. Breaks: a person's save in that moment is lost.
- MR-KEEP — if a refresh cannot read the pair records, the repository imports survive switching Mate off and on. Breaks: one unreadable record drops every repository's instructions.
- MR-REUSE — When a managed block and a Mate import occur together, a refresh keeps one copy of the active instructions and every personal note. Breaks: turning Mate back on adds another copy of an import.
