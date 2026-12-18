# A release proposal (`app_proposal.go`)

- RO-SETUP — A release proposal's note names the parts production's setup builds from a repository, or says it builds none, and that a release never creates a part the setup does not list; a setup that is absent or does not read adds nothing. Breaks: the agent tells the person a release adds parts production's setup lacks, and the person releases a production that cannot work.
