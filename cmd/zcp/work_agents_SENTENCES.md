# The release's instructions on a Mate

- WA-RELEASE — zcp work's start, which the release loader runs with every zcp it commits, rewrites the managed block of AGENTS.md (and the CLAUDE.md wrapper) with that zcp's text, keeping what a person or agent wrote outside the ZCP markers. Breaks: a Mate no session started on since an update keeps the old instructions, and the next session loads them before its serve refreshes them.
- WA-NAMELESS — without the project's name (Zerops not answering) the release-start refresh writes nothing; serve's start refresh stays the writer. Breaks: a block missing the Mate's identity line is written, and serve flips it back.
