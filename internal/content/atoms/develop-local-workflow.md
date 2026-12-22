---
id: develop-local-workflow
priority: 3
phases: [develop-active]
environments: [local]
title: "Local development workflow"
coverageExempt: "local-mode develop overview — 30 canonical scenarios are container-focused; covered by Phase 5 quarterly live-eval"
---

### Development workflow

Edit code locally in your checkout. Managed services (databases, caches,
object storage) are reachable over Zerops VPN:

```
zcli vpn up
```

Test locally against the VPN-exposed managed services, then deploy when
ready via `zerops_deploy`: it uploads your working directory as it
stands, uncommitted changes included.
