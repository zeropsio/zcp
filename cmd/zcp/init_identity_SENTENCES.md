# zcp init's birth writes the Mate's identity first (`init_identity.go`)

- BIRTH-IDENTITY-WRITE — when the Mate's environment (its identity) cannot be written, init installs no loader and reports why. Breaks: a loader is born that cannot name its Mate to HQ, and its asks stay keyless for good.
- BIRTH-IDENTITY-PROJECT — without a project id the identity cannot be written, so init installs no loader. Breaks: a loader born with no project asks HQ under no project key.
