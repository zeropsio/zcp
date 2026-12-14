# A change's preview services

- PW-WIRING — A preview deploys its part's setup with the named variables set in that setup's run.envVariables and every `${<own stage>_…}` reference there moved to the preview service; other setups, other parts' references and literal addresses stay as written. Breaks: a preview calls main's preview of itself, another change's preview, or a setup of another part is rewired.
- PW-JOINED — A Preview candidate of a head that shares no history with a `main` whose tree is empty, as HQ seeds every repository, is the head's own tree, as HQ lands it; onto a `main` holding files it is refused in git's words. Breaks: the first Accept of an app that arrives with its own history never builds.
