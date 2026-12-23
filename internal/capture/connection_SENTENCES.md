# The scoped capture connection (`connection.go`)

- CP-CONNECT — An eval started under a capture wrapper waits for the wrapper's answer as long as the wrapper lives, and stops at once when it has ended. Breaks: on a busy machine a slow answer fails the whole run before its first step.
