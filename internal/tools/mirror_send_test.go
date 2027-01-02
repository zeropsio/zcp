package tools

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

const (
	sendAppHead = "1111111111111111111111111111111111111111"
	sendWebHead = "2222222222222222222222222222222222222222"
)

// sendChangeOf is open change #4 of this Mate, touching app and web.
func sendChangeOf() *hq.MateChange {
	app, web := sendAppHead, sendWebHead
	return &hq.MateChange{Number: 4, State: hq.ChangeOpen, Branch: "mate/p1/4", Repos: []hq.ChangeRepo{{Repo: "app", Head: &app}, {Repo: "web", Head: &web}}}
}

func sendOf(repo string) ops.GitHubSend {
	return ops.GitHubSend{Repo: repo, Change: 4, Branch: "fix/checkout-total", Title: "Round the checkout total once", Body: "Rounds the total once.", Repository: "acme/shop"}
}

// witness: internal/tools/mirror.go | in, touched := change.In(send.Repo) → in, touched := change.In(change.Repos[0].Repo)
func TestMirrorSend_ORSend_AsksForTheChangesHeadInHQ(t *testing.T) {
	t.Parallel()
	repos := []hq.AppRepo{{Name: "app"}, {Name: "web"}}
	answer, err := sendAnswerOf(sendOf("web"), repos, nil, sendChangeOf())
	if err != nil || answer.Requested == nil || answer.Requested.Send == nil || answer.Connected != nil {
		t.Fatalf("a valid send is answered %+v (%v)", answer, err)
	}
	want := ops.GitHubSend{Repo: "web", Change: 4, Head: sendWebHead, Branch: "fix/checkout-total", Title: "Round the checkout total once", Body: "Rounds the total once.", Repository: "acme/shop"}
	if *answer.Requested.Send != want {
		t.Errorf("the send asks %+v, want %+v", *answer.Requested.Send, want)
	}
}

// witness: internal/tools/mirror.go | if remote := app.Remote; remote != nil && remote.Via == hq.RemoteViaApp { → if remote := app.Remote; remote != nil && remote.Via != hq.RemoteViaApp {
func TestMirrorSend_ORSendConnected_AnAppRemoteAsksNothing(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/shop"
	for _, tc := range []struct {
		name      string
		remote    *hq.RepoRemote
		connected bool
	}{
		{"through the organisation's GitHub app", &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}, true},
		{"through a person's token", &hq.RepoRemote{URL: url, Via: "token"}, false},
		{"none", nil, false},
	} {
		answer, err := sendAnswerOf(sendOf("app"), []hq.AppRepo{{Name: "app", Remote: tc.remote}}, nil, sendChangeOf())
		if err != nil || (answer.Connected != nil) != tc.connected || (answer.Requested != nil) == tc.connected {
			t.Errorf("%s: connected %v, requested %v (%v)", tc.name, answer.Connected != nil, answer.Requested != nil, err)
		}
		if tc.connected && answer.Connected.Mirror != (ops.MirrorConnection{Repo: "app", URL: url}) {
			t.Errorf("%s: connected to %+v", tc.name, answer.Connected.Mirror)
		}
	}
}

// witness: internal/tools/mirror.go | if !touched { → if !touched && in.Head != nil {
// witness: internal/tools/mirror.go | if !hq.ChangeIsOpen(change.State) { → if hq.ChangeIsOpen(change.State) && false {
func TestMirrorSend_ORSendUntouched_RefusedAskingNothing(t *testing.T) {
	t.Parallel()
	merged := sendChangeOf()
	merged.State = hq.ChangeMerged
	untouched := sendChangeOf()
	untouched.Repos = untouched.Repos[:1]
	for _, tc := range []struct {
		name   string
		change *hq.MateChange
	}{
		{"a change that does not touch web", untouched},
		{"a merged change", merged},
		{"another Mate's change", nil},
	} {
		answer, err := sendAnswerOf(sendOf("web"), []hq.AppRepo{{Name: "app"}, {Name: "web"}}, nil, tc.change)
		var pe *platform.PlatformError
		if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter || answer.Requested != nil || answer.Connected != nil {
			t.Errorf("%s: answered %+v (%v)", tc.name, answer, err)
		}
	}
}

// witness: internal/tools/mirror.go | if in.Change != 0 { → if in.Change < 0 {
func TestMirrorSend_ORSendWithdraw_ClosesTheSendAskOnly(t *testing.T) {
	t.Parallel()
	var sent mirrorAnswer
	if err := json.Unmarshal([]byte(extractText(mirrorWithdraw(MirrorInput{Action: "withdraw", Repo: "app", Change: 4}))), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Withdrawn == nil || sent.Withdrawn.Mirror != nil || sent.Withdrawn.Send == nil || *sent.Withdrawn.Send != (ops.GitHubSendWithdrawal{Repo: "app", Change: 4}) {
		t.Errorf("withdrawing a send answers %+v", sent.Withdrawn)
	}
	var connect mirrorAnswer
	if err := json.Unmarshal([]byte(extractText(mirrorWithdraw(MirrorInput{Action: "withdraw", Repo: "app"}))), &connect); err != nil {
		t.Fatal(err)
	}
	if connect.Withdrawn == nil || connect.Withdrawn.Send != nil || connect.Withdrawn.Mirror == nil || connect.Withdrawn.Mirror.Repo != "app" {
		t.Errorf("withdrawing a connect ask answers %+v", connect.Withdrawn)
	}
}

// witness: internal/mate/manifest.go | c, err := compareSemver(core, first) → c, err := compareSemver(first, core)
// witness: internal/mate/manifest.go | if c, err := compareSemver(MinimumMateVersion, first); err == nil && c >= 0 { → if c, err := compareSemver(MinimumMateVersion, first); err == nil && c > 0 {
func TestMirrorSend_ORSendOldMate_AsksNothing(t *testing.T) {
	t.Parallel()
	const first = "99.0.5"
	for _, tc := range []struct {
		running, first string
		draws          bool
	}{
		{"99.0.4", first, false},
		{"", first, false},
		{"99.0.6", "", false},
		{"99.0.5", first, true},
		{"99.0.6", first, true},
		{"99.0.5-dev.gabc1234.20270102120000", first, true},
		{"", mate.MinimumMateVersion, true},
	} {
		err := gitHubSendDrawn(tc.running, tc.first)
		var pe *platform.PlatformError
		if tc.draws != (err == nil) || err != nil && (!errors.As(err, &pe) || pe.Code != platform.ErrPrerequisiteMissing) {
			t.Errorf("a Mate at %q, the card from %q: %v", tc.running, tc.first, err)
		}
	}
}
