# zcp selfcheck --mate

- SCK-UNCROSSED — a container the release loader does not own fails the check, so a loader smoke never passes a zcp against files it did not read. Breaks: an absent state.json passes.
- SCK-ENV — an unreadable live environment store fails: zcp then cannot know which HQ to ask. Breaks: the store error is ignored.
- SCK-PASS — a readable state and a readable store exit 0 with nothing on stderr; no floor or contract is checked (the planner owns pairs). Breaks: a passing check prints or exits non-zero.
