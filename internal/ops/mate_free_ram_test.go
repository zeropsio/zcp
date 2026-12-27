package ops

import (
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/mate_free_ram.go | ScalingReplacement(svc, change) → ScalingReplacement(&platform.ServiceStack{ID: svc.ID}, change)
func TestMateFreeRAMParams_MFBlock_OnlyTheReserveChanges(t *testing.T) {
	t.Parallel()
	f := func(v float64) *float64 { return &v }
	i := func(v int32) *int32 { return &v }
	swap := true
	tests := []struct {
		name string
		cur  *platform.CustomAutoscaling
		want *platform.AutoscalingParams
	}{
		{
			name: "zcp@1 default reserve, every bound kept",
			cur:  &platform.CustomAutoscaling{MinCPU: 1, MaxCPU: 8, MinRAM: 2, MaxRAM: 48, MaxDisk: 250, HorizontalMaxCount: 1},
			want: &platform.AutoscalingParams{VerticalMinCPU: i(1), VerticalMaxCPU: i(8), VerticalMinRAM: f(2), VerticalMaxRAM: f(48), VerticalMaxDisk: f(250), HorizontalMaxCount: i(1), VerticalMinFreeRAMGB: f(1), VerticalMinFreeRAMPct: f(10)},
		},
		{
			name: "hand reserve 2 GB with swap, minRam 1 raised",
			cur:  &platform.CustomAutoscaling{MinRAM: 1, MinFreeRAMGB: 2, MinFreeRAMPercent: 10, SwapEnabled: true, MinCPU: 2},
			want: &platform.AutoscalingParams{VerticalMinCPU: i(2), VerticalSwapEnabled: &swap, VerticalMinRAM: f(2), VerticalMinFreeRAMGB: f(1), VerticalMinFreeRAMPct: f(10)},
		},
		{
			name: "maxRam under the floor keeps minRam",
			cur:  &platform.CustomAutoscaling{MinRAM: 0.5, MaxRAM: 1},
			want: &platform.AutoscalingParams{VerticalMinRAM: f(0.5), VerticalMaxRAM: f(1), VerticalMinFreeRAMGB: f(1), VerticalMinFreeRAMPct: f(10)},
		},
		{
			name: "already 1 GB / 10 %, no write",
			cur:  &platform.CustomAutoscaling{MinRAM: 0.5, MinFreeRAMGB: 1, MinFreeRAMPercent: 10},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, due := mateFreeRAMParams(&platform.ServiceStack{ID: "svc-zcp", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "zcp@1"}, CustomAutoscaling: tt.cur})
			if due != (tt.want != nil) {
				t.Fatalf("write due %v, want %v", due, tt.want != nil)
			}
			if tt.want != nil && !reflect.DeepEqual(got.params, *tt.want) {
				t.Errorf("sent %+v, want %+v", got.params, *tt.want)
			}
		})
	}
}
