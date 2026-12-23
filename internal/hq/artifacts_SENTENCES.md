# Artifacts, HQ's side as zcp uploads it (`artifacts.go`)

- HF-PATHS — An upload to HQ carries the title and every file at its whole path within the artifact, under the Mate's own key, and is sent once: an HQ that answers 503 is not asked again. Breaks: a page's pictures are missing at the link, or one ask makes two links.
- HF-UPDATE — An update goes to the artifact's own address and names only what it changes: with no files and no title it carries neither, so it extends the link and leaves both. Breaks: extending a link empties it, or makes a second one.
