package bundle

import (
	"slices"
	"strings"
	"testing"
)

// TestBuildGroupRecipe_GSToSet_HandSetValueNamedAndNeverCarried is atlas.studio's Bea:
// every tier wrote ATLAS_GOOGLE_CLIENT_ID and ATLAS_GOOGLE_CLIENT_SECRET, which
// a person set by hand in the Mate, as 32 random characters, and the project
// made from the AI Agent tier answered Google's sign-in with invalid_client
// while its agent worked out that the values were in no format of Google's.
// A random value serves only a secret the app makes and reads itself — a
// signing secret like ATLAS_AUTH_SECRET. A value a person set by hand — an
// OAuth client's, an API key, a mail password — no tier carries and none
// makes up. A project's is written empty and sensitive, so whatever makes an
// environment from the tier sees its key is to be set (HQ names it in a
// release's review and a Mate's stand-up); a service's is left out of its
// vault, which an import would write onto the runtime as held. The tier's
// header names each as what to set before the environment can work.
// witness: internal/ops/bundle/group_env.go | if w.project() { → if false {
func TestBuildGroupRecipe_GSToSet_HandSetValueNamedAndNeverCarried(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.MateProjectName = "atlas.studio - Ada"
	in.ProjectEnvs = []ProjectEnvVar{
		{Key: "ATLAS_AUTH_SECRET", Value: strings.Repeat("a", 43), Sensitive: true},
		{Key: "ATLAS_GOOGLE_CLIENT_ID", Value: "1234567890-" + "abcdefghijklmnop" + ".apps.googleusercontent.com", Sensitive: true},
		{Key: "ATLAS_GOOGLE_CLIENT_SECRET", Value: "GOC" + "SPX-" + strings.Repeat("q9", 14), Sensitive: true},
		{Key: "LOG_LEVEL", Value: "info"},
	}
	in.Runtimes[0].Stages[0].ServiceEnvs = []ProjectEnvVar{
		{Key: "NODE_ENV", Value: "production"},
		{Key: "OPENAI_API_KEY", Value: "sk-" + "proj-abcdefghijklmnopqrstuvwx"},
		{Key: "SMTP_PASSWORD", Value: "m4il-Pa55-w0rd"},
	}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	// The tier names it too, a required step of the pass, so the agent asks
	// for each once the environment exists, rather than meaning to set it by
	// hand some day.
	for _, tier := range layout.Tiers {
		step := UnsetStep(tier, in.MateProjectName, nil)
		if tier.Title == "AI Agent" {
			if step != "" {
				t.Errorf("the AI Agent tier asks for values no environment of the application holds: %s", step)
			}
			continue
		}
		if !strings.Contains(step, tier.Title+` — Set before this environment can work: ATLAS_GOOGLE_CLIENT_ID`) || !strings.Contains(step, "zerops_propose_env secret=true") {
			t.Errorf("%s does not name what it needs set and how to ask for it: %q", tier.Title, step)
		}
	}
	for _, tier := range layout.Tiers {
		t.Run(tier.Title, func(t *testing.T) {
			t.Parallel()
			body := tier.ImportYAML
			stage := "api"
			if tier.Title == "AI Agent" {
				stage = "apistage"
			}
			if got, _ := tierVaultValue(t, body, "", "ATLAS_AUTH_SECRET"); got != "<@generateRandomString(<43>)>" {
				t.Errorf("ATLAS_AUTH_SECRET = %q, want the app's own secret generated anew", got)
			}
			if got, _ := tierVaultValue(t, body, "", "LOG_LEVEL"); got != "info" {
				t.Errorf("LOG_LEVEL = %q, want it written as it is", got)
			}
			if got, _ := tierVaultValue(t, body, stage, "NODE_ENV"); got != "production" {
				t.Errorf("%s's NODE_ENV = %q, want it written as it is", stage, got)
			}
			for _, key := range []string{"ATLAS_GOOGLE_CLIENT_ID", "ATLAS_GOOGLE_CLIENT_SECRET"} {
				if got, ok := tierVaultValue(t, body, "", key); !ok || got != "" {
					t.Errorf("the project's %s is written as %q (present %t), want it written empty", key, got, ok)
				}
			}
			if got := sensitiveKeys(mappingValue(mappingValue(tierMapping(t, body), "project"), "vault")); !slices.Contains(got, "ATLAS_GOOGLE_CLIENT_ID") || !slices.Contains(got, "ATLAS_GOOGLE_CLIENT_SECRET") {
				t.Errorf("the project's sensitive keys are %q, want both hand-set keys among them", got)
			}
			for _, key := range []string{"OPENAI_API_KEY", "SMTP_PASSWORD"} {
				if got, ok := tierVaultValue(t, body, stage, key); ok {
					t.Errorf("%s's %s is written as %q, want it left out", stage, key, got)
				}
			}
			header := tierHeaderText(body)
			want := `Set before this environment can work: ATLAS_GOOGLE_CLIENT_ID and ATLAS_GOOGLE_CLIENT_SECRET in the project; OPENAI_API_KEY and SMTP_PASSWORD in runtime "` + stage + `". Each is a secret of the Mate "atlas.studio - Ada" that a tier carries no value of and makes none up: written empty in the project's vault, left out of a service's.`
			if !strings.Contains(header, want) {
				t.Errorf("header = %q, want it to say %q", header, want)
			}
			if strings.Contains(header, "ATLAS_AUTH_SECRET") || strings.Contains(header, "LOG_LEVEL") {
				t.Errorf("header = %q, names a value the tier writes", header)
			}
			if strings.Contains(body, "Set by hand in") {
				t.Errorf("the tier still asks for a value it generated:\n%s", body)
			}
		})
	}
}

// A tier that writes every value has nothing to set first, and says nothing
// of it.
func TestBuildGroupRecipe_NothingHandSet_HeaderSaysNothing(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.ProjectEnvs = []ProjectEnvVar{
		{Key: "JWT_SECRET", Value: strings.Repeat("j", 48)},
		{Key: "LOG_LEVEL", Value: "info"},
	}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	for _, tier := range layout.Tiers {
		if header := tierHeaderText(tier.ImportYAML); strings.Contains(header, "Set before") {
			t.Errorf("%s: header = %q, want nothing to set first", tier.Title, header)
		}
	}
}

// TestBuildGroupRecipe_AUIsOwnSignIn_StaysGenerated: mailpit's MP_UI_AUTH is
// the sign-in of mailpit's own web UI, which shows every mail the app sends —
// sign-up links, password resets — on a public subdomain. It is the
// service's own access credential, not a third party's: any random password
// serves it, and left out, the UI would answer anyone. So a basic-auth pair
// guarding a service's own UI is generated as an app's own secret is, its
// user kept, and never named as one to set first.
func TestBuildGroupRecipe_AUIsOwnSignIn_StaysGenerated(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.Utilities = []GroupUtility{{
		Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app", SubdomainEnabled: true,
		ServiceEnvs: []ProjectEnvVar{{Key: "MP_UI_AUTH", Value: "admin:" + strings.Repeat("p", 24)}},
	}}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	carried := 0
	for _, tier := range layout.Tiers {
		if serviceNodeOrNil(t, tier.ImportYAML, "mailpit") == nil {
			continue
		}
		carried++
		if got, _ := tierVaultValue(t, tier.ImportYAML, "mailpit", "MP_UI_AUTH"); got != "admin:<@generateRandomString(<24>)>" {
			t.Errorf("%s: mailpit's MP_UI_AUTH = %q, want its user kept and its password generated", tier.Title, got)
		}
		if header := tierHeaderText(tier.ImportYAML); strings.Contains(header, "MP_UI_AUTH") {
			t.Errorf("%s: header = %q, names mailpit's own sign-in as one to set first", tier.Title, header)
		}
	}
	if carried == 0 {
		t.Fatal("no tier carries mailpit")
	}
}
