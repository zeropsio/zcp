package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DevServerInput is the input type for zerops_dev_server.
//
// NoHTTPProbe is FlexBool so the MCP schema accepts both JSON booleans
// and stringified forms — matches every other boolean input across the
// tool surface. The reflection-based schema would otherwise publish
// plain `boolean` and reject the stringified form that some LLM agents
// send.
type DevServerInput struct {
	Action      string   `json:"action"`
	Hostname    string   `json:"hostname"`
	Name        string   `json:"name,omitempty"`
	Command     string   `json:"command,omitempty"`
	Port        int      `json:"port,omitempty"`
	HealthPath  string   `json:"healthPath,omitempty"`
	WaitSeconds int      `json:"waitSeconds,omitempty"`
	LogLines    int      `json:"logLines,omitempty"`
	WorkDir     string   `json:"workDir,omitempty"`
	NoHTTPProbe FlexBool `json:"noHttpProbe,omitempty"`
}

// devServerInputSchema is the explicit InputSchema for zerops_dev_server.
// Field descriptions live here rather than on struct tags so FlexBool
// fields can declare the `oneOf: [boolean, string]` schema needed by the
// stringified-boolean agents.
func devServerInputSchema() *jsonschema.Schema {
	return objectSchema(map[string]*jsonschema.Schema{
		"action": {
			Type:        "string",
			Description: "Action to perform: start, stop, status, logs, restart. start has the supervisor run the named server and waits for the health endpoint to return 2xx. On a lease whose pool already declares its Preview server, another undeclared start is runtime state in that container and does not edit the repository; without one it declares the server under the pool, as a classic dev service declares its first server. stop ends the server's whole process group and frees its port. status reports the supervisor's state and probes the port — without name on a dev service with several servers, each of them. logs tails the server's own log. restart is stop+start.",
		},
		"hostname": {
			Type:        "string",
			Description: "Target dev-container hostname in the current project, or a dev-pool lease alias <pool>-<number> from zerops_lease.",
		},
		"name": {
			Type:        "string",
			Description: "Name of the declared or runtime dev server (e.g. web, api, worker) — lowercase letters, digits, dashes. Omit for the target's one server: a classic dev service names it after the hostname, and a lease reuses its sole server. Name each server when several run in one container.",
		},
		"command": {
			Type:        "string",
			Description: "Shell command that runs the dev server (run as `/bin/sh -c` in workDir, e.g. 'npm run start:dev', 'PORT=3000 bun --watch index.ts'). For static files, serve only the intended public directory, never the repository root. Before sharing a Draft, verify that its public address blocks access to Git metadata (.git). Required the first time a server is started; later starts reuse its declared or runtime state. On a lease a different command runs in that copy only; on a classic dev service it replaces the declared one. Unused by stop/status/logs.",
		},
		"port": {
			Type:        "integer",
			Description: "HTTP port the dev server listens on: the app's own port. Required the first time a server with HTTP is started unless noHttpProbe=true; later calls reuse its declared or runtime port. Example: 3000 for NestJS, 5173 for Vite. On a dev-pool lease, never one of the pool's preview ports (the lease's reservedFrom through reservedTo): they forward the lease's address to this port.",
		},
		"healthPath": {
			Type:        "string",
			Description: "HTTP path to probe for readiness. A start keeps it with the server's declaration or lease runtime state, so later calls reuse it; defaults to '/'. Example: '/api/health', '/health', '/'. Must return 2xx or 3xx to count as ready. Ignored when noHttpProbe=true.",
		},
		"waitSeconds": {
			Type:        "integer",
			Description: "Start and restart wait 15 seconds by default; status waits only when waitSeconds is given. At most 300 seconds when the dev service's supervisor waits, at most 45 on start and none on status with an older supervisor. The supervisor wait ends as soon as it reports running, crashed, stopped or stalled. Ignored for a start with noHttpProbe=true.",
		},
		"logLines": {
			Type:        "integer",
			Description: "Number of log lines to tail for the logs action, as plain text (colour codes taken out). Default 20, max 500.",
		},
		"workDir": {
			Type:        "string",
			Description: "Absolute working directory inside the repo, as the container sees it (/var/www/apps/web) or where zcp mounts the copy (/var/www/<hostname>/apps/web); both name the same directory. Defaults to the repo root. The dev-server command runs there. A declared server keeps the directory its declaration names; a lease runtime server keeps the directory in that container's supervisor state.",
		},
		"noHttpProbe": flexBoolSchema("Skip the HTTP health probe. Set true for worker services that have no HTTP port — NATS/Kafka consumers, disk-queue runners, cron-style processes. With noHttpProbe=true, 'port' becomes optional and the tool decides 'running' from the supervisor's status after a 3-second settle. This tool CANNOT verify a worker is actually consuming messages in no-probe mode — always follow up with zerops_logs to confirm the subscription loop is alive."),
	}, "action", "hostname")
}

// DevServerDeps is what zerops_dev_server needs: the supervisor is driven
// over SSH, and moving a dev setup onto it redeploys the dev service once
// (dev_server_migrate.go).
//
// HTTPClient + StateDir are S7's public-access hook plumbing (docs/spec-
// workflows.md §8 O3 PA-1's second hook): after a successful start, a
// passing health probe proves a live listener exists, so ensurePublicAccess
// runs with that fact forced regardless of the runtime's static deferred-
// start classification. Both may be nil/empty (annotations-only registry
// snapshots, local-only installs) — the hook then no-ops.
type DevServerDeps struct {
	Client     platform.Client
	HTTPClient ops.HTTPDoer
	ProjectID  string
	SSH        ops.SSHDeployer
	StateDir   string
	AuthInfo   *auth.Info
	LogFetcher platform.LogFetcher
	RtInfo     runtime.Info
	// Devsup finds the zcp-devsup a dev setup moved onto the supervisor
	// installs.
	Devsup DevsupSource
	// Swarm reaches the pools' orchestrators: a lease's container is asked
	// about before anything reaches it (docs/spec-workflows.md §8 DP-2); nil
	// refuses every lease.
	Swarm ops.SwarmFactory
	// vouch replaces the orchestrator's answer for a lease (tests).
	vouch leaseVouch
}

// RegisterDevServer registers the zerops_dev_server tool. The tool is
// only useful when zcp has an SSH deployer wired in — local (non-
// container) installs skip registration.
func RegisterDevServer(srv *mcp.Server, d DevServerDeps) {
	client, httpClient, projectID, ssh, stateDir := d.Client, d.HTTPClient, d.ProjectID, d.SSH, d.StateDir
	vouch := d.vouch
	if vouch == nil {
		vouch = orchestratorVouch(client, projectID, stateDir, d.Swarm)
	}
	// Where this zcp's previous status of each dev server read its log to,
	// whoever called it: the next status carries only what came after.
	logCursors := ops.NewDevServerLogCursors()
	mcp.AddTool(srv, &mcp.Tool{
		Name: "zerops_dev_server",
		Description: "Start, stop, probe, tail, or restart a named development server on a Zerops dev container. " +
			"The dev servers run under zcp-devsup. Repository servers are declared in .zcp/dev-servers.json. A lease start declares its pool's first Preview server so later leases can find it; once the pool has one, another undeclared server, or a declared one started with another command, lives only in that container's supervisor state and does not become a repository change. " +
			"Later starts reuse the server's command, port, health path and working directory. " +
			"Each server is its own process group with its own log; stop ends the whole group and frees the port, and the other servers keep running. " +
			"A declared server comes back by itself after its container restarts or is redeployed; one that crashes while starting is started once more after its siblings settle (status says so); any other crash stays down (status says crashed, with its exit) until you start it again. " +
			"On a dev service whose dev setup does not run the supervisor yet, the first start moves it there: zcp makes zcp-devsup its run.start in zerops.yaml, declares the server, and redeploys the dev service once (uncommitted work stays; while the redeploy would lose files, it waits and names them); on a work branch zcp commits both files as a commit of its own first, else the result says what to commit. " +
			"Results include running, startMillis, healthStatus, url, logTail and a reason code on failure (crashed, port_in_use, supervisor_unresponsive, start_stalled, port_elsewhere, health_probe_*). action=status with waitSeconds waits for a starting server in one call. Status adds newLog, the current run's log lines since the previous status, and on a lease unsaved, what releasing it would lose. Open a running Mate Draft at draftUrl. Outside a Mate a lease's browser address is previewUrl. A lease's url answers only inside the project. In a Mate an accepted change's Preview runs in services of the change's own and a part's stage runs only main; zcp alone deploys both. " +
			"The health probe asks one HTTP request from inside the container: a page that arrives but renders nothing passes it, so look at the page itself (zerops_verify on a lease opens the dev copy in the browser). " +
			"For worker services with no HTTP port (NATS/queue consumers, cron runners), pass noHttpProbe=true. " +
			"Prefer this tool over raw Bash + ssh for every dev-server lifecycle operation.",
		InputSchema: devServerInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Manage dev server lifecycle",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input DevServerInput) (*mcp.CallToolResult, any, error) {
		params := devServerParams(input)
		// A lease's container is asked about once, before anything reaches
		// it (docs/spec-workflows.md §8 DP-2): one that is no longer the
		// lease's — maybe another holder's — or that the orchestrator does not
		// answer about is never reached over ssh, nor a supervisor started in
		// it. Nothing answers on a parked one (DP-28).
		lease, isLease, err := checkedLeaseOf(ctx, stateDir, vouch, input.Hostname, "reached by zerops_dev_server")
		if err != nil {
			return convertError(err), nil, nil
		}
		if isLease && lease.Parked {
			return convertError(ops.LeaseParkedError(lease, "zerops_dev_server")), nil, nil
		}
		params.Root = supervisorRoot(stateDir, input.Hostname)
		params.StateDir = stateDir
		params.PoolParts = poolParts(stateDir)
		params.LogCursors = logCursors
		result, err := ops.ExecuteDevServer(ctx, ssh, client, projectID, params)
		var noSup *ops.NoSupervisorError
		var migration *devServerMigration
		if errors.As(err, &noSup) {
			migration, result, err = migrateToSupervisor(ctx, req, d, params)
		}
		if err != nil {
			// verifyDevServerTarget may return a precondition error (target
			// not ACTIVE — deploy it first); a plain PlatformError carries
			// its own Suggestion through convertError.
			return convertError(err), nil, nil
		}

		resp := &devServerToolResult{DevServerResult: result}
		if steer := codeVolumeSteerFor(stateDir, input.Hostname); steer != "" {
			resp.Warnings = append(resp.Warnings, steer)
		}
		if d.RtInfo.MateEnabled {
			if meta, _ := workflow.FindServiceMeta(stateDir, input.Hostname); meta.PoolMigrateStandIn(input.Hostname) {
				resp.StandIn = &topology.StandIn{For: topology.StandInPoolMigrate}
			}
		}
		if migration != nil {
			resp.MigratedToSupervisor = migration.redeployed
			resp.MigrationTimes = &migration.times
			if migration.redeployed {
				resp.Message = migration.sentence() + " " + resp.Message
			}
			resp.Warnings = append(resp.Warnings, migration.warnings...)
		}
		// PA-1's second hook (docs/spec-workflows.md §8 O3): a start/restart
		// the supervisor reports running just proved a live listener — its
		// status is running only once the port accepts connections — so force
		// listener=true regardless of the runtime's static deferred-start
		// classification. The address it reports and probes is the started
		// server's own port's — a lease's own preview port — never the
		// service's first HTTP port's. A server listening on loopback only has
		// no public address.
		if result.Running && isDevServerStartAction(input.Action) && result.Reason != ops.ReasonLoopbackOnly {
			scratch := ensureDevServerPublicAccess(ctx, client, httpClient, projectID, stateDir, input.Hostname, result)
			resp.SubdomainURL = scratch.SubdomainURL
			resp.PublicAccess = scratch.PublicAccess
			resp.Warnings = append(resp.Warnings, scratch.Warnings...)
		}
		if result.Pool != "" {
			// A lease's public address is its pool's subdomain on its preview
			// port: the one the hook above just enabled, else whatever the
			// pool's subdomain serves now.
			if result.PreviewPort > 0 {
				result.PreviewURL = resp.SubdomainURL
				if result.PreviewURL == "" {
					result.PreviewURL = ops.LeasePreviewURL(ctx, client, projectID, result.Pool, result.PreviewPort)
				}
			}
		}
		states := ops.DevServerStates(ctx, client, projectID, result)
		explainLeasePreview(resp, states)
		resp.nameBrowserAddress(input.Action, d.RtInfo.MateEnabled, states)
		if d.RtInfo.MateEnabled && result.Read != nil {
			target := ops.MateCopyTarget{Hostname: input.Hostname}
			if isLease {
				target.Pool, target.Branch, target.AcquiredAt = lease.Pool, lease.Branch, lease.AcquiredAt
			}
			ld := ops.LeaseDeps{StateDir: stateDir, SSH: ssh, Client: client, ProjectID: projectID}
			if err := ops.ReportMateCopy(ctx, ld, mate.StatusFilePath(), target, result.Read); err != nil {
				logMateCopyError("report dev server", err)
			}
			if isLease {
				if err := ops.StoreMateLeaseServers(stateDir, mate.StatusFilePath(), lease, states, result.Read.ReadAt); err != nil {
					logMateCopyError("publish lease servers", err)
				}
			} else if err := storeClassicServers(stateDir, mate.StatusFilePath(), input.Hostname, states, result.Read.ReadAt); err != nil {
				logMateCopyError("publish dev servers", err)
			}
			resp.Pages = copyPagesLine(stateDir, input.Hostname, ObserveMateCheckout(ctx, ssh, stateDir, input.Hostname))
		}
		// A status of a lease read its checkout: leases[] carries what
		// releasing it would lose, as a zerops_lease status's does.
		var reads []workflow.EnvelopeOption
		if result.Unsaved != nil || result.LeaseActivity != nil {
			reads = append(reads, workflow.WithLeaseActivity(map[string]workflow.LeaseRead{
				input.Hostname: {Activity: result.LeaseActivity, Unsaved: result.Unsaved},
			}))
		}
		if env := freshEnvelope(ctx, stateDir, client, projectID, d.RtInfo, reads...); env != nil {
			withServers := env.WithParts(map[string][]topology.DevServerState{input.Hostname: states})
			resp.Envelope = &withServers
		}
		if input.Action == "logs" || result.Unreported {
			return jsonResult(devServerLogRead{devServerToolResult: resp}), nil, nil
		}
		return jsonResult(resp), nil, nil
	})
}

// devServerParams maps the tool input onto ops.DevServerParams.
func devServerParams(input DevServerInput) ops.DevServerParams {
	return ops.DevServerParams{
		Action:      input.Action,
		Hostname:    input.Hostname,
		Name:        input.Name,
		Command:     input.Command,
		Port:        input.Port,
		HealthPath:  input.HealthPath,
		WaitSeconds: input.WaitSeconds,
		LogLines:    input.LogLines,
		WorkDir:     input.WorkDir,
		NoHTTPProbe: input.NoHTTPProbe.Bool(),
	}
}

// explainLeasePreview corrects a lease result about a server the preview
// forward does not reach. The projected server states already carry the
// lease's one Draft address on the server it does reach.
func explainLeasePreview(resp *devServerToolResult, states []topology.DevServerState) {
	result := resp.DevServerResult
	if result == nil || result.Pool == "" || result.PreviewPort > 0 || result.Unreported || result.Read == nil {
		return
	}
	for _, state := range states {
		previewPort := result.Read.State.Servers[state.Name].PreviewPort
		if previewPort <= 0 {
			continue
		}
		resp.SubdomainURL, resp.PublicAccess = "", nil
		name := result.Name
		if name == "" {
			name = result.Hostname
		}
		if state.URL == "" {
			result.Message += fmt.Sprintf(" %s has no public address. This lease answers only on preview port %d, whose Draft address is not available while the pool's route is off.", name, previewPort)
			return
		}
		result.Message += fmt.Sprintf(" %s has no public address. This lease answers only on preview port %d, which reaches %s at %s.", name, previewPort, state.Name, state.URL)
		if preview, ok := result.Read.Server(state.Name); ok && ops.IsStaticPreviewServer(preview) {
			result.Message += " That preview server already serves this checkout: edit the files and reload " + state.URL + "; start no other server to view a static part."
		}
		result.Message += fmt.Sprintf(" To preview %s instead, make it the one server marked `\"preview\": true` in .zcp/dev-servers.json.", name)
		return
	}
}

func (r *devServerToolResult) nameBrowserAddress(action string, inMate bool, states []topology.DevServerState) {
	copyURL := r.DevServerResult.PreviewURL
	if !inMate {
		r.PreviewURL = copyURL
	}
	if !r.Running || r.Reason == ops.ReasonLoopbackOnly {
		return
	}
	label := "its preview"
	if inMate {
		label = "the Draft address"
		if r.Pool == "" {
			copyURL = r.SubdomainURL
			for _, state := range states {
				if state.Name == cmp.Or(r.Name, r.Hostname) && state.Status == string(devsup.StatusRunning) && state.URL != "" {
					copyURL = state.URL
					break
				}
			}
		}
		r.DraftURL = copyURL
	}
	if copyURL != "" && (isDevServerStartAction(action) || action == actionStatus) {
		r.Message += " Open " + label + " in a browser at " + copyURL + "."
	}
}

// isDevServerStartAction reports whether action is one that can bring up a
// listener — start or restart. status/stop/logs never do.
func isDevServerStartAction(action string) bool {
	switch strings.ToLower(action) {
	case actionStart, "restart":
		return true
	default:
		return false
	}
}

// devServerToolResult is the zerops_dev_server response envelope: every
// field of ops.DevServerResult plus the public-access enrichment the
// start-success hook adds (S7, docs/spec-workflows.md §8 O3/E9).
type devServerToolResult struct {
	*ops.DevServerResult
	// Browser addresses are named for the surface they reach.
	DraftURL   string `json:"draftUrl,omitempty"`
	PreviewURL string `json:"previewUrl,omitempty"`
	// MigratedToSupervisor is true when this start moved the host onto the
	// supervisor and redeployed it (docs/spec-mate.md §2.8a.2); omitted
	// otherwise. The Mate acts on this field, never on the message sentence.
	MigratedToSupervisor bool `json:"migratedToSupervisor,omitempty"`
	// MigrationTimes is where that move spent its time; omitted otherwise.
	MigrationTimes *migrationTimes `json:"migrationTimes,omitempty"`
	// SubdomainURL is the L7 subdomain URL when the start-success hook
	// enabled (or found already-enabled) the route for this hostname.
	SubdomainURL string `json:"subdomainUrl,omitempty"`
	// PublicAccess is the PA-5 structured summary (docs/spec-workflows.md
	// §8 O3): {intent, subdomain, url, domains[]}, copied verbatim from the
	// hook's scratch *ops.DeployResult — nil when the hook never ran (a
	// non-start action, or a failed start).
	PublicAccess *ops.PublicAccessSummary `json:"publicAccess,omitempty"`
	// Pages is, inside a Mate, the pages line of the copy's part as its
	// checkout describes them (docs/spec-mate.md §2.8g).
	Pages string `json:"pages,omitempty"`
	// Warnings carries any non-fatal anomaly: a public-access hook failure,
	// or what moving the dev setup onto the supervisor could not finish —
	// and, for a variant-B dev service, that pool-migrate moves its pair.
	Warnings []string `json:"warnings,omitempty"`
	// StandIn marks, inside a Mate, a dev service pool-migrate holds as its
	// repository's stand-in — the same object its envelope snapshot carries
	// (docs/spec-workflows.md §13 PM-14); nil otherwise.
	StandIn *topology.StandIn `json:"standIn,omitempty"`
	// Envelope is the post-call state envelope with the dev service's
	// devServers[] (docs/spec-mate.md §2.8a.3).
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// devServerLogRead is the answer of a call that reports no one server's
// running — a log read, which checks nothing, or a status of several servers
// (ops.DevServerResult.Unreported): Running, always nil, shadows the embedded
// result's `running`, which a reader would take for "it stopped".
type devServerLogRead struct {
	*devServerToolResult
	Running *bool `json:"running,omitempty"`
}
