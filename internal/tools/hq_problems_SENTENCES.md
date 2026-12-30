# HQ's findings a Mate is told (`hq_change_status.go`)

- HF-MINEFIRST — The findings that wait for the Mate are told before the others, each group in HQ's order. Breaks: the Mate's own step is lost behind what it cannot do.
- HF-OWNCHANGE — Outside deployments, an author finding waits for this Mate on its own open change or on main. Breaks: the Mate repairs another Mate's branch or a settled change.
- HF-DEPLOY — A deployment asks this Mate to act as author only when HQ lists the matching open or merged change. Breaks: the author misses a failed deployment after merge or another Mate takes the turn.
- HF-DEPLOYMISSING — If the change is unreadable or the deployment lacks a change number, the Mate never claims the author's turn. Breaks: every Mate tries to repair the same deployment.
- HF-UNREAD — A change of the Mate's that cannot be read takes nothing from the ones that can: their findings are told, and as this Mate's turn. Breaks: one malformed change hides what is wrong with another, or hands it to somebody else.
