# A change's preview services

- PW-WIRING — A preview deploys its part's setup with the named variables set in that setup's run.envVariables and every `${<own stage>_…}` reference there moved to the preview service; other setups, other parts' references and literal addresses stay as written. Breaks: a preview calls main's preview of itself, another change's preview, or a setup of another part is rewired.
