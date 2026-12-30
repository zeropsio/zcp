package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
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
	source            standupSource
	cleared           bool
	moved             map[string]movedValues
}

// movedValues are the variables main took out of a service's zerops.yaml into
// the tier, while the service ran version, whose zerops.yaml still gives them.
type movedValues struct {
	version string
	keys    []string
}

// A merge can reach the state file one main at a time, the code's first.
func (v *tierValues) recipe(ctx context.Context, d devGitDeps, read hq.MateRead, app string) (*tierGate, error) {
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
		return nil, nil //nolint:nilnil // an application without a tier has no gate, distinct from an unread one
	}
	hqc, linked := openHQ(d.httpClient, d.rt)
	if !linked {
		return nil, hq.ErrNoIdentity
	}
	if app != v.source.appID {
		*v = tierValues{}
	}
	if mains.String() != v.mains {
		var tier hq.RecipeTier
		err := tryTier(ctx, func() (err error) {
			tier, err = hqc.RecipeTier(ctx, hq.RecipeTierMate)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("read the application's tier: %w", err)
		}
		src := standupSource{appID: app, head: tier.MainHead, tierYAML: tier.ImportYAML}
		switch tier.State {
		case hq.RecipeAbsent:
			v.head, v.tier, v.moved = "", "", nil
		case hq.RecipePresent:
			if src.head == "" {
				return nil, errors.New("HQ did not name the recipe commit")
			}
			recorded, err := workflow.ListServiceMetas(d.stateDir)
			if err != nil {
				return nil, err
			}
			src.tier, err = workflow.ParseMateTier(src.tierYAML, hqc.Address(), app, recorded...)
			if err != nil && !errors.Is(err, workflow.ErrMateTierNoPairs) {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown recipe state %q", tier.State)
		}
		v.source, v.mains = src, mains.String()
	}
	if v.source.tierYAML == "" {
		return nil, nil //nolint:nilnil // an application without a tier has no gate, distinct from an unread one
	}
	return &tierGate{client: d.client, hqc: hqc, project: d.rt.ProjectID, stateDir: d.stateDir, rt: d.rt}, nil
}

// bring adds the variables once per recipe head, after the gate admits main.
func (v *tierValues) bring(ctx context.Context, d devGitDeps, g *tierGate, services []platform.ServiceStack) (lines []string, err error) {
	if v.source.head == v.head {
		return nil, nil
	}
	err = tryTier(ctx, func() error {
		said, err := v.try(ctx, d, g, services)
		lines = append(lines, said...)
		return err
	})
	return lines, err
}

func tryTier(ctx context.Context, try func() error) error {
	for n := 1; ; n++ {
		err := try()
		if err == nil || n == tierValueTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tierValueRest):
		}
	}
}

func (v *tierValues) try(ctx context.Context, d devGitDeps, g *tierGate, services []platform.ServiceStack) (lines []string, failed error) {
	if len(g.report.Needs) == 0 {
		lines, failed = g.addProject(ctx)
		if failed != nil {
			return lines, failed
		}
	}
	v.tier, v.moved = g.yaml, map[string]movedValues{}
	for _, svc := range services {
		line, _, err := v.addTo(ctx, d, svc, nil, false)
		if line != "" {
			lines = append(lines, line)
		}
		failed = errors.Join(failed, err)
	}
	if failed == nil {
		v.head = v.source.head
	}
	return lines, failed
}

// addTo gives svc the tier's variables it lacks, of only alone when it names
// any, and keeps in moved those its running version still gives; after an error
// moved stays as it was, to be tried again. ended is whether main's version on
// svc ended without going active. gained is whether it stored one.
func (v *tierValues) addTo(ctx context.Context, d devGitDeps, svc platform.ServiceStack, only []string, ended bool) (line string, gained bool, err error) {
	done, err := ops.AddTierServiceVariables(ctx, gaining(d.client, d.stateDir, []string{svc.Name}), d.rt.ProjectID, v.tier, svc, only, ended)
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
// started since, one file each in a directory of zcp's state directory. A pass
// moves a service's file aside before it looks at the service (take) and
// removes that one alone (settle), so a value gained meanwhile leaves its own
// file. zcp's processes write it at once, and no write reads what another wrote.
type gainedStages struct{ dir string }

func gainedIn(stateDir string) gainedStages {
	return gainedStages{dir: filepath.Join(stateDir, "preview-gained")}
}

func (g gainedStages) gained(name string) string { return filepath.Join(g.dir, name) }
func (g gainedStages) taken(name string) string  { return filepath.Join(g.dir, name+".taken") }

// add records that each of names gained a value.
func (g gainedStages) add(names []string) error {
	if len(names) == 0 {
		return nil
	}
	if err := os.MkdirAll(g.dir, 0o700); err != nil {
		return fmt.Errorf("record the services to restart: %w", err)
	}
	for _, name := range names {
		if err := os.WriteFile(g.gained(name), nil, 0o600); err != nil {
			return fmt.Errorf("record that %s is to restart: %w", name, err)
		}
	}
	return nil
}

// take is whether name gained a value it has not started with, by this pass's
// record or one an earlier pass took and did not settle; true beside an error,
// so that an unread record is not settled.
func (g gainedStages) take(name string) (bool, error) {
	err := os.Rename(g.gained(name), g.taken(name))
	if errors.Is(err, fs.ErrNotExist) {
		_, err = os.Stat(g.taken(name))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("could not read whether %s is to restart: %w", name, err)
	}
	return true, nil
}

// settle ends what take answered for name.
func (g gainedStages) settle(name string) error {
	if err := os.Remove(g.taken(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("record that %s needs no restart: %w", name, err)
	}
	return nil
}

// migrateGained moves the record of a zcp that kept it as one JSON list,
// preview-gained.json, to a file per service.
func migrateGained(stateDir string) error {
	path := filepath.Join(stateDir, "preview-gained.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the services to restart: %w", err)
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return fmt.Errorf("read the services to restart from %s: %w", path, err)
	}
	if err := gainedIn(stateDir).add(names); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove the services to restart: %w", err)
	}
	return nil
}

// gainingClient records names, the services a value reaches, before Zerops is
// asked to store it, so a lost answer loses no restart. It records them again
// once Zerops has it: a restart before then starts without the value.
type gainingClient struct {
	platform.Client
	gained  gainedStages
	names   []string
	storing *sync.Map // the processes that store a value
}

func gaining(client platform.Client, stateDir string, names []string) gainingClient {
	return gainingClient{Client: client, gained: gainedIn(stateDir), names: names, storing: &sync.Map{}}
}

func (c gainingClient) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	return c.store(func() (*platform.Process, error) {
		return c.Client.CreateProjectEnv(ctx, projectID, key, content, sensitive)
	})
}

func (c gainingClient) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	return c.store(func() (*platform.Process, error) {
		return c.Client.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive)
	})
}

func (c gainingClient) UpdateProjectEnv(ctx context.Context, envID, key, content string, sensitive bool) (*platform.Process, error) {
	return c.store(func() (*platform.Process, error) {
		return c.Client.UpdateProjectEnv(ctx, envID, key, content, sensitive)
	})
}

func (c gainingClient) UpdateServiceEnvVar(ctx context.Context, userDataID, key, content string, sensitive bool) (*platform.Process, error) {
	return c.store(func() (*platform.Process, error) {
		return c.Client.UpdateServiceEnvVar(ctx, userDataID, key, content, sensitive)
	})
}

func (c gainingClient) store(ask func() (*platform.Process, error)) (*platform.Process, error) {
	if err := c.gained.add(c.names); err != nil {
		return nil, err
	}
	process, err := ask()
	if err != nil && !unanswered(err) {
		return process, err // refused: nothing is stored
	}
	if process != nil && process.ID != "" {
		c.storing.Store(process.ID, true)
	}
	if again := c.gained.add(c.names); err == nil {
		err = again
	}
	return process, err
}

// GetProcess records names once more when the process storing a value ended.
func (c gainingClient) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := c.Client.GetProcess(ctx, id)
	if err != nil || process == nil || !ops.ProcessOutcomeOf(process.Status).Ended() {
		return process, err
	}
	if _, stores := c.storing.LoadAndDelete(id); stores {
		err = c.gained.add(c.names)
	}
	return process, err
}
