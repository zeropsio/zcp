package tools

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// HC-CODEADDRESS — a hand-over whose code holds an address only this Mate's
// project has is refused, with the value every place can be given instead.
// witness: internal/tools/handover_preview.go | err != nil || strings.Contains(before, address) → err != nil || strings.Contains(before[:0], address)
// witness: internal/tools/handover_preview.go | called = served[0] → _ = served
// witness: internal/tools/handover_preview.go | callers := slices.DeleteFunc(slices.Clone(stages), func(stage topology.StageRef) bool { return stage.Hostname == called }) → callers := slices.DeleteFunc(slices.Clone(stages), func(stage topology.StageRef) bool { return stage.Hostname == "" })
// witness: internal/tools/handover_preview.go | if !running(called) && !slices.ContainsFunc( → if false && !slices.ContainsFunc(
// witness: internal/tools/handover_preview.go | return !running(stage.Hostname) }) → return running("") })
// witness: internal/tools/handover_preview.go | callers = slices.Clone(stages) // → callers = nil //
// witness: internal/tools/handover_preview.go | callers = slices.Clone(stages) // → callers = stages //
// witness: internal/tools/handover_preview.go | if len(callers) == 1 && !born { → if len(callers) == 1 {
// witness: internal/tools/handover_preview.go | return port.Port → return 80
// witness: internal/ops/lease_overlay.go | if port != 80 { → if port != 0 {
func TestHandover_HCCodeAddress_AnAddressOfThisProjectInTheCodeIsRefused(t *testing.T) {
	t.Parallel()
	const body = "zerops:\n  - setup: api\n    run:\n      base: nodejs@22\n      ports:\n        - port: 3000\n          httpSupport: true\n" +
		"  - setup: web\n    run:\n      base: static@1.0\n"
	const value = "https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app"
	for _, tt := range []struct {
		name, address, before string
		unread, refused       bool
		only                  string // the one stage of this repository, "" for both
		runs                  string // the one part that runs, "" for both
		bornCaller            bool   // the refusal names the pool's setup alone
		caller                string // the stage to set it on, "" for webstage
		added                 bool   // the change adds adminstage too, which may call it
		port                  int    // the port apistage runs on, 0 for 3000
	}{
		{name: "the stage's address", address: "https://apistage-3ca5.prg1.zerops.app", refused: true},
		{name: "the pool's address", address: "https://apipool-3ca5-4001.prg1.zerops.app", refused: true},
		{name: "a part of another repository", address: "https://apistage-3ca5-3000.prg1.zerops.app", only: "webstage", refused: true},
		{name: "a part of another repository on port 80", address: "https://apistage-3ca5.prg1.zerops.app", only: "webstage", port: 80, refused: true},
		{name: "the part's own address", address: "https://apistage-3ca5-3000.prg1.zerops.app", only: "apistage", caller: "apistage", refused: true},
		{name: "a caller the change adds, with no service yet", address: "https://apistage-3ca5-3000.prg1.zerops.app", runs: "apistage", refused: true, bornCaller: true},
		{name: "both parts added", address: "https://apistage-3ca5-3000.prg1.zerops.app", runs: "none", refused: true, bornCaller: true},
		{name: "the part's own address, before it runs", address: "https://apistage-3ca5-3000.prg1.zerops.app", only: "apistage", runs: "none", refused: true, bornCaller: true},
		{name: "a caller that runs and one the change adds", address: "https://apistage-3ca5-3000.prg1.zerops.app", added: true, caller: "<the stage of the part that calls>", refused: true},
		{name: "a part of another repository that does not run yet", address: "https://apistage-3ca5-3000.prg1.zerops.app", only: "webstage", runs: "webstage"},
		{name: "a service that is no part", address: "https://mailer-3ca5.prg1.zerops.app"},
		{name: "main held it already", address: "https://apistage-3ca5.prg1.zerops.app", before: "x = 'https://apistage-3ca5.prg1.zerops.app'"},
		{name: "a file before the branch that did not read", address: "https://apistage-3ca5.prg1.zerops.app", unread: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			held := handoverCopy{
				addresses: func(_ context.Context, label string) (map[string][]string, error) {
					if label != "3ca5" {
						return nil, errors.New("asked for label " + label)
					}
					return map[string][]string{"web/config.js": {tt.address}}, nil
				},
				before: func(context.Context, string) (string, error) {
					if tt.unread {
						return "", errors.New("ssh: no answer")
					}
					return tt.before, nil
				},
			}
			stages := slices.DeleteFunc([]topology.StageRef{{Hostname: "apistage", SetupName: "api"}, {Hostname: "webstage", SetupName: "web"}},
				func(stage topology.StageRef) bool { return tt.only != "" && stage.Hostname != tt.only })
			if tt.added {
				stages = append(stages, topology.StageRef{Hostname: "adminstage", SetupName: "web"})
			}
			services := slices.DeleteFunc([]platform.ServiceStack{{Name: "apistage", Ports: []platform.Port{{Port: cmp.Or(tt.port, 3000), Scheme: "http"}}}, {Name: "webstage"}},
				func(service platform.ServiceStack) bool { return tt.runs != "" && service.Name != tt.runs })
			err := held.codeAddressRefusal(t.Context(), body, stages,
				wiring.Names{Parts: []string{"apistage", "webstage"}, SubdomainHost: "3ca5.prg1.zerops.app"},
				map[string][]string{"apipool": {"apistage"}, "webpool": {"webstage"}}, services)
			if !tt.refused {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				return
			}
			value := value
			if tt.port == 80 {
				value = strings.Replace(value, "-3000", "", 1)
			}
			way := "serviceHostname=\"" + cmp.Or(tt.caller, "webstage") + "\" variables=[\"API_URL=" + value + "\"]"
			if tt.bornCaller {
				way = "with the value " + value + ", in run.envVariables of the calling part's dev pool setup, which its stage is created with when this change merges."
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, "web/config.js holds "+tt.address) || !strings.Contains(pe.Suggestion, way) {
				t.Fatalf("got %v, want a refusal naming the file, the address and %q", err, way)
			}
		})
	}
}
