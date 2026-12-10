# Pulling the docs snapshot (`pull_docs.go`)

- PD-PAGES — A docs pull writes every page of the bundle to `docs/<path>.md` with the bundle's hash, and removes the pages that the bundle no longer has. Breaks: a page that the docs deleted stays in the corpus.
- PD-HASH — A docs pull fails if the bundle's hash isn't the published one, and leaves the docs directory unchanged. Breaks: a cut download embeds a partial corpus.
