package ops

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/ops/git"
)

// PushHQDraftHead publishes the captured commit to its draft branch in HQ.
// A successful push confirms that HQ recorded the ref before it answered.
func PushHQDraftHead(ctx context.Context, relay git.SSHExecutor, hostname, root, repoURL, branch, head string) error {
	ref := head + ":refs/heads/" + branch
	script := hqGit("push --no-follow-tags --recurse-submodules=no -- " + shellQuote(repoURL) + " " + shellQuote(ref))
	runner := git.SSHRunner{Executor: relay, Hostname: hostname}
	if _, _, err := runner.Run(ctx, root, script); err != nil {
		return fmt.Errorf("publish draft branch: %w", err)
	}
	return nil
}
