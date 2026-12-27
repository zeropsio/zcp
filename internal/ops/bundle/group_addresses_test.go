package bundle

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/wiring"
)

// witness: internal/ops/wiring/wiring.go | o.kind == kindBare && o.suffix == "" → o.kind == kindBare
func TestServicesRead_GSNetworkRead_AnInternalDomainIdentifiesAService(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{
		"vault: {API_URL: 'http://api.zerops:3000'}": true,
		"vault: {API_HOST: api.zerops}":              true,
		"vault: {MODE: api}":                         false,
		"vault: {MAIL: help@api}":                    false,
		"vault: {DOCS: 'http://api.zerops.example'}": false,
		"start: pull api:7":                          false,
		"start: echo ${api_port}":                    true,
		"vault: [http://api.zerops:3000":             false,
		"vault: [${api_hostname}":                    true,
	} {
		if got := ServicesRead(body, []string{"api"})["api"]; got != want {
			t.Errorf("ServicesRead(%q) reads api = %t, want %t", body, got, want)
		}
	}
}

// witness: internal/ops/bundle/group_parts.go | names.TierTargets(vaultText(value)) → names.ReferencedParts(vaultText(value))
func TestTierCallerValues_GSNetwork_TheCallerGetsItsLinkInEitherOrder(t *testing.T) {
	t.Parallel()
	const caller = "services:\n  - hostname: web\n    buildFromGit: https://git.example/web.git\n    zeropsSetup: web\n"
	const part = "  - hostname: api\n    buildFromGit: https://git.example/api.git\n    zeropsSetup: api\n"
	for _, address := range []string{
		"http://api.zerops:3000",
		"https://api-${zeropsSubdomainHost}-3000.${zeropsLocation}.zerops.app",
		"wss://api-${zeropsSubdomainHost}-3000.prg1.zerops.app",
		"api:${PORT}",
	} {
		composed := caller + "    vault:\n      API_URL: " + address + "\n      CONTACT: help@api\n      DOCS: https://example.org/api\n      NOTE: the api is ready\n" + part
		parts := []string{"api"}
		if got := (wiring.Names{Parts: parts}).PointsAt(address); !slices.Equal(got, parts) {
			t.Errorf("PointsAt(%s) = %v, want api", address, got)
		}
		for step, keys := range map[string][]string{
			"service added with link": TierCallerValues(caller, composed, parts)["web"],
			"service already held":    TierLinkValues(caller+part, composed)["web"],
		} {
			if !slices.Equal(keys, []string{"API_URL"}) {
				t.Errorf("%s: %s gets %v, want API_URL", address, step, keys)
			}
		}
	}
}

// witness: internal/ops/wiring/wiring.go | o.suffix = networkSuffix → o.suffix = ""
func TestBuildGroupRecipe_GSProjectAddress_TheTierKeepsTheNetworkSuffix(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.ProjectEnvs = []ProjectEnvVar{{Key: "API_URL", Value: "http://apistage.zerops:3000"}}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatal(err)
	}
	for tier, want := range map[string]string{
		"AI Agent":         "http://apistage.zerops:3000",
		"Stage":            "http://api.zerops:3000",
		"Small Production": "http://api.zerops:3000",
	} {
		if got := TierVaultValue(tierBody(t, layout.Tiers, tier), "", "API_URL"); got != want {
			t.Errorf("%s gives API_URL %q, want %q", tier, got, want)
		}
	}
}

// witness: internal/ops/bundle/group_mend.go | len(names.TierTargets(address)) == 0 → len(names.ReferencedParts(address)) == 0
func TestTierMends_GSRestore_OnlyTheRemovedAddressCanRestoreTheList(t *testing.T) {
	t.Parallel()
	const main = "project:\n  vault:\n    HOSTS: db.zerops:5432,api.zerops:3000\n"
	const cut = "project:\n  vault:\n    HOSTS: api.zerops:3000\n"
	tier := &tierAddresses{services: newServiceReader([]string{"api", "db"})}
	tier.leavesOut("db", false)
	mends, err := TierMends(main, tier.withoutRunning)
	if err != nil || len(mends) != 1 {
		t.Fatalf("mends = %v, %v, want one", mends, err)
	}
	m := mends[0]
	if got, err := m.In(main); err != nil || got != cut {
		t.Fatalf("mend = %q, %v, want %q", got, err, cut)
	}
	if m.RunsAgain(cut, main, []string{"api"}) || !m.RunsAgain(cut, main, []string{"db"}) {
		t.Error("only db can restore the missing address")
	}
	if got, err := m.Undone(cut, main); err != nil || got != main {
		t.Errorf("restored %q, %v, want %q", got, err, main)
	}
}
