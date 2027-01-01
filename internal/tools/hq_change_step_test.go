package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordedStandings is every standing HQ recorded for zcp (standings.json).
func recordedStandings(t *testing.T) []string {
	t.Helper()
	names := hqtest.Standings(t)
	if len(names) < 50 {
		t.Fatalf("HQ recorded %d standings, want its whole set", len(names))
	}
	return names
}

// witness: internal/tools/hq_change_step.go | change := mateEditChange(state, s, in) → change := mateEditChange(state, hq.MateChange{Number: s.Number, Repos: s.Repos}, in)
// witness: internal/tools/hq_change_step.go | step.Copy, step.Lease = leases[0], true → step.Copy = leases[0]
// witness: internal/workflow/change_step.go | return c.Next.Mates(hq.NextDescribe) && → return (c.Next == nil || c.Next.Mates(hq.NextDescribe)) &&
// witness: internal/workflow/change_step.go | !c.Elsewhere.Diverged && c.Next.Mates(hq.NextDescribe) && → !c.Elsewhere.Diverged &&
// witness: internal/workflow/change_step.go | (draft == nil || kind == hq.DraftWorking) → true
func TestChangeStep_HCOneStep_EveryAnswerSaysTheSame(t *testing.T) {
	t.Parallel()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const older = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mateNext := func(move string) *hq.ChangeNext {
		return &hq.ChangeNext{Move: move, Who: hq.NextWho{Mate: true, Group: "mate"}}
	}
	type row struct {
		name     string
		standing hq.ChangeStanding
		next     *hq.ChangeNext
		person   bool
		accepted string
		action   string // "" not pinned here
	}
	standings := recordedStandings(t)
	rows := make([]row, 0, 3*len(standings)+7)
	for _, name := range standings {
		standing := recordedStanding(t, name)
		accepted := ""
		if standing.Change != nil {
			accepted = head
		}
		for _, next := range []*hq.ChangeNext{nil, mateNext(hq.NextDescribe), mateNext(hq.NextMergeMain)} {
			label := name
			if next != nil {
				label += ", next " + next.Move
			}
			rows = append(rows, row{name: label, standing: standing, next: next, accepted: accepted})
		}
	}
	review := &hq.ChangeNext{Move: hq.NextReview, Who: hq.NextWho{People: []string{"alice"}}}
	withDiverged := func(draft string) hq.ChangeStanding {
		return hq.ChangeStanding{Draft: recordedStanding(t, draft).Draft, Change: recordedStanding(t, "change.sending.diverged").Change}
	}
	told := recordedStanding(t, "change.conflict")
	side := *told.Change
	side.Notice = "taken"
	told.Change = &side
	toldDraft := recordedStanding(t, "draft.ready")
	toldDraft.Change = &side
	rows = append(rows,
		row{name: "a clash of an accepted change", standing: told, next: mateNext(hq.NextMergeMain), accepted: head, action: "repair conflict"},
		row{name: "a clash of a Draft", standing: toldDraft, next: mateNext(hq.NextMergeMain), action: "repair conflict"},
		row{name: "a failed check", standing: recordedStanding(t, "draft.failed"), next: mateNext(hq.NextDescribe), action: "repair failed Preview"},
		row{name: "a failed check nobody is asked to repair", standing: recordedStanding(t, "draft.failed"), action: workflow.EditHandedOver},
		row{name: "a failed check its people decide on", standing: recordedStanding(t, "draft.failed"), next: &hq.ChangeNext{Move: "accept", Who: hq.NextWho{People: []string{"alice"}}}, action: workflow.EditHandedOver},
		row{name: "commits on GitHub its Mate brings in", standing: recordedStanding(t, "change.sending.diverged"), next: mateNext(hq.NextDescribe), accepted: head, action: "take GitHub's commits"},
		row{name: "commits on GitHub its people act on", standing: recordedStanding(t, "change.sending.diverged"), next: review, accepted: head, action: workflow.EditHandedOver},
		row{name: "a ready Draft beside commits on GitHub", standing: withDiverged("draft.ready"), next: review, accepted: older, action: workflow.EditHandedOver},
		row{name: "a failed Draft beside commits on GitHub", standing: withDiverged("draft.failed"), next: mateNext(hq.NextDescribe), accepted: older, action: "repair failed Preview"},
		row{name: "a failed rebuild", standing: recordedStanding(t, "change.rebuild-failed"), next: mateNext(hq.NextDescribe), accepted: head, action: "repair failed Preview"},
		row{name: "a merging Draft", standing: recordedStanding(t, "draft.accepting.then-merges"), action: workflow.EditAccepting},
		row{name: "new work on an accepted change", standing: recordedStanding(t, "change.mergeable"), next: mateNext(hq.NextDescribe), accepted: older, action: "describe change"},
		row{name: "a person's push", standing: recordedStanding(t, "draft.working"), next: mateNext(hq.NextDescribe), person: true},
	)
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			at, acceptedHead := head, (*string)(nil)
			current := &hq.Change{Number: 7, Branch: "feature", Standing: tt.standing, Next: tt.next, Repos: []hq.ChangeRepo{{Repo: "code", Head: &at}}}
			listed := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: tt.standing, Next: tt.next}
			if tt.accepted != "" {
				acceptedHead = &tt.accepted
				current.AcceptedVersion = &hq.AcceptedVersion{Repos: []hq.AcceptedRepo{{Repo: "code", Head: tt.accepted}}}
				listed.AcceptedVersion = 1
			}
			if tt.person {
				listed.DraftReason = hq.DraftPushedByPerson
			}
			listed.Repos = []hq.ChangeRepo{{Repo: "code", Head: &at, AcceptedHead: acceptedHead}}
			app := labApp
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{listed}})
			mate := func() *hq.MateState { return &state }
			stateDir := t.TempDir()
			writeHQLeaseRecord(t, stateDir, "pool", 1, "https://hq.example/git/"+labOrg+"/"+labApp+"/code.git", "feature")

			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-1", Branch: "feature", Lease: true, State: ops.LeaseStateHeld, HasHQ: true}}}
			planWhereEdits(&facts, map[string]string{"pool-1": "code"}, map[string]whereEvent{"pool-1": {value: "feature", head: head}},
				map[string]whereEvent{"pool-1": {ref: &topology.BranchRef{Head: head, Published: true}}}, map[string]whereEvent{"pool-1": {change: current}}, mate)
			where := *facts.Copies[0].Step

			body, err := json.Marshal(map[string]*hq.Change{"change": current})
			if err != nil {
				t.Fatal(err)
			}
			hqc, err := hq.Open(checkLogDoer(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}), hq.Identity{Origin: "https://hq.example", ProjectID: labMate, Key: "unit-key"})
			if err != nil {
				t.Fatal(err)
			}
			deps := ops.LeaseDeps{StateDir: stateDir,
				SSH: &stubSSHWithCommands{statusOutput: []byte("checkout-head:" + head + "\ncheckout-branch:feature\ncheckout-clean\n")},
				GitRelay: func(context.Context, string, ...string) ([]byte, error) {
					return []byte(head + "\trefs/heads/feature\n"), nil
				}}
			describe, _, _ := readHandoverStep(t.Context(), deps, hqc, changeTarget{AppID: labApp, Repo: "code", Branch: "feature"},
				descriptionCopy{name: "pool-1", root: ops.LeaseWorkDir, branch: "feature", head: head, lease: true}, mate)

			pass := placedOpenStep(stateDir, labApp, openChangeStep(state, listed, "code", "feature"), nil, func(string) repoRoute { return repoDevHost(stateDir, labApp, "code") })

			if tt.action != "" && where.Action != tt.action {
				t.Errorf("step %q, want %q", where.Action, tt.action)
			}
			if describe != where {
				t.Errorf("describe decides %+v\nwhere decides %+v", describe, where)
			}
			// Where's copy holds a person's push already; the pass, which reads
			// no checkout, tells to take it.
			if !tt.person && (pass.Action != where.Action || pass.Words() != where.Words()) {
				t.Errorf("the pass says %q\nwhere says %q", pass.Words(), where.Words())
			}
			told, _ := hqChangeStanding(workflow.HQChange{AppID: labApp, Repos: []string{"code"}, Number: 7, Branch: "feature"}, listed, pass, func(string) corePlace { return corePlace{leases: []string{"pool-1"}} })
			if pass.Told() && told != pass.Words() {
				t.Errorf("the pass tells %q, want %q", told, pass.Words())
			}
			status := askedWords(stateDir, &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), workflow.WhereFacts{}, "")
			if pass.Asks() && (len(status) != 1 || status[0] != pass.Words()) {
				t.Errorf("status asks %q, want %q", status, pass.Words())
			}
		})
	}
}

// A Draft that spans the recipe repository is worked on in its code: the
// recipe's own part is zcp's, though a pass may reach the Draft there first.
// witness: internal/tools/hq_change_step.go | if in == hq.RecipeRepo { → if in == "" {
func TestChangeStep_HCStepPlace_ARecipePartIsNeverThePlace(t *testing.T) {
	t.Parallel()
	recipe, code := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	s := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: recordedStanding(t, "draft.working"),
		Repos: []hq.ChangeRepo{{Repo: hq.RecipeRepo, Head: &recipe}, {Repo: "code", Head: &code}}}
	step := openChangeStep(hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{s}}), s, hq.RecipeRepo, "feature")
	if step.Action != "describe change" || step.Repo != "code" || step.Head != code {
		t.Errorf("step %+v, want the Draft's handover at its code's head", step)
	}
}

// A repository the Draft was opened in and no push reached is never its place
// while its work is in another; with work in none it is where it was opened.
// witness: internal/tools/hq_change_step.go | at.Head == nil && pushed { → at.Head == nil && !pushed {
func TestChangeStep_HCStepHead_TheRepositoryWithTheWorkIsThePlace(t *testing.T) {
	t.Parallel()
	recipe, api := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	at := func(apiHead *string) workflow.EditStep {
		s := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: recordedStanding(t, "draft.ready"),
			Repos: []hq.ChangeRepo{{Repo: "web"}, {Repo: "api", Head: apiHead}, {Repo: hq.RecipeRepo, Head: &recipe}}}
		return openChangeStep(hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{s}}), s, "web", "feature")
	}
	if step := at(&api); step.Action != workflow.EditHandedOver || step.Repo != "api" || step.Head != api {
		t.Errorf("step %+v, want the Draft handed over at the head in api", step)
	}
	if step := at(nil); step.Action != workflow.EditUnknown || !strings.Contains(step.Reason, "names no head") {
		t.Errorf("step %+v, want no head named", step)
	}
}

// Where names no step of a branch on GitHub it could not read.
// witness: internal/tools/hq_change_step.go | change.GitHubUnread = true → change.GitHubUnread = false
func TestChangeStep_HCStepUnread_AnUnreadStateSaysSo(t *testing.T) {
	t.Parallel()
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	current := &hq.Change{Number: 7, Branch: "feature", Standing: recordedStanding(t, "change.sending.diverged"),
		Next: &hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}, Repos: []hq.ChangeRepo{{Repo: "code", Head: &head}}}
	step := workflow.ChangeStep(*editChange(current, "code", func() *hq.MateState { return nil }))
	if step.Action != workflow.EditUnknown || !strings.Contains(step.Reason, "HQ did not answer") {
		t.Errorf("step %+v, want unknown while the Mate's state is unread", step)
	}
}

// A step of a change whose only copies another conversation holds is that
// conversation's, so the answer to this one asks nothing of it.
// witness: internal/tools/hq_change_status.go | if !step.Asks() || facts.HeldByOthers(step) { → if !step.Asks() {
func TestAskedWords_HCStepOthers_AnotherConversationsCopyAsksNothing(t *testing.T) {
	t.Parallel()
	head, app := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", labApp
	s := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: recordedStanding(t, "draft.failed"), Next: &hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}, Repos: []hq.ChangeRepo{{Repo: "code", Head: &head}}}
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{s}})
	copies := []workflow.WhereCopy{{Name: "pool-1", Branch: "feature", Lease: true, Change: &workflow.HQChangeLine{Number: 7}}}
	for alias, want := range map[string]int{"pool-1": 1, "pool-2": 0} {
		words := askedWords(t.TempDir(), &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), workflow.WhereFacts{LeaseAliases: []string{alias}, Copies: copies}, "")
		if len(words) != want {
			t.Errorf("a conversation holding %s is asked %q, want %d", alias, words, want)
		}
	}
	s.Next = exampleNext(t, `{"who":"mate","move":"describe","why":"checks_failed"}`)
	s.Standing = recordedStanding(t, "change.not-merged.check-failed")
	s.Repos[0].Checks = hq.ChecksFailing
	s.Repos = append(s.Repos, hq.ChangeRepo{Repo: "web", Head: &head})
	state = hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{s}})
	current := &hq.Change{Number: 7, Branch: s.Branch, Standing: s.Standing, Next: s.Next, Repos: s.Repos}
	facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{
		{Name: "pool-1", Branch: s.Branch, Lease: true, HasHQ: true, State: ops.LeaseStateHeld},
		{Name: "pool-2", Branch: s.Branch, Lease: true, HasHQ: true, State: ops.LeaseStateHeld},
	}}
	ref := whereEvent{ref: &topology.BranchRef{Head: head, Published: true}}
	at := whereEvent{value: s.Branch, head: head}
	planWhereEdits(&facts, map[string]string{"pool-1": "code", "pool-2": "web"}, map[string]whereEvent{"pool-1": at, "pool-2": at}, map[string]whereEvent{"pool-1": ref, "pool-2": ref}, map[string]whereEvent{"pool-1": {change: current}, "pool-2": {change: current}}, nil)
	for alias, want := range map[string]int{"pool-1": 1, "pool-2": 0} {
		facts.LeaseAliases = []string{alias}
		answer := workflow.RenderWhere(facts)
		answer = withAsks(answer, askedWords(t.TempDir(), &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), facts, answer))
		if strings.Count(answer, "fix the failure") != want {
			t.Errorf("%s received %q", alias, answer)
		}
	}
	facts.Copies = facts.Copies[1:]
	for alias, want := range map[string]int{"pool-2": 1, "pool-3": 0} {
		facts.LeaseAliases = []string{alias}
		if words := askedWords(t.TempDir(), &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), facts, ""); len(words) != want {
			t.Errorf("with only the change's other repository held, %s is asked %q, want %d", alias, words, want)
		}
	}
}

// These next moves are hand-written examples, not HQ recordings.
func exampleNext(t *testing.T, answer string) *hq.ChangeNext {
	t.Helper()
	var next hq.ChangeNext
	if err := json.Unmarshal([]byte(answer), &next); err != nil {
		t.Fatal(err)
	}
	return &next
}

// witness: internal/workflow/change_step.go | case why == hq.WhyChecksFailed: → case why == hq.WhyChecksFailed && c.Head != c.AcceptedHead:
// witness: internal/tools/where.go | item.Step.ReportsReason() && item.Step.Repo != repo: → item.Step.ReportsReason() && item.Step.Repo == repo:
func TestChangeStep_HCCheckWhy_GitHubRepair(t *testing.T) {
	t.Parallel()
	head, app := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", labApp
	next := exampleNext(t, `{"who":"mate","move":"describe","why":"checks_failed"}`)
	standing := recordedStanding(t, "change.not-merged.check-failed")
	const instruction = "GitHub’s checks failed. Check the pull request, fix the failure and hand the repair over with handoverScope=\"repair\""
	for _, scoped := range []bool{true, false} {
		code := hq.ChangeRepo{Repo: "code", Head: &head, AcceptedHead: &head}
		other := hq.ChangeRepo{Repo: "other", Head: &head, AcceptedHead: &head}
		listed := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: standing, Next: next, AcceptedVersion: 1, Repos: []hq.ChangeRepo{other, code}}
		current := hq.Change{Number: 7, Branch: "feature", Standing: standing, Next: next, Repos: []hq.ChangeRepo{other, code},
			AcceptedVersion: &hq.AcceptedVersion{Number: 1, Repos: []hq.AcceptedRepo{{Repo: "other", Head: head}, {Repo: "code", Head: head}}}}
		want := "pull requests before choosing a copy"
		if scoped {
			listed.Repos[1].Checks = hq.ChecksFailing
			if err := json.Unmarshal([]byte(`{"pullRequest":{"checks":"failing"}}`), &current.Repos[1]); err != nil {
				t.Fatal(err)
			}
			want = instruction
		}
		state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{listed}})
		dir := t.TempDir()
		pass := openChangeStep(state, listed, "other", "feature")
		change := workflow.HQChange{AppID: app, Number: 7, Branch: "feature"}
		told, now := hqChangeStanding(change, listed, pass, nil)
		if !pass.Asks() || !pass.Told() || pass.HandedOver() || pass.ReadyToSwitch || !strings.Contains(told, want) || strings.Contains(told, "zerops_check_log") {
			t.Errorf("scoped=%t, pass %+v tells %q", scoped, pass, told)
		}
		if now.Repo != pass.Repo || now.Head != pass.Head {
			t.Errorf("told %+v of %+v", now, pass)
		}
		change.Told = &now
		if again, _ := hqChangeStanding(change, listed, pass, nil); again != "" {
			t.Errorf("pass repeated %q", again)
		}
		changes := hqChangesStatus(nil, nil, nil, recordedNow, &state)
		for _, repo := range changes {
			for i := range repo.Changes {
				repo.Changes[i].Ages = []string{"updated 3 days ago"}
				repo.Changes[i].Labels = append(repo.Changes[i].Labels, repo.Changes[i].Ages...)
			}
		}
		status := askedWords(dir, &state, changes, workflow.WhereFacts{}, "")
		if len(status) != 1 || status[0] != told {
			t.Errorf("status %q, pass %q", status, told)
		}
		env := workflow.StateEnvelope{Services: []workflow.ServiceSnapshot{
			{Hostname: "dev", Stages: []topology.StageRef{{Hostname: "stage"}}, HQRepo: "other"},
		}}
		zero := 0
		facts := whereFacts(env, nil, map[string]whereEvent{"dev": {value: "main", head: head}}, nil, nil, changes,
			runtime.Info{MateEnabled: true}, nil, recordedNow, map[string]whereEvent{"dev": {baseUnpushed: &zero}}, nil, func() *hq.MateState { return &state })
		answer := workflow.RenderWhere(facts)
		answer = withAsks(answer, askedWords(dir, &state, changes, facts, answer))
		if strings.Contains(answer, "checkout feature in dev") || strings.Count(answer, want) != 1 {
			t.Errorf("where without a copy gave %q", answer)
		}
		if words := repairWords(&listed); strings.Contains(words, readinessRepairWords) {
			t.Error("GitHub failure asks for Preview repair")
		}
		copies := []workflow.EditCopy{{Name: "pool-1", Lease: true, Ref: &topology.BranchRef{Head: head, Published: true}}}
		where := workflow.PlanEdit(copies, editChange(&current, "code", nil), true)
		reply := changeDescriptionResult{PullRequest: 7}
		reply.handover("code", head, where, &current, &listed, nil, nil)
		if where.Words() != told || !strings.Contains(reply.Message, want) || strings.Contains(reply.Message, "not handed over") {
			t.Errorf("where %q, describe %q", where.Words(), reply.Message)
		}
		otherStep := workflow.PlanEdit(copies, editChange(&current, "other", nil), true)
		otherReply := changeDescriptionResult{PullRequest: 7}
		otherReply.handover("other", head, otherStep, &current, &listed, nil, nil)
		if !strings.Contains(otherReply.Message, want) || strings.Contains(otherReply.Message, "End your turn") {
			t.Errorf("other handover %q", otherReply.Message)
		}
		if scoped {
			placedOpenStep(dir, app, pass, nil, func(string) repoRoute { t.Error("placed a GitHub repair"); return repoRoute{} })
		} else {
			copies := []workflow.WhereCopy{{Name: "dev", Step: &where}, {Name: "api", Step: &otherStep}}
			lines := workflow.RenderEditCopies(workflow.WhereFacts{Copies: copies})
			edit := editBriefingContent{lines: []string{lines}, plan: editNext(copies, nil)}
			env.Phase = workflow.PhaseIdle
			env.HQStateStanding = withAsks("", askedWords(dir, &state, changes, workflow.WhereFacts{Copies: copies}, lines))
			guidance, plan := statusGuidance(&env, nil, nil, workflow.Plan{}, edit, true)
			if all := env.HQStateStanding + strings.Join(guidance, " ") + plan.Primary.Label; strings.Count(all, want) != 1 {
				t.Errorf("idle status %q", all)
			}
		}
		current.Next = exampleNext(t, `{"who":["reader"],"move":"review","why":"checks_failed"}`)
		at := whereFacts(env, nil, map[string]whereEvent{"dev": {value: "feature", head: head}}, nil, nil, changes, runtime.Info{MateEnabled: true}, nil, recordedNow, map[string]whereEvent{"dev": {ref: &topology.BranchRef{Head: head, Published: true}}}, map[string]whereEvent{"dev": {change: &current}}, func() *hq.MateState { return &state })
		read := workflow.RenderWhere(at)
		if !strings.Contains(read, "updated 3 days ago") {
			t.Errorf("the change's line lost its age: %q", read)
		}
		if got := withAsks(read, askedWords(dir, &state, changes, at, read)); strings.Contains(got, "fix the failure") || strings.Contains(got, "Inspect its pull") || strings.Contains(got, "this Mate repairs") {
			t.Errorf("review still asks for repair %q", got)
		}

		if scoped {
			if pass.Repo != "code" || !otherStep.HandedOver() {
				t.Error("repair chose the unrelated checkout")
			}
		} else if pass.Repo != "" || where.Copy != "" || strings.Count(told, "#7") != 1 {
			t.Errorf("unscoped repair chose a copy or repeated the change: %+v, %q", where, told)
		}
	}
	twoFailedRepairs(t, head, standing, next)
}

// twoFailedRepairs checks a change whose GitHub checks failed in two of its three
// repositories: both are told to repair, and an idle briefing asks HQ nothing more.
func twoFailedRepairs(t *testing.T, head string, standing hq.ChangeStanding, next *hq.ChangeNext) {
	t.Helper()
	app := labApp
	listed := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: standing, Next: next, Repos: []hq.ChangeRepo{
		{Repo: "docs", Head: &head, AcceptedHead: &head}, {Repo: "api", Head: &head, Checks: hq.ChecksFailing}, {Repo: "web", Head: &head, Checks: hq.ChecksFailing},
	}}
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{listed}})
	for _, repo := range listed.Repos {
		step := workflow.ChangeStep(*mateEditChange(state, listed, repo.Repo))
		if step.HandedOver() != (repo.Repo == "docs") {
			t.Errorf("two failures, %s gave %+v", repo.Repo, step)
		}
	}
	change := workflow.HQChange{Number: 7}
	for _, checks := range []bool{false, true, true} {
		if checks {
			listed.Repos[2].Checks = ""
		}
		step := openChangeStep(state, listed, "docs", "feature")
		words, now := hqChangeStanding(change, listed, step, nil)
		if words == "" {
			t.Errorf("pass missed %+v", step)
		}
		change.Told = &now
		if checks {
			newHead := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			listed.Repos[1].Head = &newHead
		}
	}
	reads := 0
	rt := runtime.Info{MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: labMate, Key: "key", HTTP: checkLogDoer(func(*http.Request) (*http.Response, error) { reads++; return nil, context.Canceled })}}
	env := workflow.StateEnvelope{Phase: workflow.PhaseIdle, HQChanges: hqChangesStatus(nil, nil, nil, recordedNow, &state), Services: []workflow.ServiceSnapshot{{Hostname: "pool", DevIsPool: true, HQRepo: "docs", Stages: []topology.StageRef{{Hostname: "stage"}}}, {Hostname: "stage"}}}
	if _, ok, err := statusEditBriefing(t.Context(), platform.NewMock(), labMate, t.TempDir(), rt, nil, env, nil, &state); err != nil || !ok || reads != 0 {
		t.Errorf("idle briefing ok=%t err=%v extra state requests=%d", ok, err, reads)
	}
}

// witness: internal/workflow/change_next.go | if next.Why == "" { → if next.Why == "" || next.Move == hq.NextDescribe {
func TestChangeStep_HCNewWhy_UnknownReason(t *testing.T) {
	t.Parallel()
	c := workflow.EditChange{Number: 7, Repo: "code", Head: "abcdef1", AcceptedHead: "abcdef1", Standing: recordedStanding(t, "change.not-merged.check-failed"),
		Next: exampleNext(t, `{"who":"mate","move":"describe","why":"future_reason"}`)}
	for _, draft := range []*hq.StandingSide{nil, recordedStanding(t, "draft.working").Draft, recordedStanding(t, "draft.failed").Draft} {
		c.Standing.Draft = draft
		step := workflow.ChangeStep(c)
		for _, words := range []string{workflow.NextWords(c.Next, nil), step.Words()} {
			if !strings.Contains(words, "future_reason") || !strings.Contains(words, "describe") || strings.Contains(words, "not handed over") || strings.Contains(words, "zerops_") || step.Asks() || step.HandedOver() {
				t.Errorf("unfamiliar reason gave %q (%+v)", words, step)
			}
		}
	}
	change := workflow.HQChange{Number: 7}
	for _, why := range []string{"future_reason", "another_reason"} {
		c.Next.Why = why
		step := workflow.ChangeStep(c)
		placedOpenStep(t.TempDir(), labApp, step, nil, func(string) repoRoute { t.Error("placed an unfamiliar reason"); return repoRoute{} })
		words, now := hqChangeStanding(change, hq.MateChange{}, step, nil)
		if !strings.Contains(words, why) {
			t.Errorf("pass missed %s", why)
		}
		change.Told = &now
	}
	for _, row := range []struct {
		name   string
		handed bool
	}{{"draft.ready", true}, {"draft.blocked.base-not-accepted", false}} {
		review := workflow.EditChange{Number: 7, Repo: "code", Head: "abcdef1", Standing: recordedStanding(t, row.name), Next: exampleNext(t, `{"who":["reader"],"move":"review"}`)}
		step := workflow.ChangeStep(review)
		if step.HandedOver() != row.handed || step.Told() || step.Asks() {
			t.Errorf("%s review gave %+v", row.name, step)
		}
	}

	c.Standing.Draft = nil
	for _, why := range []string{"checks_failed", "changes_requested", "future_reason"} {
		c.Next = exampleNext(t, `{"who":["reader"],"move":"review","why":"`+why+`"}`)
		if step := workflow.ChangeStep(c); !step.HandedOver() || step.Told() || step.Asks() {
			t.Errorf("review gave %+v", step)
		}
	}
	c.Next = exampleNext(t, `{"who":null,"move":"wait-build","why":"future_reason"}`)
	if !c.Next.HoldsBranch() || !strings.Contains(workflow.NextWords(c.Next, nil), "future_reason") {
		t.Error("wait lost the branch hold or its reason")
	}
}
