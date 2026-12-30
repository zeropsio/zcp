# App-version pagination (unit)

- AV-PAGES — The app-version page reader keeps every row of a recorded page (whatever total the page states), and continues after a full page until a short or empty page. Breaks: a stage version disappears from the review build's read.
- AV-BUILD — A direct app-version read keeps the build stack and its timing when they are present. A version without build facts has none. Breaks: the failed build or deploy loses its log.
- AV-CANCELED — Every app-version read (direct, search, and the version a process carries) reports a cancelled version as CANCELED, the spelling a canceled process has, so one comparison catches both. Breaks: a canceled deploy reads as an unexpected status in record-deploy and gets the generic failure hint in deploy polling.
- AV-NAME — The active version's name comes from the service's own data in the service list, and only when that data names the active version's id: after a failed deploy it names the version that failed. Breaks: every message to a Mate with a stage waits for Zerops' search, or a stage is said to run the commit whose deploy failed.
- PM-REASON — A process read from Zerops carries the reason of its failure its public data names, and none when that is empty. Breaks: the agent is told a deploy failed without why, or with an empty reason.
- AV-ASK — Zerops names a repeated build request, a missing version and a deletion that lost to a build. A generic 404 proves none of them.
- AV-HISTORY — Only an explicit empty list reports no versions or processes. A missing list leaves the Preview waiting.
