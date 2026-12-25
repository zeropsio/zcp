package topology

import "testing"

// The rows of the table in docs/spec-workflows.md §8 O3.
//
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → running:
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → (running || true) && obs.Asked != SubdomainOff:
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → running && false:
// witness: internal/topology/public_access.go | case obs.Asked == SubdomainOff: → case false:
// witness: internal/topology/public_access.go | case marked && obs.Asked != SubdomainOn && !obs.Portless: → case false:
// witness: internal/topology/public_access.go | case marked && obs.Asked != SubdomainOn && !obs.Portless: → case marked && !obs.Portless:
// witness: internal/topology/public_access.go | marked := rec.Marks(obs.Created) → marked := rec.SubdomainEnabledByZcpAt != ""
// witness: internal/topology/public_access.go | obs.FormerAsked == SubdomainOff: → false:
// witness: internal/topology/public_access.go | !marked && !wished && obs.Asked == "" → !marked && (wished || true) && obs.Asked == ""
// witness: internal/topology/public_access.go | !marked && !wished && obs.Asked == "" → !marked && !wished
// witness: internal/topology/public_access.go | !marked.Before(born.Truncate(time.Second)) → !marked.Before(born)
func TestReconcilePublicAccess_PAReconcile_Transitions(t *testing.T) {
	t.Parallel()
	const born, before, since = "2026-12-20T10:00:00.5Z", "2026-12-01T10:00:00Z", "2026-12-20T10:00:00Z"
	record := func(intent PublicAccessIntent, mark string) PublicAccessRecord {
		return PublicAccessRecord{Intent: intent, SubdomainEnabledByZcpAt: mark}
	}
	const auto, opened, none = PublicAccessAuto, PublicAccessSubdomain, PublicAccessNone
	const on, off, enabling = SubdomainOn, SubdomainOff, SubdomainEnabling
	for _, tc := range []struct {
		name string
		rec  PublicAccessRecord
		obs  PublicAccessObserved
		want PublicAccessRecord
	}{
		{"new", record(auto, ""), PublicAccessObserved{Subdomain: off}, record(auto, "")},
		{"on, and nothing new", record(auto, since), PublicAccessObserved{Subdomain: on}, record(auto, since)},
		{"closed by a person, the switch no more listed", record(auto, since), PublicAccessObserved{Subdomain: off}, record(none, since)},
		{"opened by a person, then closed", record(opened, since), PublicAccessObserved{Subdomain: off}, record(none, since)},
		{"closed by a person before zcp saw it on", record(auto, ""), PublicAccessObserved{Subdomain: off, Asked: off}, record(none, "")},
		{"closed by a person while the version has no port", record(auto, since), PublicAccessObserved{Subdomain: off, Asked: off, Portless: true}, record(none, since)},
		{"zcp's switch-on failed", record(auto, since), PublicAccessObserved{Subdomain: off, Asked: on}, record(auto, "")},
		{"closed", record(none, since), PublicAccessObserved{Subdomain: off}, record(none, since)},
		{"closed, asked on before the close", record(none, ""), PublicAccessObserved{Subdomain: off, Asked: on}, record(none, "")},
		{"closed, then opened by a person", record(none, since), PublicAccessObserved{Subdomain: on}, record(opened, since)},
		{"closed, being opened by a person", record(none, since), PublicAccessObserved{Subdomain: enabling, Asked: on}, record(opened, since)},
		{"closed, its switch-off still running", record(none, since), PublicAccessObserved{Subdomain: on, Asked: off}, record(none, since)},
		{"made again", record(auto, before), PublicAccessObserved{Subdomain: off}, record(auto, "")},
		{"opened by a person, made again", record(opened, before), PublicAccessObserved{Subdomain: off}, record(opened, "")},
		{"closed, then made again", record(none, before), PublicAccessObserved{Subdomain: off}, record(none, before)},
		{"closed in Zerops unread, then made again", record(auto, before), PublicAccessObserved{Subdomain: off, FormerAsked: off}, record(none, before)},
		{"never marked, closed unread, then made again", record(auto, ""), PublicAccessObserved{Subdomain: off, FormerAsked: off}, record(none, "")},
		{"asked open before it was made again", record(opened, ""), PublicAccessObserved{Subdomain: off, FormerAsked: off}, record(opened, "")},
		{"made again and on once, after a close of the one before", record(auto, since), PublicAccessObserved{Subdomain: off, Asked: on, FormerAsked: off, Portless: true}, record(auto, "")},
	} {
		tc.obs.Created = born
		for _, domains := range [][]string{nil, {"shop.example.com"}} {
			tc.obs.Domains = domains
			got, changed := ReconcilePublicAccess(tc.rec, tc.obs)
			if got != tc.want || changed != (tc.want != tc.rec) {
				t.Errorf("%s, domains %v: recorded %+v, changed %t, want %+v", tc.name, domains, got, changed, tc.want)
			}
			if again, more := ReconcilePublicAccess(got, tc.obs); again != got || more {
				t.Errorf("%s, domains %v: read again it is recorded %+v, want %+v", tc.name, domains, again, got)
			}
		}
	}
}

// witness: internal/topology/public_access.go | obs.Asked != SubdomainOn && !obs.Portless: → obs.Asked != SubdomainOn:
func TestReconcilePublicAccess_PAPortless_ClearsTheStampAndKeepsTheIntent(t *testing.T) {
	t.Parallel()
	for _, intent := range []PublicAccessIntent{PublicAccessAuto, PublicAccessSubdomain} {
		rec := PublicAccessRecord{Intent: intent, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"}
		out, changed := ReconcilePublicAccess(rec, PublicAccessObserved{Subdomain: SubdomainOff, Portless: true})
		if want := (PublicAccessRecord{Intent: intent}); out != want || !changed {
			t.Errorf("record = %+v, changed = %v, want %+v, changed = true", out, changed, want)
		}
		if !ShouldAutoEnableSubdomain(out, PublicAccessObserved{Subdomain: SubdomainOff, Listener: true}) {
			t.Errorf("intent %s: the next version with a port gets no subdomain", intent)
		}
	}
}

// TestShouldAutoEnableSubdomain_Table pins PA-1's meta half: auto-enable
// fires only for an unstamped `auto` intent with no domains, subdomain off,
// and a live listener. The mode allow-list stays the caller's job.
func TestShouldAutoEnableSubdomain_Table(t *testing.T) {
	t.Parallel()
	base := PublicAccessObserved{Subdomain: SubdomainOff, Listener: true}
	cases := []struct {
		name string
		rec  PublicAccessRecord
		obs  PublicAccessObserved
		want bool
	}{
		{
			name: "auto/nostamp/off/listener => true",
			rec:  PublicAccessRecord{Intent: PublicAccessAuto},
			obs:  base,
			want: true,
		},
		{
			name: "stamped => false",
			rec:  PublicAccessRecord{Intent: PublicAccessAuto, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:  base,
			want: false,
		},
		{
			name: "domains => false",
			rec:  PublicAccessRecord{Intent: PublicAccessAuto},
			obs:  PublicAccessObserved{Subdomain: SubdomainOff, Listener: true, Domains: []string{"example.com"}},
			want: false,
		},
		{
			name: "no listener => false",
			rec:  PublicAccessRecord{Intent: PublicAccessAuto},
			obs:  PublicAccessObserved{Subdomain: SubdomainOff, Listener: false},
			want: false,
		},
		{
			name: "unstamped subdomain => true",
			rec:  PublicAccessRecord{Intent: PublicAccessSubdomain},
			obs:  base,
			want: true,
		},
		{
			name: "intent none => false",
			rec:  PublicAccessRecord{Intent: PublicAccessNone},
			obs:  base,
			want: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := ShouldAutoEnableSubdomain(c.rec, c.obs)
			if got != c.want {
				t.Errorf("ShouldAutoEnableSubdomain() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestDeriveAdoptedIntent_Table pins PA-6's adopt rule: an observed-on
// subdomain, else auto; a custom domain is never recorded.
func TestDeriveAdoptedIntent_Table(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		obs  PublicAccessObserved
		want PublicAccessIntent
	}{
		{"domains => auto", PublicAccessObserved{Domains: []string{"example.com"}}, PublicAccessAuto},
		{"on => subdomain", PublicAccessObserved{Subdomain: SubdomainOn}, PublicAccessSubdomain},
		{"off => auto", PublicAccessObserved{Subdomain: SubdomainOff}, PublicAccessAuto},
		{"enabling => auto", PublicAccessObserved{Subdomain: SubdomainEnabling}, PublicAccessAuto},
		{"on beside domains => subdomain", PublicAccessObserved{Subdomain: SubdomainOn, Domains: []string{"example.com"}}, PublicAccessSubdomain},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := DeriveAdoptedIntent(c.obs)
			if got != c.want {
				t.Errorf("DeriveAdoptedIntent() = %q, want %q", got, c.want)
			}
		})
	}
}

// TestPublicAccessIntent_IsValid pins that "" is NOT a valid intent — callers
// default "" → auto at the boundary rather than treating empty as a fifth value.
func TestPublicAccessIntent_IsValid(t *testing.T) {
	t.Parallel()
	cases := []struct {
		intent PublicAccessIntent
		want   bool
	}{
		{PublicAccessAuto, true},
		{PublicAccessSubdomain, true},
		{PublicAccessDomain, true},
		{PublicAccessNone, true},
		{"", false},
		{"bogus", false},
	}
	for _, c := range cases {
		if got := c.intent.IsValid(); got != c.want {
			t.Errorf("IsValid(%q) = %v, want %v", c.intent, got, c.want)
		}
	}
}

// TestParsePublicAccessIntent pins the string-to-intent parse helper used at
// I/O boundaries (plan JSON, tool input).
func TestParsePublicAccessIntent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		s      string
		want   PublicAccessIntent
		wantOK bool
	}{
		{"auto", PublicAccessAuto, true},
		{"subdomain", PublicAccessSubdomain, true},
		{"domain", PublicAccessDomain, true},
		{"none", PublicAccessNone, true},
		{"", "", false},
		{"bogus", "", false},
	}
	for _, c := range cases {
		got, ok := ParsePublicAccessIntent(c.s)
		if got != c.want || ok != c.wantOK {
			t.Errorf("ParsePublicAccessIntent(%q) = (%q, %v), want (%q, %v)", c.s, got, ok, c.want, c.wantOK)
		}
	}
}
