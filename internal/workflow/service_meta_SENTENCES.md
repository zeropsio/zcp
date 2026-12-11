# The pair record (`service_meta.go`)

- META-STAGEKEYS — A zcp start moves every pair record off stageHostname and stageSetupName: a record without stages gets its one stage from them, a record carrying them is written again without them, and no write carries them. Breaks: a pair whose record predates stages loses its stage, or Mates keep the old keys a reader would have to know.
