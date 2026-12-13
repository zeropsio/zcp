# Release loader files (`loader.go`, `request.go`)

- LDR-ABSENT — A container without the loader's state.json reads as not crossed, so the old updater keeps it. Breaks: zcp reads an uncrossed container as one whose loader committed nothing and stops driving its updater.
- LDR-UNREAD — A state.json that does not decode or names another schema is an error, never "not crossed" or "nothing committed". Breaks: a damaged projection sends zcp back to the old updater beside a running loader.
- LDR-WHOLE — A submitted request is one complete file named by its id in the inbox, with no partial file beside it. Breaks: the loader takes a half-written request or two files of one request.
- LDR-ACCEPT — A request is accepted once its file is gone from the inbox, and not before. Breaks: `zcp mate update --request` returns before the request is durable, or never returns.
- LDR-VERDICT — A waited request is 0 when every component committed, 1 when any failed, 3 while it is not answered, not done or left waiting. Breaks: a person's Update settles on the wrong outcome.
- LDR-PIN — A pin lasts 24 h unless told otherwise and is refused beyond 7 days. Breaks: a dev build stays on a Mate for good.
- LDR-HOLDLOCAL — A local hold is refused beyond 30 minutes. Breaks: a maintenance stop leaves a Mate's server down for good.
- LDR-CONTRACT — the committed Mate's contract is read from the package the loader extracted, and a package declaring none is an error, never contract 0 passing as some number. Breaks: a missing field reads as a contract.
- LDR-HELD — a done hold-local receipt whose outcome is "held" is success: exit 0 with "held: <why>". Breaks: a held Mate reads as still waiting (exit 3).
- LDR-C2 — zcp reads state.json as the loader writes it (C2): policy a string, zcpGeneration, requests with their outcome, pin null or {reason,until}. Breaks: a real state.json fails to decode, or a receipt wait never sees its receipt.
