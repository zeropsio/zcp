// Tests for: internal/ops/reveal_proposal.go — a Mate proposes showing the
// person a hidden value it cannot read; the card reveals it on the person's
// screen with their access, and nothing here ever holds a value
// (docs/spec-mate.md §2.11).
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestProposeReveal_Shape pins the env.reveal proposal a Mate's card is drawn
// from: the key and where it lives, named as Mate's menu names the place, and
// never a value.
func TestProposeReveal_Shape(t *testing.T) {
	t.Parallel()
	note := `"note":"` + RevealNote + `"`
	tests := []struct {
		name string
		in   RevealInput
		want string
	}{
		{
			name: "a service's value in production",
			in:   RevealInput{Environment: "production", Service: "db", Key: "DATABASE_PASSWORD", Label: "the database password", Reason: "You asked for it to connect from your laptop."},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.reveal","summary":"Show the database password","reason":"You asked for it to connect from your laptop.","projectId":"pProd","projectName":"Production","serviceId":"sDb","serviceName":"db","params":{"scope":"service","key":"DATABASE_PASSWORD"}},` + note + `}`,
		},
		{
			name: "a project's value on stage, by the stage's id",
			in:   RevealInput{Environment: "stage", Project: "pStage", Key: "STRIPE_SECRET_KEY", Label: "the Stripe secret key", Reason: "to compare with your local one"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.reveal","summary":"Show the Stripe secret key","reason":"to compare with your local one","projectId":"pStage","projectName":"Client demo","params":{"scope":"project","key":"STRIPE_SECRET_KEY"}},` + note + `}`,
		},
		{
			name: "a service's value in this Mate",
			in:   RevealInput{Environment: "mate", Service: "appdev", Key: "JWT_SECRET", Label: "the token signing secret", Reason: "to sign a test token"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.reveal","summary":"Show the token signing secret","reason":"to sign a test token","projectId":"pMate","projectName":"This Mate","serviceName":"appdev","params":{"scope":"service","key":"JWT_SECRET"}},` + note + `}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ProposeReveal(context.Background(), revealTestApp(), fixedID, "pMate", tt.in)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var gotDoc, wantDoc any
			_ = json.Unmarshal(raw, &gotDoc)
			if err := json.Unmarshal([]byte(tt.want), &wantDoc); err != nil {
				t.Fatalf("bad want: %v", err)
			}
			if !reflect.DeepEqual(gotDoc, wantDoc) {
				t.Errorf("proposal\n got %s\nwant %s", raw, tt.want)
			}
		})
	}
}

// TestProposeReveal_ReadsOnlyWhatItNames: a reveal in this Mate reads nothing
// through HQ; one in production reads production's services only when it
// names a service, beside the names of the variables it holds.
func TestProposeReveal_ReadsOnlyWhatItNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   RevealInput
		want []string
	}{
		{name: "this Mate", in: RevealInput{Environment: "mate", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: nil},
		{name: "a project value", in: RevealInput{Environment: "production", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: nil},
		{name: "a service value", in: RevealInput{Environment: "production", Service: "db", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: []string{"pProd"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := revealTestApp()
			app.keys["pProd"], app.keys["sDb"] = []string{"API_KEY"}, []string{"API_KEY"}
			if _, err := ProposeReveal(context.Background(), app, fixedID, "pMate", tt.in); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(app.read, tt.want) {
				t.Errorf("services read for %v, want %v", app.read, tt.want)
			}
		})
	}
}

// TestProposeReveal_RefusesAValue: a reveal carries a name, a label and a
// reason, never a value — a key written as KEY=value, a reason holding what
// looks like a secret or more than one line, a name Mate's vault never lists,
// and a label that is a variable's name or holds a token are refused before
// anything is read, and the refusal never repeats the value.
func TestProposeReveal_RefusesAValue(t *testing.T) {
	t.Parallel()
	secret := strings.Join([]string{"hK7q", "2mVz", "P9xR", "4tLw", "8nB3"}, "")
	tests := []struct {
		name string
		in   RevealInput
		want string
	}{
		{name: "a key with its value", in: RevealInput{Environment: "production", Key: "DATABASE_PASSWORD=" + secret, Reason: "r"}, want: "never KEY=value"},
		{name: "a reason with a token in it", in: RevealInput{Environment: "production", Key: "DATABASE_PASSWORD", Label: "the database password", Reason: "it is " + secret + " I think"}, want: "never a value"},
		{name: "a reason quoting the key's value", in: RevealInput{Environment: "production", Key: "API_KEY", Label: "the API key", Reason: "API_KEY: abc"}, want: "never a value"},
		{name: "a reason on two lines", in: RevealInput{Environment: "production", Key: "API_KEY", Label: "the API key", Reason: "to connect\nabc"}, want: "one line"},
		{name: "a name the vault never lists", in: RevealInput{Environment: "mate", Key: "ZCP_TOKEN", Reason: "r"}, want: "keep for themselves"},
		{name: "a label that is the key", in: RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "ADMIN_PASSWORD", Reason: "r"}, want: "words a person reads"},
		{name: "a label naming the key", in: RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "Show ADMIN_PASSWORD", Reason: "r"}, want: "words a person reads"},
		{name: "a label naming another variable", in: RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "the shop's ADMIN_PASS", Reason: "r"}, want: "words a person reads"},
		{name: "a label of capitals alone", in: RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "SHOP PASSWORD", Reason: "r"}, want: "words a person reads"},
		{name: "a label writing a key as a word", in: RevealInput{Environment: "production", Key: "PASSWORD", Label: "the shop's PASSWORD", Reason: "r"}, want: "words a person reads"},
		{name: "a label with a token in it", in: RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "it is " + secret, Reason: "r"}, want: "looks like a value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := revealTestApp()
			_, err := ProposeReveal(context.Background(), app, fixedID, "pMate", tt.in)
			assertRevealRefusal(t, err, tt.want)
			if strings.Contains(err.Error(), secret) {
				t.Errorf("refusal %q repeats the value", err)
			}
			if app.read != nil || app.envsRead {
				t.Errorf("read HQ before refusing a value")
			}
		})
	}
}

// TestProposeReveal_RefusesWhatIsNotThere: a place other than the
// application's stage, production or this Mate, a service the environment
// lacks, and a reveal with no reason are refused with a plain error.
func TestProposeReveal_RefusesWhatIsNotThere(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   RevealInput
		want string
	}{
		{name: "no environment", in: RevealInput{Key: "API_KEY", Label: "the API key", Reason: "r"}, want: "stage, production or mate"},
		{name: "another environment", in: RevealInput{Environment: "dev", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: "stage, production or mate"},
		{name: "a production that is the stage", in: RevealInput{Environment: "production", Project: "pStage", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: "zerops_observe"},
		{name: "no such service", in: RevealInput{Environment: "production", Service: "cache", Key: "API_KEY", Label: "the API key", Reason: "r"}, want: "zerops_observe"},
		{name: "no reason", in: RevealInput{Environment: "production", Key: "API_KEY", Label: "the API key"}, want: "reason"},
		{name: "no label", in: RevealInput{Environment: "production", Key: "API_KEY", Reason: "r"}, want: "the card's title"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ProposeReveal(context.Background(), revealTestApp(), fixedID, "pMate", tt.in)
			assertRevealRefusal(t, err, tt.want)
		})
	}
}

func assertRevealRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("want a refusal")
	}
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a platform error the agent can act on", err)
	}
	if text := pe.Message + " " + pe.Suggestion; !strings.Contains(text, want) {
		t.Errorf("refusal %q, want it to mention %q", text, want)
	}
}

// revealApp is testApp that also records whether the environments were read.
type revealApp struct {
	*testApp
	envsRead bool
}

func (a *revealApp) Environments(ctx context.Context) (AppEnvironments, error) {
	a.envsRead = true
	return a.testApp.Environments(ctx)
}

func revealTestApp() *revealApp {
	app := newTestApp()
	app.services["pProd"] = append(app.services["pProd"], platform.ServiceStack{ID: "sDb", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")})
	app.keys = map[string][]string{"sDb": {"DATABASE_PASSWORD"}, "pStage": {"STRIPE_SECRET_KEY"}, "pProd": {"STRIPE_SECRET_KEY"}}
	return &revealApp{testApp: app}
}

// TestProposeReveal_RVNames_ReadsThePlacesNames: a reveal reads the names of the
// variables its place holds, never a value. A key the place holds as
// written is offered; one it does not hold — in another case too — is
// refused, naming the place and the key and where the value is added; names
// that could not be read refuse nothing, and the note says so, never that
// the value is there.
// witness: internal/ops/reveal_proposal.go | if err == nil && !slices.Contains(keys.Keys, key) { → if err == nil && len(keys.Keys) < 0 {
func TestProposeReveal_RVNames_ReadsThePlacesNames(t *testing.T) {
	t.Parallel()
	in := RevealInput{Environment: "production", Key: "ADMIN_PASSWORD", Label: "the shop admin's password", Reason: "to sign in to the admin"}

	held := revealTestApp()
	held.keys["pProd"] = []string{"ADMIN_PASSWORD"}
	got, err := ProposeReveal(context.Background(), held, fixedID, "pMate", in)
	if err != nil || got.Note != RevealNote {
		t.Errorf("a key production holds: %+v, %v; want the card with the reveal's note alone", got, err)
	}
	other := revealTestApp()
	other.keys["pProd"] = []string{"admin_password"}
	_, err = ProposeReveal(context.Background(), other, fixedID, "pMate", in)
	assertRevealRefusal(t, err, "Production holds no ADMIN_PASSWORD")

	_, err = ProposeReveal(context.Background(), revealTestApp(), fixedID, "pMate", in)
	assertRevealRefusal(t, err, "Production holds no ADMIN_PASSWORD")
	assertRevealRefusal(t, err, "release sheet")
	stage := in
	stage.Environment = "stage"
	_, err = ProposeReveal(context.Background(), revealTestApp(), fixedID, "pMate", stage)
	assertRevealRefusal(t, err, "vault")

	unread := revealTestApp()
	unread.keysErr = errors.New("cut short")
	got, err = ProposeReveal(context.Background(), unread, fixedID, "pMate", in)
	if err != nil || !strings.Contains(got.Note, "could not be read") || !strings.Contains(got.Note, "never tell the person it is there") {
		t.Errorf("names unread: %+v, %v; want the card, its note saying whether the value is there could not be read", got, err)
	}
}

// TestProposeReveal_RVScript_LabelsInAnyScript: a label is words in any script (here
// Chinese, Arabic and Hebrew, escaped), and a short acronym key may be one of
// its words.
// witness: internal/ops/reveal_proposal.go | return unicode.IsLetter(r) && !unicode.IsUpper(r) && !unicode.IsTitle(r) → return unicode.IsLower(r)
func TestProposeReveal_RVScript_LabelsInAnyScript(t *testing.T) {
	t.Parallel()
	for _, in := range []RevealInput{
		{Environment: "mate", Key: "ADMIN_PASSWORD", Label: "\u7ba1\u7406\u5458\u5bc6\u7801", Reason: "r"},
		{Environment: "mate", Key: "ADMIN_PASSWORD", Label: "\u0643\u0644\u0645\u0629 \u0645\u0631\u0648\u0631 \u0627\u0644\u0645\u0633\u0624\u0648\u0644", Reason: "r"},
		{Environment: "mate", Key: "ADMIN_PASSWORD", Label: "\u05d4\u05e1\u05d9\u05e1\u05de\u05d4 \u05e9\u05dc \u05de\u05e0\u05d4\u05dc \u05d4\u05d7\u05e0\u05d5\u05ea", Reason: "r"},
		{Environment: "mate", Key: "DSN", Label: "the Sentry DSN", Reason: "r"},
	} {
		got, err := ProposeReveal(context.Background(), revealTestApp(), fixedID, "pMate", in)
		if err != nil || got.Proposal.Summary != "Show "+in.Label {
			t.Errorf("label %q: %+v, %v; want it shown as the card's title", in.Label, got, err)
		}
	}
}
