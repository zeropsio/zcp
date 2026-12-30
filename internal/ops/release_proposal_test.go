// Tests for: ops/app_proposal.go — what a release proposal tells the agent
// production's setup creates.

package ops

import (
	"strings"
	"testing"
)

// witness: internal/ops/app_proposal.go | if strings.TrimSpace(svc.BuildFromGit) != "" && strings.TrimSpace(svc.Hostname) != "" { → if strings.TrimSpace(svc.Hostname) != "" {
// witness: internal/ops/app_proposal.go | if yaml.Unmarshal([]byte(tier.ImportYAML), &doc) != nil { → if false {
func TestProposeRelease_ROSetup_TheNoteNamesThePartsProductionsSetupBuilds(t *testing.T) {
	t.Parallel()
	const parts = `project:
  name: shop production
services:
  - hostname: db
    type: postgresql:ha@18
  - hostname: api
    type: go@1.22
    zeropsSetup: api
    buildFromGit: https://hq.example/git/o/a/app
  - hostname: app
    type: nodejs@22
    zeropsSetup: app
    buildFromGit: https://hq.example/git/o/a/app
`
	const dbOnly = `services:
  - hostname: db
    type: postgresql:ha@18
`
	for _, tc := range []struct {
		name   string
		tier   ProductionTier
		says   []string
		denies []string
	}{
		{"a setup building parts", ProductionTier{Present: true, ImportYAML: parts},
			[]string{"builds api and app:", "never creates a part production's setup does not list"}, []string{"db"}},
		{"a setup building none", ProductionTier{Present: true, ImportYAML: dbOnly},
			[]string{"builds no part from a repository, so this release creates none", "never creates a part"}, []string{"db"}},
		{"no setup", ProductionTier{ImportYAML: parts}, nil, []string{"setup"}},
		{"a setup that does not read", ProductionTier{Present: true, ImportYAML: "services: ["}, nil, []string{"setup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			note := ReleaseSetupNote(tc.tier)
			if tc.says == nil && note != "" {
				t.Fatalf("note = %q, want nothing", note)
			}
			for _, want := range tc.says {
				if !strings.Contains(note, want) {
					t.Errorf("note = %q, want it to say %q", note, want)
				}
			}
			for _, not := range tc.denies {
				if strings.Contains(note, not) {
					t.Errorf("note = %q, want it never to say %q", note, not)
				}
			}
		})
	}
}

// witness: internal/ops/app_proposal.go | If production's setup still lists the service and production still lacks it, the next release → The next release
func TestProposeRelease_RORetry_OnlyServicesStillInTheSetupGetAnotherAttempt(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"zerops_observe action=deployments", "reason", "evidence.processes[].error",
		"name the service", "explain what failed",
		"If production's setup still lists the service and production still lacks it, the next release tries to create it again",
		"Never tell the person to run the deploy again",
	} {
		if !strings.Contains(ReleaseNote, want) {
			t.Errorf("release advice lacks %q in %q", want, ReleaseNote)
		}
	}
	if strings.Contains(ReleaseNote, "zerops_propose_") {
		t.Errorf("release advice asks for another proposal in %q", ReleaseNote)
	}
}
