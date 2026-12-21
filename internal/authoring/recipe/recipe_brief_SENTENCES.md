# Recipe brief dispatch (build-brief, build-subagent-prompt, verify-subagent-dispatch)

- RB-VERIFY — verify-subagent-dispatch for a multi-file kind (codebase-content, env-content, refinement) passes a dispatch naming the emitted index whose listed parts exist non-empty, and refuses a dispatch that does not name it. Breaks: a paraphrased or truncated dispatch of the kinds with the highest paraphrase risk goes unchecked, or a faithful one is refused.
- RB-PHASEDIR — verify-subagent-dispatch for a plan-wide multi-file kind (env-content, refinement) looks for the index where build-subagent-prompt wrote it for the same arguments, a codebase carried from an earlier phase included. Breaks: the exact returned brief path is refused.
- RB-CODEBASE — build-brief binds the plan codebase for every per-codebase kind (scaffold, codebase-content, claudemd-author), not scaffold alone. Breaks: build-brief kind=codebase-content fails on an empty codebase hostname.
