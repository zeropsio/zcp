# Page file command

- LC-WRITE — zcp links set writes only the checkout's page file, in its sorted form, keeps the flags a page edit did not give, turns a slot held twice into one line, takes any page key as the usual page and --nowhere as opening nowhere, and leaves the file untouched when it refuses a usual page the service lacks or a file with lines it cannot read.
- LC-LOCK — Only one zcp links write runs in a checkout at a time; another waits a bounded time and then refuses, so it never overwrites the first one's edit.
- LC-MERGE — zcp links merge after a Git merge with no conflict still names a usual choice whose page the merge removed, and exits 1.
