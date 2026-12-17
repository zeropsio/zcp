# The docs pages in the corpus (`docs_index.go`, `docs_refresh.go`)

- DB-SPLIT — A docs bundle is split only where a separator line is followed by a page heading and its Source line, so a page that contains a separator line keeps all of its text. Breaks: the text after a horizontal rule leaves its page, or the pull fails.
- DB-PATH — A bundle page whose path isn't lowercase letters, digits, `-`, `_` and `/` is refused. Breaks: a pull writes a file outside `internal/knowledge/docs`.
- DH-HTML — A hash file that is an HTML page is reported as not published by the docs site. Breaks: zcp and CI say only "holds no SHA-256 hash" while the docs site serves its SPA for a file it does not publish yet.
- DR-SAME — If the published hash is the snapshot's, the refresh downloads nothing else and keeps the snapshot. Breaks: every zcp start downloads the whole bundle.
- DR-COPY — A bundle on disk with the published hash replaces the docs pages without a download. Breaks: every zcp start after a docs deploy downloads the bundle again.
- DR-SWAP — A newer bundle replaces every docs page, keeps every other document, and is saved on disk. Breaks: a page that the docs removed stays, or themes and recipes disappear.
- DR-REFUSE — A bundle whose hash isn't the published one, or that has under 90 % of the snapshot's pages, leaves the store unchanged. Breaks: a cut download or a broken docs build replaces the docs pages.
- DR-KEEP — If a newer bundle lacks a page or a section that an answer of zcp contains, that page stays as it is in the snapshot. Breaks: a heading renamed in the docs removes the PostgreSQL card from the briefings of every zcp already installed.
- DR-SNAPSHOT — The snapshot has every page and section that an answer of zcp contains. Breaks: zcp is released with service cards or rules missing from its answers.
