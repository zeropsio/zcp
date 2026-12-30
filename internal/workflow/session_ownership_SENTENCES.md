# Session ownership

- SO-1 — A Mate leaves an interrupted bootstrap for explicit resume; a standalone engine recovers its sole interrupted bootstrap. Breaks: another conversation inherits unfinished work or standalone recovery is lost.
- SO-2 — Starting another bootstrap in a Mate keeps an interrupted bootstrap with a recorded plan available for explicit resume, even when it is old. Breaks: one conversation erases another's unfinished work.
- SO-3 — An unfinished Mate bootstrap holds its hostnames while its session exists, including between processes. Breaks: another bootstrap overwrites its unfinished service.
- SO-4 — A Mate prunes only old dead plan-less bootstraps without incomplete metas, while standalone retention stays unchanged. Breaks: abandoned empty sessions pile up or unfinished work is erased.
- SO-5 — An incomplete meta keeps its old interrupted bootstrap when another bootstrap starts. Breaks: one conversation erases another's unfinished services.
- SO-6 — A resume cannot claim an old empty bootstrap already pruned by another start. Breaks: stale state recreates an unregistered session.
- SO-7 — An unfinished bootstrap's recorded plan holds its dev and stage hostnames before any meta exists, by the rule and with the refusal of an incomplete meta. Breaks: a second bootstrap plans and imports the services the first is creating.
- SO-8 — A session registry that cannot be read holds every hostname a plan names, the refusal naming each with the read's error; a readable registry holds only what its sessions hold. Breaks: a corrupt registry reads as no sessions and a second bootstrap plans over another's hostnames.
- SO-9 — After its process ends, an unfinished bootstrap reads as interrupted until a process resumes it or resets it; a running, finished or work session never does. Breaks: a tool needing a workflow cannot name the bootstrap a restart cut, or names one nobody can continue.
- SO-10 — A skip that finishes a bootstrap ends its session as completing its last step does: it leaves the registry, and a later complete returns the retained terminal progress. Breaks: the finished bootstrap reads as interrupted work after the next restart and is offered for resume forever.
- SO-11 — A deploy that ends after its task was closed and another opened counts for neither: the open work session takes no attempt begun before it, and a landed one still marks the service as deployed. Breaks: the new task closes on code that is not its own, or reads a service with code as never deployed.
- SO-TARGETS — Session progress and automatic completion require the builds selected by delivery, even without a pair stamp. Breaks: a push waits for dev or a direct deploy closes before Stage passes.
