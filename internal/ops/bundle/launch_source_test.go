package bundle

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/bundle/helpers.go | r.ServiceEnvs = orderedLaunchEnvs(r.ServiceEnvs) → r.ServiceEnvs = nil
func TestBuildLaunch_LNReview_TheSnapshotFollowsTheSource(t *testing.T) {
	t.Parallel()
	build := func(change func(*LaunchBundleInputs)) *LaunchBundle {
		t.Helper()
		in := launchInputsWith(launchYAMLNoDBRef, []ProjectEnvVar{{Key: "COLOR", Value: "blue"}, {Key: "REGION", Value: "west"}})
		in.Runtimes[0].SourceName = "app"
		in.Runtimes[0].ServiceEnvs = []ProjectEnvVar{{Key: "LOG_LEVEL", Value: "info"}, {Key: "COLOR", Value: "red"}}
		in.Runtimes[0].Scaling = &Scaling{MinContainers: 3}
		change(&in)
		b, err := BuildLaunch(in, map[string]topology.SecretClassification{
			"COLOR": topology.SecretClassPlainConfig, "LOG_LEVEL": topology.SecretClassPlainConfig,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	base := build(func(*LaunchBundleInputs) {})
	for _, tc := range []struct {
		name   string
		change func(*LaunchBundleInputs)
	}{
		{"service value", func(in *LaunchBundleInputs) { in.Runtimes[0].ServiceEnvs[0].Value = "debug" }},
		{"service sensitivity", func(in *LaunchBundleInputs) { in.Runtimes[0].ServiceEnvs[1].Sensitive = true }},
		{"project sensitivity", func(in *LaunchBundleInputs) { in.ProjectEnvs[0].Sensitive = true }},
		{"source scale", func(in *LaunchBundleInputs) { in.Runtimes[0].Scaling.MinContainers = 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			changed := build(tc.change)
			if base.ImportYAML == changed.ImportYAML {
				t.Fatal("the change did not reach the import")
			}
			if changed.CompareSource(base.SourceSnapshot) != SourceChanged || base.CompareSource(changed.SourceSnapshot) != SourceChanged {
				t.Error("different imports have the same source snapshot")
			}
		})
	}
	same := build(func(in *LaunchBundleInputs) {
		slices.Reverse(in.ProjectEnvs)
		slices.Reverse(in.Runtimes[0].ServiceEnvs)
		in.Runtimes[0].ProdHostname = "shop"
		in.Runtimes[0].MinContainers = 1
		in.Variant = VariantLaunchExisting
	})
	if base.CompareSource(SourceSnapshot{}) != SourceUnreviewed {
		t.Error("a direct launch has no review")
	}
	if same.CompareSource(base.SourceSnapshot) != SourceUnchanged {
		t.Error("variable order or production choices changed the source snapshot")
	}
}
