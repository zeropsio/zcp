# HQ's answers to observe (`observation.go`)

- OB-NEWFIELD — An observe answer with a field zcp does not know, at the top or in `coverage`, reaches the agent whole. Breaks: HQ adds one field and every Mate not updated yet loses `zerops_observe`.
- OB-WIRE — Observation carries the same wire number. Breaks: HQ counts an observation as an older caller.
