# The visitor's line in zcp's shell file

Owner: `internal/content/templates/visitor`, written by `generateAliases` (`init.go`). What the line says is `cmd/zcp/visitor_SENTENCES.md`.

- VV-WHO — In a Mate, only an interactive shell without a command that Zerops's daemon (`zerops-zembed`: SSH and Zerops's terminal) starts on a terminal runs `zcp visitor`, once for it and every shell inside it. A command, a script on stdin, a tmux pane, a shell of the Mate and a server with Mate off get no byte. Breaks: scp, git and our own tools read a sentence as their data, or a colleague comes in and reads nothing.
