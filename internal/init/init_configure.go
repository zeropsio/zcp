package init

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
)

// ErrNoKey is Configure's answer for a container whose live env store holds
// no ZCP_API_KEY: an installed Mate waiting for its owner has nothing to
// configure yet.
var ErrNoKey = errors.New("no " + hq.EnvKey + " in the container's environment yet: an installed Mate is configured once its owner's key is written")

// Configure is `zcp mate configure`: the steps of a Mate's container that
// need its key, every one of them idempotent, so a second run changes
// nothing (docs/spec-mate.md §2.1). The key is read from the live env store
// as it is now, so a key written after the container started is the one
// used. Each step runs whatever the one before it answered; the failures come
// back joined, each with what stops working, for the caller to say once.
func Configure(rt runtime.Info, opts ...Option) error {
	return buildOptions(opts).configure(rt)
}

func (o options) configure(rt runtime.Info) error {
	if strings.TrimSpace(mate.LiveLookup(mate.LiveEnvStorePath)(hq.EnvKey)) == "" {
		return ErrNoKey
	}
	// A Mate's container is a reader of its project's service variables: the
	// data console reads a secret the API withholds from the Mate's key in the
	// container's live env store (docs/spec-mate.md C-14).
	steps := []step{
		{"Project variable sharing", o.envAdmissionStep, "a service whose variables do not reach this container answers no_credentials in the data console"},
		{"HQ git credential", o.hqGitStep, "git in the Mate's shell outside the dev copy asks HQ for a password it cannot give"},
	}
	var errs []error
	for _, s := range steps {
		fmt.Fprintf(os.Stderr, "  → %s\n", s.name)
		if err := s.fn("", rt); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w (%s)", s.name, err, s.degraded))
		}
	}
	return errors.Join(errs...)
}

// configureStep is Configure at a container's start: a container started
// without its key says so and leaves the configuration to `zcp mate
// configure` once the key is written.
func (o options) configureStep(_ string, rt runtime.Info) error {
	err := o.configure(rt)
	if errors.Is(err, ErrNoKey) {
		fmt.Fprintf(os.Stderr, "    → %v\n", err)
		return nil
	}
	return err
}
