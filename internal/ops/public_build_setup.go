package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// PublicBuildSetup is which setup of its public repository's zerops.yaml a
// running service was built from. The platform returns none, and where an
// import names none it builds the setup named like the hostname, so a tier
// that leaves it out creates a service whose build fails.
type PublicBuildSetup struct {
	// Name is the setup an import has to name, "" where the platform finds
	// it by the hostname or no zerops.yaml could be found.
	Name string
	// Unread reports a repository that serves no zerops.yaml.
	Unread bool
	// Unknown are the setups declared where nothing tells which one built
	// the service.
	Unknown []string
}

// publicBuildYamls keeps each version's zerops.yaml by the version and its
// address: a version is built once, and a recipe is composed many times.
var publicBuildYamls sync.Map

// ReadPublicBuildSetup reads the zerops.yaml of the public repository shape
// was built from and picks its setup (bundle.PublicBuildSetup), on the
// default branch: a tier names the repository alone, and that is what it
// builds. A git host
// that did not answer is an error: what it declares is unknown then, and a
// tier written without it would lose the setup main holds.
func ReadPublicBuildSetup(ctx context.Context, shape ServiceShape, hostname, serviceType string) (PublicBuildSetup, error) {
	rawURL, err := rawZeropsYamlURL(shape.PublicGitURL, "HEAD")
	if err != nil {
		return PublicBuildSetup{Unread: true}, nil //nolint:nilerr // a host with no raw address has no file to read
	}
	key := shape.AppVersionID + " " + rawURL
	kept, ok := publicBuildYamls.Load(key)
	body, _ := kept.(string)
	if !ok {
		body, err = rawGitYamlFetcher(ctx, rawURL)
		if errors.Is(err, errRawYamlAbsent) {
			body, err = rawGitYamlFetcher(ctx, strings.TrimSuffix(rawURL, "zerops.yaml")+zeropsYmlFallback)
		}
		if errors.Is(err, errRawYamlAbsent) {
			return PublicBuildSetup{Unread: true}, nil
		}
		if err != nil {
			return PublicBuildSetup{}, fmt.Errorf("read %s: %w", rawURL, err)
		}
		publicBuildYamls.Store(key, body)
	}
	name, declared, known := bundle.PublicBuildSetup(body, hostname, serviceType)
	switch {
	case len(declared) == 0:
		return PublicBuildSetup{Unread: true}, nil
	case !known:
		return PublicBuildSetup{Unknown: declared}, nil
	case strings.TrimSpace(name) == hostname && slices.Contains(declared, hostname):
		return PublicBuildSetup{}, nil
	}
	return PublicBuildSetup{Name: name}, nil
}

// OverridePublicBuildYamlForTest replaces the read of a public repository's
// zerops.yaml and returns what puts it back.
func OverridePublicBuildYamlForTest(read func(ctx context.Context, rawURL string) (string, error)) (restore func()) {
	previous := rawGitYamlFetcher
	rawGitYamlFetcher = read
	return func() { rawGitYamlFetcher = previous }
}
