# The project a production launch acts in (`launch_state.go`, `launch_reset.go`, `workflow_launch_production.go`, `launch_failure_response.go`, `launch_status_recovery.go`)

- LT-GIVEN — A reset never deletes a project zcp did not make, nor one whose launch record does not show who made it: it removes the staged token and the launch's record, and its answer says the project stays and names the services this launch imported there. Breaks: a failed launch into a person's own project ends with that project and its databases deleted.
- LT-WORDS — Every answer about a failed launch into a project zcp did not make says that the project stays, and none calls it an orphan or advises deleting it. Breaks: the agent deletes a person's project in the dashboard because zcp named it a leftover.
