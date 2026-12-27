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

// witness: internal/ops/bundle/group_parts.go | !strings.HasPrefix(lines[start][dash:], "- ") || item.Content[0].Column != dash+3 → item.Content[0].Column == 0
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
		{"its type before its hostname", "services:\n  - type: nodejs@22\n    hostname: web\n    enableSubdomainAccess: true\n", false},
		{"its fields three columns after the dash", "services:\n  -  hostname: web\n     enableSubdomainAccess: true\n", true},
		{"its fields in braces", "services:\n  - {hostname: web, enableSubdomainAccess: true}\n", true},
	} {
		if got := TierPublicAccess(tt.main, "web"); got != "true" {
			t.Errorf("%s: main says %q, want true", tt.name, got)
		}
		closed, err := SplicePublicAccess(tt.main, "web", "false")
		if (err != nil && strings.Contains(err.Error(), "fields two columns after")) != tt.refused || TierPublicAccess(closed, "web") == "false" == tt.refused {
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

// witness: internal/ops/bundle/group_parts.go | !reflect.DeepEqual(want, got) → false
func TestTierEdits_GSServiceEntry_OnlyTheListedServiceChanges(t *testing.T) {
	t.Parallel()
	const head = "project:\n  name: example\n  vault:\n    EXAMPLE: |\n      - hostname: api\n        enableSubdomainAccess: true\n        maxContainers: 8\n        verticalAutoscaling:\n          minRam: 7\nservices:\n"
	const api = "  - hostname: api\n    type: go@1.22\n    enableSubdomainAccess: true\n    maxContainers: 3\n    verticalAutoscaling:\n      minRam: 1\n"
	const worker = "  - hostname: worker\n    type: go@1.22\n"
	const main = head + api + worker
	const composed = head + "  - hostname: api\n    type: go@1.22\n    maxContainers: 5\n    verticalAutoscaling:\n      minRam: 2\n"

	closed, err := SplicePublicAccess(main, "api", "false")
	if err != nil || closed != head+strings.Replace(api, "true", "false", 1)+worker {
		t.Errorf("close returned %v, service access is %q, example intact = %t", err, TierPublicAccess(closed, "api"), strings.HasPrefix(closed, head))
	}
	removed, err := RemoveTierService(main, "api")
	if err != nil || removed != head+worker {
		t.Errorf("remove returned %v, service listed = %t, example intact = %t", err, TierListsService(removed, "api"), strings.HasPrefix(removed, head))
	}
	scaled, err := SpliceHostScaling(main, composed, "api")
	changes := HostScalingChanges(main, composed, "api")
	if err != nil || scaled != head+strings.Replace(api, "minRam: 1", "minRam: 2", 1)+worker || len(changes) != 1 || changes[0] != (ScalingChange{"minRam", "1", "2"}) {
		t.Errorf("scale returned %v, changes %v, got\n%s", err, changes, scaled)
	}
	limited, changes, err := SpliceHostMaxContainers(main, composed, "api")
	if err != nil || limited != head+strings.Replace(api, "maxContainers: 3", "maxContainers: 5", 1)+worker || len(changes) != 1 || changes[0] != (ScalingChange{"maxContainers", "3", "5"}) {
		t.Errorf("container limit returned %v, changes %v, got\n%s", err, changes, limited)
	}
	added, err := AddTierServiceInRank(head+worker, main, "api")
	if err != nil || added != head+worker+"\n"+api {
		t.Errorf("add returned %v, got\n%s", err, added)
	}

	const kept = "services:\n  - hostname: worker\n    vault:\n      TEXT: |+\n        keep the blank line\n\n"
	if got, err := RemoveTierService(kept+api, "api"); err == nil || got != kept+api {
		t.Errorf("removal that shortens another service's value returned %v, got\n%s", err, got)
	}
}
