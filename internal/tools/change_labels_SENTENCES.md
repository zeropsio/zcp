# Change standing (`hq_change_status.go`)

- HC-STANDING — Status reports both sides of HQ's change standing with their details, the latest accepted version and HQ's one next move with who makes it, independently of mergeability or check verdicts outside that standing. Breaks: the agent reports a mergeable version as failed, misses its author's newer draft, or names another person or step than the change's card.
- HC-UNKNOWN — Status preserves a standing kind it does not know by its wire value. Breaks: the agent loses HQ's answer when a later release adds a standing.
- HC-NEXT — One table words HQ's next move on a change for every answer of zcp's: the author as its author, any other person as the one the change's card names, a group by what it is, the Mate as this Mate, a wait by what it waits for, and a move it does not know by its wire value. Breaks: the Mate tells its person to accept what another person merges, or waits for a person where HQ waits for itself.
- HC-DIVERGED — A change whose branch on GitHub holds commits Mate lacks names no wait in its labels, since the Mate's step takes them in. Breaks: one answer says nobody acts and that the Mate does.
