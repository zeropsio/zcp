---
id: launch-pipeline-configured
priority: 4
phases: [launch-production-active]
title: "Pipeline integration confirmed"
references-fields: []
---

### Pipeline integration confirmed

ZCP read each runtime's `external-repository-integration-status` and found every one active, started by a tag, and reading the service's repository. Ongoing CD is wired:

- Tag pushes matching the configured regex trigger Zerops builds automatically.
- To deploy: `zerops_workflow action="release" service="<source-runtime-hostname>"`. It asks for the version and the commit, and pushes that one tag.

State file (`.zcp/state/launch-production/<launchID>.json`) records the live config under `pipelineConfigurations` for audit.
