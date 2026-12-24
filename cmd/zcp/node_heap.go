package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
)

// `zcp node-heap <host>` answers, as one JSON line, the heap a Node process
// gets in the service host: the one `zcp run` gives, which the Mate gives a
// crewmate's setup and check.

const nodeHeapVerb = "node-heap"

// nodeHeapBudget bounds the read of the service's RAM maximum: the command
// runs without it, on Node's own heap.
const nodeHeapBudget = 4 * time.Second

// serviceNodeHeap is host's heap, or why there is none: Zerops did not say the
// service's RAM maximum in time.
func serviceNodeHeap(ctx context.Context, host string, resolve func(context.Context) (ops.LeaseDeps, error)) (ops.NodeHeap, error) {
	if resolve == nil {
		return ops.NodeHeap{}, errors.New("no Zerops API here")
	}
	type answer struct {
		heap ops.NodeHeap
		err  error
	}
	read := make(chan answer, 1)
	ctx, cancel := context.WithTimeout(ctx, nodeHeapBudget)
	defer cancel()
	go func() {
		deps, err := resolve(ctx)
		if err != nil {
			read <- answer{err: err}
			return
		}
		heap, err := ops.ServiceNodeHeap(ctx, deps.Client, deps.ProjectID, host)
		if err == nil && heap.LimitMB == 0 {
			err = fmt.Errorf("Zerops did not say the RAM maximum of %s", host) //nolint:staticcheck // a name
		}
		if err != nil {
			read <- answer{err: err}
			return
		}
		read <- answer{heap: heap}
	}()
	select {
	case a := <-read:
		return a.heap, a.err
	case <-ctx.Done():
		return ops.NodeHeap{}, fmt.Errorf("Zerops did not say the RAM maximum of %s within %s", host, nodeHeapBudget) //nolint:staticcheck // a name
	}
}

func runNodeHeapCmd(args []string, stdout io.Writer, resolve func(context.Context) (ops.LeaseDeps, error)) int {
	// "help" is a service name like any other.
	if len(args) != 1 || isHelpArg(args[0]) && args[0] != helpVerb {
		fmt.Fprintln(os.Stderr, "usage: zcp node-heap <host>")
		return 2
	}
	heap, err := serviceNodeHeap(context.Background(), args[0], resolve)
	var answer any = heap
	code := 0
	if err != nil {
		answer = struct {
			Error string `json:"error"`
		}{err.Error()}
		code = 1
	}
	if err := json.NewEncoder(stdout).Encode(answer); err != nil {
		fmt.Fprintf(os.Stderr, "node-heap: write answer: %v\n", err)
		return 1
	}
	return code
}
