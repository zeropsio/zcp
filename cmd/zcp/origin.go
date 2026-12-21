package main

import (
	"errors"
	"flag"
	"io"
	"strings"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

const originAnsweredUsage = "usage: zcp origin answered --repo <repo> --url <address> --json"

// runOriginCmd is `zcp origin`: the Mate's tells about the origin asks its
// card answers (docs/mate-contract.md, The origin tell).
func runOriginCmd(args []string, stdout io.Writer, stateDir func() (string, error)) int {
	if len(args) == 0 || args[0] != "answered" {
		printLeaseJSON(stdout, tools.LeaseReleaseFailedAnswer(platform.NewPlatformError(platform.ErrInvalidUsage, originAnsweredUsage, "")))
		return tools.LeaseReleaseExitFailed
	}
	fs := flag.NewFlagSet("origin answered", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("repo", "", "the repository the ask named")
	url := fs.String("url", "", "the address the ask named")
	asJSON := fs.Bool("json", false, "answer as JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 || !*asJSON || strings.TrimSpace(*repo) == "" || strings.TrimSpace(*url) == "" {
		printLeaseJSON(stdout, tools.LeaseReleaseFailedAnswer(platform.NewPlatformError(platform.ErrInvalidUsage, originAnsweredUsage, "")))
		return tools.LeaseReleaseExitFailed
	}
	dir, err := stateDir()
	var answer tools.OriginAnsweredResult
	if err == nil {
		answer, err = tools.OriginAnswered(dir, *url, *repo)
	}
	var refusal *tools.OriginAnsweredRefusalError
	switch {
	case errors.As(err, &refusal):
		printLeaseJSON(stdout, struct {
			Refused *tools.OriginAnsweredRefusalError `json:"refused"`
		}{Refused: refusal})
		return tools.LeaseReleaseExitRefused
	case err != nil:
		printLeaseJSON(stdout, tools.LeaseReleaseFailedAnswer(err))
		return tools.LeaseReleaseExitFailed
	}
	printLeaseJSON(stdout, answer)
	return 0
}

// liveOriginStateDir is the state directory of the Mate's zcp container, the
// one its agents' asks are recorded in.
func liveOriginStateDir() (string, error) {
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if !rt.InContainer || !rt.MateEnabled {
		return "", platform.NewPlatformError(platform.ErrPrerequisiteMissing, "zcp origin answered runs inside the Mate's zcp container.", "")
	}
	return runtime.ContainerStateDir, nil
}
