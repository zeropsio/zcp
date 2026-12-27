# zerops_knowledge's search (`knowledge.go`)

- KS-MATE — A search in a Mate finds the pages about a Mate (`search: mate`), and the same search outside a Mate does not. Breaks: a Mate's agent that searches for its git or its changes gets nothing about them.
- KS-REFRESH — After a docs refresh, repeating a search finds the same updated page as fetching its URI. Breaks: an agent reads outdated guidance until it changes the query or the limit.
