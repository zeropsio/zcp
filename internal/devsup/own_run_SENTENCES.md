# A copy's own run of a declared server (`own_run.go`, `supervisor_unix.go`)

- OR-COPY — A `run` of a declared server is this copy's alone: the copy starts that command from then on, through a restart of its supervisor too, and the repository's declaration keeps its bytes. Breaks: one try-out of a command edits a tracked file, which then blocks the copy's handover and its other checkouts.
- OR-NEWER — An own run ends when its declared entry is edited or when the run given is the entry itself; the copy then runs the declaration. Breaks: a command somebody commits for the branch never reaches the copy that once tried another.
- OR-PORT — An own run keeps its entry's port, and one on another port is refused with the file to change. Breaks: the branch's other copies call the declared port, where nothing listens.
