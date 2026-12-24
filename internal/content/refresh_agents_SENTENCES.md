# Rewriting the managed instructions

- RA-ATOMIC — a rewrite of the managed block goes through a temporary file in the same directory and a rename: a write that fails part-way leaves AGENTS.md and CLAUDE.md byte for byte as they were, and no temporary file stays. Breaks: a full disk during an unattended release-start rewrite erases what a person wrote outside the markers.
- RA-MODE — a rewrite keeps the file's mode. Breaks: a rewrite narrows or widens who reads the instructions.
- RA-LINK — a rewrite reaches the file a link leads to, also one that does not exist yet, and the link stands; one to /dev/null takes the text and stands too; where the links lead to no folder, to a folder or in a circle, nothing is written and the caller gets an error. Breaks: a person's link to a shared file becomes a file of its own, or a CLAUDE.md turned off by a link to /dev/null stops zcp init.
- RA-RETRY — a rewrite that a save crossed is made again on the saved text, three times at most; then the file is as saved and the caller gets an error. Breaks: a person's save is lost.
- RA-ONEFILE — a server start over AGENTS.md and CLAUDE.md that are two names of one file leaves zcp's rules in it. Breaks: every start puts the include over the rules, and no agent gets them.
- RA-BLOCK — zcp's block starts at the begin line nearest above its end line; a begin line higher up lost its end, and the lines after it are the person's. Breaks: a rewrite takes a person's lines for zcp's block and drops them.
