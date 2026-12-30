# From a checkout to its builds, outside a Mate (`workflow_release.go`, `workflow_launch_production.go`, `workflow_build_integration.go`, `deploy_git_push.go`, `deploy_local_git.go`, `launch_pipeline.go`)

- GD-TAGS — The production workflow zcp writes starts on exactly the tag names `action="release"` accepts. Breaks: a release candidate such as v1.2.3-rc.1 deploys to production.
