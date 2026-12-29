package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

const askUsage = "usage: zcp ask held --key <KEY> [--service <hostname>] [--environment <projectId>] [--replace] --json" +
	" or zcp ask declined --key <KEY> [--service <hostname>] [--environment <projectId>] --at <RFC 3339> --json"

const (
	askHeld     = "held"
	askDeclined = "declined"
)

// askBudget bounds one zcp ask end to end: a read of Zerops or of HQ's
// observation.
const askBudget = 30 * time.Second

// runAskCmd is `zcp ask`: what the Mate server asks and tells zcp about the
// values its open cards ask a person for (docs/mate-contract.md, The value
// asks). live resolves what they are answered from; keyed asks for the
// platform client too.
func runAskCmd(args []string, stdout io.Writer, live func(keyed bool) (tools.AskDeps, error)) int {
	fail := func(err error) int {
		printLeaseJSON(stdout, tools.LeaseReleaseFailedAnswer(err))
		return tools.LeaseReleaseExitFailed
	}
	misused := func() int { return fail(platform.NewPlatformError(platform.ErrInvalidUsage, askUsage, "")) }
	if len(args) == 0 || args[0] != askHeld && args[0] != askDeclined {
		return misused()
	}
	verb := args[0]
	fs := flag.NewFlagSet("ask "+verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var asked tools.AskedValue
	var at string
	fs.StringVar(&asked.Key, "key", "", "the variable's name")
	fs.StringVar(&asked.Service, "service", "", "the service whose own value was asked for; without it, the project's")
	fs.Func("environment", "the project of the stage or production it was asked for", func(id string) error {
		if id == "" {
			return errors.New("environment needs a project id")
		}
		asked.Environment = id
		return nil
	})
	if verb == askHeld {
		fs.BoolVar(&asked.Replace, "replace", false, "the ask replaces a held value")
	} else {
		fs.StringVar(&at, "at", "", "when the declined card opened")
	}
	asJSON := fs.Bool("json", false, "answer as JSON")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 || !*asJSON || strings.TrimSpace(asked.Key) == "" || asked.Environment != "" && asked.Replace {
		return misused()
	}
	var openedAt time.Time
	if verb == askDeclined {
		var err error
		if openedAt, err = time.Parse(time.RFC3339, at); err != nil {
			return misused()
		}
	}
	deps, err := live(verb == askHeld && asked.Environment == "")
	if err != nil {
		return fail(err)
	}
	var answer any
	if verb == askDeclined {
		answer, err = tools.AskDeclined(deps.StateDir, asked, openedAt)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), askBudget)
		defer cancel()
		answer, err = tools.AskHeld(ctx, deps, asked)
	}
	if err != nil {
		return fail(err)
	}
	printLeaseJSON(stdout, answer)
	return 0
}

// liveAskDeps are the deps of the Mate's zcp container, whose agents' asks are
// recorded there.
func liveAskDeps(keyed bool) (tools.AskDeps, error) {
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if !rt.InContainer || !rt.MateEnabled {
		return tools.AskDeps{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing, "zcp ask runs inside the Mate's zcp container.", "")
	}
	deps := tools.AskDeps{HTTP: httpc.ByContext(), RT: rt, StateDir: runtime.ContainerStateDir}
	if !keyed {
		return deps, nil
	}
	client, err := buildAgentPlatformClient()
	deps.Client = client
	return deps, err
}
