package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/tools"
)

const whereBudget = 3 * time.Second

func runWhereCmd(args []string) int {
	started := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), started.Add(whereBudget))
	defer cancel()
	jsonOutput := false
	// A malformed flag still returns JSON when the caller asked for JSON.
	for _, arg := range args {
		if arg == "--json" || arg == "-json" || strings.HasPrefix(arg, "--json=") || strings.HasPrefix(arg, "-json=") {
			jsonOutput = true
		}
	}
	flags := flag.NewFlagSet("where", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var aliases []string
	flags.Func("lease", "alias of a lease bound to this conversation; repeat for each lease", func(alias string) error {
		aliases = append(aliases, alias)
		return nil
	})
	asJSON := flags.Bool("json", false, "")
	if err := flags.Parse(args); err != nil {
		return whereError(jsonOutput, fmt.Errorf("where: invalid flags"))
	}
	jsonOutput = *asJSON
	if flags.NArg() != 0 {
		return whereError(jsonOutput, fmt.Errorf("where: unexpected argument"))
	}
	getenv := mate.LiveLookup(mate.LiveEnvStorePath)
	rt := runtime.DetectFrom(getenv)
	// A Chief's project holds no part, so its where says no bootstrap line;
	// a Chief mark that could not be read leaves the Mate's wording, as
	// serve's single-project surface does then.
	if rt.MateEnabled {
		rt.Chief, _ = chiefOf(mate.HQIdentity(getenv))
	}
	if !rt.InContainer {
		return whereError(jsonOutput, fmt.Errorf("where runs inside the project's zcp container"))
	}
	if rt.ProjectID == "" {
		return whereError(jsonOutput, fmt.Errorf("where: no project in this container"))
	}
	key := getenv(hq.EnvKey)
	if key == "" {
		return whereError(jsonOutput, fmt.Errorf("where: no project key in this container"))
	}
	rt.ZCPVersion = server.Version
	// The client is not bound to its organization first: only a version's name
	// search asks for it, and one more request is one more that can fail.
	client, err := platform.NewKeyedZeropsClient(func() string { return key }, mate.ResolveAPIHost(getenv("ZCP_API_HOST")))
	if err != nil {
		return whereError(jsonOutput, fmt.Errorf("where: %w", err))
	}
	deps := containerLeaseDeps(client, rt)
	answer, repairDue, err := tools.WhereAnswerRepairDue(ctx, deps, rt, aliases, started)
	if err != nil {
		return whereError(jsonOutput, err)
	}
	if repairDue {
		startTierRepair(deps.StateDir)
	}
	if jsonOutput {
		whereJSON(struct {
			Where  string `json:"where"`
			ReadAt string `json:"readAt"`
			TookMs int64  `json:"tookMs"`
		}{answer, started.UTC().Format(time.RFC3339), time.Since(started).Milliseconds()})
	} else {
		fmt.Fprintln(os.Stdout, answer)
	}
	return 0
}

func whereError(asJSON bool, err error) int {
	if asJSON {
		whereJSON(struct {
			Error string `json:"error"`
		}{err.Error()})
	} else {
		fmt.Fprintln(os.Stderr, err)
	}
	return 1
}

func whereJSON(answer any) {
	data, err := json.Marshal(answer)
	if err != nil {
		fmt.Fprintln(os.Stdout, `{"error":"could not encode answer"}`)
		return
	}
	fmt.Fprintln(os.Stdout, string(data))
}
