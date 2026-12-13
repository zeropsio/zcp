# The Zerops push watcher

The key after a sentence is its place in docs/spec-mate.md §2.8e.

- WB-RESET — A push connection that ended is reconnected after a backoff that doubles from its least up to its cap over connections that delivered nothing past their connect and starts again at its least after one that delivered a push or a pong; each ended connection is journaled with its cause and the wait before the next. Breaks: after one bad hour every drop of a healthy connection leaves the Mate's waits on the cap's delay, a server dropping each socket right after its connect makes every Mate reconnect each second, or a connection that keeps failing says nothing of why. (The runs value)
