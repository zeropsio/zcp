# zcp capabilities

- CAP-ONE — zcp capabilities --json prints the contract and the same capabilities mate status reports, so the signed manifest and the running zcp never disagree. Breaks: the verb keeps a list of its own.
- CAP-SERVING-ASK — zcp lists serving-ask, which tells the Mate server it reads ZCP_SERVING_FILE's ask line (docs/mate-contract.md C-17). Breaks: the server writes the ask line to a zcp that reads it as part of the id, and HQ refuses every answer to an ask.
- CAP-ORIGIN-ANSWERED — zcp lists origin-answered, which tells the Mate server it has zcp origin answered (docs/mate-contract.md, The origin tell). Breaks: the server tells an answer to a zcp without the verb, or never tells one to a zcp that has it.
- CAP-VALUE-ASKS — zcp lists value-asks, which tells the Mate server it has zcp ask held and zcp ask declined (docs/mate-contract.md, The value asks). Breaks: the server asks a zcp without the verb, or never tells a decline to one that has it.
