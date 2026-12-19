# Origin tip reads (`origin_tip.go`)

- OT-STALL — Every git call of an origin read carries git's stall bound: a transfer below one byte a second for the read's stall seconds ends. Breaks: an origin that answers and then stops feeding holds the read until its whole call deadline, or for ever.
