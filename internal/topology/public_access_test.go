package topology

import "testing"

// witness: internal/topology/public_access.go | off && (open || rec.Intent == PublicAccessDomain): → off && open:
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → running:
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → (running || true) && obs.Asked != SubdomainOff:
// witness: internal/topology/public_access.go | running && obs.Asked != SubdomainOff: → running && false:
// witness: internal/topology/public_access.go | case open && off && obs.Asked == SubdomainOff: → case false:
func TestReconcilePublicAccess_PAReconcile_Transitions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		rec        PublicAccessRecord
		obs        PublicAccessObserved
		wantIntent PublicAccessIntent
		wantChange bool
	}{
		{
			name:       "stamped domain removed with subdomain off",
			rec:        PublicAccessRecord{Intent: PublicAccessDomain, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Listener: true},
			wantIntent: PublicAccessNone,
			wantChange: true,
		},
		{
			name:       "auto+stamp+off => none, changed",
			rec:        PublicAccessRecord{Intent: PublicAccessAuto, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff},
			wantIntent: PublicAccessNone,
			wantChange: true,
		},
		{
			name:       "subdomain+stamp+off => none, changed",
			rec:        PublicAccessRecord{Intent: PublicAccessSubdomain, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff},
			wantIntent: PublicAccessNone,
			wantChange: true,
		},
		{
			name:       "auto+nostamp+off => auto, unchanged",
			rec:        PublicAccessRecord{Intent: PublicAccessAuto},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff},
			wantIntent: PublicAccessAuto,
			wantChange: false,
		},
		{
			name:       "auto+stamp+off+domains => domain",
			rec:        PublicAccessRecord{Intent: PublicAccessAuto, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Domains: []string{"example.com"}},
			wantIntent: PublicAccessDomain,
			wantChange: true,
		},
		{
			name:       "unstamped domain removed with subdomain off",
			rec:        PublicAccessRecord{Intent: PublicAccessDomain},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff},
			wantIntent: PublicAccessAuto,
			wantChange: true,
		},
		{
			name:       "stamped domain removed with subdomain on",
			rec:        PublicAccessRecord{Intent: PublicAccessDomain, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOn},
			wantIntent: PublicAccessAuto,
			wantChange: true,
		},
		{
			name:       "stamped domain removed with subdomain enabling",
			rec:        PublicAccessRecord{Intent: PublicAccessDomain, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainEnabling},
			wantIntent: PublicAccessAuto,
			wantChange: true,
		},
		{
			name:       "stamped, off, no port, domain removed => none",
			rec:        PublicAccessRecord{Intent: PublicAccessDomain, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Portless: true},
			wantIntent: PublicAccessNone,
			wantChange: true,
		},
		{
			name:       "none+stamp+off, no port => none, unchanged",
			rec:        PublicAccessRecord{Intent: PublicAccessNone, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Portless: true},
			wantIntent: PublicAccessNone,
			wantChange: false,
		},
		{
			name:       "none+off => none, unchanged",
			rec:        PublicAccessRecord{Intent: PublicAccessNone},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff},
			wantIntent: PublicAccessNone,
			wantChange: false,
		},
		{
			name:       "none, on => subdomain",
			rec:        PublicAccessRecord{Intent: PublicAccessNone, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOn},
			wantIntent: PublicAccessSubdomain,
			wantChange: true,
		},
		{
			name:       "none, still on while a person's switch-off runs => none, unchanged",
			rec:        PublicAccessRecord{Intent: PublicAccessNone, SubdomainEnabledByZcpAt: "2026-01-01T00:00:00Z"},
			obs:        PublicAccessObserved{Subdomain: SubdomainOn, Asked: SubdomainOff},
			wantIntent: PublicAccessNone,
			wantChange: false,
		},
		{
			name:       "auto+nostamp+off, asked off => none",
			rec:        PublicAccessRecord{Intent: PublicAccessAuto},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Asked: SubdomainOff},
			wantIntent: PublicAccessNone,
			wantChange: true,
		},
		{
			name:       "none, off, asked on before the close => none, unchanged",
			rec:        PublicAccessRecord{Intent: PublicAccessNone},
			obs:        PublicAccessObserved{Subdomain: SubdomainOff, Asked: SubdomainOn},
			wantIntent: PublicAccessNone,
			wantChange: false,
		},
		{
			name:       "none+domains => domain",
			rec:        PublicAccessRecord{Intent: PublicAccessNone},
			obs:        PublicAccessObserved{Domains: []string{"example.com"}},
			wantIntent: PublicAccessDomain,
			wantChange: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			want := c.rec
			want.Intent = c.wantIntent
			out, changed := ReconcilePublicAccess(c.rec, c.obs)
			if out != want {
				t.Errorf("record = %+v, want %+v", out, want)
			}
			if changed != c.wantChange {
				t.Errorf("changed = %v, want %v", changed, c.wantChange)
			}
			again, changedAgain := ReconcilePublicAccess(out, c.obs)
			if again != out || changedAgain {
				t.Errorf("second reconcile = %+v, changed = %v, want %+v, changed = false", again, changedAgain, out)
			}
		})
	}
}

// witness: internal/topology/public_access.go | (obs.Asked == SubdomainOn || obs.Portless): → obs.Asked == SubdomainOn:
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

// TestDeriveAdoptedIntent_Table pins PA-6's adopt rule: domains win, then
// an observed-on subdomain, else auto.
func TestDeriveAdoptedIntent_Table(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		obs  PublicAccessObserved
		want PublicAccessIntent
	}{
		{"domains => domain", PublicAccessObserved{Domains: []string{"example.com"}}, PublicAccessDomain},
		{"on => subdomain", PublicAccessObserved{Subdomain: SubdomainOn}, PublicAccessSubdomain},
		{"off => auto", PublicAccessObserved{Subdomain: SubdomainOff}, PublicAccessAuto},
		{"enabling => auto", PublicAccessObserved{Subdomain: SubdomainEnabling}, PublicAccessAuto},
		{"domains win over on", PublicAccessObserved{Subdomain: SubdomainOn, Domains: []string{"example.com"}}, PublicAccessDomain},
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
