package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// addTierValues gives the project, and each pool and stage of a pooled part it
// holds, the variables the tier declares and they lack (SB-VALUES,
// docs/spec-mate.md §2.8b B-2): a Draft of another Mate brings its variables
// into the tier, and its code reads them here too once it merged. A stage that
// runs is restarted once when it, or the project, gained one: a running
// process keeps the variables it started with. A pool is never restarted, since
// that would stop its dev servers.
func (d standupDeps) addTierValues(ctx context.Context, src standupSource, live map[string]*platform.ServiceStack, progress *standupProgress) {
	if src.tierYAML == "" {
		return
	}
	client, projectID := d.batch.client, d.batch.projectID
	projectKeys, err := ops.AddTierProjectVariables(ctx, client, projectID, src.tierYAML)
	if err != nil {
		progress.say(fmt.Sprintf("could not add the variables the recipe declares: %v", err))
	}
	if len(projectKeys) > 0 {
		progress.say("added the tier's project variables " + strings.Join(projectKeys, ", ") + ": this project lacked them")
	}
	for _, pair := range src.tier.Pairs {
		if !pair.DevPool {
			continue
		}
		for i, rt := range append([]workflow.MateTierRuntime{pair.Dev}, pair.Stages...) {
			svc := live[rt.Hostname]
			if svc == nil {
				continue
			}
			keys, err := ops.AddTierServiceVariables(ctx, client, projectID, src.tierYAML, *svc)
			if err != nil {
				progress.say(fmt.Sprintf("could not add the variables the recipe declares: %v", err))
			}
			if len(keys) > 0 {
				progress.say("added the tier's variables " + strings.Join(keys, ", ") + " to " + svc.Name + ": it lacked them")
			}
			isStage := i > 0
			if !isStage || len(keys)+len(projectKeys) == 0 || !svc.IsLive() || !svc.HasDeployedCode() {
				continue
			}
			if _, err := client.RestartService(ctx, svc.ID); err != nil {
				progress.say(fmt.Sprintf("could not restart %s for its new variables: %v", svc.Name, err))
			}
		}
	}
}
