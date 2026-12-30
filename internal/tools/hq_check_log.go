package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// CheckLogInput names a change and, optionally, the check and lines to read.
type CheckLogInput struct {
	Repo   string  `json:"repo"            jsonschema:"Repository name as shown by status and the notice: whose checks to read; each repository's of the change when empty."`
	Change int     `json:"change"          jsonschema:"The change's number."`
	Check  *int64  `json:"check,omitempty" jsonschema:"GitHub check run id; omit to list failing checks."`
	Setup  string  `json:"setup,omitempty" jsonschema:"Preview build setup; omit to list failing checks."`
	From   *int64  `json:"from,omitempty"  jsonschema:"First log line, numbered from 1."`
	To     *int64  `json:"to,omitempty"    jsonschema:"Last log line, inclusive."`
	Match  *string `json:"match,omitempty" jsonschema:"RE2 pattern selecting log lines."`

	ExpectedHead string `json:"expectedHead,omitempty" jsonschema:"Commit from a repair notice, whole or abbreviated. Refuses if the selected log or failed Preview build is of another commit."`
}

// RegisterCheckLog lets a Mate read its own change's checks through HQ.
func RegisterCheckLog(srv *mcp.Server, httpClient hq.Doer, rt runtime.Info, platformClient platform.Client, logFetcher platform.LogFetcher, projectID string) {
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	if _, ok := openHQ(httpClient, rt); !ok {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_check_log",
		Description: "Read failing GitHub checks and Preview build parts on your open or merged change; a merged one's GitHub checks are those of its commit on main. Without check or setup, list both; with check, read its GitHub log; with setup, read that Preview build's platform log or health observation; from..to and match select a log's lines.",
		Annotations: &mcp.ToolAnnotations{Title: "Read failing checks and logs", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CheckLogInput) (*mcp.CallToolResult, any, error) {
		if in.ExpectedHead != "" && !topology.IsCommitRef(in.ExpectedHead) {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"expectedHead must be a Git commit ID, whole or abbreviated to at least 7 hex digits.", "Use the commit named by the repair notice.")), nil, nil
		}
		if in.Check != nil && in.Setup != "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, "Choose either `check` or `setup`.", "")), nil, nil
		}
		pick, err := logPickOf(in)
		if err != nil {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, fmt.Sprintf("`match` is no RE2 pattern: %v.", err), "")), nil, nil
		}
		client, ok := openHQ(httpClient, rt)
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "GitHub or HQ did not answer; nothing to fix on your side, ask again later.", "")), nil, nil
		}
		client = client.Once().Bounded(3*time.Second, 10*time.Second)
		var log *hq.CheckLogAnswer
		if in.Check != nil {
			answer, err := client.CheckLog(ctx, in.Change, in.Repo, *in.Check, hq.CheckLogQuery{From: in.From, To: in.To, Match: in.Match})
			if err != nil {
				return convertError(causedError(err, platform.ErrAPIError, checkLogRefusal(in.Change, err), "")), nil, nil
			}
			log = &answer
		}
		// Read the failed Preview build from HQ in this call, after the log,
		// rather than from the Mate state.
		checks, err := client.FailingChecks(ctx, in.Change)
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, checkLogRefusal(in.Change, err), "")), nil, nil
		}
		if refusal := checkLogHeadRefusal(in.Repo, in.ExpectedHead, checks, log); refusal != nil {
			return convertError(refusal), nil, nil
		}
		var change *hq.MateChange
		if log == nil {
			change = heardChange(client, in.Change)
		}
		if in.Setup != "" {
			return textResult(reviewBuildLog(ctx, platformClient, logFetcher, projectID, in.Setup, checks, change, pick)), nil, nil
		}
		text := checkLogText(in.Repo, in.Change, checks, change, log)
		if change != nil {
			text += currentBuildWords(change.PreviewBuild, checks.PreviewBuild)
		}
		return textResult(text), nil, nil
	})
}

// checkLogHeadRefusal refuses a read for a repair of expected, a commit of
// repo, once what it reads ran another commit: the GitHub log's run, or else
// HQ's failed Preview build in repo. HQ's accepted head is never the commit
// a failed Accept built, so it plays no part.
func checkLogHeadRefusal(repo, expected string, checks hq.ChecksAnswer, log *hq.CheckLogAnswer) *platform.PlatformError {
	if expected == "" {
		return nil
	}
	if log != nil {
		if log.Head == nil || !topology.NamesCommit(*log.Head, expected) {
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("The repair addresses commit %s. The selected log is for commit %s.", expected, checkLogValue(log.Head)),
				"Read the current checks for this draft before acting on the notice.")
		}
		return nil
	}
	asked := checks.Asked(repo)
	repos := make([]string, 0, len(asked))
	var built []string
	for _, in := range asked {
		repos = append(repos, in.Repo)
		if checks.PreviewBuild == nil {
			continue
		}
		if r, ok := checks.PreviewBuild.In(in.Repo); ok {
			if topology.NamesCommit(r.Head, expected) {
				return nil
			}
			if r.Head != "" {
				built = append(built, fmt.Sprintf("commit %s in %s", r.Head, r.Repo))
			}
		}
	}
	if len(built) == 0 {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The repair addresses commit %s. HQ holds no failed Preview build in %s: no check of this Draft failed there.", expected, reposList(repos)),
			"Read the draft's current standing before acting on the notice.")
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("The repair addresses commit %s. The failed Preview build covered %s.", expected, reposList(built)),
		"Read the draft's current standing before acting on the notice.")
}

const readinessRepairWords = "Repair the app in the Draft. Verify its configured readiness check there with the same method, path and port. Ask the person before changing the check. Follow their deployment instructions. The failed Preview build gives no permission to deploy. Read zerops_knowledge uri=\"zerops://atoms/develop-mate-accept\" for the repair steps."

// acceptAgainWords tell the Mate how a failed build of an accepted change
// runs again: the Draft's dev copies outlast a build that did not pass
// (docs/spec-workflows.md §8 DP-34), so the repair goes into them; the
// failure keeps the Accept, so the repair's handover builds again with no
// person's press until the third failed build in a row
// (zeropsio/mate-hq:spec/changes.md, A failed build keeps the Accept); HQ
// builds a revision once, so a cause outside the repository is repaired there
// and handed over as an empty commit.
const acceptAgainWords = "The person's acceptance stands behind this build, and the Draft's dev copies stay through a failed build: repair in the Draft's dev copy (acquire the Draft's branch again when you hold none), commit, push and hand over; when the cause was outside the repository (a service's setting, a passing fault), repair it there and hand over an empty commit. The failure keeps the acceptance, so your handover builds the repair with no new press, until a third failed build in a row, or the person sending it back, gives the change back to them: then the handover waits for their acceptance."

// repairWords is what a failed deploy or health of an accepted change's
// build asks of the Mate: the repair while HQ names a repair the Mate's next
// move (a clash found meanwhile comes first) or the state was not read (nil),
// and who moves the change on otherwise, as after the third failed build.
func repairWords(change *hq.MateChange) string {
	if change != nil && change.Next.Mates(hq.NextDescribe) && change.Next.Why != "" && change.Next.Why != hq.WhyBuildFailed {
		return workflow.NextWords(change.Next, change.AuthorUserID)
	}
	if change != nil && !change.Next.Mates(hq.NextDescribe) && !change.Next.Mates(hq.NextMergeMain) {
		who := workflow.NextWords(change.Next, change.AuthorUserID)
		if who == "" {
			return "HQ asks this Mate for no repair of it."
		}
		return "HQ asks this Mate for no repair of it now; " + who + ". Repair it only when a person asks you to."
	}
	return readinessRepairWords + " " + acceptAgainWords
}

// isAcceptFailure reports whether HQ's failed build, the change's latest
// settled one, is the Mate's to repair: an Accept's or a Rebuild's, whose
// failure keeps the Accept.
func isAcceptFailure(build *hq.PreviewBuild) bool {
	return build != nil && (build.Origin == hq.PreviewBuildAccept || build.Origin == hq.PreviewBuildRebuild) && build.State == hq.PreviewBuildFailed
}

// buildHeadsWords names the heads a build ran: "commit <head>" for one
// repository, "app at <head>, api at <head>" for several.
func buildHeadsWords(build hq.PreviewBuild) string {
	if len(build.Repos) == 1 {
		return "commit " + build.Repos[0].Head
	}
	named := make([]string, 0, len(build.Repos))
	for _, r := range build.Repos {
		named = append(named, r.Repo+" at "+r.Head)
	}
	return strings.Join(named, ", ")
}

func isDeploymentFailure(part hq.PreviewBuildPart) bool {
	return part.Outcome == reviewOutcomeFailed && (part.Phase == previewPhaseHealth || part.Phase == reviewPhaseDeploy)
}

// checkLogText renders HQ's checks or log without choosing among its lines:
// repo's checks, each repository's of the change for "".
func checkLogText(repo string, change int, checks hq.ChecksAnswer, heard *hq.MateChange, log *hq.CheckLogAnswer) string {
	if log == nil {
		asked := checks.Asked(repo)
		if !slices.ContainsFunc(asked, func(in hq.ChecksRepo) bool { return len(in.Checks) > 0 }) && (checks.PreviewBuild == nil || len(checks.PreviewBuild.Parts) == 0) {
			return noCheckWords(change, asked)
		}
		var b strings.Builder
		for _, in := range asked {
			if len(in.Checks) == 0 {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "Failing checks for #%d in %s at commit %s:", change, in.Repo, checkLogValue(in.Head))
			for _, check := range in.Checks {
				fmt.Fprintf(&b, "\n- %s: %s, check run %d, %s", check.Name, checkLogValue(check.Conclusion), check.ID, check.URL)
			}
		}
		if checks.PreviewBuild != nil && len(checks.PreviewBuild.Parts) > 0 {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			build := *checks.PreviewBuild
			fmt.Fprintf(&b, "Preview build failed for #%d at %s:", change, buildHeadsWords(build))
			for _, part := range checks.PreviewBuild.Parts {
				if part.Outcome != reviewOutcomeFailed {
					continue
				}
				fmt.Fprintf(&b, "\n- setup %s, preview %s, phase %s, app version %s: %s", part.Setup, part.Service, part.Phase, part.AppVersionID, part.Reason)
			}
			b.WriteString("\nCall zerops_check_log with setup to read a part.")
			if isAcceptFailure(checks.PreviewBuild) && slices.ContainsFunc(checks.PreviewBuild.Parts, isDeploymentFailure) {
				b.WriteString("\n" + repairWords(heard))
			}
		}
		return b.String()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s), check run %d, commit %s: %d lines read, %d selected, %d shown.",
		log.Check.Name, checkLogValue(log.Check.Conclusion), log.Check.ID, checkLogValue(log.Head), log.Lines, log.Selected, len(log.Entries))
	if ran, _ := checks.In(log.Repo); log.Head != nil && ran.Head != nil && *log.Head != *ran.Head {
		fmt.Fprintf(&b, " This log is for commit %s. The change's checks are now those of %s.", *log.Head, *ran.Head)
	}
	if !log.Whole {
		b.WriteString(" The log is longer than HQ reads: these are of its first part.")
	}
	for _, entry := range log.Entries {
		fmt.Fprintf(&b, "\n%d: %s", entry.N, entry.Text)
		if entry.Cut {
			b.WriteString(" …[cut]")
		}
	}
	return b.String()
}

// noCheckWords says no GitHub check fails for change in the asked
// repositories, at the accepted head of each that has one.
func noCheckWords(change int, asked []hq.ChecksRepo) string {
	repos, heads := make([]string, 0, len(asked)), make([]string, 0, len(asked))
	for _, in := range asked {
		repos = append(repos, in.Repo)
		if in.Head != nil {
			heads = append(heads, *in.Head+" in "+in.Repo)
		}
	}
	switch {
	case len(heads) == 0:
		return fmt.Sprintf("No GitHub check to read in %s: #%d has no Accepted version yet, and GitHub checks are read on its accepted head. HQ checks a revision that changes a stage when it is described; that check shows here as a Preview build.", reposList(repos), change)
	case len(asked) == 1:
		return fmt.Sprintf("No check run is failing on commit %s.", *asked[0].Head)
	}
	return fmt.Sprintf("No check run is failing on commit %s.", reposList(heads))
}

// heardChange is the change as the Mate's state carries it, with its latest
// Preview build and next move; nil when the state was not read or holds no
// such change, which leaves the answer as HQ's checks alone.
func heardChange(client hq.Client, number int) *hq.MateChange {
	state, err := client.ReadMate(hq.MatePartChanges).State()
	if err != nil {
		return nil
	}
	change, err := state.Change(number)
	if err != nil {
		return nil
	}
	return change
}

// currentBuildWords is HQ's row for the change's latest Preview build — its
// state since when, taken or not, its last reported phase, its wait and
// reason — unless it is the failed build the checks already list. The
// build is the state the agent asks check_log about while no check fails
// yet, so check_log, which reads it, says it.
func currentBuildWords(build, failed *hq.PreviewBuild) string {
	if build == nil || (failed != nil && failed.ID == build.ID && len(failed.Parts) > 0) {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nPreview build of #%d (%s) at %s: %s since %s", build.Number, build.Origin, buildHeadsWords(*build), build.State, checkLogValue(&build.At))
	switch build.State {
	case hq.PreviewBuildQueued:
		b.WriteString(", not taken yet")
	case hq.PreviewBuildBuilding:
		b.WriteString(", taken")
		if n := len(build.Steps); n > 0 {
			step := build.Steps[n-1]
			fmt.Fprintf(&b, ", part %s at phase %s %s", step.Part, step.Phase, step.State)
		}
	case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
	}
	if build.Wait != "" {
		fmt.Fprintf(&b, ", waiting: %s", build.Wait)
		if build.RetryAt != "" {
			fmt.Fprintf(&b, " until %s", build.RetryAt)
		}
	}
	if build.Reason != "" {
		fmt.Fprintf(&b, ", reason %s", build.Reason)
	}
	b.WriteString(".")
	if build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding {
		b.WriteString(" It has not ended, so it has no failure to read; Mate shows its outcome.")
	}
	return b.String()
}

// logPick selects a Preview build log's lines, as from, to and match do a
// GitHub check's; its zero value asks for the last lines.
type logPick struct {
	from, to int64
	match    *regexp.Regexp
}

func logPickOf(in CheckLogInput) (logPick, error) {
	var pick logPick
	if in.From != nil {
		pick.from = *in.From
	}
	if in.To != nil {
		pick.to = *in.To
	}
	if in.Setup != "" && in.Match != nil && *in.Match != "" {
		match, err := regexp.Compile(*in.Match)
		if err != nil {
			return logPick{}, err
		}
		pick.match = match
	}
	return pick, nil
}

func (p logPick) all() bool { return p.from == 0 && p.to == 0 && p.match == nil }

// read is how many of a log's newest lines the pick is made from: all the
// platform answers in one read when lines are searched.
func (p logPick) read() int {
	if p.all() {
		return reviewLogLines
	}
	return platform.LogLimitMax
}

// words is what the answer says of lines, the newest of a log called name:
// all that were read, the container's alerts among them, or the picked ones
// under their numbers with the counts.
func (p logPick) words(name string, lines []string) string {
	if p.all() {
		return fmt.Sprintf(" Last %s log lines:\n%s", name, strings.Join(lines, "\n"))
	}
	var picked []string
	for i, line := range lines {
		n := int64(i + 1)
		if n < p.from || (p.to > 0 && n > p.to) || (p.match != nil && !p.match.MatchString(line)) {
			continue
		}
		picked = append(picked, fmt.Sprintf("%d: %s", n, line))
	}
	shown := lastLines(picked)
	head := fmt.Sprintf(" %s log: %d lines read, %d selected, the last %d shown.", name, len(lines), len(picked), len(shown))
	if len(lines) >= platform.LogLimitMax {
		head += " The log is longer than one read: these are of its newest lines."
	}
	return strings.Join(append([]string{head}, shown...), "\n")
}

func lastLines(lines []string) []string {
	return lines[max(0, len(lines)-reviewLogLines):]
}

// reviewBuildLog reads the setup HQ named, from the platform rather than HQ.
func reviewBuildLog(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, setup string, checks hq.ChecksAnswer, change *hq.MateChange, pick logPick) string {
	build := checks.PreviewBuild
	if build == nil {
		return fmt.Sprintf("No failing Preview build part for setup %s.", setup)
	}
	for _, part := range build.Parts {
		if part.Setup != setup {
			continue
		}
		var b strings.Builder
		// A part the change touches is built from its repository's head; a
		// caller from its repository's main.
		commit := cmp.Or(part.Commit, build.Heads()[part.Repo])
		fmt.Fprintf(&b, "Preview build setup %s, preview %s, commit %s, phase %s, app version %s: %s.", part.Setup, part.Service, commit, part.Phase, part.AppVersionID, part.Reason)
		if isAcceptFailure(checks.PreviewBuild) && isDeploymentFailure(part) {
			b.WriteString(" " + repairWords(change))
		}
		if part.Phase == previewPhaseHealth {
			if part.Probe != nil {
				fmt.Fprintf(&b, " Probe %s at %s", part.Probe.URL, part.Probe.At)
				if part.Probe.Status != nil {
					fmt.Fprintf(&b, ", HTTP %d", *part.Probe.Status)
				}
				b.WriteByte('.')
			}
			return b.String()
		}
		if part.AppVersionID == "" {
			b.WriteString(" No app version was built, so the platform holds no log of it: the reason above is the failure.")
			return b.String()
		}
		if part.Phase == reviewPhaseDeploy {
			return b.String() + reviewDeployLog(ctx, client, fetcher, projectID, part, pick)
		}
		lines, err := ops.FetchVersionBuildLogs(ctx, client, fetcher, projectID, part.Service, part.AppVersionID, pick.read())
		switch {
		case err != nil:
			fmt.Fprintf(&b, " The platform log could not be read: %v.", err)
		case len(lines) == 0:
			b.WriteString(" The platform keeps no log for this version.")
		default:
			lines = strings.Split(strings.Join(reviewLogWithoutBanner(lines), "\n"), "\n")
			b.WriteString(buildCauseWords(lines) + pick.words("platform", lines))
		}
		return b.String()
	}
	return fmt.Sprintf("No failing Preview build part for setup %s.", setup)
}

// buildCauseWords is the known cause a build's own lines name and its repair,
// as a deploy's failure says them; "" when they name none and the classifier
// answers with the phase alone.
func buildCauseWords(lines []string) string {
	cause := ops.ClassifyDeployFailure(ops.FailureInput{Phase: ops.PhaseBuild, BuildLogs: lines})
	if cause == nil || slices.Contains(cause.Signals, "phase:build") {
		return ""
	}
	return " " + cause.LikelyCause + " " + cause.SuggestedAction
}

// reviewDeployLog is the runtime log of a part whose version was built and
// failed to deploy: its container's lines since its creation, masked as a
// failure reason is. Its build log passed, so it does not say why.
func reviewDeployLog(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID string, part hq.PreviewBuildPart, pick logPick) string {
	serviceID, event, err := ops.FindVersionEvent(ctx, client, projectID, part.Service, part.AppVersionID)
	var lines []string
	if err == nil {
		lines, err = ops.FetchVersionRuntimeLogs(ctx, client, fetcher, projectID, serviceID, containerCreationAnchor(event))
	}
	switch {
	case err != nil:
		return fmt.Sprintf(" The platform's runtime log could not be read: %v.", err)
	case len(lines) == 0:
		return " The platform keeps no runtime log for this version."
	}
	if pick.all() {
		lines = lastLines(lines)
	}
	masked := ops.RedactEnvLogLine(ctx, client, projectID, &platform.ServiceStack{ID: serviceID}, strings.Join(lines, "\n"), reasonRedaction, maskReviewLogCredentials)
	if masked == "" {
		return " The platform's runtime log could not be masked, so it is not shown."
	}
	return pick.words("runtime", strings.Split(masked, "\n"))
}

// reviewLogLines is how many lines of a Preview build's log one answer shows.
const reviewLogLines = 100

// Remove the complete builder startup banner only when it begins the read;
// a partial tail or unfamiliar output must remain available for diagnosis.
func reviewLogWithoutBanner(entries []string) []string {
	lines := strings.Split(strings.Join(entries, "\n"), "\n")
	title := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "ZEROPS BUILD CONTAINER STARTED") {
			title = i
			break
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "BUILD appVersionId:") && !strings.HasPrefix(trimmed, "┏") {
			return entries
		}
	}
	if title < 0 {
		return entries
	}
	for i := title + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "┏") {
			return entries
		}
		if len(strings.ReplaceAll(trimmed, " ", "")) < 10 || strings.Trim(trimmed, "@ ") != "" {
			continue
		}
		start := i
		for i < len(lines) && strings.Trim(strings.TrimSpace(lines[i]), "@ ") == "" && strings.Contains(lines[i], "@") {
			i++
		}
		if i-start < 2 || strings.Trim(strings.TrimSpace(lines[i-1]), "@") != "" {
			return entries
		}
		for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
			i++
		}
		return lines[i:]
	}
	return entries
}

// checkLogValue keeps an absent HQ value distinct from an empty string.
func checkLogValue(value *string) string {
	const absent = "null"
	if value == nil {
		return absent
	}
	return *value
}

// checkLogRefusal says what HQ's refusal means for another read.
func checkLogRefusal(change int, err error) string {
	const conflict = "conflict"
	if hq.IsUnavailable(err) {
		return "GitHub or HQ did not answer; nothing to fix on your side, ask again later."
	}
	var refusal *hq.RefusedError
	if !errors.As(err, &refusal) {
		return fmt.Sprintf("HQ could not answer: %v.", err)
	}
	switch {
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == reasonChangeNotOpen:
		switch refusal.State {
		case hq.ChangeClosed:
			return fmt.Sprintf("#%d was closed.", change)
		default:
			return fmt.Sprintf("#%d is not open.", change)
		}
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == "actions_not_granted":
		return "HQ's GitHub app may not read Actions logs for this repository (it lacks Actions: read). Nothing reads the log until a person grants it on GitHub: tell your owner. The checks' pages are in the list."
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == "check_has_no_log":
		return "GitHub keeps no log for this check run: it is not a GitHub Actions job, is still running, or its log expired."
	case refusal.Status == http.StatusNotFound && refusal.Code == "not_found" && refusal.Reason == "check_not_found":
		return "No such check run on this change's commits. Call the tool without `check` for the ones failing now."
	case refusal.Status == http.StatusForbidden && refusal.Code == "forbidden" && refusal.Reason == "not_your_change",
		refusal.Status == http.StatusNotFound && refusal.Code == "change_not_found":
		return "This Mate reads checks for its own open and merged changes. See `status` for the list."
	case refusal.Status == http.StatusBadRequest && refusal.Code == "invalid":
		return fmt.Sprintf("HQ says `%s` is not valid.", refusal.Reason)
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == "github_unavailable",
		refusal.Status == http.StatusServiceUnavailable:
		return "GitHub or HQ did not answer; nothing to fix on your side, ask again later."
	default:
		return fmt.Sprintf("HQ refused the check read (%v).", refusal)
	}
}
