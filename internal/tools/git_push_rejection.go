package tools

import (
	"cmp"
	"fmt"
	"path"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// GitPushRejectionOption is one of the named choices offered on a
// GIT_PUSH_NON_FAST_FORWARD refusal. zcp classifies the rejection; it never
// executes any of these on the user's behalf (docs/spec-workflows.md §12
// GF-11).
type GitPushRejectionOption struct {
	// Name is one of "rebase", "merge", "replace-remote".
	Name        string `json:"name"`
	Description string `json:"description"`
	// Command is the exact command the agent (or user) would run to take
	// this option — zcp never runs it itself.
	Command string `json:"command"`
}

// GitPushRejectionPayload is the structured GIT_PUSH_NON_FAST_FORWARD error
// payload: the divergence between the commit pushed and the tracked remote ref,
// plus the named recovery options. Attached to the wire
// response via WithGitPushRejection.
type GitPushRejectionPayload struct {
	RemoteURL   string                   `json:"remoteUrl"`
	Ref         string                   `json:"ref"`
	RemoteAhead int                      `json:"remoteAhead"`
	LocalAhead  int                      `json:"localAhead"`
	Unrelated   bool                     `json:"unrelated"`
	Next        []GitPushRejectionOption `json:"next"`
}

// gitPushRejectionMessage is the suggestion text on every
// GIT_PUSH_NON_FAST_FORWARD error — stated once so it can never drift
// between the container and local paths. Names the actor explicitly: this
// is a user decision, never zcp's to make.
const gitPushRejectionMessage = "zcp will not choose for you and will never force-push or merge on your behalf. Show the user the available commands in `next`. Run only the command they choose. Replacing the remote discards its ahead commits and requires explicit approval."

// buildGitPushRejectionOptions builds the named options a
// GIT_PUSH_NON_FAST_FORWARD refusal offers, none of which zcp executes. A pair
// wired to this Mate's HQ never gets here: its git-push is refused first.
// remote is a remote's name or an address, ref what was pushed there.
// remoteHead is the commit whose history the person is told of: replacing
// leases exactly it, so work pushed there since is never discarded. Unknown
// (""), no replacement is offered: nothing says what it would discard.
// git is the command that runs git in the checkout: zcp's own, whose pull stops
// before it writes over a file git ignores there. A submodule stays on its
// commit: git writes over what is ignored inside one unasked.
func buildGitPushRejectionOptions(git, remote, ref, localBranch, remoteHead string, remoteAhead int) []GitPushRejectionOption {
	if remote != configuredRemote {
		remote = ops.ShellQuote(remote)
	}
	pushed := strings.TrimPrefix(ref, "+")
	source, branch := ops.GitPushEnds(ref)
	switchBranch := git + " switch --no-guess --no-overwrite-ignore --no-recurse-submodules -- " + ops.ShellQuote(localBranch) + " && "
	options := []GitPushRejectionOption{
		{
			Name:        "rebase",
			Description: "Replay your local commits on top of the remote's history, then re-push. Rewrites your local commit SHAs.",
			Command:     switchBranch + fmt.Sprintf("%s pull --no-recurse-submodules --rebase %s %s", git, remote, ops.ShellQuote(branch)),
		},
		{
			Name:        "merge",
			Description: "Merge the remote's commits into your local branch with a merge commit, then re-push.",
			Command:     switchBranch + fmt.Sprintf("%s pull --no-recurse-submodules --no-rebase %s %s", git, remote, ops.ShellQuote(branch)),
		},
		{
			Name: "replace-remote",
			Description: fmt.Sprintf(
				"Discard the remote's %d commit(s) and replace the ref with your local %s. Destructive to the remote's history — requires the user's explicit say-so before running.",
				remoteAhead, source,
			),
			Command: fmt.Sprintf("%s push --no-follow-tags --force-with-lease=%s:%s %s %s", git, branch, remoteHead, remote, pushed),
		},
	}
	if remoteHead == "" {
		options = options[:2]
	}
	if localBranch == "" {
		options = options[2:]
	}
	return options
}

// classifyGitPushNonFastForward builds the GIT_PUSH_NON_FAST_FORWARD
// payload for a rejected push whose output matched
// ops.IsNonFastForwardRejection. run probes the remote (container: SSH via
// sshGitRunner; local: exec.Command via localGitRunner) to compute
// divergence. Best-effort: a probe failure (rare — the push being
// classified already proved the remote reachable) falls back to a payload
// with remoteAhead=localAhead=0 rather than blocking the error response.
func classifyGitPushNonFastForward(run ops.GitRunner, git, remote, remoteURL, ref string) *GitPushRejectionPayload {
	payload := &GitPushRejectionPayload{
		RemoteURL: topology.CanonicalRepoURL(remoteURL),
		Ref:       ref,
	}
	remoteHead := ""
	if probe, refExists, err := ops.ProbeGitDivergence(run, remote, ref); err == nil && refExists && probe != nil {
		payload.RemoteAhead = probe.RemoteAhead
		payload.LocalAhead = probe.LocalAhead
		payload.Unrelated = probe.Unrelated
		remoteHead = probe.RemoteHead
	}
	payload.Next = buildGitPushRejectionOptions(git, remote, ref, pushedLocalBranch(run, ref), remoteHead, payload.RemoteAhead)
	return payload
}

// pushedLocalBranch is the local branch ref pushes, "" when its source is none.
func pushedLocalBranch(run ops.GitRunner, ref string) string {
	source, _ := ops.GitPushEnds(ref)
	full, err := run("rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", source)
	branch, ok := strings.CutPrefix(strings.TrimSpace(full), "refs/heads/")
	if err != nil || !ok {
		return ""
	}
	return branch
}

// checkoutGitCall is `zcp git` for host's checkout at workingDir, as a person
// types it.
func checkoutGitCall(stateDir, host, workingDir string) string {
	call, own := "zcp git "+host, ops.DevRepoRoot
	if meta, _ := workflow.FindServiceMeta(stateDir, host); meta != nil {
		own = cmp.Or(meta.WorkingDirFor(host), own)
	}
	if dir := path.Clean(workingDir); dir != own {
		call += " -C " + ops.ShellQuote(dir)
	}
	return call
}

// localGitCall is `zcp git` for the checkout in the current directory of the
// person's own machine.
const localGitCall = "zcp git ."

// newGitPushNonFastForwardError builds the GIT_PUSH_NON_FAST_FORWARD
// PlatformError. detail carries the real git stderr (non-fast-forward /
// "fetch first" / "Updates were rejected") so the agent sees the exact
// rejection text, not just the structured payload.
func newGitPushNonFastForwardError(hostname, detail string) *platform.PlatformError {
	return platform.NewPlatformError(
		platform.ErrGitPushNonFastForward,
		fmt.Sprintf("git-push from %s was rejected as non-fast-forward: %s", hostname, detail),
		gitPushRejectionMessage,
	)
}
