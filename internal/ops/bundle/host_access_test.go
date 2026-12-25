package bundle

import "testing"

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
