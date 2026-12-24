package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
// tier's values, and what it waits between: a stand-up may add the same one
// beside it, and the next try finds it held.
const (
	tierValueTries = 3
	tierValueRest  = 2 * time.Second
)

// tierValues is what the pass over main's previews last brought of the tier's
// values: mains are the mains it asked HQ for the tier at, head the recipe's
// main HQ answered then, both "" for none yet.
type tierValues struct{ mains, head string }

// bring gives the project, and each of services, the variables main's AI Agent
// tier declares and they lack, once per main of the recipe repository. It asks
// HQ for the tier at each move of any main: a Merge over several repositories
// reaches the read one main at a time, the code's first, while HQ holds them
// all. gained is each service that has a value it did not start with, all of them for a
// project's. An error leaves them to the next read, whose deploys of main wait
// for it.
func (v *tierValues) bring(ctx context.Context, d devGitDeps, read hq.MateRead, services []platform.ServiceStack) (gained map[string]bool, lines []string, err error) {
	repos, err := read.Repos()
	if err != nil {
		return nil, nil, err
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
		return nil, nil, standsOnNoTier(d.stateDir)
	}
	if mains.String() == v.mains {
		return nil, nil, nil
	}
	hqc, linked := openHQ(d.httpClient, d.rt)
	if !linked {
		return nil, nil, nil
	}
	gained = map[string]bool{}
	for try := 1; ; try++ {
		var said []string
		said, err = v.try(ctx, d, hqc, services, gained)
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
	return gained, lines, err
}

// try is one try of bring, naming in gained the services that got a value.
func (v *tierValues) try(ctx context.Context, d devGitDeps, hqc hq.Client, services []platform.ServiceStack, gained map[string]bool) (lines []string, err error) {
	tier, err := hqc.RecipeTier(ctx, hq.RecipeTierMate)
	if err != nil {
		return nil, fmt.Errorf("read the application's tier: %w", err)
	}
	if tier.State != hq.RecipePresent || tier.MainHead == v.head {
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
	keys, failed := ops.AddTierProjectVariables(ctx, d.client, d.rt.ProjectID, tier.ImportYAML)
	if len(keys) > 0 {
		lines = append(lines, "added the variables "+strings.Join(keys, ", ")+", which the application's recipe declares, to the project")
		for _, svc := range services {
			gained[svc.Name] = true
		}
	}
	for _, svc := range services {
		keys, err := ops.AddTierServiceVariables(ctx, d.client, d.rt.ProjectID, tier.ImportYAML, svc)
		if len(keys) > 0 {
			gained[svc.Name] = true
			lines = append(lines, "added the variables "+strings.Join(keys, ", ")+", which the application's recipe declares, to "+svc.Name)
		}
		failed = errors.Join(failed, err)
	}
	if failed == nil {
		v.head = tier.MainHead
	}
	return lines, failed
}

// restartGained restarts a stage that runs main already and gained a value: a
// process keeps the variables it started with, and no deploy of main comes to
// start it again.
func (s mainStage) restartGained(ctx context.Context, d devGitDeps) string {
	if !s.svc.IsLive() {
		return ""
	}
	process, err := d.client.RestartService(ctx, s.svc.ID)
	if err != nil {
		return fmt.Sprintf("could not restart %s for its new variables: %v", s.svc.Name, err)
	}
	if process == nil || process.ID == "" {
		return ""
	}
	switch outcome, err := waitPreviewProcess(ctx, d.client, process.ID, processUntil, nil); {
	case err != nil:
		return fmt.Sprintf("could not see %s's restart for its new variables end: %v", s.svc.Name, err)
	case outcome != ops.ProcessFinished:
		return fmt.Sprintf("%s's restart for its new variables %s", s.svc.Name, outcome)
	}
	return ""
}
