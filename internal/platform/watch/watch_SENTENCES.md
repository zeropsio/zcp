# The Zerops push watcher

The key after a sentence is its place in docs/spec-mate.md §2.8e.

- WB-RESET — A push connection that ended is reconnected after a backoff that doubles from its least up to its cap over connections that delivered nothing and starts again at its least after one that delivered a frame; each ended connection is journaled with its cause and the wait before the next. Breaks: after one bad hour every drop of a healthy connection leaves the Mate's waits on the cap's delay, or a connection that keeps failing says nothing of why. (The runs value)
