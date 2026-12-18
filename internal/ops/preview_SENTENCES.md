# A change's preview services

- WR-BUILDLIST — A preview deploys its part's setup with that setup's run.envVariables and build.envVariables each wired, so an address its build bakes in is the change's; other setups stay as written. Breaks: a built frontend calls main's api although its preview runs beside the change's. (Wiring)
- PW-JOINED — A Preview candidate of a head that shares no history with a `main` whose tree is empty, as HQ seeds every repository, is the head's own tree, as HQ lands it; onto a `main` holding files it is refused in git's words. Breaks: the first Accept of an app that arrives with its own history never builds.
