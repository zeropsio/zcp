# HQ's findings a Mate is told (`hq_change_status.go`)

- HF-MINEFIRST — The findings that wait for the Mate are told before the others, each group in HQ's order. Breaks: the Mate's own step is lost behind what it cannot do.
- HF-OWNCHANGE — A finding for a change's author waits for this Mate only on its own open change; on another's or a settled change it is told as that change's author's. Breaks: the Mate repairs another Mate's branch, or a dead one.
