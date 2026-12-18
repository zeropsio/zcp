# Page file command

- LC-WRITE — zcp links set writes only the checkout's page file, in its sorted form, keeps the flags a page edit did not give, turns a slot held twice into one line, takes any page key as the usual page and --nowhere as opening nowhere, removes a page's statement when set without --stated (and says STATED), and leaves the file untouched when it refuses a usual page the service lacks or a file with lines it cannot read.
- LC-LOCK — Only one zcp links write runs in a checkout at a time; another waits a bounded time and then refuses, so it never overwrites the first one's edit.
- LC-UNLOCK — A write's end releases the checkout's lock at once, even while a process started meanwhile still holds a copy of its descriptor, so the next write never waits on the one that ended.
- LC-MERGE — zcp links merge names a usual choice whose page a merge removed, and exits 1, whether Git merged the file on its own or left a conflict elsewhere in it.
