package matestart

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/matestart/mate_free_ram.go | if _, err := os.Stat(marker); err == nil || !errors.Is(err, os.ErrNotExist) { → if _, err := os.Stat(marker); errors.Is(err, os.ErrClosed) {
func TestHoldMateFreeRAMOnce_MSFreeRAM_OnceThenMarked(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		reserve    float64
		writeErr   error
		wantMarker bool
		wantSaid   string
	}{
		{name: "2 GB written once", reserve: 2, wantMarker: true, wantSaid: "set zcp's own minimum free RAM to 1 GB / 10 %"},
		{name: "already 1 GB, marked without a write", reserve: 1, wantMarker: true},
		{name: "refused write leaves it for the next start", reserve: 2, writeErr: errors.New("403 insufficientPermissions"), wantSaid: "left for the next start"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().WithServices([]platform.ServiceStack{{
				ID: "svc-zcp", Name: "zcp", Mode: "NON_HA",
				CustomAutoscaling: &platform.CustomAutoscaling{MinRAM: 2, MinFreeRAMGB: tt.reserve, MinFreeRAMPercent: 10},
			}})
			if tt.writeErr != nil {
				mock.WithError("SetAutoscaling", tt.writeErr)
			}
			stateDir := t.TempDir()
			var said []string
			log := func(line string) { said = append(said, line) }
			holdMateFreeRAMOnce(t.Context(), mock, "svc-zcp", stateDir, nil, log)
			_, err := os.Stat(filepath.Join(stateDir, mateFreeRAMMarker))
			if marked := err == nil; marked != tt.wantMarker {
				t.Fatalf("marker set %v, want %v (said %q)", marked, tt.wantMarker, said)
			}
			if tt.wantSaid == "" && len(said) != 0 || tt.wantSaid != "" && (len(said) != 1 || !strings.Contains(said[0], tt.wantSaid)) {
				t.Errorf("said %q, want one line with %q", said, tt.wantSaid)
			}
			reads := mock.CallCount("GetService")
			holdMateFreeRAMOnce(t.Context(), mock, "svc-zcp", stateDir, nil, func(string) {})
			if again := mock.CallCount("GetService") - reads; tt.wantMarker && again != 0 {
				t.Errorf("a later start read the service %d times, want none", again)
			}
		})
	}
}
