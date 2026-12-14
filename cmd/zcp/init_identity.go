package main

import (
	"fmt"

	"github.com/zeropsio/zcp/internal/runtime"
)

// birthWithIdentity writes the Mate's Zerops identity, then births the loader: a born loader's first run
// may start the server before init's Mate step (review 12-13: a born Mate served without its identity).
// No identity, no birth (review 12-14): the error is a failed birth, repeated at the next start.
func birthWithIdentity(rt runtime.Info, write func(runtime.Info) error, birth func() (bool, error)) (bool, error) {
	if rt.ProjectID == "" {
		return false, fmt.Errorf("no project id: the Mate's identity cannot be written, the loader is not installed")
	}
	if err := write(rt); err != nil {
		return false, fmt.Errorf("the Mate's identity: %w; the loader is not installed", err)
	}
	return birth()
}
