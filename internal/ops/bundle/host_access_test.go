package bundle

import (
	"strings"
	"testing"
)

// witness: internal/ops/bundle/host_access.go | "${1}"+value+"${3}" → "${1}"+value
// witness: internal/ops/bundle/host_access.go | indentOf(lines[i]) != indentOf(lines[start])+2 || → false ||
// witness: internal/ops/bundle/host_access.go | at = block → at = end
func TestSplicePublicAccess_GSPublicAccess_OneLineOfOneService(t *testing.T) {
	t.Parallel()
	const head, tail = "services:\n  - hostname: web\n    type: nodejs@22\n", "    verticalAutoscaling:\n      minRam: 0.5\n  - hostname: api\n    enableSubdomainAccess: true\n"
	tests := []struct {
		name, line, value, now, want string
		refused                      bool
	}{
		{"closed", "    enableSubdomainAccess: true # the shop\n", "false", "true", "    enableSubdomainAccess: false # the shop\n", false},
		{"opened", "    enableSubdomainAccess: false\n", "true", "false", "    enableSubdomainAccess: true\n", false},
		{"said no more", "    enableSubdomainAccess: false\n", "", "false", "", false},
		{"said nothing", "", "false", "", "    enableSubdomainAccess: false\n", false},
		{"a key of the same name inside another", "    vault:\n      enableSubdomainAccess: true\n", "false", "", "    vault:\n      enableSubdomainAccess: true\n    enableSubdomainAccess: false\n", false},
		{"written another way", "    enableSubdomainAccess: ${OPEN}\n", "false", "", "    enableSubdomainAccess: ${OPEN}\n", true},
	}
	for _, tt := range tests {
		main := head + tt.line + tail
		if got := TierPublicAccess(main, "web"); got != tt.now {
			t.Errorf("%s: main says %q, want %q", tt.name, got, tt.now)
		}
		got, err := SplicePublicAccess(main, "web", tt.value)
		if got != head+tt.want+tail || (err != nil) != tt.refused {
			t.Errorf("%s: error %v, got\n%s", tt.name, err, got)
		}
	}
	if got, err := SplicePublicAccess(head, "worker", "false"); got != head || err != nil {
		t.Errorf("a service the tier lacks: error %v, got\n%s", err, got)
	}
}

// witness: internal/ops/bundle/host_scaling.go | (?:\s+#.*)?\s*$ → \s*$
// witness: internal/ops/bundle/host_scaling.go | return mainBody, unreadEntry(mainBody, host) → return mainBody, nil
// witness: internal/ops/bundle/host_access.go | return mainBody, unreadEntry(mainBody, host) → return mainBody, nil
func TestTierEdits_GSEntryShape_ACommentHidesNoService(t *testing.T) {
	t.Parallel()
	const composed = "services:\n  - hostname: web\n    verticalAutoscaling:\n      minRam: 2\n"
	for _, tt := range []struct {
		name, main string
		refused    bool
	}{
		{"a comment after the hostname", "services:\n  - hostname: web # the shop\n    enableSubdomainAccess: true\n", false},
		{"a quoted hostname with a comment", "services:\n  - hostname: \"web\"  # the shop\n    enableSubdomainAccess: true\n", false},
		{"its type before its hostname", "services:\n  - type: nodejs@22\n    hostname: web\n    enableSubdomainAccess: true\n", true},
	} {
		if got := TierPublicAccess(tt.main, "web"); got != "true" {
			t.Errorf("%s: main says %q, want true", tt.name, got)
		}
		closed, err := SplicePublicAccess(tt.main, "web", "false")
		if (err != nil) != tt.refused || TierPublicAccess(closed, "web") == "false" == tt.refused {
			t.Errorf("%s: closing answers %v, got\n%s", tt.name, err, closed)
		}
		scaled, err := SpliceHostScaling(tt.main, composed, "web")
		if (err != nil) != tt.refused || strings.Contains(scaled, "minRam: 2") == tt.refused {
			t.Errorf("%s: scaling answers %v, got\n%s", tt.name, err, scaled)
		}
	}
}

// witness: internal/ops/bundle/host_scaling.go | value != rest && value[0] == '#' → false
// witness: internal/ops/bundle/host_scaling.go | value != rest && value[0] == '#' → true
func TestOpensBlock_GSHeaderComment_ACommentAfterAHeader(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]bool{
		"vault:": true, "vault: # its own": true, "vault: {A: b}": false, "vault:#x": false, "vaults:": false, "# vault:": false,
	} {
		if got := opensBlock(line, "vault"); got != want {
			t.Errorf("%q opens the vault's block: %t, want %t", line, got, want)
		}
	}
}
