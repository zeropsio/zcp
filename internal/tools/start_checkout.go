package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// startCheckoutsDir holds, beside zcp's state, one record per repository whose
// start gave the agent a checkout that no lease has taken in yet.
const startCheckoutsDir = "start-checkouts"

// startCheckout is that record: the checkout, the pools it is for and the
// conversation that writes in it.
type startCheckout struct {
	Repository string   `json:"repository"`
	AppID      string   `json:"appId"`
	Pools      []string `json:"pools"`
	Path       string   `json:"path"`
	Serving    string   `json:"serving,omitempty"`
	PID        int      `json:"pid"`
	Start      string   `json:"start,omitempty"`
}

func (c startCheckout) file(stateDir string) string {
	return filepath.Join(stateDir, startCheckoutsDir, c.Repository+".json")
}

func (c startCheckout) keep(stateDir string) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	path := c.file(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// mine is whether this conversation writes in the checkout: its serving file
// outlives its zcp. Without one the process does, or nobody any more.
func (c startCheckout) mine() bool {
	if own := os.Getenv(servingFileEnv); own != "" || c.Serving != "" {
		return own == c.Serving
	}
	return c.PID == os.Getpid() || !workflow.ProcessAlive(c.PID, c.Start)
}

// of is whether the checkout is of one of pools.
func (c startCheckout) of(pools []string) bool {
	return slices.ContainsFunc(c.Pools, func(p string) bool { return slices.Contains(pools, p) })
}

// stay says that a call which took nothing left the files alone.
func (c startCheckout) stay() string {
	return "What you wrote stays in " + c.Path + "."
}

// startCheckoutFor is this conversation's checkout for one of pools. A record
// whose checkout is gone, or leads to a lease already, goes.
func startCheckoutFor(stateDir string, pools []string) (startCheckout, bool) {
	paths, _ := filepath.Glob(filepath.Join(stateDir, startCheckoutsDir, "*.json"))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		var c startCheckout
		if err != nil || json.Unmarshal(raw, &c) != nil || !c.mine() ||
			!c.of(pools) {
			continue
		}
		info, err := os.Lstat(c.Path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			_ = os.Remove(path)
			continue
		}
		return c, true
	}
	return startCheckout{}, false
}

// handedStart is a start that answered while its containers are made: early is
// that answer, and call brings its end, which the agent is told once.
type handedStart struct {
	call  *handedCall
	files startCheckout
	early startedEarly
	told  atomic.Bool
}

// startedEarly is the answer of a start whose repository and services exist
// and whose containers do not yet.
type startedEarly struct {
	Kind        workflow.BootstrapResponseKind `json:"kind"`
	SessionID   string                         `json:"sessionId"`
	Intent      string                         `json:"intent"`
	Progress    workflow.BootstrapProgress     `json:"progress"`
	HandedBack  bool                           `json:"handedBack"`
	Processes   []ops.StartedProcess           `json:"processes"`
	Checkout    string                         `json:"checkout"`
	Message     string                         `json:"message"`
	NextActions string                         `json:"nextActions"`
}

func (s *handedStart) tell() bool { return s.told.CompareAndSwap(false, true) }

func (s *handedStart) failed() bool { return s.call.answer == nil || s.call.answer.IsError }

// end is the start's own last answer; a failed one names the bootstrap that
// failed and where the files are.
func (s *handedStart) end() json.RawMessage {
	text := answerText(s.call.answer)
	if !s.failed() {
		return text
	}
	return withFields(text, s.files.stay(), map[string]any{"start": map[string]any{"sessionId": s.early.SessionID, "failed": true}})
}

// withFields adds fields to an answer that is an object, and said to its
// suggestion.
func withFields(answer json.RawMessage, said string, fields map[string]any) json.RawMessage {
	var object map[string]any
	if json.Unmarshal(answer, &object) != nil || object == nil {
		object = map[string]any{"error": strings.Trim(string(answer), "\"")}
	}
	maps.Copy(object, fields)
	suggestion, _ := object["suggestion"].(string)
	object["suggestion"] = strings.TrimSpace(suggestion + " " + said)
	raw, err := json.Marshal(object)
	if err != nil {
		return answer
	}
	return raw
}

// handOver answers a new app's start once its repository and services exist,
// with a checkout to write the app in, while the call goes on to the
// containers. A start that brings in code, rides on a Draft or whose PHP needs
// its container to begin answers at its end, as does one whose checkout cannot
// be made.
func (b *pooledBirth) handOver(ctx context.Context, hqc hq.Client, appID, repository string, parts []pooledPlanPart, processes []ops.ImportProcessOutput) {
	call, handed := ctx.Value(handedCallKey{}).(*handedCall)
	if !handed || !ops.CanHandOver(ctx) || !b.seeded || b.draft != nil || b.status == nil || len(processes) == 0 ||
		slices.ContainsFunc(parts, func(p pooledPlanPart) bool { return strings.Contains(p.devType, "php") }) {
		return
	}
	status, err := b.status()
	if err != nil {
		return
	}
	calls, stateDir := handedCallsOf(ctx), b.d.batch.stateDir
	files := startCheckout{
		Repository: repository, AppID: appID, Path: filepath.Join(calls.codeBase(), repository+ops.StartCheckoutSuffix),
		Serving: os.Getenv(servingFileEnv), PID: os.Getpid(), Start: workflow.CurrentProcessStartTime(),
	}
	var setups []string
	var stages []topology.StageRef
	types := map[string]string{}
	for _, p := range parts {
		stages = append(stages, topology.StageRef{Hostname: p.stage, SetupName: p.part})
		types[p.stage] = p.stageType
		files.Pools = append(files.Pools, p.pool)
		setups = append(setups, p.part, p.pool)
	}
	checkout, err := hqc.OpenCheckout(appID, repository, files.Path)
	if err == nil {
		err = checkout.Clone(ctx, ops.DeployGitIdentity.Name, ops.DeployGitIdentity.Email)
	}
	if err != nil {
		b.progress.say(fmt.Sprintf("no checkout to write in meanwhile: %v", err))
		return
	}
	drop := func() {
		_ = os.RemoveAll(files.Path)
		_ = os.Remove(files.file(stateDir))
	}
	if err := files.keep(stateDir); err != nil {
		b.progress.say(fmt.Sprintf("no checkout to write in meanwhile: %v", err))
		drop()
		return
	}
	goWords := ""
	if slices.ContainsFunc(parts, func(p pooledPlanPart) bool { return ops.IsGoType(p.devType) }) {
		goWords = goToolchainWords(b.goRelease(ctx))
	}
	// The app is written before the acquire that says what the containers note
	// asks of its code.
	var notes containersNotes
	notes.read(b.setups, stages, func(hostname string) string { return types[hostname] })
	started := make([]ops.StartedProcess, 0, len(processes))
	for _, p := range processes {
		started = append(started, ops.StartedProcess{ProcessID: p.ProcessID, Action: p.ActionName, Status: p.Status, Service: p.Service})
	}
	s := &handedStart{call: call, files: files, early: startedEarly{
		Kind: status.Kind, SessionID: status.SessionID, Intent: status.Intent, Progress: status.Progress,
		HandedBack: true, Processes: started, Checkout: files.Path,
		Message:     joinNext(fmt.Sprintf("The repository %q and its services exist, and Zerops is making the containers; this start goes on by itself. %s is a checkout of the repository: write the whole app there now. Its zerops.yaml holds the setups %s: keep their names and fill them in for the app.", repository, files.Path, strings.Join(setups, ", ")), joinNext(goWords, notes.words())),
		NextActions: fmt.Sprintf("Read zerops_knowledge uri=\"zerops://themes/dev-servers\" and uri=\"zerops://atoms/develop-dev-pool-mate\", then write the app in %s. Install, build and run nothing there: that is the container's. acquire installs what a package.json or a go.mod names before the dev servers start; for other dependencies declare the command as prepare in .zcp/dev-servers.json. Work that has to run first, a generator say, waits for the container: then acquire at once. When the app is written, call zerops_workflow action=\"start\" workflow=\"develop\" and zerops_lease action=\"acquire\" pools=[\"%s\"] branch=\"<your branch>\": they wait for the containers, and acquire brings your files in and says how this start ended.", files.Path, strings.Join(files.Pools, "\", \"")),
	}}
	calls.start.Store(s)
	if !ops.HandOver(ctx, s.early, started...) {
		calls.start.CompareAndSwap(s, nil)
		drop()
	}
}

// goToolchainWords names the Go release a pool container compiles while the
// app is written (docs/spec-workflows.md §8 DP-48), "" when it was not read.
func goToolchainWords(release string) string {
	if release == "" {
		return ""
	}
	return fmt.Sprintf("Go: write the line `toolchain %s` under the go line of go.mod from the start. The container compiles the standard library of that release while you write. With another release, or when the line is added later, the first run compiles it again, which takes a minute or more.", release)
}

// codeBase is the directory checkouts and mounts are in.
func (h *HandedCalls) codeBase() string { return cmp.Or(h.CodeBase, "/var/www") }

// startGoesOn is the answer of a call that waits for a start and was let go
// before its end.
type startGoesOn struct {
	Message     string `json:"message"`
	NextActions string `json:"nextActions"`
}

// heldByStart holds a call until the start this process handed over ended, and
// answers it in the call's place when the person writes meanwhile, or with the
// start's failure, once. nil lets the call run.
func (h *HandedCalls) heldByStart(ctx context.Context, what string) *mcp.CallToolResult {
	s := h.start.Load()
	if s == nil {
		return nil
	}
	if !s.call.over() {
		wait, end := h.holdWait(ctx, []string{what + " waits for " + s.early.SessionID})
		defer end()
		select {
		case <-s.call.done:
		case <-wait.Done():
			answer := startGoesOn{Message: "Zerops is still making the containers; the start goes on by itself.", NextActions: "Send this same call again."}
			if errors.Is(context.Cause(wait), errPersonWrote) {
				answer = startGoesOn{Message: "The person wrote during this call; the start goes on by itself.", NextActions: answerFirst + "send this same call again."}
			}
			return jsonResult(answer)
		}
	}
	if s.failed() && s.tell() {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(s.end())}}}
	}
	return nil
}

// workflowHeldByStart is heldByStart for zerops_workflow: a status answers what
// the start said and how far its builds are, and a start sent again takes the ended one's place.
func workflowHeldByStart(ctx context.Context, client ops.ProcessGetter, input WorkflowInput, rt runtime.Info) *mcp.CallToolResult {
	h := handedCallsOf(ctx)
	s := h.start.Load()
	if s == nil {
		return nil
	}
	switch over := s.call.over(); input.Action {
	case actionStatus:
		if !over {
			early := s.early
			if rows, _ := bootstrapStandupRows(ctx, client); rows != "" {
				early.Message = rows + "\n\n" + early.Message
			}
			return jsonResult(early)
		}
	case actionStart:
		if over && startsMatePlan(input, rt) {
			h.start.CompareAndSwap(s, nil)
			return nil
		}
	}
	return h.heldByStart(ctx, input.Action+" "+input.Workflow)
}

// startJoin is a checkout on its way into the lease an acquire takes.
type startJoin struct {
	files    startCheckout
	checkout *hq.Checkout
	branch   string
	head     string
	ahead    bool
}

// joinStart commits what the agent wrote while the containers were made and
// pushes it to branch, which the acquire then checks out. Whatever stops it is
// answered before a container is taken, with the files untouched. nil and nil
// is an acquire with nothing to bring in.
func joinStart(ctx context.Context, stateDir string, httpClient ops.HTTPDoer, rt runtime.Info, pools []string, branch string) (*startJoin, *mcp.CallToolResult) {
	calls := handedCallsOf(ctx)
	if s := calls.start.Load(); s != nil && s.files.of(pools) {
		if held := calls.heldByStart(ctx, "acquire"); held != nil {
			return nil, held
		}
	}
	files, found := startCheckoutFor(stateDir, pools)
	if !found || branch == "" || branch == hqBase {
		return nil, nil
	}
	refuse := func(code, message, next string) (*startJoin, *mcp.CallToolResult) {
		return nil, convertError(platform.NewPlatformError(code, message, "No container was taken. "+files.stay()+" "+next))
	}
	for _, pool := range files.Pools {
		if meta, err := workflow.FindServiceMeta(stateDir, pool); err != nil || meta == nil || !meta.IsComplete() {
			_, refused := refuse(platform.ErrPrerequisiteMissing, fmt.Sprintf("The start of %s did not end, so its containers are not ready.", strings.Join(files.Pools, ", ")),
				"Send the same start again: it goes on where it stopped. Then send this call again.")
			if end := calls.startEnd(); end != nil {
				refused.Content = []mcp.Content{&mcp.TextContent{Text: string(withFields(answerText(refused), "start says where it stopped.", map[string]any{"start": end}))}}
			}
			return nil, refused
		}
	}
	again := "Send the same call again."
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return refuse(platform.ErrPrerequisiteMissing, "HQ was not read, so the files could not go to the branch.", again)
	}
	checkout, err := hqc.OpenCheckout(files.AppID, files.Repository, files.Path)
	if err != nil {
		return refuse(platform.ErrAPIError, fmt.Sprintf("Could not name %s in HQ: %v.", files.Repository, err), again)
	}
	join := &startJoin{files: files, checkout: checkout, branch: branch}
	join.head, join.ahead, err = checkout.Save(ctx, "Write "+files.Repository)
	if nested := (*hq.NestedRepositoryError)(nil); errors.As(err, &nested) {
		return refuse(platform.ErrInvalidParameter, fmt.Sprintf("In %s, %v, so its files would be left behind.", files.Path, nested),
			"Keep the nested repository intact. Check it for local-only commits (git log --all --not --remotes) and stashes (git stash list). "+
				"If you cannot verify its history or .git points elsewhere, stop. "+
				"Move the whole repository outside the checkout, including .git. "+
				"Copy back only the intended files, then send the same call again.")
	}
	if err != nil {
		return refuse(platform.ErrAPIError, fmt.Sprintf("Could not commit %s: %v.", files.Path, err), "Put right what git names, then send the same call again.")
	}
	if join.ahead {
		switch err := checkout.Push(ctx, join.head, branch); {
		case errors.Is(err, hq.ErrBranchMoved):
			return refuse(platform.ErrInvalidParameter, fmt.Sprintf("The branch %q holds other commits in HQ.", branch), "Send the same call with a branch name of its own.")
		case err != nil:
			return refuse(platform.ErrAPIError, fmt.Sprintf("HQ did not take the files of %s: %v.", files.Path, err), afterPushStop(err.Error(), again))
		}
	}
	return join, nil
}

// refused is an acquire's own refusal that says where the files are.
func (j *startJoin) refused(result *mcp.CallToolResult) *mcp.CallToolResult {
	if j == nil {
		return result
	}
	return &mcp.CallToolResult{IsError: result.IsError, Content: []mcp.Content{&mcp.TextContent{Text: string(withFields(answerText(result), j.files.stay(), nil))}}}
}

// keptFilesNamed is how many files left out of the commit an answer names.
const keptFilesNamed = 8

// into puts the lease in the checkout's place, so a path the agent already
// used leads to the container, and says what came in and what did not.
func (j *startJoin) into(ctx context.Context, stateDir, base string, lease ops.LeaseView) string {
	if j == nil {
		return ""
	}
	mount, kept := filepath.Join(base, lease.Alias), j.files.Path+".left"
	said := fmt.Sprintf("What you wrote is in this lease: commit %s on %s, in HQ too.", shortCommit(j.head), j.branch)
	switch {
	case !j.ahead:
		said = "The checkout held nothing beyond main."
	case lease.Reused:
		said = fmt.Sprintf("What you wrote is commit %s on %s in HQ. This lease stood before it: bring it in with zcp git %s pull --ff-only.", shortCommit(j.head), j.branch, lease.Alias)
	}
	left, commits, err := j.checkout.Left(ctx, kept, j.head)
	if _, moved := os.Lstat(kept); moved != nil {
		return said + " Write on in " + mount + "."
	}
	if err := os.Symlink(mount, j.files.Path); err != nil {
		said += " Write on in " + mount + "."
	} else {
		said += fmt.Sprintf(" %s now leads to %s: write on there.", j.files.Path, mount)
	}
	_ = os.Remove(j.files.file(stateDir))
	switch {
	case err != nil:
		return said + fmt.Sprintf(" What the commit left out did not read; the old checkout is %s.", kept)
	case commits:
		said += fmt.Sprintf(" The old checkout holds a commit, a stash or a file only staged (git show refs/zcp/staged there) that did not go to HQ: %s keeps it.", kept)
	case len(left) == 0:
		_ = os.RemoveAll(kept)
	}
	if len(left) == 0 {
		return said
	}
	named := strings.Join(left[:min(len(left), keptFilesNamed)], ", ")
	if more := len(left) - keptFilesNamed; more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	return said + fmt.Sprintf(" No commit took %s: %s keeps them.", named, kept)
}

// startEnd is the end of the start this process handed over, once and without
// its envelope, for the acquire that waited for it.
func (h *HandedCalls) startEnd() json.RawMessage {
	s := h.start.Load()
	if s == nil || !s.call.over() || !s.tell() {
		return nil
	}
	var end map[string]json.RawMessage
	if json.Unmarshal(s.end(), &end) != nil {
		return nil
	}
	delete(end, "envelope")
	raw, err := json.Marshal(end)
	if err != nil {
		return nil
	}
	return raw
}
