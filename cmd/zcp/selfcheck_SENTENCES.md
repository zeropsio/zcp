# zcp selfcheck --mate

- SCK-UNCROSSED — a container the release loader does not own fails the check, so a loader smoke never passes a zcp against files it did not read. Breaks: an absent state.json passes.
- SCK-ENV — an unreadable live environment store fails: zcp then cannot know which HQ to ask. Breaks: the store error is ignored.
- SCK-PASS — a readable state and a readable store exit 0 with nothing on stderr; no floor or contract is checked (the planner owns pairs). Breaks: a passing check prints or exits non-zero.
- SCK-UNREADABLE — a live environment store that cannot be read exits 75 (the environment's failure), not 1. Breaks: the loader rolls back a good release over a passing read error.
- SCK-UNDECODABLE — a live environment store that does not decode exits 75 too. Breaks: the same rollback for a store another writer left half written.
