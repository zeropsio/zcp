package workflow

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/compute_envelope.go | return func(c *envelopeConfig) { c.edit = true } → return func(c *envelopeConfig) { c.edit = false }
func TestEditEnvelope_IG2_DoesNotReadOrWriteWorkFile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		edit      bool
		wantError bool
	}{
		{"edit ignores corrupt deploy session", true, false},
		{"deploy reads corrupt deploy session", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := workSessionPath(dir, os.Getpid())
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			const before = "{corrupt deploy session"
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			var options []EnvelopeOption
			if tt.edit {
				options = append(options, WithEditPhase())
			}
			env, err := ComputeEnvelope(context.Background(), nil, dir, "", runtime.Info{}, time.Time{}, options...)
			if (err != nil) != tt.wantError {
				t.Fatalf("envelope error = %v, want error %v", err, tt.wantError)
			}
			if tt.edit && (env.Phase != PhaseDevelopEdit || env.WorkSession != nil) {
				t.Errorf("edit envelope = %+v", env)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != before {
				t.Errorf("work file = %q, error %v", after, err)
			}
		})
	}
}

// witness: internal/workflow/render.go | for _, copy := range copies { → for _, copy := range copies[:1] {
func TestEditCopies_IG3_RendersEveryCopyAndStep(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		copies []WhereCopy
		want   []string
	}{
		{"one copy", []WhereCopy{{Name: "pool-1", Branch: "one", Step: &EditStep{Action: "commit", Copy: "pool-1"}}}, []string{"pool-1", "commit"}},
		{"both copies", []WhereCopy{{Name: "pool-1", Branch: "one", Step: &EditStep{Action: "commit", Copy: "pool-1"}}, {Name: "pool-2", Branch: "two", Step: &EditStep{Action: "push", Copy: "pool-2"}}}, []string{"pool-1", "commit", "pool-2", "push"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := RenderEditCopies(WhereFacts{Copies: tt.copies})
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("briefing %q lacks %q", got, want)
				}
			}
		})
	}
}

// witness: internal/workflow/compute_envelope.go | HasLiveCode:  svc.HasDeployedCode(), → HasLiveCode:  false,
func TestEditLiveCode_IG4_ProjectsTheActiveVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		active *platform.ActiveAppVersionDigest
		want   bool
	}{
		{"absent", nil, false},
		{"empty placeholder", &platform.ActiveAppVersionDigest{ID: "v1", Source: platform.AppVersionSourceNone}, false},
		{"real deploy", &platform.ActiveAppVersionDigest{ID: "v2", Source: "CLI", Built: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := platform.ServiceStack{Name: "dev", ActiveAppVersion: tt.active}
			if got := buildOneSnapshot(svc, nil, nil).HasLiveCode; got != tt.want {
				t.Errorf("has live code = %v, want %v", got, tt.want)
			}
		})
	}
}

// witness: internal/content/atoms/develop-edit.md | phases: [develop-edit] → phases: [develop-active]
func TestEditBriefing_IG5_SelectsEditGuidance(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("load atoms: %v", err)
	}
	for _, tt := range []struct {
		name    string
		phase   Phase
		runtime topology.RuntimeClass
		want    bool
	}{
		{"classic edit", PhaseDevelopEdit, topology.RuntimeDynamic, true},
		{"pool edit", PhaseDevelopEdit, topology.RuntimePool, true},
		{"deploy session", PhaseDevelopActive, topology.RuntimeDynamic, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: tt.phase, Environment: EnvContainer, Mate: true,
				Services: []ServiceSnapshot{{Hostname: "dev", RuntimeClass: tt.runtime}}}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("synthesize: %v", err)
			}
			if got := atomFired(matches, "develop-edit"); got != tt.want {
				t.Errorf("edit guidance = %t, want %t", got, tt.want)
			}
		})
	}
}

// witness: internal/content/atoms/develop-dev-pool-mate.md | phases: [develop-active, develop-edit] → phases: [develop-active]
func TestEditBriefing_IG6_SelectsThePoolLoop(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("load atoms: %v", err)
	}
	for _, tt := range []struct {
		name    string
		runtime topology.RuntimeClass
		want    bool
	}{
		{"pool", topology.RuntimePool, true},
		{"classic", topology.RuntimeDynamic, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: PhaseDevelopEdit, Environment: EnvContainer, Mate: true,
				Services: []ServiceSnapshot{{Hostname: "dev", RuntimeClass: tt.runtime}}}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("synthesize: %v", err)
			}
			if got := atomFired(matches, "develop-dev-pool-mate"); got != tt.want {
				t.Errorf("pool guidance = %t, want %t", got, tt.want)
			}
		})
	}
}

// witness: internal/content/atoms/develop-dev-pool.md | mate: [outside] → mate: [in]
func TestPoolBriefing_IG7_UsesThePlacementGuidance(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("load atoms: %v", err)
	}
	for _, tt := range []struct {
		name                  string
		phase                 Phase
		mate, outside, inside bool
	}{
		{"standalone", PhaseDevelopActive, false, true, false},
		{"mate deploy session", PhaseDevelopActive, true, false, true},
		{"mate edit", PhaseDevelopEdit, true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: tt.phase, Environment: EnvContainer, Mate: tt.mate,
				Services: []ServiceSnapshot{{Hostname: "pool", RuntimeClass: topology.RuntimePool}}}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("synthesize: %v", err)
			}
			if outside, inside := atomFired(matches, "develop-dev-pool"), atomFired(matches, "develop-dev-pool-mate"); outside != tt.outside || inside != tt.inside {
				t.Errorf("pool guidance outside=%v mate=%v, want %v, %v", outside, inside, tt.outside, tt.inside)
			}
			if !tt.mate {
				return
			}
			for _, match := range matches {
				if match.AtomID != "develop-dev-pool-mate" {
					continue
				}
				body := strings.Join(strings.Fields(match.Body), " ")
				for _, instruction := range []string{
					"pass `base` with `main` or the chosen `change` and `version`",
					"For new work pass `place`: `grouping` `same-draft:<N>`",
					"On `placed.waitsFor`, say to accept #N first and end your turn.",
					"`candidates.start` with no Draft open, call acquire with `ask`",
					"On `requested.start`, say one sentence and end your turn.",
				} {
					if !strings.Contains(body, instruction) {
						t.Errorf("Mate pool briefing is missing starting guidance %q", instruction)
					}
				}
				_, stage, ok := strings.Cut(match.Body, "**A change's previews.**")
				if !ok {
					t.Fatal("Mate pool guidance has no stage section")
				}
				stage, _, ok = strings.Cut(stage, "**A pool or stage that is not built.**")
				if !ok {
					t.Fatal("Mate pool guidance has no unbuilt section after stage")
				}
				if !strings.Contains(stage, `zerops_knowledge uri="zerops://atoms/develop-mate-accept"`) || strings.Contains(stage, "zerops_deploy") {
					t.Errorf("Mate Preview guidance lacks the one reference or offers a deploy: %s", stage)
				}
			}
			if body, found, reference := LookupReferenceAtomBody(corpus, "develop-mate-accept"); !found || !reference || body == "" {
				t.Error("Mate Preview guidance points to an unreadable atom")
			}
		})
	}
}

// witness: internal/content/atoms/idle-dev-pool-entry.md | mate: [outside] → mate: [in]
func TestPoolIdle_IG8_UsesThePlacementGuidance(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("load atoms: %v", err)
	}
	for _, tt := range []struct {
		name                  string
		mate, outside, inside bool
	}{
		{"standalone", false, true, false},
		{"mate", true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, Mate: tt.mate,
				Services: []ServiceSnapshot{{Hostname: "pool", RuntimeClass: topology.RuntimePool}}}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("synthesize: %v", err)
			}
			if outside, inside := atomFired(matches, "idle-dev-pool-entry"), atomFired(matches, "idle-dev-pool-entry-mate"); outside != tt.outside || inside != tt.inside {
				t.Errorf("idle pool guidance outside=%v mate=%v, want %v, %v", outside, inside, tt.outside, tt.inside)
			}
		})
	}
}
