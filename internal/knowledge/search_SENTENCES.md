# Who finds a page by a search (`documents.go`, `engine.go`)

- KS-SCOPE — A page whose frontmatter says `search: mate` is found by a search only in a Mate, one that says `search: never` by no search, and both are read by their URI everywhere. Breaks: a Mate's agent searches for its git or its changes and gets nothing, or an agent outside a Mate gets a page about a Mate.
- KS-STATE — Every playbook states its search scope, and every page for recipe authors states `search: never`. Breaks: an agent building an app gets the rules for writing recipe texts as an answer.
- KS-ADDRESS — A word in the address of a docs page ranks the page as a word of its title does. Breaks: a search for `firewall` returns pages that mention one in passing, and not the page `references/networking/firewall`, titled "Outbound ports".
