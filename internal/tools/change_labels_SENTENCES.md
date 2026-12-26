# Change standing (`hq_change_status.go`)

- HC-STANDING — Status reports both sides of HQ's change standing with their details, a ready Draft as waiting until the person accepts it, and the latest accepted version, independently of mergeability or check verdicts outside that standing. Breaks: the agent reports a mergeable version as failed or misses its author's newer draft.
- HC-UNKNOWN — Status preserves a standing kind it does not know by its wire value. Breaks: the agent loses HQ's answer when a later release adds a standing.
