package tools

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The stand-up's answer: one entry per service of the tier, each with what
// happened to it and the model's next call — the report the model carries on
// from, whether the stand-up finished or stopped.

const (
	// standUp states.
	standupReady   = "ready"
	standupPartial = "partial"
	standupFailed  = "failed"
	// standupDevelopment is every dev half standing with the stages queued
	// for the next call.
	standupDevelopment = "development"

	// Roles.
	standupRoleDev           = "dev"
	standupRoleDevPool       = "dev pool"
	standupRoleStage         = "stage"
	standupRoleManaged       = "managed"
	standupRolePlatformBuild = "built by the platform"
	standupRoleNotStoodUp    = "not stood up"

	// Adopted / wired.
	standupNow     = "now"
	standupAlready = "already"

	// Deploy states.
	standupDeployed        = "deployed"
	standupAlreadyDeployed = "already deployed"
	standupDeployFailed    = "failed"
	standupInFlight        = "still building"
	standupNotDeployed     = "not deployed"
	// standupQueued is a stage whose dev half this call deployed: it builds on
	// the next call.
	standupQueued = "queued"

	// Dev server states.
	standupDevServerNotStarted = "not started"
	standupDevServerRunning    = "running"
	standupDevServerDown       = "did not come up"
	// standupDevServerUnread: zcp could not read the dev half's supervisor.
	standupDevServerUnread = "unread"

	// standupAgain is how every stopped report ends: the call is idempotent.
	standupAgain = "then call zerops_standup again — it continues from here and skips what is done."
)

// standupResponse is zerops_standup's result.
type standupResponse struct {
	StandUp   string           `json:"standUp"`
	GroupRepo string           `json:"groupRepo"`
	Tier      string           `json:"tier"`
	Message   string           `json:"message"`
	Services  []standupService `json:"services"`
	Next      string           `json:"next"`
	// SetupChanges are the Mate's setup changes pooled parts were built
	// from while their repository's main lacks the parts' setups (B-10).
	SetupChanges []standupSetupChange    `json:"setupChanges,omitempty"`
	Envelope     *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// standupSetupChange is a setup change pooled parts were built from: its
// repository, number and branch.
type standupSetupChange struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	Branch     string `json:"branch"`
}

// standupService is one service of the tier after the stand-up.
type standupService struct {
	Hostname   string `json:"hostname"`
	Role       string `json:"role"`
	Pair       string `json:"pair,omitempty"`
	Repository string `json:"repository,omitempty"`
	Setup      string `json:"setup,omitempty"`
	// Status is the platform's, for a service the stand-up leaves as it is.
	Status    string            `json:"status,omitempty"`
	Adopted   string            `json:"adopted,omitempty"`
	Wired     string            `json:"wired,omitempty"`
	Failed    string            `json:"failed,omitempty"`
	Deploy    *standupDeploy    `json:"deploy,omitempty"`
	DevServer *standupDevServer `json:"devServer,omitempty"`
	// Containers is what holding the pair's dev services at one container
	// changed, on the dev half's entry (docs/spec-workflows.md §8 O7).
	Containers string `json:"containers,omitempty"`
	// CodeVolume is a variant-B dev half's code volume: filled once, and
	// every dev service's supervisor reloaded.
	CodeVolume *standupCodeVolume `json:"codeVolume,omitempty"`
	// Verdict is a pooled part's pool or stage's row of the verdict.
	Verdict *mate.StandupRow `json:"verdict,omitempty"`
	Next    string           `json:"next"`
}

// buildStandupResponse is the report: the pairs, dev half, further dev
// services, then every stage, in the order they were deployed, a pooled
// part's pool and stages each with its verdict row, then every service the
// stand-up left as it is.
func buildStandupResponse(src standupSource, pairs []*standupPair, live map[string]*platform.ServiceStack, pooled pooledOutcome) standupResponse {
	resp := standupResponse{
		GroupRepo: src.groupRepo,
		Tier:      hq.RecipeTierPaths[hq.RecipeTierMate] + "@" + hqBase,
	}
	rows := map[string]mate.StandupRow{}
	for _, r := range pooled.verdict.Rows {
		rows[r.Hostname] = r
	}
	resp.SetupChanges = setupChangesOf(pooled)
	stood, devs, queued, pools := 0, 0, 0, 0
	names := make([]string, 0, len(pairs))
	for _, sp := range pairs {
		names = append(names, sp.pair.Dev.Hostname+"→"+strings.Join(stageHostnames(sp.pair), "+"))
		if sp.pair.DevPool {
			pools++
			resp.Services = append(resp.Services, standupPooledService(sp, sp.pair.Dev.Hostname, standupRoleDevPool, sp.pair.Dev.Setup, rows))
			for _, st := range sp.pair.Stages {
				resp.Services = append(resp.Services, standupPooledService(sp, st.Hostname, standupRoleStage, st.Setup, rows))
			}
			continue
		}
		resp.Services = append(resp.Services, standupDevService(sp))
		if cv := sp.codeVolume; cv != nil {
			for _, ds := range cv.devServices {
				resp.Services = append(resp.Services, standupFurtherDevService(sp, ds))
			}
		}
		for _, st := range sp.stages {
			resp.Services = append(resp.Services, standupStageService(sp, st))
		}
		switch {
		case sp.stoodUp():
			stood++
		case sp.stagesQueued():
			queued++
		}
		if sp.devStands() {
			devs++
		}
	}
	for _, s := range src.tier.Skipped {
		resp.Services = append(resp.Services, standupSkippedService(s, live[s.Hostname]))
	}

	containers := len(pairs) - pools
	switch {
	case containers == 0:
		resp.StandUp = string(pooled.verdict.Headline)
		resp.Next = standupPooledNext(pooled)
	case stood == containers:
		resp.StandUp = standupReady
		resp.Next = "Every pair stands: each dev half and each part's stage run main's code. " +
			"Start each dev half's dev server as its next step says if it is not running yet and verify. " + standupDraftReady + " " +
			"Nothing was committed, pushed or proposed."
	case devs == containers && stood+queued == containers:
		resp.StandUp = standupDevelopment
		resp.Next = standupDevelopmentNext
	case devs == 0 && stood == 0:
		resp.StandUp = standupFailed
		resp.Next = standupStoppedNext(stood, containers, queued)
	default:
		resp.StandUp = standupPartial
		resp.Next = standupStoppedNext(stood, containers, queued)
	}
	if containers > 0 && pools > 0 {
		if resp.StandUp == standupReady && pooled.verdict.Headline != mate.HeadlineDone {
			resp.StandUp = standupPartial
		}
		resp.Next += " For the parts whose dev half is a dev pool: " + standupPooledNext(pooled)
	}
	if containers == 0 && pools > 0 {
		resp.Message = standupPooledMessage(pooled)
	} else {
		resp.Message = fmt.Sprintf("%d of %d pairs stand and %d of %d dev halves run, from %s's %s (%s).",
			stood, containers, devs, containers, src.groupRepo, hq.RecipeTierPaths[hq.RecipeTierMate], strings.Join(names, ", "))
		if pools > 0 {
			resp.Message += fmt.Sprintf(" The %d pooled parts' verdict is %s.", pools, pooled.verdict.Headline)
			for repo, commit := range pooled.main {
				if pooled.built[repo] {
					resp.Message += builtWords(repo, commit, pooled.setup[repo])
				} else {
					resp.Message += fmt.Sprintf(" %s's main is at %s; nothing was built.", repo, shortCommit(commit))
				}
			}
		}
	}
	return resp
}

// standupRowWords gives the failed row's state and explanation.
func standupRowWords(row *mate.StandupRow) string {
	words := fmt.Sprintf("%s %s", row.Hostname, row.State)
	if row.Class != "" {
		words += " (" + string(row.Class) + ")"
	}
	if row.Cause != "" {
		words += ": " + row.Cause
	}
	return words
}

// standupPooledMessage reports only the pooled verdict and repository heads.
func standupPooledMessage(pooled pooledOutcome) string {
	var message strings.Builder
	fmt.Fprintf(&message, "The pooled parts' verdict is %s.", pooled.verdict.Headline)
	for i := range pooled.verdict.Rows {
		row := &pooled.verdict.Rows[i]
		if row.State != mate.RowDone {
			fmt.Fprintf(&message, " %s.", strings.TrimSuffix(standupRowWords(row), "."))
		}
	}
	repos := make([]string, 0, len(pooled.main))
	for repo := range pooled.main {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	for _, repo := range repos {
		commit := pooled.main[repo]
		if pooled.built[repo] {
			message.WriteString(builtWords(repo, commit, pooled.setup[repo]))
		} else {
			fmt.Fprintf(&message, " %s's main is at %s; nothing was built.", repo, shortCommit(commit))
		}
	}
	return message.String()
}

// standupPooledService is a pooled part's pool or stage after the stand-up:
// its verdict row, whose next step is the service's.
func standupPooledService(sp *standupPair, host, role, setup string, rows map[string]mate.StandupRow) standupService {
	s := standupService{
		Hostname: host, Role: role, Repository: sp.repository, Setup: setup,
		Adopted: sp.adopted, Wired: sp.wired,
	}
	if host == sp.pair.Dev.Hostname {
		s.Pair = strings.Join(stageHostnames(sp.pair), "+")
	} else {
		s.Pair = sp.pair.Dev.Hostname
	}
	if row, ok := rows[host]; ok {
		s.Verdict, s.Next = &row, row.Next
	}
	return s
}

// standupPooledNext is the model's way on for the pooled parts, by the
// verdict's headline, and where main moved during the run (F13).
func standupPooledNext(pooled pooledOutcome) string {
	var next string
	switch pooled.verdict.Headline {
	case mate.HeadlineDone:
		next = "Every pooled part's pool and stages run main. " +
			"The person tries a draft in Mate once its dev server is running and verified. " +
			"Work on a part goes through zerops_workflow action=\"start\" workflow=\"develop\" intent=\"<what this task changes>\" scope=[\"<pool>\"], each branch in a lease of its own."
	case mate.HeadlineReady:
		next = "The pools are ready to work and lease; a stage is not built — its verdict row says why and its next step how to fix it. " +
			"The person tries a draft in Mate after its dev server is running."
	case mate.HeadlineBuilding, mate.HeadlineFailed:
		next = "Each pooled service's verdict row names its state, the cause in the source's words and its next step; " +
			"zerops_standup continues from there and never builds twice."
	}
	for repo, head := range pooled.ahead {
		ahead := hqBase
		if pooled.setup[repo] > 0 {
			ahead = "setup change #" + strconv.Itoa(pooled.setup[repo])
		}
		next += fmt.Sprintf(" %s's %s is at %s, ahead of what was built (%s).",
			repo, ahead, shortCommit(head), shortCommit(pooled.main[repo]))
	}
	for _, c := range setupChangesOf(pooled) {
		next += " " + setupChangeNext(c)
	}
	return next
}

// builtWords says what a repository's pooled parts were built at: main's
// head, or the head of the setup change built in its place.
func builtWords(repo, commit string, setup int) string {
	if setup > 0 {
		return fmt.Sprintf(" %s was built at %s, the head of setup change #%d, because its main lacks the parts' setups.", repo, shortCommit(commit), setup)
	}
	return fmt.Sprintf(" %s was built at %s.", repo, shortCommit(commit))
}

// setupChangesOf are the setup changes the pooled outcome built from, by
// repository.
func setupChangesOf(pooled pooledOutcome) []standupSetupChange {
	repos := make([]string, 0, len(pooled.setup))
	for repo := range pooled.setup {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	out := make([]standupSetupChange, 0, len(repos))
	for _, repo := range repos {
		out = append(out, standupSetupChange{Repository: repo, Number: pooled.setup[repo], Branch: ops.SetupBranch})
	}
	return out
}

// setupChangeNext is the agent's way on with a setup change the parts run:
// it is the first work, merged before any other, for a branch cut from main
// before then lacks the setups.
func setupChangeNext(c standupSetupChange) string {
	return fmt.Sprintf("%s's parts run setup change #%d (branch %q), which adds the setups its main lacks; main holds them once the person accepts and merges #%d in Mate. "+
		"Work on it first: lease branch %q, start the part's dev server and verify it, describe the change and hand it over. "+
		"Start other work only once #%d is merged: a branch cut from main before then lacks the setups. "+
		"Tell the person what #%d adds in plain words; never hand them a file in this container or a command to run.",
		c.Repository, c.Number, c.Branch, c.Number, c.Branch, c.Number, c.Number)
}

// standupCallAgain is the next step of a half the call left undecided.
const standupCallAgain = "Call zerops_standup again."

const standupDraftReady = "Once the draft is ready, tell the person they can open it in Mate."

// standupDevelopmentNext is the model's way on once every dev half stands and
// the stages are queued: development first, then the stages on a second call.
const standupDevelopmentNext = "Every dev half runs main's code; the stages are queued. " +
	"Start each dev half's dev server with zerops_dev_server as its next step says and verify it. " + standupDraftReady + " " +
	"Then call zerops_standup again in this turn: it builds each part's stage from main, after its dev half and what its build reads, and waits for them. " +
	"Until that call the stages wait for their first deploy (READY_TO_DEPLOY), which breaks nothing. Nothing was committed, pushed or proposed."

// standupStoppedNext is the model's way on from a stand-up that stopped short:
// zcp's own tools, from each service's next step, and the stand-up again once
// a cause is fixed.
func standupStoppedNext(stood, pairs, queued int) string {
	next := fmt.Sprintf("The stand-up stopped short: %d of %d pairs stand. Carry on in this turn with zcp's own tools — each service's next step names the call "+
		"(adopt by hand: zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\"; deploy: zerops_deploy_batch; dev servers: zerops_dev_server). "+
		"Once a cause is fixed, zerops_standup continues from where it stopped and skips what is done.", stood, pairs)
	if stood > 0 || queued > 0 {
		next += " For the dev halves that run, start each dev server as its next step says."
	}
	if queued > 0 {
		next += " The stages marked queued build on the next zerops_standup call."
	}
	return next
}

func standupDevService(sp *standupPair) standupService {
	p := sp.pair
	s := standupService{
		Hostname: p.Dev.Hostname, Role: standupRoleDev, Pair: p.FirstStage().Hostname,
		Repository: sp.repository, Setup: p.Dev.Setup,
		Adopted: sp.adopted, Containers: strings.Join(sp.containers, " "), Wired: sp.wired, Failed: sp.failed,
		Deploy: sp.devDeploy, DevServer: sp.devServer, CodeVolume: sp.codeVolume,
	}
	switch d := sp.devDeploy; {
	case sp.failed != "":
		s.Next = sp.next
	case d == nil:
		s.Next = standupCallAgain
	case d.running():
		s.Next = standupDevServerNext(p.Dev.Hostname, p.Dev.Setup, sp.devServer)
	default:
		s.Next = standupDeployNext(d, p.Dev.Hostname, fmt.Sprintf("zerops_deploy targetService=%q setup=%q", p.Dev.Hostname, p.Dev.Setup))
	}
	return s
}

func standupStageService(sp *standupPair, st *standupStage) standupService {
	p := sp.pair
	stage := st.rt
	s := standupService{
		Hostname: stage.Hostname, Role: standupRoleStage, Pair: p.Dev.Hostname,
		Repository: sp.repository, Setup: stage.Setup, Adopted: sp.adopted,
		Deploy: st.deploy,
	}
	byHand := fmt.Sprintf("zerops_deploy sourceService=%q targetService=%q setup=%q", p.Dev.Hostname, stage.Hostname, stage.Setup)
	switch d := st.deploy; {
	case sp.failed != "" && sp.failedHost == stage.Hostname:
		s.Failed = sp.failed
		s.Next = sp.next
	case sp.failed != "":
		s.Deploy = &standupDeploy{Status: standupNotDeployed, Reason: p.Dev.Hostname + " did not stand up, and the stage is built from it"}
		s.Next = sp.next
	case d == nil:
		s.Next = standupCallAgain
	case d.running():
		s.Next = fmt.Sprintf("Verify it: zerops_verify serviceHostname=%q. It is the part's stage running main", stage.Hostname)
		if d.URL != "" {
			s.Next += ", at " + d.URL
		}
		s.Next += "."
	default:
		s.Next = standupDeployNext(d, stage.Hostname, byHand)
	}
	return s
}

// standupDeployNext is the next step for a half that does not run code.
func standupDeployNext(d *standupDeploy, hostname, byHand string) string {
	switch d.Status {
	case standupQueued:
		return fmt.Sprintf("It is queued: %s. Until then it waits for its first deploy (READY_TO_DEPLOY). Or deploy it by hand: %s.", d.Reason, byHand)
	case standupInFlight:
		return fmt.Sprintf("Wait for its build: zerops_process action=\"wait\" service=%q, %s", hostname, standupAgain)
	case standupDeployFailed:
		fix := "Read the reason and the logs above, fix the cause in the dev half's checkout"
		if d.Failure != nil && d.Failure.SuggestedAction != "" {
			fix = d.Failure.SuggestedAction + " Fix the cause in the dev half's checkout"
		} else if d.next != "" {
			fix = d.next + " Fix the cause in the dev half's checkout"
		}
		return fmt.Sprintf("%s, %s Or deploy it by hand: %s.", fix, standupAgain, byHand)
	default:
		return fmt.Sprintf("It waits: %s. Once that stands, %s Or deploy it by hand: %s.", d.Reason, standupAgain, byHand)
	}
}

// standupDevServerNext is a running dev half's next step: its dev server.
func standupDevServerNext(hostname, setup string, ds *standupDevServer) string {
	verify := fmt.Sprintf("zerops_verify serviceHostname=%q", hostname)
	if ds == nil {
		return "Verify it: " + verify + "."
	}
	switch ds.State {
	case standupDevServerRunning:
		return "Its supervisor runs the dev server; verify it: " + verify + "."
	case standupDevServerDown:
		return fmt.Sprintf("The dev server its supervisor runs did not come up (%s): fix the cause, then zerops_dev_server action=\"restart\" hostname=%q, then %s.", ds.Why, hostname, verify)
	case standupDevServerUnread:
		return fmt.Sprintf("zcp could not read its dev servers (%s): zerops_dev_server action=\"status\" hostname=%q says whether one runs; start it if none does, then %s.", ds.Why, hostname, verify)
	}
	port := "<the port it listens on>"
	if ds.Port > 0 {
		port = fmt.Sprint(ds.Port)
	}
	return fmt.Sprintf("Start its dev server: zerops_dev_server action=\"start\" hostname=%q command=\"<the repository's dev command>\" port=%s — "+
		"no dev command is recorded where zcp reads it, so take it from the repository (its package.json scripts, the comments beside the %s setup in zerops.yaml). Then %s.",
		hostname, port, setup, verify)
}

// standupFurtherDevService is a further dev service of a variant-B pair: its
// own dev setup deployed from the dev half's checkout.
func standupFurtherDevService(sp *standupPair, ds *standupDevServiceRun) standupService {
	dev := sp.pair.Dev.Hostname
	s := standupService{
		Hostname: ds.ref.Hostname, Role: standupRoleDev, Pair: dev,
		Repository: sp.repository, Setup: ds.ref.SetupName,
		Deploy: ds.deploy,
	}
	switch d := ds.deploy; {
	case sp.failed != "":
		s.Deploy = &standupDeploy{Status: standupNotDeployed, Reason: dev + " did not stand up, and its dev setup is deployed from it"}
		s.Next = sp.next
	case d == nil:
		s.Next = standupCallAgain
	case d.running():
		s.Next = fmt.Sprintf("Its dev servers run from the code volume %s by its supervisor; read them with zerops_dev_server action=\"status\" hostname=%q.", sp.codeVolume.volume.Hostname, ds.ref.Hostname)
	default:
		s.Next = standupDeployNext(d, ds.ref.Hostname, fmt.Sprintf("zerops_deploy sourceService=%q targetService=%q setup=%q workingDir=%q", dev, ds.ref.Hostname, ds.ref.SetupName, ops.DefaultWorkingDir))
	}
	return s
}

// standupSkippedService is a service of the tier the stand-up leaves as it is.
func standupSkippedService(s workflow.MateTierSkip, svc *platform.ServiceStack) standupService {
	out := standupService{Hostname: s.Hostname, Status: "not in this project"}
	if svc != nil {
		out.Status = svc.Status.String()
	}
	switch s.Reason {
	case workflow.MateTierSkipManaged:
		out.Role = standupRoleManaged
		out.Next = "Nothing to stand up: the platform created it at import, and the pairs reach it through its variables."
	case workflow.MateTierSkipPlatformBuild:
		out.Role = standupRolePlatformBuild
		out.Next = "Nothing to stand up: the platform builds it at import from " + s.Source + "."
		if svc == nil || !svc.IsLive() {
			out.Next += fmt.Sprintf(" It is %s — read what happened with zerops_events serviceHostname=%q.", out.Status, s.Hostname)
		}
	case workflow.MateTierSkipNoRepository, workflow.MateTierSkipForeign, workflow.MateTierSkipUnpaired:
		out.Role = standupRoleNotStoodUp
		out.Failed = standupSkipReason(s)
		out.Next = "The stand-up leaves it as it is. If the task needs it, adopt it by hand: zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\"."
	case workflow.MateTierSkipPool:
		out.Role = standupRoleNotStoodUp
		out.Failed = standupSkipReason(s)
		out.Next = "The stand-up leaves it as it is: a Swarm pool is no runtime to adopt. Leave it to the app that calls its orchestrator; if it is a part's dev pool, its stage must be named like it in the recipe (`apipool` beside `apistage`)."
	}
	return out
}

// standupSkipReason says why a service of the tier is no pair to stand up.
func standupSkipReason(s workflow.MateTierSkip) string {
	switch s.Reason {
	case workflow.MateTierSkipNoRepository:
		return "the tier names no repository for it, so there is no code to stand it up from"
	case workflow.MateTierSkipForeign:
		return "it builds from " + s.Source + ", a repository of another application than this Mate's, which HQ neither gives nor joins it"
	case workflow.MateTierSkipUnpaired:
		return "it builds from " + s.Source + " with no partner by zcp's naming — a stage half ends in `stage`, and its dev half is the repository's other runtime, the one named like it, or its part's dev pool named like it (`apistage` → `apipool`)"
	case workflow.MateTierSkipPool:
		return "it is a Swarm pool no stage of the tier pairs with — a part's dev pool is named like its stage (`apistage` → `apipool`), and a pool no stage takes is infrastructure an app uses"
	case workflow.MateTierSkipManaged, workflow.MateTierSkipPlatformBuild:
	}
	return string(s.Reason)
}
