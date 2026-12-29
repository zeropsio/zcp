// Tests for: tools/hq_retry.go writeToHQ — a write to HQ is made until HQ
// answers it, and its caller ends with what HQ holds.
package tools

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// isOpenCall matches open-change's POST to HQ.
func isOpenCall(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes"
}

// isCloseCall matches close-change's POST to HQ.
func isCloseCall(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/close")
}

// beforeCloseAgain runs do as the second close reaches HQ, whose state then
// says what it holds.
func (l *hqLab) beforeCloseAgain(do func()) {
	var closes atomic.Int32
	l.hq.around(func(r *http.Request) {
		if isCloseCall(r) && closes.Add(1) == 2 {
			do()
			l.snapshotMate(l.t.Context())
		}
	}, nil)
}

// openChanges is how many open changes the lab's Mate holds in appdev.
func (l *hqLab) openChanges() int {
	l.hq.mu.Lock()
	defer l.hq.mu.Unlock()
	return l.hq.openCount("appdev")
}

// lostAnswers are the ways an answer HQ gave does not arrive; status 0 drops
// the connection.
func lostAnswers() map[string]int {
	return map[string]int{"dropped": 0, "a 502": http.StatusBadGateway, "a 504": http.StatusGatewayTimeout}
}

// witness: internal/tools/hq_retry.go | if hqAnswered(err) || ctx.Err() != nil { → if err != nil || hqAnswered(err) {
func TestOpenChange_HCOpenLost_AnswersTheChangeItOpened(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for name, status := range lostAnswers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.hq.loseAnswers(1, status, isOpenCall)

			answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login")

			if isError || answer.PullRequest != 1 || answer.Branch != "fix-login" || !answer.Created {
				t.Fatalf("open whose answer was lost = %s, want change #1 created on fix-login", text)
			}
			if strings.Contains(text, "never arrived") || strings.Contains(text, "unknown") {
				t.Errorf("the answer leaves the open in doubt: %s", text)
			}
			if kept := lab.kept(1); kept == nil || kept.Branch != "fix-login" {
				t.Errorf("the ledger keeps %+v, want change #1 on fix-login", kept)
			}
			if n := lab.openChanges(); n != 1 {
				t.Errorf("HQ holds %d open changes, want 1", n)
			}
		})
	}
}

// witness: internal/tools/hq_change_close.go | if lost && errors.As(err, &refused) && refused.Reason == reasonChangeNotOpen { → if false {
func TestCloseChange_HCCloseLost_SaysItIsClosed(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for name, status := range lostAnswers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := describedChanges(t)
			lab.beforeCloseAgain(func() {})
			lab.hq.loseAnswers(1, status, isCloseCall)

			answer, text, isError := lab.closeChange("", "add-signup")

			if isError || !answer.Closed || answer.PullRequest != 2 || !strings.Contains(answer.Message, "branch stays") {
				t.Fatalf("close whose answer was lost = %s, want change #2 closed", text)
			}
			if c := lab.hq.change(2); c.State != hq.ChangeClosed {
				t.Errorf("change #2 in HQ = %+v, want closed", c)
			}
		})
	}
}

// A close no try of which closed it, on a change merged meanwhile, says merged.
// witness: internal/tools/hq_change_close.go | if merged != "" { → if false {
func TestCloseChange_HCCloseMerged_SaysAChangeMergedMeanwhileIsMerged(t *testing.T) {
	t.Parallel()
	lab := describedChanges(t)
	lab.beforeCloseAgain(func() { lab.hq.mergeChange("appdev", 2) })
	lab.hq.answerWith(http.StatusBadGateway, "", 1, isCloseCall)

	answer, text, isError := lab.closeChange("", "add-signup")

	if isError || answer.Closed || !strings.Contains(answer.Message, "merged") || !strings.Contains(answer.Message, "Nothing was closed") {
		t.Fatalf("close of a change merged meanwhile = %s, want it said merged and nothing closed", text)
	}
}

// witness: internal/tools/hq_change_close.go | err != nil || !heardIn(&state, target.AppID) → err != nil
func TestCloseChange_HCCloseState_OnlyTheSameApplicationsDecisionSettlesTheClose(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct {
		app, state string
		closed     bool
	}{
		{"app", "closed", true},
		{"other", "closed", false},
		{"other", "merged", false},
		{"app", "open", false},
		{"app", "", false},
	} {
		t.Run(tc.app+"/"+tc.state, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, "")
			rt.HQ.HTTP = hqtest.StateHQ(`{"rev":2,"projectId":"project","appId":"`+tc.app+`","changes":[{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"`+tc.state+`"}]}`, nil)
			hqc, ok := openHQ(rt.HQ.HTTP, rt)
			if !ok {
				t.Fatal("no HQ link")
			}
			target := changeTarget{AppID: "app", Repo: openTaskRepo, Branch: openTaskBranch}
			closed, merged := settledChange(hqc, dir, target, changePick{Number: 7, Branch: openTaskBranch}, repoRoute{})
			if (closed != nil) != tc.closed || merged != "" {
				t.Errorf("closed = %+v, merged = %q, want closed %t and no merge", closed, merged, tc.closed)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | case lost && (before == nil || !before.AcceptKept): → case lost && false:
// witness: internal/tools/hq_change_description.go | if unheard && edit.Handover { → if false {
// witness: internal/tools/hq_change_description.go | answer.Handover = &hq.Handover{Heads: edit.ExpectedHeads, At: held.UpdatedAt} → _ = held
func TestDescribeChange_HCHandoverLost_EndsHandedOver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, scope, holds string
		edits              int
	}{
		{name: "taken", holds: "draft.ready", edits: 1},
		{name: "taken, and accepted by a person since", holds: "draft.accepting.building", edits: 1},
		{name: "a taken repair", scope: hq.ScopeRepair, holds: "draft.accepting.building", edits: 1},
		{name: "a taken repair whose build failed and kept the Accept", scope: hq.ScopeRepair, holds: "draft.failed", edits: 1},
		{name: "not taken", edits: 2},
		{name: "a repair not taken", scope: hq.ScopeRepair, edits: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rig *handoverRig
			var tries atomic.Int32
			rig = newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				if tries.Add(1) == 1 {
					if tc.holds != "" {
						rig.open = withoutHandover(t, withStanding(t, hqtest.Change(t, "edit.handover"), tc.holds))
					}
					return nil, errors.New("connection reset")
				}
				body := hqtest.Change(t, "edit.handover")
				if tc.scope != "" {
					body = withStanding(t, body, "draft.accepting.building")
				}
				return previewTestAnswer(body), nil
			})
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "A description", "handover": true}
			if tc.scope != "" {
				input["handoverScope"] = tc.scope
				rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(strings.Replace(hqtest.DraftState("code"), `"previewBuild":null`, `"standing":`+hqtest.Standing(t, "draft.failed")+`,"acceptKept":true,"previewBuild":null`, 1))
			}

			body, failed := rig.call(t, input)

			edits := rig.written()
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || answer.Handover == nil || strings.Contains(body, "did not confirm") {
				t.Fatalf("handover whose answer was lost = %s, want it handed over", body)
			}
			if tc.scope != "" && tc.holds != "draft.failed" && !strings.Contains(body, "HQ accepted it again in this handover") {
				t.Errorf("repair = %s, want the kept Accept said pressed again", body)
			}
			if tc.scope == "" && strings.Contains(body, "no person's press") {
				t.Errorf("a person's Accept is told as HQ's own: %s", body)
			}
			if len(edits) != tc.edits || !reflect.DeepEqual(edits[0], edits[len(edits)-1]) || len(edits[0].ExpectedHeads) == 0 || !edits[0].Handover {
				t.Errorf("HQ heard %+v, want the same handover %d times", edits, tc.edits)
			}
			ledger, err := workflow.ListHQChanges(rig.d.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, kept := range ledger {
				if kept.Description != nil {
					t.Errorf("the words of #%d stay kept after HQ took them: %+v", kept.Number, kept.Description)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | held, err := hqc.OpenChangeOnBranch(ctx, ref.Repo, branch) → held, err := hqc.OpenChangeOnBranch(ctx, ref.Repo, branch); err = nil
// witness: internal/tools/draft_tier_repair.go | if err != nil && lost { → if err != nil && !lost {
func TestHandBackLine_HCHandBackLost_ReadsTheChangeBeforeASecondHandover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		unread int32
		edits  int32
		want   string
	}{
		{name: "taken", edits: 1, want: "nothing is yours to do"},
		{name: "taken, the first read unanswered", unread: 1, edits: 1, want: "nothing is yours to do"},
		{name: "the read never answered", unread: 1000, edits: 1, want: "is not known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads, edits atomic.Int32
				var handed hq.ChangeEdit
				old, merged := strings.Repeat("a", 40), strings.Repeat("b", 40)
				hqc := previewTestHQ(t, func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPatch {
						edits.Add(1)
						if err := json.NewDecoder(r.Body).Decode(&handed); err != nil {
							return nil, err
						}
						return nil, io.ErrUnexpectedEOF
					}
					if reads.Add(1) <= tc.unread {
						return previewTestRefusal(http.StatusBadGateway, ""), nil
					}
					head := handed.ExpectedHeads[hq.RecipeRepo]
					data, err := json.Marshal(map[string]any{"change": hq.Change{Number: 1, Branch: "add-site", Body: *handed.Body,
						Repos:    []hq.ChangeRepo{{Repo: hq.RecipeRepo, Head: &head}},
						Revision: &hq.ChangeRevision{State: hq.RevisionReady, Heads: handed.ExpectedHeads}}})
					return previewTestAnswer(string(data)), err
				})
				change := hq.MateChange{Number: 1, Branch: "add-site", Repos: []hq.ChangeRepo{{Repo: hq.RecipeRepo, Head: &old}}}

				line := handBackLine(t.Context(), hqc, change, "Adds the site.", merged)

				if !strings.Contains(line, tc.want) || edits.Load() != tc.edits {
					t.Errorf("%d handovers, line %q; want %d and %q", edits.Load(), line, tc.edits, tc.want)
				}
			})
		})
	}
}

// witness: internal/tools/hq_change_description.go | return sameWords(*edit.Body, change.Body) && → return true &&
// witness: internal/tools/hq_change_description.go | if change.Revision.State != hq.RevisionReady { → if false {
func TestHandoverTaken_HCHandoverTaken_OnlyThisHandoverCounts(t *testing.T) {
	t.Parallel()
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	words := "## What it does\n\nAdds the item count."
	edit := hq.ChangeEdit{Body: &words, Handover: true, ExpectedHeads: map[string]string{"web": head}}
	held := func(head string, accepted *string, body, state string) hq.Change {
		c := hq.Change{Body: body, Repos: []hq.ChangeRepo{{Repo: "web", Head: &head, AcceptedHead: accepted}}}
		if state != "" {
			c.Revision = &hq.ChangeRevision{State: state}
		} else {
			c.AcceptedVersion = &hq.AcceptedVersion{}
		}
		return c
	}
	for name, tc := range map[string]struct {
		change hq.Change
		want   bool
	}{
		"handed over":                {held(head, nil, "Adds the item count.", hq.RevisionReady), true},
		"accepted since":             {held(head, &head, "Adds the item count.", ""), true},
		"a newer head":               {held(other, nil, "Adds the item count.", hq.RevisionReady), false},
		"an older Accept":            {held(head, &other, "Adds the item count.", ""), false},
		"working":                    {held(head, nil, "", "working"), false},
		"working in the same words":  {held(head, nil, "Adds the item count.", "working"), false},
		"handed over in other words": {held(head, nil, "Adds a list.", hq.RevisionReady), false},
	} {
		if got := handoverTaken(tc.change, edit); got != tc.want {
			t.Errorf("%s: taken %t, want %t", name, got, tc.want)
		}
	}
}

// withoutHandover is a recorded change answer as HQ's read of the change gives
// it: only the answer to an edit carries the handover.
func withoutHandover(t *testing.T, answer string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(answer), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "handover")
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// silentHQ answers every request with do and counts them, in the bubble's
// time.
func silentHQ(t *testing.T, asked *atomic.Int32, do checkLogDoer) hq.Client {
	t.Helper()
	return previewTestHQ(t, func(r *http.Request) (*http.Response, error) {
		asked.Add(1)
		return do(r)
	})
}

// witness: internal/tools/hq_retry.go | note := func(err error) { lost = lost || !hqNotConnected(err) } → note := func(err error) { lost = lost && !hqNotConnected(err) }
// witness: internal/tools/hq_retry.go | const hqAnswerWait = 2 * time.Minute → const hqAnswerWait = 20 * time.Second
func TestOpenChangeAtHQ_HCHQSilent_SaysOnceWhetherItIsUnknown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want, never string
		silent            checkLogDoer
	}{
		{
			name: "a dropped connection", want: "unknown", never: "Nothing was opened",
			silent: func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF },
		},
		{
			name: "a slow response", want: "unknown", never: "Nothing was opened",
			silent: func(r *http.Request) (*http.Response, error) {
				httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
				<-r.Context().Done()
				return nil, r.Context().Err()
			},
		},
		{
			name: "an oversized answer", want: "unknown", never: "Nothing was opened",
			silent: func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(strings.Repeat(" ", 1<<20) + "{}"), nil
			},
		},
		{
			name: "HQ's own 503, which can follow a commit", want: "unknown", never: "Nothing was opened",
			silent: func(*http.Request) (*http.Response, error) {
				return previewTestRefusal(http.StatusServiceUnavailable, `{"code":"unavailable"}`), nil
			},
		},
		{
			name: "no connection made", want: "Nothing was opened", never: "unknown",
			silent: func(*http.Request) (*http.Response, error) { return nil, syscall.ECONNREFUSED },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var asked atomic.Int32
				start := time.Now()
				_, err := openChangeAtHQ(t.Context(), silentHQ(t, &asked, tc.silent), changeTarget{AppID: "app", Repo: "web", Branch: "feature"}, "The work", ops.LeaseOpening{}, hq.MateState{})
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.never) {
					t.Errorf("open HQ never answered = %v, want %q and never %q", err, tc.want, tc.never)
				}
				if waited := time.Since(start); waited != 2*time.Minute {
					t.Errorf("asked for %s, want two minutes", waited)
				}
				if n := asked.Load(); n < 2 || tc.name == "a dropped connection" && n != 14 {
					t.Errorf("asked HQ %d times, want an immediate retry, then after 5 s and every 10 s", n)
				}
			})
		})
	}
}

// witness: internal/tools/hq_retry.go | return !platform.ClassOf(err).WaitedOn() → return err == nil && !platform.ClassOf(err).WaitedOn()
func TestWriteToHQ_HCRefusedOnce_ARefusalIsNeverAskedTwice(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusRequestEntityTooLarge} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var asked atomic.Int32
				hqc := silentHQ(t, &asked, func(*http.Request) (*http.Response, error) {
					// The status arrived but the connection broke before the reason.
					return &http.Response{StatusCode: status, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
				})
				_, _, err := putChangeDescription(t.Context(), hqc, t.TempDir(), changeRef{Number: 7}, workflow.ChangeDescription{Text: "Adds the item count."}, nil)
				var refused *hq.RefusedError
				if !errors.As(err, &refused) || refused.Status != status || platform.ClassOf(err).WaitedOn() {
					t.Errorf("edit = %v, want HQ's %d", err, status)
				}
				if n := asked.Load(); n != 1 {
					t.Errorf("HQ was asked %d times, want once", n)
				}
				rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
					return previewTestRefusal(status, `{"code":"refused"}`), nil
				})
				body, _ := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
				if len(rig.written()) != 1 || !strings.Contains(body, "refused") || strings.Contains(body, "two minutes") || strings.Contains(body, "not known") {
					t.Errorf("handover = %s, want the immediate refusal", body)
				}
			})
		})
	}
}

// witness: internal/tools/hq_change_description.go | case errors.Is(err, errPictureUnserved): → case false:
func TestDescribeChange_HCPictureLost_HandsOverOrSaysNothingWas(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		unserved int32
		edits    int
		want     string
	}{
		{name: "served again", unserved: 1, edits: 1, want: "handed over at"},
		{name: "never served", unserved: 1000, want: "nothing was handed over"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var tries atomic.Int32
				rig := newHandoverRig(t, func(r *http.Request) (*http.Response, error) {
					switch {
					case !strings.HasSuffix(r.URL.Path, "/attachments"):
						return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
					case tries.Add(1) <= tc.unserved:
						return previewTestRefusal(http.StatusBadGateway, ""), nil
					}
					return previewTestAnswer(`{"id":"att-1","path":"/api/apps/app/changes/7/attachments/att-1"}`), nil
				})
				words := "![The page](" + keptScreenshot(t, rig.d.stateDir, []byte("\x89PNG\r\n\x1a\n-a-page"), 800, 600) + ")"

				body, _ := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": words, "handover": true})

				if !strings.Contains(body, tc.want) || strings.Contains(body, "not known") {
					t.Errorf("handover = %s, want %q and nothing in doubt", body, tc.want)
				}
				if n := len(rig.written()); n != tc.edits {
					t.Errorf("HQ heard %d edits, want %d", n, tc.edits)
				}
				ledger, err := workflow.ListHQChanges(rig.d.stateDir)
				if err != nil || len(ledger) != 1 || (ledger[0].Description != nil) != (tc.edits == 0) {
					t.Errorf("ledger = %+v, %v; want the words kept only while HQ has not taken them", ledger, err)
				}
			})
		})
	}
}

// witness: internal/tools/hq_change_description.go | if lost && err != nil && hqAnswered(err) { → if !lost && err != nil && hqAnswered(err) {
func TestDescribeChange_HCHandoverMoved_AnUnheardTryIsNotDenied(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"head_moved", reasonChangeNotOpen, reasonBuildOpen} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			var tries atomic.Int32
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				if tries.Add(1) == 1 {
					return nil, errors.New("connection reset")
				}
				return previewTestRefusal(http.StatusConflict, `{"code":"conflict","reason":"`+reason+`"}`), nil
			})

			body, _ := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})

			if !strings.Contains(body, "whether it was taken is not known") || !strings.Contains(body, "action=status first") || strings.Contains(body, "two minutes") || strings.Contains(body, "same input") {
				t.Errorf("handover refused %s after a lost answer = %s, want it unknown and standing read first", reason, body)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_edit.go | if lost && !hqAnswered(err) { → if false {
func TestGroupRecipeEdit_HCRecipeUnknown_NeverSaysNothingWasOpened(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	synctest.Test(t, func(t *testing.T) {
		dir, rt := openTaskState(t, openTaskRepo, "")
		doer := checkLogDoer(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })

		_, refusal := groupRecipeEdit(t.Context(), doer, rt, dir, "lean", "Lean production")

		if refusal == nil || !strings.Contains(refusal.Message, "is unknown") || strings.Contains(refusal.Message, "Nothing was opened") {
			t.Errorf("recipe edit HQ never answered = %v, want it unknown and nothing denied", refusal)
		}
	})
}

// witness: internal/tools/hq_change_open.go | if !lost { → if !lost || hqAnswered(openErr) {
func TestChange_HCRetryDenied_ARefusedRetryDoesNotDenyAnEarlierWrite(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, action := range []string{"open-change", "close-change", "group-recipe"} {
		t.Run(action, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, "")
			calls := 0
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return nil, io.ErrUnexpectedEOF
				}
				return previewTestRefusal(http.StatusUnauthorized, `{"code":"key_refused"}`), nil
			})
			input := WorkflowInput{Action: action, Service: "devpool-3", Title: "The work"}
			deps := ops.LeaseDeps{StateDir: dir}
			var body string
			switch action {
			case "open-change":
				res, _, _ := handleOpenChange(t.Context(), doer, deps, rt, serverWork{}, input)
				body = resultText(t, res)
			case "close-change":
				writeOpenTaskState(t, rt, `[{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"}]`)
				res, _, _ := handleCloseChange(t.Context(), doer, deps, rt, serverWork{}, input)
				body = resultText(t, res)
			case "group-recipe":
				res, _, _ := handleGroupRecipeEdit(t.Context(), doer, rt, dir, "feature", input.Title)
				body = resultText(t, res)
			}
			if calls != 2 || !strings.Contains(body, "unknown") || !strings.Contains(body, "key_refused") || strings.Contains(body, "Nothing was") || strings.Contains(body, "two minutes") {
				t.Errorf("%d requests, answer %s, want the retry refused and the earlier outcome unknown", calls, body)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | held == nil && len(opened.Change.Repos) == 1 → held == nil
func TestGroupRecipeEdit_HCRecipeJoin_ARepeatedEditKeepsTheCodeChangesHandover(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	dir, rt := openTaskState(t, openTaskRepo, "")
	calls := 0
	doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return previewTestAnswer(`{"change":{"number":7,"repos":[{"repo":"web"},{"repo":"group"}],"branch":"feature","state":"open"},"created":false}`), nil
	})
	answer, err := groupRecipeEdit(t.Context(), doer, rt, dir, "feature", "Edit the tier")
	if err != nil || answer.Created || answer.Change != 7 || !strings.Contains(answer.Message, "hand the change over") {
		t.Fatalf("recipe edit = %+v, %v, want the code change's handover", answer, err)
	}
}
