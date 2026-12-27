package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// runsCasesSum is the sum of the cases. HQ (internal/zerops) and Mate's web
// (client-runtime, serviceRuns) hold the same bytes under the same sum, so a
// changed answer is changed in all three.
const runsCasesSum = "c80b60cf5e7c07412c4853597cbcdf18ef8160dea4854772409389b11d7c11ef"

// witness: internal/platform/service_runs.go | ServiceStatusScaling:                RunRunning, → ServiceStatusScaling:                RunChanging,
// witness: internal/platform/service_runs.go | return RunEmpty → return RunRunning
func TestServiceRuns_SSRuns_EveryRecordedCaseReadsItsWord(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/runs-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != runsCasesSum {
		t.Errorf("the cases changed (%s): change them in mate-hq and Mate too, then this sum", hex.EncodeToString(sum[:]))
	}
	var cases []struct {
		Status  string `json:"status"`
		Process string `json:"process"`
		Version string `json:"version"`
		Word    string `json:"word"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	works := map[string]ServiceWork{"none": WorkNone, "start": WorkStart, "stop": WorkStop, "restart": WorkRestart}
	versions := map[string]*ActiveAppVersionDigest{"live": {ID: "v1", Built: true}, "none": nil, "without-code": {ID: "v0", Source: AppVersionSourceNone}}
	seen := map[ServiceWord]bool{}
	for _, tc := range cases {
		svc := ServiceStack{Status: ReadServiceStatus(tc.Status)}
		seen[svc.Status.Word()] = true
		version, asked := versions[tc.Version]
		got := svc.Status.Stands()
		switch {
		case asked:
			svc.ActiveAppVersion = version
			got = svc.Runs(works[tc.Process])
		case tc.Process != "none" || tc.Version != "not-needed":
			// zcp reads a service whole, and asks the process only of one that serves code.
			continue
		}
		if got.String() != tc.Word {
			t.Errorf("%+v reads %q", tc, got)
		}
	}
	for w := ServiceWord(1); int(w) < len(serviceWords); w++ {
		if !seen[w] {
			t.Errorf("no case holds %s", w)
		}
	}
}
