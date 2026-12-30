# A change's affected parts

The key after a sentence is its place in docs/spec-mate.md §2.8e.

- AF-CLOSURE — A part whose value points at an affected part joins the set, and so does each part pointing at a part that joined, until none joins; each part's calls are the parts of the set its values point at. Breaks: an app reached through an api that calls a changed part keeps running main's api, so the change cannot be seen where a person opens it. (What a change affects)
- AF-ANYREPOSITORY — A part of a repository the change touches that the Mate did not state joins as a caller when its values point at a changed part. Breaks: an api change's preview of the app in the same repository keeps calling main's api. (What a change affects)
- AF-BACKLINK — An origin or CORS list naming a part links its own part like any other value, so the api whose list names a changed storefront joins. Breaks: a storefront's preview calls an api that refuses its origin. (What a change affects)
- AF-ADDED — A part the change adds is changed whatever its Mate stated, by one rule its build and its hand-over's check both read. Breaks: the hand-over skips a part the build then builds, and the person accepts a Draft that shows no app. (What a change affects)
- AF-EMPTY — An explicit empty selection changes only added parts. Their callers still join the preview. Breaks: a change builds unrelated parts or misses a new part.
- AF-STATED — Beside those, only the parts the Mate stated are changed, and only in a repository the change touches; if the selection is absent or names only merged repositories, every touched part changes. Breaks: a change builds a part it never changed from its head, a part of a repository merged ahead is built from an empty head, or a change misses a part it did change. (What a change affects)
