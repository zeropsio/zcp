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
