# zcp mate force: the Mate's own drain forced, then the loader woken (`mate_force.go`)

- FORCE-WAITING-BUSY — with the loader's handover waiting on a busy Mate, `zcp mate force` forces the Mate's drain and then wakes the loader. Breaks: an operator's force leaves the handover waiting on the turn.
- FORCE-NO-HANDOVER — without a handover waiting on a busy Mate it drains nothing and refuses. Breaks: a Mate is left drained with nothing to take it over.
- FORCE-WAKE-FAILS — when the wake fails after the forced drain, the drain is cancelled and the Mate reopens. Breaks: a Mate stays closed to its person after a failed force.
- FORCE-STILL-BUSY — a Mate that stays busy even forced is not woken over; the command says why. Breaks: the loader stops a server mid-turn.
