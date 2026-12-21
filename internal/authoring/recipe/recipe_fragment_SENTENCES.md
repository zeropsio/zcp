# Recipe fragment ids (record-fragment, plan.json, stitch)

- RF-CLAUDEMD — A plan.json carrying the pre-run-16 `codebase/<h>/claude-md/service-facts` or `/notes` bodies has them folded into the single `codebase/<h>/claude-md` slot when it is read, so they stitch into CLAUDE.md; record-fragment refuses either old id. Breaks: a body recorded under an old id is accepted and never published.
