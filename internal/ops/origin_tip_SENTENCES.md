# Origin tip reads (`origin_tip.go`)

- OT-STALL — Every git call of an origin read carries git's stall bound: a transfer below one byte a second for the read's stall seconds ends. Breaks: an origin that answers and then stops feeding holds the read until its whole call deadline, or for ever.
- OT-TAGREFUSED — A tag push counts as refused only on git's own words that the remote turned this tag down, or that git or ssh never sent it; what the remote prints and a cut answer leave it open. Breaks: a release whose pipeline runs is told as one that never fired.
