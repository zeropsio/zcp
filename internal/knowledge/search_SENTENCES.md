# Who finds a page by a search (`documents.go`, `engine.go`)

- KS-SCOPE — A page whose frontmatter says `search: mate` is found by a search only in a Mate, one that says `search: never` by no search, and both are read by their URI everywhere. Breaks: a Mate's agent searches for its git or its changes and gets nothing, or an agent outside a Mate gets a page about a Mate.
- KS-STATE — Every playbook states its search scope, and every page for recipe authors states `search: never`. Breaks: an agent building an app gets the rules for writing recipe texts as an answer.
