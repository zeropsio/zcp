# The docs pages in the corpus (`docs_index.go`, `docs_refresh.go`, `docs_named.txt`)

- DB-SPLIT — A docs bundle is split only where a separator line is followed by a page heading and its Source line, so a page that contains a separator line keeps all of its text. Breaks: the text after a horizontal rule leaves its page, or the pull fails.
- DB-PATH — A bundle page whose path isn't lowercase letters, digits, `-`, `_` and `/` is refused. Breaks: a pull writes a file outside `internal/knowledge/docs`.
- DH-HTML — A hash file that is an HTML page is reported as not published by the docs site. Breaks: zcp and CI say only "holds no SHA-256 hash" while the docs site serves its SPA for a file it does not publish yet.
- DR-SAME — If the published hash is the snapshot's, the refresh downloads nothing else and keeps the snapshot. Breaks: every zcp start downloads the whole bundle.
- DR-COPY — A bundle on disk with the published hash replaces the docs pages without a download. Breaks: every zcp start after a docs deploy downloads the bundle again.
- DR-SWAP — A newer bundle replaces every docs page, keeps every other document, and is saved on disk. Breaks: a page that the docs removed stays, or themes and recipes disappear.
- DR-NAMED — A bundle that lacks a docs page that zcp names leaves the store unchanged, and the error names that page. Breaks: after the docs rename a page, a briefing hint silently disappears and the atoms that point to the page answer "document not found".
- DN-LIST — `docs_named.txt` lists exactly the docs pages that zcp's atoms, templates, themes and Go code name, and each of them is in the embedded docs. Breaks: a named page isn't guarded by the refresh, or zcp names a page the docs don't have.
- DR-REFUSE — A bundle whose hash isn't the published one, or that has under 90 % of the snapshot's pages, leaves the store unchanged. Breaks: a cut download or a broken docs build replaces the docs pages.
