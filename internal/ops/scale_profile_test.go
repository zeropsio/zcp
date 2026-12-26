package ops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// wireScaleClient reads from the mock and sends the scale through the real
// client, so the case sees the body Zerops gets.
type wireScaleClient struct {
	*platform.Mock
	wire *platform.ZeropsClient
}

func (c *wireScaleClient) SetAutoscaling(ctx context.Context, serviceID string, p platform.AutoscalingParams) (*platform.Process, error) {
	return c.wire.SetAutoscaling(ctx, serviceID, p)
}

// witness: internal/ops/manage.go | p.Profile, p.ProfileOverrides = svc.Profile, svc.ProfileOverrides → _ = svc.Profile
// witness: internal/platform/zerops_mappers.go | result.AutoscalingProfileOverrides = raw → _ = raw
func TestScale_SPKeep_ADatabaseKeepsItsProfile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		profile       string
		overrides     map[string]any
		wantProfile   any
		wantOverrides any
	}{
		{"profile", "production", nil, "production", nil},
		{"profile with overrides", "custom", map[string]any{"autovacuum_max_workers": 3}, "custom", map[string]any{"autovacuum_max_workers": 3.0}},
		{"no profile", "", nil, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("decode the scale's body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)
			const id = "AAAAAAAAAAAAAAAAAAAAAA"
			client := &wireScaleClient{
				Mock: platform.NewMock().WithServices([]platform.ServiceStack{{
					ID: id, Name: "db", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql:single@18"},
					Profile:              tt.profile, ProfileOverrides: tt.overrides,
				}}),
				wire: platform.NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv)),
			}
			if _, err := Scale(context.Background(), client, "proj-1", "db", ScaleParams{MinRAM: scaleFloatPtr(3)}); err != nil {
				t.Fatalf("Scale: %v", err)
			}
			if got := sent["autoscalingProfileId"]; got != tt.wantProfile {
				t.Errorf("autoscalingProfileId = %v, want %v", got, tt.wantProfile)
			}
			if got := sent["autoscalingProfileOverrides"]; !reflect.DeepEqual(got, tt.wantOverrides) {
				t.Errorf("autoscalingProfileOverrides = %v, want %v", got, tt.wantOverrides)
			}
			if sent["customAutoscaling"] == nil {
				t.Error("customAutoscaling was not sent")
			}
		})
	}
}
