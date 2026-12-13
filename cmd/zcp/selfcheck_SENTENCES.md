# zcp selfcheck --mate

- SCK-UNCROSSED — a container the release loader does not own fails the check, so a loader smoke never passes a zcp against files it did not read. Breaks: an absent state.json passes.
- SCK-SMOKEMATE — with MATE_LOADER_SMOKE_MATE set the check reads that Mate (floor, contract from versions/mate/<v>/package), the pair's candidate at a birth or a together step; unset, state.json's committed Mate (C12a). Breaks: every birth fails "commits no Mate", or a together step passes against the old Mate's contract.
- SCK-FLOOR — a committed Mate below this zcp's floor fails with the floor named. Breaks: the version check is skipped.
- SCK-CONTRACT — a committed Mate declaring a contract this zcp does not drive fails. Breaks: the contract is not compared.
- SCK-ENV — an unreadable live environment store fails: zcp then cannot know which HQ to ask. Breaks: the store error is ignored.
- SCK-PASS — a readable state, a Mate at the floor on the supported contract and a readable store exit 0 with nothing on stderr. Breaks: a passing check prints or exits non-zero.
