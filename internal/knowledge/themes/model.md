# Zerops Platform Model

How Zerops works — the mental model for understanding all Zerops configuration.

Zerops runs Linux containers (Incus) in VXLAN private networks. Build and run are separate containers — deployFiles is the only bridge. Four storage types: container disk, local storage (attached volume), SeaweedFS (network filesystem), object storage (S3).

## Container Universe

Everything on Zerops runs in **full Linux containers** (Incus, not Docker). Each container has:
- Full SSH access, working directory `/var/www`
- Connected via VXLAN private network (per project)
- Addressable by service hostname (internal DNS)
- Own disk (persistent, grow-only)

Hierarchy: **Project > Service > Container(s)**. One project = one isolated network. Services communicate by hostname over this network.

**Two core plans** govern project-level resource allowances:

| | Lightweight | Serious |
|---|---|---|
| Build time | 15 hours | 150 hours |
| Backup storage | 5 GB | 25 GB |
| Egress | 100 GB | 3 TB |
| Infrastructure | Single container | Multi-container (HA) |

Upgrading from Lightweight to Serious costs $10 one-time, is irreversible, and causes approximately 35 seconds of network unavailability.

## The Two YAML Files

| File | Purpose | Scope |
|------|---------|-------|
| `import.yaml` | **Topology** -- WHAT exists | Services, types, versions, scaling, env vars |
| `zerops.yaml` | **Lifecycle** -- HOW it runs | Build, deploy, run commands per service |

These are separate concerns. `import.yaml` creates infrastructure. `zerops.yaml` defines what happens when code is pushed. A service can exist (imported) without any code deployed yet.

## Build/Deploy Lifecycle

```
Source Code
    |
+--------------------------------+
|  BUILD CONTAINER               |
|  - Starts with base image ONLY |
|  - prepareCommands: cached     |
|  - buildCommands: compile      |
|  - Output: deployFiles         |
+-----------+--------------------+
            | deployFiles = THE ONLY BRIDGE
            v
+--------------------------------+
|  RUN CONTAINER                 |
|  - Different base image possible|
|  - prepareCommands: run BEFORE |
|    deploy files arrive         |
|  - Deploy files land at /var/www|
|  - start: launches the app     |
+--------------------------------+
```

**Phase ordering:**
1. `build.prepareCommands` -- install tools, cached in base layer
2. `build.buildCommands` -- compile, bundle, test
3. `build.deployFiles` -- select artifacts to transfer
4. `run.prepareCommands` -- customize runtime image (runs BEFORE deploy files arrive!)
5. Deploy files arrive at `/var/www`
6. `run.initCommands` -- per-container-start tasks (migrations)
7. `run.start` -- launch the application

**Critical**: `run.prepareCommands` executes BEFORE deploy files are at `/var/www`. Do NOT reference `/var/www/` paths in `run.prepareCommands`. Use `build.addToRunPrepare` to copy files to `/home/zerops/`, then reference `/home/zerops/` in `run.prepareCommands`.

**Build-container envelope** (non-configurable, identical for every runtime type): CPU 1–5 cores and disk 1–100 GB (auto-scale vertically from the minimum), RAM fixed at 8 GB. The whole build pipeline (prepareCommands + buildCommands) has a hard **60-minute timeout** — after which Zerops kills the build and deletes the container. Cache or split heavy build work; do not author builds that expect >60 min or configurable build resources.

## Environment Variable Activation

| Source | When active as OS env vars |
|--------|---------------------------|
| Platform-injected (hostname, serviceId, zeropsSubdomain) | At container start |
| run.envVariables (zerops.yaml) — the app's list, referencing vault values | **Only after deploy** processes zerops.yaml |
| Vault values (`project.vault` / a service's `vault`) | Only through a run.envVariables line that references them (Zerops still injects unreferenced ones today; strict isolation stops that) |

A `startWithoutCode` service is RUNNING but has only platform vars (and, until strict isolation, unreferenced vault values). `run.envVariables` (cross-service references like `${hostname_varname}`) do not exist as OS env vars until the zerops.yaml is deployed. Implicit-webserver types (php-nginx, php-apache) auto-serve from the filesystem — the app is reachable but runs without `run.envVariables`.

## Networking

```
Internet -> L7 Load Balancer (SSL termination) -> container VXLAN IP:port -> app
```

- **L7 LB terminates SSL/TLS** -- all internal traffic is plain HTTP
- Valid port range: **10-65435** (80/443 reserved by Zerops for SSL termination; exception: PHP uses port 80)
- Cloudflare SSL must be **Full (strict)** -- "Flexible" causes infinite redirect loops

## Storage

- **Container disk**: per-container, persistent, **grow-only** (auto-scaling only increases, never shrinks; to reduce: recreate service)
- **Local storage** (`local-storage:single@1`): a real attached volume, mounted by the runtime through zerops.yaml `run.volume`. Single-kernel POSIX — locking and `mmap` are correct, so it is the ONLY Zerops storage safe for SQLite and other embedded databases. The volume lives on one physical machine and co-locates every container of every connected service; not HA today
- **SeaweedFS** (`seaweedfs:single@3.85` / `seaweedfs:ha@3.85`): a managed network filesystem, filer at `<hostname>.zerops:8888`. The RUNTIME mounts it itself (`sudo zsc shared-storage mount <hostname>` as a `run.startCommands` entry) or uses the filer HTTP API — the platform mounts nothing for you. Max 60 GB, per-mount-only locking, so databases do NOT belong here. Do NOT use for user uploads or frequently-written files -- use Object Storage instead
- **Object storage**: S3-compatible, `forcePathStyle: true` REQUIRED, region `us-east-1`, one auto-named bucket per service (immutable name). Preferred for file uploads, media, and any high-throughput file operations

## Scaling

- **Vertical**: CPU (shared or dedicated), RAM (dual-threshold triggers), Disk (grow-only). Applies to runtimes AND managed services, **including seaweedfs and local-storage** (their imports accept a verticalAutoscaling block). Does NOT apply to object-storage (fixed `objectStorageSize` only)
- **Horizontal**: 1-10 containers for **runtimes only**. Managed services have fixed container counts set by the deployment variant: `:single`=1, `:ha`=3 -- do NOT set minContainers/maxContainers for managed services
- **HA variant** (`:ha` managed services): fixed 3 containers with master-replica topology, auto-failover. Container count is IMMUTABLE
- **Runtime services have no HA variant** — a deployment variant or legacy `mode` on a runtime is ignored. Their availability depends on `minContainers`: one container is unavailable while it restarts or its server is in maintenance, 2+ containers keep the service available. Runtime replica count is controlled via `minContainers`/`maxContainers` and serves two independent axes: throughput scaling (one container can't serve the load) and crash tolerance (a single-container pool drops traffic on container crash). Production runtimes typically want ≥2 even when a single container carries the load. Rolling-deploy cutover is platform-default zero-downtime via `temporaryShutdown: false` and operates independently of `minContainers` — don't fold it into the replica-count rationale
- **Docker**: fixed resources only (no min-max autoscaling), resource change triggers VM restart

## Base Image Contract

| Base | OS | Package Manager | Size | libc |
|------|----|----------------|------|------|
| Alpine (default) | Alpine Linux | `apk add --no-cache` | ~5 MB | musl |
| Ubuntu | Ubuntu | `sudo apt-get update && sudo apt-get install -y` | ~100 MB | glibc |

**NEVER cross them**: `apt-get` on Alpine -> "command not found". `apk` on Ubuntu -> "command not found".

Build containers run as user `zerops` with **sudo** access.

## Container Lifecycle

- **Deploy** = new container. Local files LOST. Only `deployFiles` content survives.
- **Restart, reload, stop/start, vertical scaling** = same container. Local files intact.
- Persistent data: database, object storage, a `local-storage` volume, or SeaweedFS. Never the container filesystem for anything that must survive a deploy.
- Sessions and cache: use external store (Valkey, database) when running multiple containers.

## Immutable Decisions

These CANNOT be changed after creation — choose correctly or delete+recreate:
- **Hostname** — becomes internal DNS name, max 40 chars, a-z and 0-9 only
- **Deployment variant** (`:single`/`:ha` in the type) — determines node topology for managed services (1 vs 3 containers). Immutable. (Legacy `mode: NON_HA`/`HA` ≡ `:single`/`:ha`, deprecated.)
- **Object storage bucket name** — auto-generated from hostname + random prefix
- **Service type category** — cannot change a runtime to a managed service or vice versa

## Platform Constraints

Non-negotiable rules. Violating any causes failures.

- MUST bind `0.0.0.0` (not localhost). L7 LB routes to container VXLAN IP. Binding localhost = 502.
- Internal traffic = plain HTTP. NEVER `https://` between services.
- MUST trust proxy headers from `10.0.0.0/8`. The L7 LB terminates SSL and sets `X-Forwarded-For/-Proto/-Host/-Port`; set the framework's trusted-proxy setting to that range. A framework recipe keeps its own concrete setting.
- Deploy = new container. `deployFiles` MANDATORY — without it, run container starts empty.
- Build and Run = SEPARATE containers. `deployFiles` = the ONLY bridge.
- `run.prepareCommands` runs BEFORE deploy files arrive. Never reference `/var/www/` there.
- Zerops injects env vars as OS env vars. Do NOT create `.env` files — empty values shadow OS vars.
- Cross-service wiring: `${hostname_varname}` in zerops.yaml `run.envVariables`.
- import.yaml values: `vault:` at project and service level, a secret as `{value: …, sensitive: true}`. Never the deprecated `envSecrets`/`envVariables` (a service-level `envVariables` still creates the service's values, but every one plain — a secret there is stored readable).
- Shared secrets (encryption keys, CSRF tokens): MUST be in the Shared vault (`project.vault`), not a service's own vault — and referenced in each service's `run.envVariables`.
- Migrations: `zsc execOnce ${appVersionId} -- <command>` in `initCommands`.
- Sessions: external store (Valkey, database) when running multiple containers.
