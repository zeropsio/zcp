# A change's preview services

- WR-BUILDLIST — A preview deploys its part's setup with that setup's run.envVariables and build.envVariables each wired, so an address its build bakes in is the change's; other setups stay as written. Breaks: a built frontend calls main's api although its preview runs beside the change's. (Wiring)
- PW-JOINED — A Preview candidate of a head that shares no history with a `main` whose tree is empty, as HQ seeds every repository, is the head's own tree, as HQ lands it; onto a `main` holding files it is refused in git's words. Breaks: the first Accept of an app that arrives with its own history never builds.
- PW-DRAWN — A secret drawn for a preview whose part no environment runs yet stays the first one the preview got at every later build. Breaks: each new version of a Draft signs out whoever looks at its Preview.
- PW-FAILEDROW — A preview whose first build failed keeps the variables of its zerops.yaml that Zerops refuses to delete, and its repaired revision builds; a refusal of a value the preview wants, or any other failure, is still an error. Breaks: a Draft whose first Preview build failed never builds again, whatever the Mate repairs.
