package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// CheckLogInput names a change and, optionally, the check and lines to read.
type CheckLogInput struct {
	Repo   string  `json:"repo"            jsonschema:"Repository name as shown by status and the notice: whose accepted head's checks to read, the change's first when omitted."`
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
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if _, ok := openHQ(httpClient, rt); !ok {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_check_log",
		Description: "Read failing GitHub checks and Preview build parts on your change. Without check or setup, list both; with check, read its GitHub log, optionally from..to or matching match; with setup, read that Preview build's platform log or health observation.",
		Annotations: &mcp.ToolAnnotations{Title: "Read failing checks and logs", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CheckLogInput) (*mcp.CallToolResult, any, error) {
		if in.ExpectedHead != "" && !topology.IsCommitRef(in.ExpectedHead) {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"expectedHead must be a Git commit ID, whole or abbreviated to at least 7 hex digits.", "Use the commit named by the repair notice.")), nil, nil
		}
		if in.Check != nil && in.Setup != "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, "Choose either `check` or `setup`.", "")), nil, nil
		}
		if in.Setup != "" && (in.From != nil || in.To != nil || in.Match != nil) {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, "`from`, `to` and `match` select GitHub check logs; a Preview build returns its last lines.", "")), nil, nil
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
		if text, ok := checkRunLog(runtime.ContainerStateDir, in.Setup, checks); ok {
			return textResult(text), nil, nil
		}
		if in.Setup != "" {
			return textResult(reviewBuildLog(ctx, platformClient, logFetcher, projectID, in.Setup, checks)), nil, nil
		}
		text := checkLogText(in.Repo, in.Change, checks, log)
		if log == nil {
			text += currentBuildWords(changeBuild(client, in.Change), checks.PreviewBuild)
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
	in, _ := checks.In(repo)
	var built *string
	if checks.PreviewBuild != nil {
		if r, ok := checks.PreviewBuild.In(in.Repo); ok {
			built = &r.Head
		}
	}
	if built == nil {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The repair addresses commit %s. HQ holds no failed Preview build in %s: no check of this Draft failed there.", expected, in.Repo),
			"Read the draft's current standing before acting on the notice.")
	}
	if !topology.NamesCommit(*built, expected) {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The repair addresses commit %s. HQ's failed Preview build in %s is for commit %s.", expected, in.Repo, checkLogValue(built)),
			"Read the draft's current standing before acting on the notice.")
	}
	return nil
}

const readinessRepairWords = "Repair the app in the Draft. Verify its configured readiness check there with the same method, path and port. Ask the person before changing the check. Follow their deployment instructions. The failed Preview build gives no permission to deploy. Read zerops_knowledge uri=\"zerops://atoms/develop-mate-accept\" for the repair steps."

// retryBuildAgainWords tell the Mate that a failed build runs again with no new
// commit by retry-build (plan wire §2): a failure the Draft does not have
// needs neither a commit nor a second handover.
const retryBuildAgainWords = "When the app in the Draft passes that same readiness check on its dev server and needs no change, run the failed build again with zerops_workflow action=\"retry-build\": no new commit and no second handover."

// acceptAgainWords tell the Mate how a failed Accept's build runs again
// (words without the action's name, which atoms_lint keeps in its home):
// retry-build reruns only a handover's build (HQ refuses it for an Accept's).
const acceptAgainWords = "retry-build runs only the build a handover started, not this one, which the person's acceptance started: after a repair, commit and hand over; when the Draft needs no change, the person runs this build again."

// repairWords is what a failed deploy or health of build asks of the Mate.
func repairWords(build hq.PreviewBuild) string {
	if build.Origin == hq.PreviewBuildAccept {
		return readinessRepairWords + " " + acceptAgainWords
	}
	return readinessRepairWords + " " + retryBuildAgainWords
}

// isAcceptFailure reports whether HQ's failed build, the change's latest
// settled one, checked the Draft: an Accept's or a described revision's
// stage check.
func isAcceptFailure(build *hq.PreviewBuild) bool {
	return build != nil && handoverOrigin(build.Origin) && build.State == hq.PreviewBuildFailed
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
// repo's checks, the change's first repository's for "".
func checkLogText(repo string, change int, checks hq.ChecksAnswer, log *hq.CheckLogAnswer) string {
	in, _ := checks.In(repo)
	repo = in.Repo
	if log == nil {
		head := checkLogValue(in.Head)
		if len(in.Checks) == 0 && (checks.PreviewBuild == nil || len(checks.PreviewBuild.Parts) == 0) {
			if in.Head == nil {
				return fmt.Sprintf("No GitHub check to read in %s: #%d has no Accepted version yet, and GitHub checks are read on its accepted head. HQ checks a revision that changes a stage when it is described; that check shows here as a Preview build.", repo, change)
			}
			return fmt.Sprintf("No check run is failing on commit %s.", head)
		}
		var b strings.Builder
		if len(in.Checks) > 0 {
			fmt.Fprintf(&b, "Failing checks for #%d in %s at commit %s:", change, repo, head)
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
				b.WriteString("\n" + repairWords(build))
			}
		}
		return b.String()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s), check run %d, commit %s: %d lines read, %d selected, %d shown.",
		log.Check.Name, checkLogValue(log.Check.Conclusion), log.Check.ID, checkLogValue(log.Head), log.Lines, log.Selected, len(log.Entries))
	if ran, _ := checks.In(log.Repo); log.Head != nil && ran.Head != nil && *log.Head != *ran.Head {
		fmt.Fprintf(&b, " This log is for commit %s. The branch is now at %s.", *log.Head, *ran.Head)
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

// changeBuild is HQ's latest Preview build of the change's working heads, as
// the Mate's state carries it; nil when HQ names none or the state was not
// read, which leaves the answer as HQ's checks alone.
func changeBuild(client hq.Client, number int) *hq.PreviewBuild {
	state, err := client.ReadMate(hq.MatePartChanges).State()
	if err != nil {
		return nil
	}
	change, err := state.Change(number)
	if err != nil || change == nil {
		return nil
	}
	return change.PreviewBuild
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

// checkRunLog is the output of the failed declared check of setup's part
// in HQ's failing Preview build, as the run that failed it kept it in
// stateDir; false when setup's part failed no check.
func checkRunLog(stateDir, setup string, checks hq.ChecksAnswer) (string, bool) {
	build := checks.PreviewBuild
	if build == nil || setup == "" {
		return "", false
	}
	i := slices.IndexFunc(build.Parts, func(p hq.PreviewBuildPart) bool {
		return p.Setup == setup && p.Outcome == reviewOutcomeFailed && p.Phase == hq.PreviewPhaseCheck
	})
	if i < 0 {
		return "", false
	}
	part := build.Parts[i]
	kept, ok := readCheckOutput(stateDir, build.ID, part.Part)
	if !ok {
		return fmt.Sprintf("Preview build setup %s, check failed: %s. Its output is no longer kept: the reason above is the failure.", setup, part.Reason), true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Preview build setup %s, check %s failed: %s.", setup, kept.Name, part.Reason)
	if kept.Output != "" {
		b.WriteString(" Its output (the last 64 KiB):\n" + kept.Output)
	}
	return b.String(), true
}

// reviewBuildLog reads the setup HQ named, from the platform rather than HQ.
func reviewBuildLog(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, setup string, checks hq.ChecksAnswer) string {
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
			b.WriteString(" " + repairWords(*build))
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
			return b.String() + reviewDeployLog(ctx, client, fetcher, projectID, part)
		}
		lines, err := ops.FetchVersionBuildLogs(ctx, client, fetcher, projectID, part.Service, part.AppVersionID, 100)
		switch {
		case err != nil:
			fmt.Fprintf(&b, " The platform log could not be read: %v.", err)
		case len(lines) == 0:
			b.WriteString(" The platform keeps no log for this version.")
		default:
			b.WriteString(" Last platform log lines:")
			lines = reviewLogWithoutBanner(lines)
			for _, line := range lines {
				fmt.Fprintf(&b, "\n%s", line)
			}
		}
		return b.String()
	}
	return fmt.Sprintf("No failing Preview build part for setup %s.", setup)
}

// reviewDeployLog is the runtime log of a part whose version was built and
// failed to deploy: its container's lines since its creation, masked as a
// failure reason is. Its build log passed, so it does not say why.
func reviewDeployLog(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID string, part hq.PreviewBuildPart) string {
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
	if len(lines) > reviewDeployLogLines {
		lines = lines[len(lines)-reviewDeployLogLines:]
	}
	masked := ops.RedactEnvLogLine(ctx, client, projectID, &platform.ServiceStack{ID: serviceID}, strings.Join(lines, "\n"), reasonRedaction, maskReviewLogCredentials)
	if masked == "" {
		return " The platform's runtime log could not be masked, so it is not shown."
	}
	return " Last runtime log lines:\n" + masked
}

const reviewDeployLogLines = 100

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
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == "change_not_open":
		switch refusal.State {
		case hq.ChangeMerged:
			return fmt.Sprintf("change #%d was merged.", change)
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
		return "No such check run on the branch's current commit. Call the tool without `check` for the ones failing now."
	case refusal.Status == http.StatusForbidden && refusal.Code == "forbidden" && refusal.Reason == "not_your_change",
		refusal.Status == http.StatusNotFound && refusal.Code == "change_not_found":
		return "This Mate reads checks for its own open drafts and changes. See `status` for the list."
	case refusal.Status == http.StatusBadRequest && refusal.Code == "invalid":
		return fmt.Sprintf("HQ says `%s` is not valid.", refusal.Reason)
	case refusal.Status == http.StatusConflict && refusal.Code == conflict && refusal.Reason == "github_unavailable",
		refusal.Status == http.StatusServiceUnavailable:
		return "GitHub or HQ did not answer; nothing to fix on your side, ask again later."
	case (refusal.Status == http.StatusNotFound || refusal.Status == http.StatusMethodNotAllowed) && refusal.Reason == "" &&
		(refusal.Code == "" || refusal.Code == "not_found" || refusal.Code == "method_not_allowed"):
		return "This HQ has no check reads yet."
	default:
		return fmt.Sprintf("HQ refused the check read (%v).", refusal)
	}
}
