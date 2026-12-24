---
id: bootstrap-provision-local-finalize
priority: 4
phases: [bootstrap-active]
routes: [classic]
environments: [local]
steps: [provision]
title: "Local provision — post-ACTIVE finalize (dotenv + VPN)"
---

### After services reach ACTIVE

1. `zerops_discover includeEnvs=true` — keys only.
2. `zerops_env action="generate-dotenv"` — writes `.env` resolved from
   live env vars. A zerops.yaml with several setup blocks needs
   `setup="..."` naming the block, not the service's hostname.
3. Add `.env`, `.mcp.json` and `.zcp/state/` to `.gitignore` — they contain
   secrets or ZCP's own state.
4. Guide the user to start VPN: `zcli vpn up <projectId>`. Needs
   sudo/admin; ZCP cannot start it. `zerops_knowledge uri="zerops://docs/references/networking/vpn"`
   covers VPN.
