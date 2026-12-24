# The envelope on the wire (`envelope_wire.go`, `workflow/envelope.go`)

- WIRE-STAGES — A pair's stages ride its dev half's snapshot as stages[], each with its hostname, setup and part, and no snapshot carries stageHostname or stageSetupName; the contract fixture Mate tests against is that envelope. Breaks: Mate draws a pair without its stage, or a stage without its setup.
- WIRE-ROLLBACK — A runtime service's `rollback` in the status names its running version, the version that ran before it and how many a rollback can take, never each of them; `zerops_events` lists them all. The version before is the kept one Zerops changed last, not the highest number. Breaks: a status grows by an id with every deploy, or a rollback brings back the version somebody rolled away from.
