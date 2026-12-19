package init

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

// hqGitStep gives the Mate's own git config the helper that answers its HQ
// (ops.HQGitHelper), so the Mate's shell clones and pushes an HQ repository
// anywhere — a go-live's clone into /tmp included — and not only inside the
// dev copy, whose checkout carries the helper itself (docs/spec-mate.md §2.1,
// §6.8). The helper asks zcp for the key at each call; nothing stores it.
//
// A lease checkout taken before its hint carried a reset would then answer
// plain git with that helper ahead of its hint, so each mounted HQ lease gets
// the hint again, reset first (ops.RefreshLeaseHQHints).
func (o options) hqGitStep(_ string, _ runtime.Info) error {
	origin := mate.HQIdentity(mate.LiveLookup(mate.LiveEnvStorePath)).Origin
	if err := writeHQGitHelper(filepath.Join(runtime.HomeDir(), ".gitconfig"), origin); err != nil {
		return err
	}
	if stateDir := leaseStateDir(); stateDir != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		written, err := ops.RefreshLeaseHQHints(ctx, stateDir, sshfsMountBase, origin)
		if err != nil {
			return fmt.Errorf("lease records: %w", err)
		}
		if len(written) > 0 {
			fmt.Fprintf(os.Stderr, "    → the leases %s say how to reach HQ outside zcp git ahead of it\n", strings.Join(written, ", "))
		}
	}
	return nil
}

// writeHQGitHelper writes HQ's helper for origin into the git config file at
// path, replacing whatever that entry held, so a second run changes nothing;
// an origin that names no https HQ writes nothing.
func writeHQGitHelper(path, origin string) error {
	key, helper, ok := ops.HQGitHelper(origin)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "config", "--file", path, "--replace-all", key, helper).CombinedOutput()
	if err != nil {
		return fmt.Errorf("git config %s: %w: %s", key, err, strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(os.Stderr, "    → %s answers %s with the Mate's key\n", path, strings.TrimSuffix(strings.TrimPrefix(key, "credential."), ".helper"))
	return nil
}
