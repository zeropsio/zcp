//go:build !windows

package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zeropsio/zcp/internal/ops"
)

// A process reads the record of an ask through a pipe the test holds, so
// another process asks anew between the read and the write.
//
// witness: internal/ops/vault_ask.go | return lockDir(dir) → return func() {}, nil
func TestVaultAsk_ASKDECLINED_AnAskMadeWhileAnOlderOneIsSettledStays(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		settle func(stateDir string, req *ops.EnvRequestResult, old ops.VaultAsk) error
	}{
		{"the older one is declined", func(stateDir string, req *ops.EnvRequestResult, old ops.VaultAsk) error {
			_, err := ops.DeclineVaultAsk(stateDir, req, old.AskedAt)
			return err
		}},
		{"the older one is answered", func(stateDir string, req *ops.EnvRequestResult, old ops.VaultAsk) error {
			ops.MarkVaultAskAnswered(stateDir, req, old)
			return nil
		}},
		{"the older one is asked again", ops.ReplaceVaultAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			req := &ops.EnvRequestResult{Key: "API_KEY", Label: "API key", Scope: ops.EnvRequestScopeShared}
			old := ops.NewVaultAsk(req, time.Now().Add(-time.Hour))
			record := filepath.Join(stateDir, "vault-asks", "shared.API_KEY.json")
			if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(record, 0o600); err != nil {
				t.Fatal(err)
			}
			settled := make(chan error, 1)
			go func() { settled <- tc.settle(stateDir, req, old) }()
			// Opening the pipe returns once the settling process reads it.
			pipe, err := os.OpenFile(record, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			// The other process finds the older record at its place.
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := ops.ClaimVaultAsk(stateDir, req, old); err != nil || !claimed {
				t.Fatalf("the older record was put back %t: %v", claimed, err)
			}
			anew := ops.NewVaultAsk(req, time.Now())
			asked := make(chan error, 1)
			go func() {
				err := ops.ReplaceVaultAsk(stateDir, req, old)
				if err == nil {
					_, _, err = ops.ClaimVaultAsk(stateDir, req, anew)
				}
				asked <- err
			}()
			var askedErr error
			waiting := false
			select {
			case askedErr = <-asked:
			case <-time.After(200 * time.Millisecond): // it waits for the lock
				waiting = true
			}
			if err := json.NewEncoder(pipe).Encode(old); err != nil {
				t.Fatal(err)
			}
			if err := pipe.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-settled; err != nil {
				t.Fatal(err)
			}
			if waiting {
				askedErr = <-asked
			}
			if askedErr != nil {
				t.Fatal(askedErr)
			}
			if got, found, err := ops.ReadVaultAsk(stateDir, req); err != nil || !found || got != anew {
				t.Errorf("the record holds %+v, %t, %v; want the new ask, open", got, found, err)
			}
		})
	}
}
