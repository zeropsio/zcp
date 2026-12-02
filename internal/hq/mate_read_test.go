package hq

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stateFacts = `"rev":7,"projectId":"project","appId":"app","chief":{"projectId":"chief"},` +
	`"repos":[{"name":"web"}],"mergeLimited":true,"previewBuilds":[],"problems":[],` +
	`"inventoryBranches":[{"repo":"web","branch":"feature","state":"open","head":null}],` +
	`"startCandidates":{"web":[]},"newWorkStart":"ask","changes":[` +
	`{"repo":"web","number":3,"branch":"feature","state":"open"},` +
	`{"repo":"web","number":2,"branch":"sibling","state":"open","previewBuild":null},` +
	`{"repo":"api","number":1,"branch":"elsewhere","state":"open"}]`

// witness: internal/hq/mate_read.go | return r.Kind == MateHeard && r.Link == MateLinkLinked → return r.Kind == MateHeard || r.Link == MateLinkLinked
func TestMateRead_MSRead_PreservesStandingAndKnownFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file, standing string
		kind                 MateReadKind
		err                  error
		current              bool
	}{
		{name: "absent", kind: MateAbsent, err: ErrMateStateAbsent, standing: "has not written"},
		{name: "unheard", file: `{"link":"not-linked","reason":"starting","mate":null}`, kind: MateUnheard, err: ErrMateStateUnheard, standing: "starting"},
		{name: "current", file: `{"link":"linked","mate":{` + stateFacts + `}}`, kind: MateHeard, current: true},
		{name: "last heard", file: `{"link":"not-linked","reason":"reconnecting","heardAt":"2026-12-01T10:00:00Z","mate":{` + stateFacts + `}}`, kind: MateHeard, standing: "2026-12-01T10:00:00Z"},
		{name: "foreign project", file: `{"link":"linked","mate":{` + strings.Replace(stateFacts, `"projectId":"project"`, `"projectId":"other"`, 1) + `}}`, kind: MateUnreadable, standing: "does not name this project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			unlock, err := LockMateState(filepath.Join(dir, "state.lock"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
			path := filepath.Join(dir, "state.json")
			if tc.file != "" {
				if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			read := (Identity{State: NewFileMateStateSource(path, "project")}).ReadMate()
			_, heard := read.Heard()
			if read.Kind != tc.kind || heard != (tc.kind == MateHeard) || read.Current() != tc.current ||
				(tc.err != nil && !errors.Is(read.Err(), tc.err)) || (tc.kind == MateUnreadable && read.Cause == nil) {
				t.Fatalf("read kind %d, heard %t, current %t, cause %v, error %v", read.Kind, heard, read.Current(), read.Cause, read.Err())
			}
			if standing := read.Standing(); !strings.Contains(standing, tc.standing) || (tc.standing == "" && standing != "") {
				t.Errorf("standing %q, want %q", standing, tc.standing)
			}
			app, appKnown := read.App()
			repo, repoKnown := read.Repo("web")
			changes, changesKnown := read.Changes("web")
			change, changeKnown := read.ChangeOn("web", "feature")
			chief, chiefKnown := read.Chief()
			limited, limitedKnown := read.MergeLimited()
			_, buildsKnown := read.PreviewBuilds()
			_, problemsKnown := read.Problems()
			branch, branchKnown := read.InventoryBranch("web", "feature")
			_, candidatesKnown := read.StartCandidates("web")
			for name, known := range map[string]bool{
				"app": appKnown, "repo": repoKnown, "changes": changesKnown, "change": changeKnown, "chief": chiefKnown,
				"merge rule": limitedKnown, "preview builds": buildsKnown, "problems": problemsKnown, "inventory branch": branchKnown, "start candidates": candidatesKnown,
			} {
				if known != heard {
					t.Errorf("%s known %t, want %t", name, known, heard)
				}
			}
			if heard && (app == nil || *app != "app" || repo == nil || repo.Name != "web" || len(changes) != 2 ||
				change == nil || change.Number != 3 || chief == nil || chief.ProjectID != "chief" || !limited ||
				branch == nil || branch.State != ChangeOpen) {
				t.Errorf("facts app %v, repo %+v, changes %+v, Chief %+v, limited %t, branch %+v", app, repo, changes, chief, limited, branch)
			}
		})
	}
}

// witness: internal/hq/mate_state.go | if err == nil && !jsonNull(raw) { → if !jsonNull(raw) {
func TestMateRead_MSPart_ContainsUnreadFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ field, old, newer string }{
		{"change entry", `"previewBuild":null`, `"previewBuild":"foreign"`},
		{"appId", `"appId":"app"`, `"appId":42`},
		{"repos", `"repos":[{"name":"web"}]`, `"repos":[{"name":42}]`},
		{"previewBuilds", `"previewBuilds":[]`, `"previewBuilds":{}`},
		{"problems", `"problems":[]`, `"problems":{}`},
		{"inventoryBranches", `"state":"open","head":null`, `"state":42,"head":null`},
		{"startCandidates", `"startCandidates":{"web":[]}`, `"startCandidates":[]`},
		{"mergeLimited", `"mergeLimited":true`, `"mergeLimited":"unknown"`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			raw := `{"link":"linked","mate":{` + strings.Replace(stateFacts, tc.old, tc.newer, 1) + `}}`
			read, err := decodeMateState([]byte(raw), "project")
			if err != nil || !read.Current() {
				t.Fatalf("read %d, err %v, want a heard state", read.Kind, err)
			}
			_, app := read.App()
			_, repo := read.Repo("web")
			_, builds := read.PreviewBuilds()
			_, problems := read.Problems()
			_, inventory := read.InventoryBranch("web", "feature")
			_, starts := read.StartCandidates("web")
			_, merge := read.MergeLimited()
			_, chief := read.Chief()
			sibling, siblingKnown := read.ChangeOn("web", "sibling")
			for field, known := range map[string]bool{
				"appId": app, "repos": repo, "previewBuilds": builds, "problems": problems,
				"inventoryBranches": inventory, "startCandidates": starts, "mergeLimited": merge,
				"chief": chief, "change entry": siblingKnown,
			} {
				if want := field != tc.field; known != want {
					t.Errorf("%s known %t, want %t", field, known, want)
				}
			}
			badChange := tc.field == "change entry"
			web, complete := read.Changes("web")
			api, apiComplete := read.Changes("api")
			feature, featureKnown := read.ChangeOn("web", "feature")
			missing, missingKnown := read.ChangeOn("web", "new")
			if complete == badChange || len(web) != map[bool]int{true: 1, false: 2}[badChange] ||
				!apiComplete || len(api) != 1 || !featureKnown || feature == nil || feature.Number != 3 ||
				!missingKnown || missing != nil || (badChange && sibling != nil) {
				t.Errorf("web %+v complete %t, api %+v complete %t, feature %+v, sibling %+v, missing %+v",
					web, complete, api, apiComplete, feature, sibling, missing)
			}
			if badChange {
				if err := read.ChangeReadError(""); err == nil || !strings.Contains(err.Error(), "web change #2 was not read") {
					t.Errorf("change problem = %v, want the unread change's number", err)
				}
			}
		})
	}
}
