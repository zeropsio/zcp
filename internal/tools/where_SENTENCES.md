# Where answers (`where.go`, `where_notices.go`)

- WG-PART — A paired copy and its stage use the part named by status even when its dev server has another name; a separate dev server remains visible.
- WG-MAINRUN — On a Mate, where reads each stage's main run from the runs value zcp last stored, never sweeping it; outside a Mate, or with no readable status file, it reads none. Breaks: a stage's line hides that main's new version is still building, or a where call sweeps Zerops to say it.
- WG-TASK — Where names the task bound to each of the conversation's leases. Breaks: a conversation with two Drafts loses the task for one or acts on the wrong task.

- WG-BOUND — A read still unanswered when the bound passes leaves its fact not read and the answer still comes with every fact that was read.
- WG-BASEREAD — A classic checkout's unpushed count against main can arrive while its remote branch ref is pending. A lease does not need that count.
- WG-WIRE — The early envelope snapshot exposes stages before lease reconciliation without changing the envelope tools return.
- WG-STANDING — Where lists only open changes without a working copy, while their standing leaves existing tool JSON unchanged.
- WG-ONEREAD — One where answer reads the Mate's state in HQ once, for its lease starts and its changes alike. Breaks: every turn's where asks HQ for the Mate's changes twice.
- WG-FRESH — A copy's edit step uses HQ's answer to this call; without that answer the change or its absence remains unknown.
- WG-HEAD — A detached checkout and an unborn branch say which branch or commit is absent instead of saying the checkout did not answer.
- WG-GROUP — An unread lease does not hide work in another copy, but no copy is handed over until its branch group is read.
- WG-FAILURESTEP — HQ's failed draft reaches the copy's edit step, so the agent repairs that draft.
- WG-FAILEDREPO — A failed Draft directs a repair only to copies of a repository its Preview build failed in; a repository whose parts passed is handed over. Breaks: the agent repairs, or reports as failed, a repository that passed.
- WG-NOCOPY — An unheld change uses its own repository's classic copy and fresh handover plan, or its clean main checkout with nothing unpushed, or a lease for a pool-only repository.
- WG-NOCOPYREAD — When a classic checkout's branch was not read, a change in that repository says its copy is unknown instead of claiming none exists or telling the agent to switch branches.
- WG-OPENBRANCH — Opening a change on a classic pair uses the addressed dev checkout's branch, and never opens from main.
- WG-NEEDCOPY — Describing a branch without a copy names acquiring its pool lease, or, for a branch never pushed, the classic dev half's checkout, occupied or unread state.
- WG-PUSHEDHEAD — Describing a branch the classic dev half does not hold describes the branch's pushed head, and the checkout's other branch and its unsaved work decide nothing of its handover. Breaks: on one dev service shared by a Mate's Drafts, an older Draft cannot be described, or its words are bound to another branch's commit.
- WG-DESCRIBEDHEAD — Describe hands over a ready Draft only when the branch-group plan still names the same change and commit. Breaks: the Mate reports another commit as ready and ends the turn.
- WG-KEPTHEAD — A new describe call binds its supplied words to its addressed commit, even when the same words were kept at another or an empty head; without a new call the words stay at their original head.
- WG-MOVEDSTEP — When HQ refuses a description because its head moved, the kept words stay at their commit and the reply names the branch's next step.
- WG-ACKHEAD — An acknowledgement for one commit cannot discard identical words kept for another commit.
- WG-DESCRIBECOPY — Describing cannot choose arbitrarily between several addressed checkouts.
- WG-OPENREPLY — Opening with a description preserves the open's settled-change and lost-answer notes and whether it was created, alongside the description's answer or refusal.
- WG-OPENSTEP — The open's reply asks for a description only when this call did not already supply it.
- WG-ONCE — A dev-server notice follows the turn's answer once: its key is marked said in the state dir. Breaks: the same crash is said every turn.
- WG-UNWRITTEN — A seen file that cannot be written says nothing rather than a notice every turn.
