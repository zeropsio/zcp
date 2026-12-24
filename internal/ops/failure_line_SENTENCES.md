# The line that says why (`failure_line.go`)

One line per sentence; its `Test*` is in `failure_line_test.go`.

- FL-CAUSE — Every place that quotes a failed build quotes the first line of the failed command that names the cause, whatever package manager wrote it (npm, pnpm, yarn, bun, composer, pip, go, cargo or a plain command); when none names it, the command with the last lines it wrote. Breaks: a person whose build failed reads where npm keeps its log file instead of what was missing.
- FL-REST — A memory alert wins over every line, the builder's own error stands when no command failed, and a pointer to a log file is never quoted. Breaks: a success or a file path stands as the reason.
- FL-RUNTIME — A container's log is quoted by its last line that names a failure, and by none when it holds only a request's words. Breaks: an error the app got over stands for the one it ended on.
- FL-TAIL — A build log cut to its last lines keeps the line that names the cause. Breaks: the agent reads npm's manual and guesses why the build failed.
