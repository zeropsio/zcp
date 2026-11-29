// Package hqtest makes a test's container a Mate linked to a fake HQ: the
// environment a Mate's zcp reads its identity from, and the Git credential
// file its server keeps.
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

// State writes a linked server's literal Mate state for a non-parallel test.
func State(t *testing.T, mate string) {
	t.Helper()
	path := hq.MateStatePath()
	release, err := hq.LockMateState(hq.MateStateLockPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if err := os.WriteFile(path, []byte(`{"link":"linked","mate":`+mate+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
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
	PreviewQueued       = `{"id":"build-1","repo":"code","number":7,"head":"` + PreviewHead + `","origin":"accept","state":"queued","at":"2026-11-28T12:00:00Z"}`
	PreviewBuilding     = `{"id":"build-1","repo":"code","number":7,"head":"` + PreviewHead + `","main":"` + PreviewMain + `","origin":"accept","state":"building","takeId":"take-1","parts":[{"part":"apistage","setup":"api","stage":"taken.example.test","outcome":"not_run"}],"at":"2026-11-28T12:00:00Z"}`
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

	WorkBuildQueued        = `{"buildId":"build-1","state":"queued"}`
	WorkBuildTakenEmpty    = `{"buildId":"build-1","takeId":"take-1","state":"passed"}`
	WorkBuildInvalid       = `{"code":"invalid"}`
	WorkBuildNoChange      = `{"code":"change_not_found"}`
	WorkBuildRevisionMoved = `{"code":"revision_moved"}`
	WorkBuildChangeNotOpen = `{"code":"conflict","reason":"change_not_open"}`
	WorkBuildOpen          = `{"code":"conflict","reason":"build_open"}`
	WorkBuildRecipeChange  = `{"code":"conflict","reason":"recipe_change"}`
	WorkBuildMateGone      = `{"code":"conflict","reason":"mate_gone"}`
	WorkBuildPassed        = `{"id":"earlier-build","origin":"work","trigger":"first_version","state":"passed","head":"` + PreviewHead + `","main":"` + PreviewMain + `","parts":[{"part":"apistage","setup":"api","stage":"apistage","outcome":"ok"}]}`
)

func PreviewState(builds string) string {
	return `{"link":"linked","mate":{"projectId":"project","rev":1,"chief":null,"appId":"app","repos":[{"name":"code","mainHead":"` + PreviewMain + `"}],"changes":[{"number":7,"repo":"code","state":"open","head":"` + PreviewHead + `","acceptedHead":null,"title":"A description"}],"previewBuilds":[` + builds + `]}}`
}

func WorkBuildState(repo string, first bool, build, lastPassed string) string {
	return fmt.Sprintf(`{"link":"linked","mate":{"projectId":"project","rev":1,"chief":null,"appId":"app",`+
		`"repos":[{"name":%q,"firstVersion":%t,"mainHead":"`+PreviewMain+`"}],"changes":[{"repo":%q,"number":7,`+
		`"branch":"feature","state":"open","head":"`+PreviewHead+`","previewBuild":%s,"lastPassed":%s}],"previewBuilds":[]}}`,
		repo, first, repo, build, lastPassed)
}

// PreviewProgress answers the highest recorded sequence for the given take.
func PreviewProgress(buildID string, sequence int) string {
	return fmt.Sprintf(`{"buildId":%q,"state":"building","sequence":%d}`, buildID, sequence)
}
