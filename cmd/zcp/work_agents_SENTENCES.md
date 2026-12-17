# The release's instructions on a Mate

- WA-RELEASE — zcp work's start, which the release loader runs with every zcp it commits, writes that zcp's text into zcp's own rules file (`.zcp/AGENTS.zcp.md`) and moves AGENTS.md off an old managed block, keeping what lies outside the markers (content/mate_rules_SENTENCES.md). Breaks: a Mate no session started on since an update keeps the old instructions, and the next session loads them before its serve refreshes them.
- WA-NAMELESS — without the project's name (Zerops not answering, after one retry of a transient read) the release-start refresh writes nothing; serve's start refresh stays the writer. Breaks: a block missing the Mate's identity line is written, and serve flips it back.
- WA-CHIEF-UNKNOWN — when HQ does not say whether this Mate is the Chief, the release-start refresh writes nothing. Breaks: a Chief's instructions are replaced by a project's.
- WA-COMMITTED — a candidate's zcp work, which the loader starts before it commits the candidate, writes nothing until the agents' zcp (`/usr/local/bin/zcp`) is the same file as itself; a candidate rolled back never writes. Breaks: an old serve started in that window rewrites the old text back, or a rolled-back zcp's text stays.
- WA-SAME — the agents' zcp counts as this zcp only when it is the same file (through any link). Breaks: the wait ends on another binary.
