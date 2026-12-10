// Package hqtest makes a test's container a Mate linked to a fake HQ: the
// environment a Mate's zcp reads its identity from, HQ's answer to the Mate's
// state read, and the Git credential file its server keeps.
package hqtest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// Link gives the test's container the identity of project projectID at the
// HQ at origin, presenting key. It sets the process environment through
// t.Setenv, so the test is not parallel.
func Link(t *testing.T, origin, projectID, key string) {
	t.Helper()
	t.Setenv(hq.EnvOrigin, origin)
	t.Setenv(hq.EnvProjectID, projectID)
	t.Setenv(hq.EnvKey, key)
}

// GitCredential writes a credential the Mate's server would hold to the file
// at path, mode 0600, as the server does.
func GitCredential(t *testing.T, path, credential string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
}

// These literals are the Preview build wire used by the in-process cases.
const (
	PreviewHead         = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	PreviewMain         = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	PreviewQueued       = `{"id":"build-1","number":7,"repos":[{"repo":"code","head":"` + PreviewHead + `"}],"origin":"accept","state":"queued","at":"2026-11-28T12:00:00Z"}`
	PreviewBuilding     = `{"id":"build-1","number":7,"repos":[{"repo":"code","head":"` + PreviewHead + `","main":"` + PreviewMain + `"}],"origin":"accept","state":"building","takeId":"take-1","parts":[{"repo":"code","part":"apistage","setup":"api","role":"changed","outcome":"not_run"}],"at":"2026-11-28T12:00:00Z"}`
	PreviewTaken        = `{"buildId":"build-1","takeId":"take-1","state":"building"}`
	PreviewTakenEmpty   = `{"buildId":"build-1","takeId":"take-1","state":"passed","version":1}`
	PreviewFinished     = `{"buildId":"build-1","state":"passed","version":1}`
	PreviewFailed       = `{"buildId":"build-1","state":"failed"}`
	PreviewUnavailable  = `{"buildId":"build-1","state":"unavailable"}`
	PreviewHQBusy       = `{"code":"unavailable"}`
	PreviewMainMoved    = `{"code":"conflict","reason":"main_moved"}`
	PreviewAlreadyTaken = `{"code":"conflict","reason":"build_taken"}`
	PreviewEnded        = `{"code":"conflict","reason":"build_ended"}`
	PreviewTierAbsent   = `{"state":"absent"}`
	PreviewTierParts    = `{"state":"present","mainHead":"` + PreviewMain + `","importYaml":"services:\n  - hostname: apidev\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/app/code\n    zeropsSetup: dev\n  - hostname: apistage\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/app/code\n    zeropsSetup: api\n  - hostname: workerdev\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/app/code\n    zeropsSetup: workerdev\n  - hostname: workerstage\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/app/code\n    zeropsSetup: worker\n"}`
)

// PreviewState is HQ's answer to the Mate's state read with builds queued.
func PreviewState(builds string) string {
	return `{"mate":{"projectId":"project","rev":1,"chief":null,"appId":"app","repos":[{"name":"code","mainHead":"` + PreviewMain + `"}],"changes":[{"number":7,"repos":[{"repo":"code","head":"` + PreviewHead + `","acceptedHead":null}],"state":"open","title":"A description"}],"previewBuilds":[` + builds + `]}}`
}

// DraftState is the Mate's state with one open change, #7 of repo.
func DraftState(repo string) string {
	return fmt.Sprintf(`{"projectId":"project","rev":1,"chief":null,"appId":"app",`+
		`"repos":[{"name":%q,"mainHead":"`+PreviewMain+`"}],"changes":[{"number":7,"repos":[{"repo":%q,"head":"`+PreviewHead+`"}],`+
		`"branch":"feature","state":"open","previewBuild":null}],"previewBuilds":[]}`,
		repo, repo)
}

// PreviewProgress answers the highest recorded sequence for the given take.
func PreviewProgress(buildID string, sequence int) string {
	return fmt.Sprintf(`{"buildId":%q,"state":"building","sequence":%d}`, buildID, sequence)
}
