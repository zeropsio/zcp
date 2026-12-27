# Active service versions

- AV-ROLLING — The runtime catalog keeps published rolling tags even when the ACTIVE list omits them. Breaks: a recipe that uses Rust stable can fail the service type check.
