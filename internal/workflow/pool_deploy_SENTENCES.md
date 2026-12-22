# Pool stage deploy source

- PD-CHOICE — A stage deploy chooses its pool's sole held lease only when verified; with several reported held, it names none and lists the choices with their verification state, and with none or a sole unverified one it asks for a lease. Breaks: a deploy takes another branch's work or asks for a new lease when the work already has one.
- PD-MATE — A Mate's pool-stage blocker does not ask the agent for the change's stage check, and its plan names the lease the work is tried in, never a deploy of the stage. Breaks: the agent builds every change itself, or calls a deploy zcp refuses.
