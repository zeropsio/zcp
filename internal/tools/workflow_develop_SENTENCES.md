# Develop start (`workflow_develop.go`)

- WD-POOL-SCOPE — A pair keyed by its dev pool accepts that pool hostname as develop scope and opens the session on its stages even if a legacy local-stage mode remains on the record; its note names the stage's deploy only outside a Mate. Breaks: the handover's pool scope is rejected while only its stage is listed.
- WD-INTENT — Develop start trims and refuses an empty intent before it chooses a stateless variant or creates, replaces or resumes session state. Breaks: lifecycle status carries an empty task and cannot say what the session owns.
- WD-REFUSED-KEEPS — A develop start replaces the open session only once its scope and roles are accepted and the new session is saved; a refused one leaves the session, its attempts and its registration. Breaks: a mistyped service name erases the record of every deploy and check of the task in progress.
