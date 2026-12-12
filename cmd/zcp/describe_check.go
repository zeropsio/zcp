package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/tools"
)

// runDescribeCheckCmd is `zcp describe-check --request <file>`: the owner of a
// describe's hand-over check, started by the describe call in a session of
// its own (tools.startStageCheck). It runs the describe to its end and
// writes the call's answer; a SIGINT or SIGTERM (a Mate restart) ends the
// check unfinished.
func runDescribeCheckCmd(args []string) int {
	flags := flag.NewFlagSet("describe-check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("request", "", "")
	if err := flags.Parse(args); err != nil || *path == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: zcp describe-check --request <file>")
		return 2
	}
	req, err := tools.ReadStageCheckRequest(*path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "describe-check: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deps, err := resolveLiveLeaseDeps(ctx)
	if err != nil {
		if werr := tools.StageCheckNotStarted(req, err); werr != nil {
			fmt.Fprintf(os.Stderr, "describe-check: %v\n", werr)
		}
		return 1
	}
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	rt.ZCPVersion = server.Version
	if err := tools.RunStageCheck(ctx, &http.Client{Timeout: 15 * time.Second}, deps, rt, req); err != nil {
		fmt.Fprintf(os.Stderr, "describe-check: %v\n", err)
		return 1
	}
	return 0
}
