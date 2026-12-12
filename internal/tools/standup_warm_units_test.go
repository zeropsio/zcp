package tools

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
)

// witness: internal/tools/standup_pooled.go | if err == nil && bearer != "" && d.warm != nil { → if d.warm != nil && false {
// witness: internal/tools/standup_pooled.go | if err == nil && bearer != "" && d.warm != nil { → if d.warm != nil {
func TestPooledPlan_PPWarm_APoolThatCanServeIsToppedUp(t *testing.T) {
	t.Parallel()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name   string
		ended  bool
		bearer string
		err    error
		warmed bool
	}{
		{"its bearer resolves", false, "token", nil, true},
		{"its bearer is still literal", true, "", nil, false},
		{"its bearer cannot be written", false, "", errors.New("no service id"), false},
	} {
		var warmed []string
		d := standupDeps{
			readBearer: func(context.Context, string) (string, error) { return tc.bearer, tc.err },
			warm:       func(_ context.Context, pool string) { warmed = append(warmed, pool) },
		}
		rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{{host: "apipool", kind: mate.RowPool}})
		ctx := context.Background()
		if tc.ended {
			ctx = ended
		}
		d.confirmBearer(ctx, "apipool", rows)
		if got := len(warmed) == 1 && warmed[0] == "apipool"; got != tc.warmed || len(warmed) > 1 {
			t.Errorf("%s: topped up %v, want %t", tc.name, warmed, tc.warmed)
		}
	}
}
