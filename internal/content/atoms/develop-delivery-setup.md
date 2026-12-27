---
id: develop-delivery-setup
priority: 5
phases: [develop-active]
mate: [outside]
closeDeployModes: [unset, manual]
multiService: aggregate
title: "Deliver via git push — a dimension of its own"
---
To deliver via git push, run `zerops_workflow action="git-push-setup"` (then `zerops_deploy strategy="git-push"`); CI wiring is `action="build-integration"`. Both work under either close-mode and do not change who owns the close decision.
