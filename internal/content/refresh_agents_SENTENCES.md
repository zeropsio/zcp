# Rewriting the managed instructions

- RA-ATOMIC — a rewrite of the managed block goes through a temporary file in the same directory and a rename: a write that fails part-way leaves AGENTS.md and CLAUDE.md byte for byte as they were, and no temporary file stays. Breaks: a full disk during an unattended release-start rewrite erases what a person wrote outside the markers.
- RA-MODE — a rewrite keeps the file's mode. Breaks: a rewrite narrows or widens who reads the instructions.
