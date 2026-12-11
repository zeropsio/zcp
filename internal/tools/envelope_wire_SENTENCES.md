# The envelope on the wire (`envelope_wire.go`, `workflow/envelope.go`)

- WIRE-STAGES — A pair's stages ride its dev half's snapshot as stages[], each with its hostname, setup and part, and no snapshot carries stageHostname or stageSetupName; the contract fixture Mate tests against is that envelope. Breaks: Mate draws a pair without its stage, or a stage without its setup.
