# App-version pagination (unit)

- AV-PAGES — The app-version page reader keeps the rows of a recorded page whose decoded total is lower than its row count, and continues after a full page until a short or empty page. Breaks: a stage version disappears from the review build's read.
- AV-BUILD — A direct app-version read keeps the build stack and its timing when they are present. A version without build facts has none. Breaks: the failed build or deploy loses its log.
