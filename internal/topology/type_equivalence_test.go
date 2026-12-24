package topology

import "testing"

func TestCanonicalBareForm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		// Composite runtimes — OS prefix stripped.
		{"alpine/nodejs@22", "nodejs@22"},
		{"ubuntu/nodejs@22", "nodejs@22"},
		{"alpine/php-nginx@8.4", "php-nginx@8.4"},
		{"alpine/php-apache@8.4", "php-apache@8.4"},
		// Bare runtimes — unchanged.
		{"nodejs@22", "nodejs@22"},
		{"php-nginx@8.4", "php-nginx@8.4"},
		// Managed services — mode suffix stripped.
		{"postgresql:single@18", "postgresql@18"},
		{"postgresql:ha@18", "postgresql@18"},
		{"valkey:single@7.2", "valkey@7.2"},
		{"mariadb:ha@10.6", "mariadb@10.6"},
		// Bare managed — unchanged.
		{"postgresql@18", "postgresql@18"},
		// Versionless types — unchanged.
		{"object-storage", "object-storage"},
		// Known mode suffix without a version — `:single`/`:ha` are stripped
		// even with no trailing `@version`.
		{"shared-storage:ha", "shared-storage"},
		{"shared-storage:single", "shared-storage"},
		{"local-storage:single@1", "local-storage@1"},
		// Special types — unchanged.
		{"zcp@1", "zcp@1"},
		// Unknown OS prefix — left intact (precise transform, not heuristic).
		{"debian/nodejs@22", "debian/nodejs@22"},
		// Unknown `:suffix` is NOT a mode — left intact, so it can't
		// canonicalize into (and falsely match) a real base.
		{"foo:bar", "foo:bar"},
		{"object-storage:bogus", "object-storage:bogus"},
		{"nodejs:bogus@22", "nodejs:bogus@22"},
		// Empty — unchanged.
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := CanonicalBareForm(tt.in); got != tt.want {
				t.Errorf("CanonicalBareForm(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestOSPrefix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		// Known OS prefixes — runtime.
		{"alpine/nodejs@22", "alpine"},
		{"ubuntu/nodejs@22", "ubuntu"},
		{"alpine/php-nginx@8.4", "alpine"},
		// Case-insensitive on the prefix.
		{"ALPINE/nodejs@22", "alpine"},
		{"Ubuntu/nodejs@22", "ubuntu"},
		// Bare — no prefix to report.
		{"nodejs@22", ""},
		{"php-nginx@8.4", ""},
		// Managed services never carry an OS prefix.
		{"postgresql:single@18", ""},
		{"postgresql@18", ""},
		// Unknown OS prefix — not one of the known two.
		{"debian/nodejs@22", ""},
		// Empty.
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := OSPrefix(tt.in); got != tt.want {
				t.Errorf("OSPrefix(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestTypesAreEquivalent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want bool
	}{
		// Identity.
		{"nodejs@22", "nodejs@22", true},
		{"alpine/nodejs@22", "alpine/nodejs@22", true},
		// Bare ↔ composite (the core BC pattern).
		{"nodejs@22", "alpine/nodejs@22", true},
		{"alpine/nodejs@22", "nodejs@22", true},
		{"php-nginx@8.4", "alpine/php-nginx@8.4", true},
		// Different OS variants — NOT equivalent (different runtime variants).
		{"alpine/nodejs@22", "ubuntu/nodejs@22", false},
		// Bare ↔ mode-encoded managed (the deps BC pattern).
		{"postgresql@18", "postgresql:single@18", true},
		{"postgresql@18", "postgresql:ha@18", true},
		// Different modes — NOT equivalent (HA and single are different services).
		{"postgresql:ha@18", "postgresql:single@18", false},
		// Storage modes follow the same semantic: bare matches either spelling,
		// two decorated modes are distinct.
		{"shared-storage:ha", "shared-storage", true},
		{"shared-storage:single", "shared-storage", true},
		{"shared-storage:ha", "shared-storage:single", false},
		{"local-storage@1", "local-storage:single@1", true},
		{"local-storage:ha@1", "local-storage:single@1", false},
		// Bogus (non-mode) `:suffix` must NOT canonicalize away and match — only
		// known modes (single/ha) are stripped.
		{"nodejs:bogus@22", "nodejs@22", false},
		{"object-storage:bogus", "object-storage", false},
		// Different version — not equivalent.
		{"nodejs@22", "nodejs@24", false},
		{"postgresql@18", "postgresql@17", false},
		{"alpine/nodejs@22", "alpine/nodejs@24", false},
		// Different base — not equivalent.
		{"nodejs@22", "bun@22", false},
		{"postgresql@18", "mariadb@18", false},
		// Empty — equal to empty only.
		{"", "", true},
		{"nodejs@22", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.a+"_vs_"+tt.b, func(t *testing.T) {
			t.Parallel()
			if got := TypesAreEquivalent(tt.a, tt.b); got != tt.want {
				t.Errorf("TypesAreEquivalent(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
			// Symmetry.
			if got := TypesAreEquivalent(tt.b, tt.a); got != tt.want {
				t.Errorf("TypesAreEquivalent(%q, %q) = %v, want %v (symmetry)", tt.b, tt.a, got, tt.want)
			}
		})
	}
}

func TestHasDeploymentVariant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want bool
	}{
		{"postgresql:single@18", true},
		{"postgresql:ha@18", true},
		{"valkey:single@7.2", true},
		{"shared-storage:ha", true},
		{"shared-storage:single", true},
		// Bare managed + runtime — no variant.
		{"postgresql@18", false},
		{"nodejs@22", false},
		{"object-storage", false},
		{"alpine/nodejs@22", false},
		// Unknown `:suffix` is not a known variant.
		{"foo:bar", false},
		{"object-storage:bogus", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := HasDeploymentVariant(tt.in); got != tt.want {
				t.Errorf("HasDeploymentVariant(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestWithDeploymentVariant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, variant, want string
	}{
		// Bare → variant.
		{"postgresql@18", VariantHA, "postgresql:ha@18"},
		{"postgresql@18", VariantSingle, "postgresql:single@18"},
		// Existing variant replaced.
		{"postgresql:single@18", VariantHA, "postgresql:ha@18"},
		{"postgresql:ha@18", VariantSingle, "postgresql:single@18"},
		// No version preserved.
		{"shared-storage:single", VariantHA, "shared-storage:ha"},
		{"shared-storage", VariantSingle, "shared-storage:single"},
		// OS prefix dropped (managed services carry none, but be precise).
		{"valkey@7.2", VariantHA, "valkey:ha@7.2"},
	}
	for _, tt := range tests {
		t.Run(tt.in+"+"+tt.variant, func(t *testing.T) {
			t.Parallel()
			if got := WithDeploymentVariant(tt.in, tt.variant); got != tt.want {
				t.Errorf("WithDeploymentVariant(%q, %q) = %q, want %q", tt.in, tt.variant, got, tt.want)
			}
		})
	}
}

func TestIsProfileBearing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want bool
	}{
		{"postgresql:single@18", true},
		{"postgresql:ha@18", true},
		{"postgresql@18", true},
		{"valkey:single@7.2", true},
		{"valkey@7.2", true},
		// Non-profile-bearing managed + runtimes.
		{"mariadb:ha@10.6", false},
		{"clickhouse:single@25.3", false},
		{"keydb:single@6", false},
		{"object-storage", false},
		{"shared-storage:ha", false},
		{"nodejs@22", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := IsProfileBearing(tt.in); got != tt.want {
				t.Errorf("IsProfileBearing(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestTypeFamily_StripsOSPrefixAndVersion_KeepsVariant pins
// docs/spec-workflows.md §2.4: TypeFamily strips OS prefix and @version (so
// alpine/nodejs@22 and ubuntu/nodejs@24 share a family) but, unlike
// CanonicalBaseName, does NOT strip a managed-service deployment variant
// (:single/:ha) — a mode mismatch is a genuine difference, not a
// version-resolution tolerance the provision type check should paper over.
func TestTypeFamily_StripsOSPrefixAndVersion_KeepsVariant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"bare runtime", "nodejs@22", "nodejs"},
		{"OS-prefixed runtime, different version", "ubuntu/nodejs@24", "nodejs"},
		{"alpine runtime", "alpine/bun@1.3", "bun"},
		{"go by its other name", "ubuntu/golang@latest", "go"},
		{"bare, no version", "nodejs", "nodejs"},
		{"managed, single variant kept", "postgresql:single@18", "postgresql:single"},
		{"managed, ha variant kept", "postgresql:ha@18", "postgresql:ha"},
		{"managed, bare (no variant)", "postgresql@18", "postgresql"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := TypeFamily(tt.in); got != tt.want {
				t.Errorf("TypeFamily(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestScalingProfileName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		serviceType, tierBase, want string
	}{
		// PostgreSQL → oltp- prefix.
		{"postgresql:single@18", "hobby", "oltp-hobby"},
		{"postgresql:ha@18", "staging", "oltp-staging"},
		{"postgresql@16", "production", "oltp-production"},
		// Valkey → bare.
		{"valkey:single@7.2", "hobby", "hobby"},
		{"valkey:ha@7.2", "staging", "staging"},
		// Non-profile-bearing → empty regardless of tier.
		{"mariadb:single@10.6", "hobby", ""},
		{"clickhouse:ha@25.3", "staging", ""},
		{"object-storage", "hobby", ""},
		{"nodejs@22", "staging", ""},
	}
	for _, tt := range tests {
		t.Run(tt.serviceType+"/"+tt.tierBase, func(t *testing.T) {
			t.Parallel()
			if got := ScalingProfileName(tt.serviceType, tt.tierBase); got != tt.want {
				t.Errorf("ScalingProfileName(%q, %q) = %q, want %q", tt.serviceType, tt.tierBase, got, tt.want)
			}
		})
	}
}
