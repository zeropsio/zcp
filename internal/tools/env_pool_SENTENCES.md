# A dev pool's own variables (`env_pool.go`)

- EP-HELD — A set, a delete or a request on a dev pool names each lease of that pool zcp holds, with its branch, and says that a running dev server keeps its value until its restart; a lease record it cannot read makes it name zerops_lease action=status instead. Breaks: the agent tells the person that the leases read the change now, while a held copy's app goes on without its database.
- EP-DELETED — A deleted key of a pool that main's pool setup sets reaches a held lease from its own branch's zerops.yaml, and the answer says a branch without the line merges origin/main first. Breaks: a hand-set value is removed for the "normal way" and the copy's app crashes, with nothing said that would give it the value.
