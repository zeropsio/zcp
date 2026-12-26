package deployend

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

var noon = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func version(status string) *platform.AppVersionEvent {
	return &platform.AppVersionEvent{ID: "v1", Status: platform.ReadVersionStatus(status), Created: "2026-01-01T11:00:00Z", Build: &platform.BuildInfo{}}
}

// witness: internal/deployend/deployend.go | Fix: e.fix, At: e.at → At: e.at
func TestEnd_EDWords_EveryWordIsWholeAndSurvivesStorage(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	for w := range words {
		row := table[w]
		if row.name == "" || row.says == "" || row.next == "" || names[row.name] {
			t.Errorf("word %d: %+v", w, row)
		}
		names[row.name] = true
		e := End{
			word: w, service: "api", version: "v1", status: "BUILDING", process: "p1", phase: platform.VersionPhaseBuild,
			class: topology.FailureClassBuild, refused: true, why: "because", fix: "do this", at: noon, seen: noon.Add(time.Minute),
		}
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var back End
		if err := json.Unmarshal(raw, &back); err != nil || back != e || back.Line() != e.Line() || back.Next() != e.Next() {
			t.Errorf("%s came back as %+v (%v)", raw, back, err)
		}
		if tool, _ := e.Call(); (tool != "") != e.Open() {
			t.Errorf("%s: open %t, its call %q", row.name, e.Open(), tool)
		}
	}
}

// witness: internal/deployend/deployend.go | if row.name == w.Word { → if e.word = word(at); row.name == w.Word {
func TestEnd_EDLater_AWordOfALaterBuildIsNotKnown(t *testing.T) {
	t.Parallel()
	var e End
	if err := json.Unmarshal([]byte(`{"word":"paused","service":"api"}`), &e); err != nil || !e.Open() || e.Deployed() || e.Failed() {
		t.Errorf("%+v %v", e, err)
	}
}

// witness: internal/deployend/deployend.go | e.word, e.at = cancelled, endedAt(version) → e.word, e.at = deployed, endedAt(version)
func TestRead_EDRead_EachZeropsWordIsOneEnd(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]string{
		"UPLOADING":                "running",
		"WAITING_TO_BUILD":         "running",
		"BUILDING":                 "running",
		"PREPARING_RUNTIME":        "running",
		"WAITING_TO_DEPLOY":        "running",
		"DEPLOYING":                "running",
		"ACTIVE":                   "deployed",
		"BACKUP":                   "deployed",
		"BUILD_VALIDATION_FAILED":  "failed-by-change",
		"BUILD_FAILED":             "failed-by-change",
		"PREPARING_RUNTIME_FAILED": "failed-by-change",
		"DEPLOY_FAILED":            "failed-by-change",
		"CANCELED":                 "cancelled",
		"SOME_NEW_WORD":            "not-known",
	} {
		if got := table[Read("api", version(status), Cause{}, noon).word].name; got != want {
			t.Errorf("%s reads as %s, want %s", status, got, want)
		}
	}
	marked := version("BUILDING")
	marked.Build.PipelineFailed = &marked.Created
	sent := version("UPLOADING")
	sent.Build = nil
	for _, tc := range []struct {
		name string
		end  End
		want word
	}{
		{"no version", Read("api", nil, Cause{}, noon), notKnown},
		{"a pipeline marked failed before its status", Read("api", marked, Cause{}, noon), failedByChange},
		{"an upload no build took", Read("api", sent, Cause{}, noon), notKnown},
		{"Zerops' own process", Read("api", version("DEPLOY_FAILED"), Cause{ZeropsProcess: "stack.deploy"}, noon), failedByZerops},
		{"processes not read", Read("api", version("DEPLOY_FAILED"), Cause{Unread: "no answer"}, noon), failedUnclear},
		{"cancelled, processes not read", Read("api", version("CANCELED"), Cause{Unread: "no answer"}, noon), cancelled},
	} {
		if tc.end.word != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, table[tc.end.word].name, table[tc.want].name)
		}
	}
}

// witness: internal/deployend/deployend.go | e.word, e.refused, e.why = notKnown, true, → e.refused, e.why = true,
func TestUnseen_EDUnseen_WhatNobodySawEndIsStillOpen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  End
		line string
	}{
		{"the wait ran out", Unseen("api", version("BUILDING"), "", noon), "api: deploy still building (version v1, since 11:00 UTC)"},
		{"the read was refused", Unseen("api", version("BUILDING"), "not allowed", noon), "api: deploy not known (last seen BUILDING 12:00 UTC; not allowed)"},
		{"no build showed", Unseen("api", nil, "", noon), "api: deploy not known (no build of it showed)"},
	} {
		if !tc.end.Open() || tc.end.Failed() || tc.end.Line() != tc.line {
			t.Errorf("%s: open %t, %q, want %q", tc.name, tc.end.Open(), tc.end.Line(), tc.line)
		}
		if next := tc.end.Next(); !strings.Contains(next, "No deploy of api before that.") {
			t.Errorf("%s: next %q", tc.name, next)
		}
	}
}

// witness: internal/deployend/deployend.go | topology.FailureClassConfig, topology.FailureClassCredential, topology.FailureClassBuild → topology.FailureClassCredential, topology.FailureClassBuild
func TestNotSent_EDNotsent_WhoseFailureItWas(t *testing.T) {
	t.Parallel()
	for class, want := range map[topology.FailureClass]word{
		topology.FailureClassConfig: failedByChange, topology.FailureClassCredential: failedByChange,
		topology.FailureClassNetwork: failedUnclear, topology.FailureClassOther: failedUnclear,
	} {
		if got := NotSent("api", class, "refused", "", noon).word; got != want {
			t.Errorf("%s: %s, want %s", class, table[got].name, table[want].name)
		}
	}
}

// witness: internal/deployend/deployend.go | urlCredential.ReplaceAllString(strings.Join(strings.Fields(said), " "), "://***@") → strings.Join(strings.Fields(said), " ")
func TestEnd_EDSecret_NoCredentialOfAnAddressIsKept(t *testing.T) {
	t.Parallel()
	said := "fatal: https://me:hunter2@git.example/app.git\n" + strings.Repeat("x", 400)
	raw, err := json.Marshal(NotSent("api", topology.FailureClassNetwork, said, "", noon))
	if err != nil || strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), strings.Repeat("x", 300)) {
		t.Errorf("%s (%v)", raw, err)
	}
}

// witness: internal/deployend/deployend.go | || !e.seen.IsZero() && e.at.After(e.seen) { → {
func TestEnd_EDAt_NothingEndsAfterItWasSeen(t *testing.T) {
	t.Parallel()
	ahead := version("ACTIVE")
	at := noon.Add(3 * time.Second).Format(time.RFC3339)
	ahead.Build.PipelineFinish = &at
	if got := Read("api", ahead, Cause{}, noon).At(); !got.Equal(noon) {
		t.Errorf("a version of Zerops' faster clock went up at %s, want %s, when it was seen", got, noon)
	}
	if got := Unseen("api", version("BUILDING"), "", noon).At(); !got.Equal(noon) {
		t.Errorf("an open deploy is at %s, want when it was last looked at", got)
	}
}
