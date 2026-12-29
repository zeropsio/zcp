package tools

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// The table of a moved Mate's previews: what one pass does with a running
// preview of change #15 of part apistage, by the application its mark names
// and what HQ answers of the Mate's application now, whose own change #15 it
// may list. The pass prints it.
// witness: internal/tools/preview_pass.go | app != nil && mark.Elsewhere(*app) → app != nil && false
func TestPreviewPass_MRMoved_APreviewLivesInItsOwnApplicationAlone(t *testing.T) {
	t.Parallel()
	change := func(state, previews string) string {
		return `"appId":"app","changes":[{"number":15,"repos":[{"repo":"api","head":null}],"branch":"f","state":"` + state + `","previews":"` + previews + `"}],"previewBuilds":[]`
	}
	none := `"appId":"app","changes":[],"previewBuilds":[]`
	building := strings.Replace(change("open", "run"), `"previewBuilds":[]`,
		`"previewBuilds":[{"id":"b1","number":15,"repos":[{"repo":"api","head":"`+strings.Repeat("a", 40)+`"}],"origin":"accept","state":"building","at":"2026-12-09T15:00:00Z"}]`, 1)
	whole := func(read hq.MateRead) hq.MateRead { return read }
	marks := []string{"app", "former", ""}
	for _, tc := range []struct {
		name  string
		state string
		as    func(hq.MateRead) hq.MateRead
		held  bool
		want  [3]string // by marks
	}{
		{"its #15 open, previews run", change("open", "run"), whole, false, [3]string{"keep", "delete", "keep"}},
		{"its #15 open, previews stop", change("open", "stop"), whole, false, [3]string{"stop", "delete", "stop"}},
		{"its #15 merged", change("merged", ""), whole, false, [3]string{"delete", "delete", "delete"}},
		{"its #15 building", building, whole, false, [3]string{"keep", "delete", "keep"}},
		// A Mate moved there and back can have the former application's own build at work.
		{"a build at work holds #15", none, whole, true, [3]string{"keep", "keep", "keep"}},
		{"no #15", none, whole, false, [3]string{"delete", "delete", "delete"}},
		{"no #15, the read patched since", none, patchedRead, false, [3]string{"keep", "delete", "keep"}},
		// An absent Mate reads as placed nowhere, which can pass.
		{"HQ names no application", strings.Replace(none, `"app"`, "null", 1), whole, false, [3]string{"keep", "keep", "keep"}},
		{"HQ did not answer", none, func(hq.MateRead) hq.MateRead {
			return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
		}, false, [3]string{"keep", "keep", "keep"}},
	} {
		for i, app := range marks {
			mark := topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged}.Encode()
			if app != "" {
				mark = strings.TrimSuffix(mark, "}") + `,"app":"` + app + `"}`
			}
			svc := runsTestService("apic15", 3000, "v-15")
			mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
				WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark}}).
				WithProcess(&platform.Process{ID: "proc-delete-" + svc.ID, Status: "FINISHED"}).
				WithProcess(&platform.Process{ID: "proc-stop-" + svc.ID, Status: "FINISHED"})
			d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
			if tc.held {
				release, err := ops.HoldPreview(d.stateDir, 15, "build-b1", time.Now().Add(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
			}
			previewPass(t.Context(), d, tc.as(runsTestState(t, tc.state)), nil, func() {})
			got := "keep"
			switch {
			case mock.CallCount("DeleteService") == 1:
				got = "delete"
			case mock.CallCount("StopService") == 1:
				got = "stop"
			}
			t.Logf("%-36s mark %-8q %s", tc.name, app, got)
			if got != tc.want[i] {
				t.Errorf("%s: a preview marked %q: %s, want %s", tc.name, app, got, tc.want[i])
			}
		}
	}
}

// A Mate moved while it was not linked: the first delivery after its link
// opened, whichever application it was told for, asks HQ's whole state, and
// so does one written while HQ answers. The former application's main is never
// patched into the new one's repository of the same name. The opening alone asks nothing, and later deliveries patch.
// witness: internal/tools/mate_state_reads.go | reopened = true → reopened = false
// witness: internal/tools/mate_state_reads.go | if reopened && newDeliveries(deliveries, applied) != "" { → if reopened {
// witness: internal/tools/mate_state_reads.go | reopened = newDeliveries(since, applied) != "" → reopened = newDeliveries(since, applied) == "-"
// witness: internal/tools/mate_state_reads.go | reopened = newDeliveries(since, applied) != "" → reopened = newDeliveries(since, applied) != "-"
func TestShareMateState_MRMovedRead_TheFirstDeliveryOfANewLinkReadsWhole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, first, during string }{
		{"a merge kept from the former application", `{"delivery":"m1","type":"merged","repo":"api","sha":"former-2"}`, ``},
		{"a stage kept from the former application", `{"delivery":"m1","type":"stage","repo":"api","stageHead":"former-2"}`, ``},
		{"the new application's first merge", `{"delivery":"m1","type":"merged","repo":"api","sha":"own-1"}`, ``},
		{"a merge kept from the former application, one more written while HQ answers", `{"delivery":"m0","type":"merged","repo":"web","sha":"former-2"}`,
			`{"delivery":"m1","type":"merged","repo":"api","sha":"former-2"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				state := func(app, main string) hq.MateRead {
					return hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
				}
				file := mateStateTestFile(t)
				file.name(`"deliveries":[]`)
				answer, reads := state("former", "former-1"), 0
				changed, reader := make(chan struct{}), make(chan hq.MateRead, 1)
				go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
					reads++
					if reads == 2 && tc.during != "" {
						file.name(`"deliveries":[` + tc.first + `,` + tc.during + `]`)
					}
					return answer
				}), noBuildRead, func(string) {}, nil, []chan hq.MateRead{reader})
				next := func(fields, wantMain string, wantReads int) {
					t.Helper()
					file.name(fields)
					changed <- struct{}{}
					synctest.Wait()
					main := ""
					select {
					case read := <-reader:
						app, _ := read.App()
						repo, _ := read.Repo("api")
						if app == nil || repo == nil || repo.MainHead == nil {
							t.Fatalf("the read names application %v and api %+v", app, repo)
						}
						main = *app + " " + *repo.MainHead
					default:
					}
					if main != wantMain || reads != wantReads {
						t.Errorf("after %s: handed %q with %d reads of HQ's whole state, want %q with %d", fields, main, reads, wantMain, wantReads)
					}
				}
				synctest.Wait()
				<-reader
				next(`"link":"not-linked","deliveries":[]`, "", 1)
				answer = state("app", "own-1")
				next(`"deliveries":[]`, "", 1)
				next(`"deliveries":[`+tc.first+`]`, "app own-1", 2)
				if tc.during != "" {
					next(`"deliveries":[`+tc.first+`,`+tc.during+`]`, "app own-1", 3)
				}
				next(`"deliveries":[`+tc.first+`,{"delivery":"m2","type":"merged","repo":"api","sha":"own-2"}]`, "app own-2", reads)
			})
		})
	}
}
