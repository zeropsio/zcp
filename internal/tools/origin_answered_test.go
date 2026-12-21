package tools

import (
	"errors"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/workflow"
)

// OR-ANSWERED — The Mate's tell that the person answered an origin ask
// outside GitHub ends zcp's open ask of that address and lets the address
// go, so a plan the ask held, or whose task names the address (in a bootstrap
// started after the answer too), goes on while HQ records no origin; the same tell again ends nothing and is no error, a
// GitHub address is refused (HQ's record ends that ask), and an open ask of
// another address stays open.
// witness: internal/tools/origin_answered.go | if err := workflow.EndHQOriginAsk(stateDir, ask.Repo); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/pooled_part.go | if l.At.Before(since) && !l.Answered { → if l.At.Before(since) {
// witness: internal/tools/origin_answered.go | if ops.IsGitHubRepository(w.URL) { → if false {
func TestOrigin_ORAnswered_TheMatesAnswerEndsTheAskOutsideGitHub(t *testing.T) {
	t.Parallel()
	const gitlab = "https://gitlab.com/acme/shop"
	unanswered := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app"}}})}
	tests := []struct {
		name     string
		asked    string
		told     string
		refused  string
		ended    bool
		openLeft bool
	}{
		{name: "kept in Mate outside GitHub", asked: gitlab, told: gitlab + ".git", ended: true},
		{name: "told again", told: gitlab},
		{name: "on GitHub", asked: "https://github.com/acme/shop", told: "https://github.com/acme/shop", refused: originAnsweredOnGitHub, openLeft: true},
		{name: "another address asked", asked: "https://gitlab.com/acme/other", told: gitlab, refused: originAnsweredAskDiffers, openLeft: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if tt.asked != "" {
				if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: tt.asked, Repo: "app"}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := OriginAnswered(stateDir, tt.told, "app")
			var refusal *OriginAnsweredRefusalError
			if tt.refused != "" {
				if !errors.As(err, &refusal) || refusal.Code != tt.refused {
					t.Fatalf("err = %v, want refusal %s", err, tt.refused)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got.Ended != tt.ended || got.Repo != "app" {
				t.Errorf("answer %+v, want ended %v of app", got, tt.ended)
			}
			if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "app"); open != tt.openLeft {
				t.Fatalf("the ask open = %v, want %v", open, tt.openLeft)
			}
			if !tt.ended {
				return
			}
			if err := awaitOriginAnswer(stateDir, unanswered, "app-1/app", "app"); err != nil {
				t.Errorf("the plan is still held by the ask: %v", err)
			}
			named := repositoryAddresses("Bring in the code from " + gitlab)
			later := time.Now().Add(time.Minute) // a bootstrap started after the answer
			if err := originNamedFirst(stateDir, unanswered, "app", named, later); err != nil {
				t.Errorf("the plan naming %s is still held: %v", gitlab, err)
			}
		})
	}
}
