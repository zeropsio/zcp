package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// A merged Draft's variables arrive with it in main's AI Agent tier
// (draftValues), and its code reads them in every other Mate of the
// application from the moment main's previews there run it. So the pass over
// main's previews gives the project what the tier declares and it lacks before
// it deploys main (docs/spec-mate.md §2.8e).

// tierValueTries and tierValueRest are how often one pass tries to add the
// tier's values, and what it waits between: a stand-up may create the same
// service beside it, and the next try finds it there.
const (
	tierValueTries = 3
	tierValueRest  = 2 * time.Second
)

// tierValues is what the pass over main's previews last brought of the tier's
// values: mains are the mains it asked HQ for the tier at, head the recipe's
// main HQ answered then, both "" for none yet. tier is that tier, and moved the
// variables of it that wait for a service's next version, by service.
type tierValues struct {
	mains, head, tier string
	moved             map[string]movedValues
}

// movedValues are the variables main took out of a service's zerops.yaml into
// the tier, while the service ran version, whose zerops.yaml still gives them.
type movedValues struct {
	version string
	keys    []string
}

// bring gives the project, and each of services, the variables main's AI Agent
// tier declares and they lack, once per main of the recipe repository. It asks
// HQ for the tier at each move of any main: a Merge over several repositories
// reaches the read one main at a time, the code's first, while HQ holds them
// all. It records each service that has a value it did not start with
// (gainedStages), all of them for a project's. An error leaves them to the
// next pass, whose deploys of main wait for it.
func (v *tierValues) bring(ctx context.Context, d devGitDeps, read hq.MateRead, services []platform.ServiceStack) (lines []string, err error) {
	repos, err := read.Repos()
	if err != nil {
		return nil, err
	}
	var recipe bool
	var mains strings.Builder
	for _, repo := range repos {
		if repo.MainHead != nil {
			recipe = recipe || repo.Name == hq.RecipeRepo
			fmt.Fprintf(&mains, "%s %s\n", repo.Name, *repo.MainHead)
		}
	}
	if !recipe {
		*v = tierValues{}
		return nil, standsOnNoTier(d.stateDir)
	}
	if mains.String() == v.mains {
		return nil, nil
	}
	hqc, linked := openHQ(d.httpClient, d.rt)
	if !linked {
		return nil, nil
	}
	for try := 1; ; try++ {
		var said []string
		said, err = v.try(ctx, d, hqc, services)
		lines = append(lines, said...)
		if err == nil || try == tierValueTries || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(tierValueRest):
		}
	}
	if err == nil {
		v.mains = mains.String()
	}
	return lines, err
}

// try is one try of bring.
func (v *tierValues) try(ctx context.Context, d devGitDeps, hqc hq.Client, services []platform.ServiceStack) (lines []string, err error) {
	tier, err := hqc.RecipeTier(ctx, hq.RecipeTierMate)
	if err != nil {
		return nil, fmt.Errorf("read the application's tier: %w", err)
	}
	if tier.State != hq.RecipePresent {
		// What the tier declared and a service still waited for went with it.
		v.head, v.tier, v.moved = "", "", nil
		return nil, nil
	}
	if tier.MainHead == v.head {
		return nil, nil
	}
	// A value of the tier may read a service that came with it, so the
	// services come first.
	added, err := addTierServices(ctx, d.client, d.rt.ProjectID, d.stateDir, bearerService(d.rt), tier.ImportYAML)
	if err != nil {
		return nil, fmt.Errorf("the application's recipe: %w", err)
	}
	if len(added) > 0 {
		lines = append(lines, "created "+strings.Join(added, ", ")+", which the application's recipe lists, in the project")
	}
	names := make([]string, 0, len(services))
	for _, svc := range services {
		names = append(names, svc.Name)
	}
	gained := gainedIn(d.stateDir)
	keys, failed := ops.AddTierProjectVariables(ctx, gainingClient{d.client, gained, names}, d.rt.ProjectID, tier.ImportYAML)
	if len(keys) > 0 {
		lines = append(lines, "added the variables "+strings.Join(keys, ", ")+", which the application's recipe declares, to the project")
	}
	v.tier, v.moved = tier.ImportYAML, map[string]movedValues{}
	for _, svc := range services {
		line, _, err := v.addTo(ctx, d, svc, nil, false)
		if line != "" {
			lines = append(lines, line)
		}
		failed = errors.Join(failed, err)
	}
	if failed == nil {
		v.head = tier.MainHead
	}
	return lines, failed
}

// addTo gives svc the tier's variables it lacks, of only alone when it names
// any, and keeps in moved those its running version still gives; after an error
// moved stays as it was, to be tried again. ended is whether main's version on
// svc ended without going active. gained is whether it stored one.
func (v *tierValues) addTo(ctx context.Context, d devGitDeps, svc platform.ServiceStack, only []string, ended bool) (line string, gained bool, err error) {
	done, err := ops.AddTierServiceVariables(ctx, gainingClient{d.client, gainedIn(d.stateDir), []string{svc.Name}}, d.rt.ProjectID, v.tier, svc, only, ended)
	if len(done.Added) > 0 {
		line = "added the variables " + strings.Join(done.Added, ", ") + ", which the application's recipe declares, to " + svc.Name
	}
	switch {
	case err != nil:
	case len(done.Waiting) > 0:
		v.moved[svc.Name] = movedValues{version: runningVersionID(svc), keys: done.Waiting}
	default:
		delete(v.moved, svc.Name)
	}
	return line, len(done.Added) > 0, err
}

// addMoved gives each of services that runs another version since, or is one of
// left, where main's version did not go active, the variables that waited for
// one: main's version may have failed for the lack of them. It names the
// services that gained any, and those for the next try, which restarts them.
func (v *tierValues) addMoved(ctx context.Context, d devGitDeps, services []platform.ServiceStack, left []string) (lines, gained, unread []string, err error) {
	for _, svc := range services {
		moved, waits := v.moved[svc.Name]
		ended := slices.Contains(left, svc.Name)
		if !waits || !ended && moved.version == runningVersionID(svc) {
			continue
		}
		line, added, failed := v.addTo(ctx, d, svc, moved.keys, ended)
		if added {
			lines = append(lines, line)
		}
		switch {
		case failed != nil:
			unread, err = append(unread, svc.Name), errors.Join(err, failed)
		case added:
			gained = append(gained, svc.Name)
		}
	}
	return lines, gained, unread, err
}

func runningVersionID(svc platform.ServiceStack) string {
	if svc.ActiveAppVersion == nil {
		return ""
	}
	return svc.ActiveAppVersion.ID
}

// gainedStages is the record of the services that gained a value and have not
// started since, in zcp's state directory: it stands before the value is
// stored, so neither a lost answer nor zcp's end loses their restart.
type gainedStages struct {
	mu   sync.Mutex
	path string
}

func gainedIn(stateDir string) *gainedStages {
	return &gainedStages{path: filepath.Join(stateDir, "preview-gained.json")}
}

// names is the record, none when zcp cannot read it.
func (g *gainedStages) names() []string {
	raw, err := os.ReadFile(g.path)
	if err != nil {
		return nil
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		return nil
	}
	return names
}

func (g *gainedStages) has(name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.names(), name)
}

// add records names.
func (g *gainedStages) add(names []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	held := g.names()
	all := slices.Clone(held)
	for _, name := range names {
		if !slices.Contains(all, name) {
			all = append(all, name)
		}
	}
	if len(all) == len(held) {
		return nil
	}
	return writeHosts(g.path, all)
}

// drop takes name, started since, off the record.
func (g *gainedStages) drop(name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	held := g.names()
	if !slices.Contains(held, name) {
		return nil
	}
	return writeHosts(g.path, slices.DeleteFunc(held, func(other string) bool { return other == name }))
}

// gainingClient records names, the services a value reaches, before Zerops is
// asked to store it.
type gainingClient struct {
	platform.Client
	gained *gainedStages
	names  []string
}

func (c gainingClient) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	if err := c.gained.add(c.names); err != nil {
		return nil, err
	}
	return c.Client.CreateProjectEnv(ctx, projectID, key, content, sensitive)
}

func (c gainingClient) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	if err := c.gained.add(c.names); err != nil {
		return nil, err
	}
	return c.Client.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive)
}
