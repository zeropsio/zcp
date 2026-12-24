package topology

// SharedRows names what an app keeps in its database, because each of its
// containers has a memory of its own. The start's guide and the lease's words
// on containers both say it (docs/spec-mate.md §2.8e The containers note).
const SharedRows = "sign-ins, counters, limits per minute, who is online or in a room"
