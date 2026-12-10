# The docs pages in the corpus (`docs_index.go`)

- DB-SPLIT — A docs bundle is split only where a separator line is followed by a page heading and its Source line, so a page that contains a separator line keeps all of its text. Breaks: the text after a horizontal rule leaves its page, or the pull fails.
- DB-PATH — A bundle page whose path isn't lowercase letters, digits, `-`, `_` and `/` is refused. Breaks: a pull writes a file outside `internal/knowledge/docs`.
