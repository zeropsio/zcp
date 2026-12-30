package ops

import (
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// sentence: NP-GENERATED
// witness: internal/ops/generated_env.go | && !changed.After(row.Changed), nil → , nil
// witness: internal/ops/generated_env.go | row.ID == id && → true &&
// witness: internal/ops/generated_env.go | drawn[env.Key] = env.Generated → drawn[env.Key] = drawn[env.Key] || env.Generated
// witness: internal/ops/env.go | pairs[at[k]].generated = generateString.MatchString(inputs[k]) → pairs[at[k]].generated = true
func TestGeneratedEnv_NPGenerated_OnlyTheRowZcpDrewIsGenerated(t *testing.T) {
	t.Parallel()
	set := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	svc := platform.ServiceStack{ID: "svc-api", Name: "api"}
	mock := platform.NewMock().WithServices([]platform.ServiceStack{svc}).
		WithProjectEnv([]platform.ProjectEnvVar{
			{ID: "row-drawn", Key: "GREETER_TOKEN", LastUpdate: set},
			{ID: "row-given", Key: "PARTNER_TOKEN", LastUpdate: set},
			{ID: "row-around", Key: "SMTP_URL", LastUpdate: set},
			{ID: "row-over", Key: "MAP_KEY", LastUpdate: set},
		})
	stateDir := t.TempDir()
	record := func(hostname string, variables ...string) {
		result, err := EnvSet(t.Context(), mock, "proj-1", hostname, hostname == "", variables, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := RecordGeneratedEnvs(t.Context(), mock, "proj-1", stateDir, result); err != nil {
			t.Fatal(err)
		}
	}
	record("", "GREETER_TOKEN=<@generateRandomString(<48>)>", "PARTNER_TOKEN=given-by-a-partner", "SMTP_URL=smtp://shop:<@generateRandomString(<32>)>@mail")
	record("", "MAP_KEY=<@generateRandomString(<48>)>", "MAP_KEY=given-by-a-partner")
	record("api", "GREETER_TOKEN=<@generateRandomString(<48>)>")

	tests := []struct {
		name, hostname, key, id string
		changed                 time.Time
		want                    bool
	}{
		{"the project's row zcp wrote", "", "GREETER_TOKEN", "row-drawn", set, true},
		{"the service's row zcp wrote", "api", "GREETER_TOKEN", "udata-svc-api-GREETER_TOKEN", time.Time{}, true},
		{"the row changed since", "", "GREETER_TOKEN", "row-drawn", set.Add(time.Second), false},
		{"another row under the key", "", "GREETER_TOKEN", "row-new", set, false},
		{"a value somebody gave", "", "PARTNER_TOKEN", "row-given", set, false},
		{"a value somebody gave after the drawn one, in one call", "", "MAP_KEY", "row-over", set, false},
		{"a value drawn in part", "", "SMTP_URL", "row-around", set, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := GeneratedEnv(stateDir, tt.hostname, tt.key, tt.id, tt.changed)
			if err != nil || got != tt.want {
				t.Errorf("GeneratedEnv = %v (%v), want %v", got, err, tt.want)
			}
		})
	}
}
