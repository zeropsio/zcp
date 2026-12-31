# Relayed git (`git_brokered_relay.go`, `git_relayed_script.go`)

- GR-NO-AUTO — Read-only relayed git commands do not start automatic garbage collection or maintenance; object-writing commands and relayed scripts retain foreground maintenance.
- GR-IDLE — A relayed git's transfer that moves no byte for hq.GitStallSeconds ends, and the call says in one line that git stalled and for how long; a transfer that moves runs as long as it moves. Breaks: a dev service's git waiting on a dead connection holds the agent's `zcp git` call with no bound but the agent's own.
- GB-FASTFORWARD — Before a fast-forward merge or pull overwrites a local secret, the broker stops and names the path. Identical contents and unrelated changes can advance, and a pull's options for its merge reach the merge. Breaks: a branch that starts tracking .env replaces a person's ignored file.
- GB-CREWREAD — `zcp git <host> -C /var/www/.crew/<builder>` runs reading subcommands only, with no config, no --output and no lock on the builder's copy. Breaks: the Mate cannot see what its builder has made, or changes the copy under the builder's hands.
