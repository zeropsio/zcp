// Tests for: tools/hq_change_shoot.go — the Draft's pages describe-change
// pictures itself where the Draft's copy serves it.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// draftPageRunner answers a walk as agent-browser does for a page whose
// document answered status: the eval of the document's status reads it, and
// the screenshot is written where the walk asks for it.
type draftPageRunner struct {
	png    []byte
	status int
	opened []string
}

func (*draftPageRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }
func (*draftPageRunner) Acquire(context.Context, string) (func(bool) (string, error), bool, string, error) {
	return func(bool) (string, error) { return "", nil }, false, "", nil
}

func (r *draftPageRunner) Run(_ context.Context, stdin string, _ time.Duration, _ []bool) (string, string, bool, error) {
	var batch [][]string
	if err := json.Unmarshal([]byte(stdin), &batch); err != nil {
		return "", "", false, fmt.Errorf("draftPageRunner: parse stdin: %w", err)
	}
	out := make([]map[string]any, 0, len(batch))
	for _, cmd := range batch {
		result := map[string]any{}
		switch cmd[0] {
		case "open":
			r.opened = append(r.opened, cmd[len(cmd)-1])
		case "eval":
			result["result"] = r.status
		case "screenshot":
			if err := os.WriteFile(cmd[len(cmd)-1], r.png, 0o600); err != nil {
				return "", "", false, fmt.Errorf("draftPageRunner: write PNG: %w", err)
			}
		}
		out = append(out, map[string]any{"command": cmd, "success": true, "result": result})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", "", false, fmt.Errorf("draftPageRunner: marshal: %w", err)
	}
	return string(b), "", false, nil
}

// witness: internal/ops/browser_shoot.go | case status >= 400: → case status >= 500:
func TestDescribe_HCShoot_PicturesTheNamedPagesWhereTheDraftRuns(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	const draft = "https://devpool-abc1-9003.prg1.zerops.app"
	const picturePath = "/api/apps/app/changes/code/7/attachments/att-1"
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	var shot bytes.Buffer
	if err := png.Encode(&shot, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	for _, tc := range []struct {
		name    string
		status  int
		running bool
		refusal []string
	}{
		{name: "a page that answers is pictured and shown", status: 200, running: true},
		{name: "a page that answers 404 refuses, naming it", status: 404, running: true, refusal: []string{"/guestbook", "HTTP 404"}},
		{name: "no copy serves the Draft", status: 200, refusal: []string{"No copy serves the Draft"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &draftPageRunner{png: shot.Bytes(), status: tc.status}
			defer ops.OverrideBrowserRunnerForTest(runner)()
			d := previewTestDeps(t)
			writeWorkBuildState(t, &d, "code", false, "", "")
			deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, tc.running)
			deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
			}
			const words = "The guestbook keeps each visitor's line."
			input := WorkflowInput{Action: actionDescribeChange, Service: "devpool-3", Description: words,
				Shoot: []DraftShot{{Path: "/guestbook", Caption: "The guestbook with two lines"}}}
			var edit hq.ChangeEdit
			var attachments [][]byte
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + hqtest.ChangeEditReady + `}`), nil
				case "POST /api/mate/changes/code/7/attachments":
					data, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, fmt.Errorf("read attached picture: %w", err)
					}
					attachments = append(attachments, data)
					answer := previewTestAnswer(`{"id":"att-1","path":"` + picturePath + `"}`)
					answer.Header.Set("Mate-State-Rev", "3")
					return answer, nil
				case "PATCH /api/mate/changes/code/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode description: %w", err)
					}
					answer := previewTestAnswer(hqtest.ChangeEditReady)
					answer.Header.Set("Mate-State-Rev", "4")
					return answer, nil
				}
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				return nil, fmt.Errorf("unexpected change request %s", req.Method)
			})
			result, _, err := handleDescribeChange(t.Context(), doer, deps, d.rt, input)
			if err != nil || result == nil {
				t.Fatalf("describe result = %v, %v", result, err)
			}
			body := resultText(t, result)
			if tc.refusal != nil {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil {
					t.Fatal(err)
				}
				for _, want := range tc.refusal {
					if !result.IsError || wire.Code != platform.ErrPrerequisiteMissing || !strings.Contains(wire.Error, want) {
						t.Fatalf("describe result = %s, want a %s refusal naming %q", body, platform.ErrPrerequisiteMissing, want)
					}
				}
				_, found, err := workflow.ReadHQChange(d.stateDir, "app", "code", 7)
				if err != nil || found || edit.Body != nil || len(attachments) != 0 {
					t.Fatalf("refused description reached the ledger or HQ: kept=%t edit=%+v attachments=%d err=%v", found, edit, len(attachments), err)
				}
				t.Logf("refused: %s", wire.Error)
				return
			}
			want := words + "\n\n" + `<img alt="The guestbook with two lines" width="720" height="405" src="https://hq.example` + picturePath + `">`
			if result.IsError || edit.Body == nil || *edit.Body != want {
				t.Fatalf("describe result = %s, edit = %+v, want the body %q", body, edit, want)
			}
			if len(runner.opened) != 1 || runner.opened[0] != draft+"/guestbook" {
				t.Errorf("the browser opened %v, want %s/guestbook", runner.opened, draft)
			}
			if len(attachments) != 1 || !bytes.Equal(attachments[0], shot.Bytes()) {
				t.Errorf("HQ received %d attachments, want the one picture the browser took", len(attachments))
			}
			t.Logf("opened %v and published %q", runner.opened, *edit.Body)
		})
	}
}
