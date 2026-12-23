# A long-lived project client (unit): the key and the org it works in

Owner: `internal/platform/zerops.go` (NewKeyedProjectClient), `internal/platform/zerops_pushes.go` (CurrentOrg).
The case lives in `zerops_keyed_project_test.go`.

- KP-FOLLOW — A project client made with a key it reads at each request presents the key as it reads now, and after its project moves to another org its push connect (CurrentOrg) rebinds it, so its searches carry the org that owns the project now; a key Zerops no longer accepts makes that org read a refusal, retried at the refused pace. Breaks: the runs keeper of a claimed pool item reads under the revoked pool key or in the pool's org, and each push republishes every preview as unknown.
- KP-SEARCHORG — A search carries the org its client is bound to, else the token's only org; a token in several orgs with nothing bound is refused before anything is asked. Breaks: a search answers from another organization, and the caller takes its emptiness for the truth.
