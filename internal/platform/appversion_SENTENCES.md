# App-version pagination (unit)

- AV-PAGES — The app-version page reader keeps every row of a recorded page (whatever total the page states), and continues after a full page until a short or empty page. Breaks: a stage version disappears from the review build's read.
- AV-BUILD — A direct app-version read keeps the build stack and its timing when they are present. A version without build facts has none. Breaks: the failed build or deploy loses its log.
- AV-CANCELED — Every app-version read (direct, search, and the version a process carries) reports a cancelled version as CANCELED, the spelling a canceled process has, so one comparison catches both. Breaks: a canceled deploy reads as an unexpected status in record-deploy and gets the generic failure hint in deploy polling.
- AV-NAME — A version's name never changes, so zcp searches for it once; a version the search does not return yet is asked for again. Breaks: every message to a Mate with a stage waits for Zerops' search.
