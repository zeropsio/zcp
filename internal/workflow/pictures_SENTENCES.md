# A Mate's pictures (`pictures.go`)

- PIC-FILE — A kept picture is the PNG as taken, at `<state dir>/pictures/<id>.png`, the file the Mate server reads to show `![what it shows](shot-N)` in the agent's answer. Breaks: the conversation shows "Image unavailable" for a picture zcp keeps.
- PIC-UNREADLEDGER — A change's file that cannot be parsed is skipped and the prune goes on for the rest; a ledger that cannot be read at all stops the prune, since which pictures a kept description names is unknown then. Breaks: a picture a described change shows is deleted while the ledger is unreadable.
