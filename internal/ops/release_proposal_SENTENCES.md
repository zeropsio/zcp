# A release proposal (`app_proposal.go`)

- RO-SETUP — A release proposal's note names the parts production's setup builds from a repository, or says it builds none, and that a release never creates a part the setup does not list; a setup that is absent or does not read adds nothing. Breaks: the agent tells the person a release adds parts production's setup lacks, and the person releases a production that cannot work.
- RO-RETRY — If service creation fails, the agent checks deployments, names the service and explains the failure. Only if production's setup still lists the service and production still lacks it does the next release try to create it again. Breaks: the person expects a service that the release cannot create.
