package bundle

import (
	"reflect"
	"slices"
	"testing"
)

// witness: internal/ops/bundle/group_mend.go | 		delete(tier.absent, host) → 		_ = host
// witness: internal/ops/bundle/group_mend.go | (sensitive || rest == "")}} → sensitive}}
// witness: internal/ops/bundle/group_mend.go | if mend.Rest || host == "" || public { → if mend.Rest || public {
func TestTierMends_GSMend_AValueMainHoldsIsLeftAsTheComposerWouldLeaveIt(t *testing.T) {
	t.Parallel()
	const services = "services:\n  - hostname: api\n    type: nodejs@22\n    vault:\n"
	const before = "# a person's words\nproject:\n  vault:\n    # where mail goes\n    SMTP_HOST: mailpit\n    SMTP_PORT: \"1025\"\n    HOSTS: mailpit:1025,db:5432\n    CACHE: cache\n    ORIGINS: https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app,https://shop.example,capacitor://localhost\n    LINKS: '[\"http://shop\",\"http://mailpit:8025\"]'\n" +
		"    PAIR:\n      value: smtp://mailpit:1025\n      sensitive: false\n    LIKE: mailpitish\n" + services + "      OWN: mailpit\n      MODE: live\n"
	const after = "# a person's words\nproject:\n  vault:\n    # where mail goes\n    SMTP_HOST: {value: \"\", sensitive: true}\n    SMTP_PORT: \"1025\"\n    HOSTS: db:5432\n    CACHE: cache\n    ORIGINS: https://shop.example,capacitor://localhost\n    LINKS: {value: \"\", sensitive: true}\n" +
		"    PAIR: {value: \"\", sensitive: true}\n    LIKE: mailpitish\n" + services + "      MODE: live\n"
	const cache = "  - hostname: cache\n    type: valkey@7.2\n"
	hosts := []string{"api", "db", "cache", "mailpit"}
	tier := &tierAddresses{services: newServiceReader(hosts), carried: map[string]bool{"api": true, "db": true}}
	tier.leavesOut("mailpit", true)
	tier.leavesOut("cache", false)

	body := before + cache
	mends, err := TierMends(body, tier.withoutRunning)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(mends))
	for _, mend := range mends {
		if mend.Made(body) {
			t.Errorf("%s reads as made before it was", mend.Key)
		}
		if body, err = mend.In(body); err != nil {
			t.Fatal(err)
		}
		if !mend.Made(body) {
			t.Errorf("%s does not read as made", mend.Key)
		}
		keys = append(keys, mend.Key)
	}
	slices.Sort(keys)
	if body != after+cache || !reflect.DeepEqual(keys, []string{"HOSTS", "LINKS", "ORIGINS", "OWN", "PAIR", "SMTP_HOST"}) {
		t.Errorf("mended %q to\n%s\nwant\n%s", keys, body, after+cache)
	}
}

// witness: internal/ops/bundle/group_absent.go | t.otherDevLink(host, project) || project == label && out(host) → project == label && out(host)
// witness: internal/ops/bundle/group_service_in.go | others = append(others, a.host) → _ = a
func TestTierMends_GSOtherLink_OnlyTiersThatRunTheToolKeepItsLink(t *testing.T) {
	t.Parallel()
	const page = "https://mailpit-a012-8025.prg1.zerops.app/inbox"
	const portable = "https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app"
	const shop = "https://shop.example"
	const smtp = "smtp://mailpit:1025"
	const external = "https://mailpit-a012-8025.prg1.zerops.app.example.com"
	for _, tt := range []struct {
		name, value, want string
		listed, runs      []string
		public            bool
	}{
		{"no public build", portable, "", nil, nil, true},
		{"portable link on main", portable, "", []string{"mailpit"}, nil, true},
		{"other label", page, "", []string{"mailpit"}, nil, true},
		{"one of several", page + "," + shop, shop, nil, nil, false},
		{"draft adds the service", page, page, nil, []string{"mailpit"}, false},
		{"private address", smtp, smtp, []string{"mailpit"}, nil, false},
		{"another domain", external, external, []string{"mailpit"}, nil, false},
	} {
		in := GroupRecipeInputs{
			ProjectHostnames: []string{"api"}, ProjectEnvs: []ProjectEnvVar{{Key: "INBOX_URL", Value: tt.value}},
			OtherMates: tt.listed, MainTiers: map[string][]string{groupTiers[0].importPath(): tt.listed},
		}
		plan := groupPlan{inputs: in, promoter: newPairPromoter(nil), otherMates: in.runElsewhere(), mate: mateAddressReader{label: "b023"}}
		for _, policy := range groupTiers {
			tier := plan.addressWriter(policy, nil)
			want, public := tt.want, tt.public
			if policy.pairs && len(tt.listed) > 0 {
				want, public = tt.value, false
			}
			rest, _, link := tier.withoutRunning(tt.value, tt.runs)
			if rest != want || link != public {
				t.Errorf("%s on %s kept %q (public %v), want %q (public %v)", tt.name, policy.title, rest, link, want, public)
			}
			if want != tt.value {
				fields := groupVaultFields(in.ProjectEnvs, tier.writer("", ""))
				if len(fields) != 1 || fields[0].value != (vaultValue{value: want}) {
					t.Errorf("%s on %s wrote %+v, want %q", tt.name, policy.title, fields, want)
				}
			}
		}
	}
}

// witness: internal/ops/bundle/group_mend.go | host == "" || public { → host == "" {
// witness: internal/ops/bundle/group_mend.go | sensitive: !public && → sensitive: true ||
func TestTierMends_GSMendLink_ALinkToTheMatesOwnPageIsLeftEmpty(t *testing.T) {
	t.Parallel()
	const held = "project:\n  vault:\n    INBOX_URL: {value: https://mailpit.example, sensitive: true}\nservices:\n  - hostname: api\n    type: nodejs@22\n    vault:\n      INBOX_URL: https://mailpit.example\n"
	const want = "project:\n  vault:\n    INBOX_URL: \"\"\nservices:\n  - hostname: api\n    type: nodejs@22\n    vault:\n      INBOX_URL: \"\"\n"
	without := func(value string, _ []string) (rest, names string, public bool) {
		if value == "" {
			return "", "", false
		}
		return "", "mailpit", true
	}
	mends, err := TierMends(held, without)
	if err != nil {
		t.Fatal(err)
	}
	body := held
	for _, mend := range mends {
		if body, err = mend.In(body); err != nil {
			t.Fatal(err)
		}
	}
	if body != want {
		t.Errorf("mended to\n%s\nwant\n%s", body, want)
	}
}
