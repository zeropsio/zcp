package wiring

import (
	"slices"
	"testing"
)

var names = Names{Parts: []string{"apistage", "appstage", "hqstage"}, SubdomainHost: "a012.prg1.zerops.app"}

// witness: internal/ops/wiring/wiring.go | if rest == "" || o.kind == kindHostPort → if rest == "" && o.kind != kindBare || o.kind == kindHostPort
// witness: internal/ops/wiring/wiring.go | found = append(found, urlHosts(value, parts)...) → found = append(found)
// witness: internal/ops/wiring/wiring.go | found = append(found, n.addresses(value, parts)...) → found = append(found)
// witness: internal/ops/wiring/wiring.go | host = from + k + 1 → host = from
// witness: internal/ops/wiring/wiring.go | case !ok && prefix != "": → case false:
func TestPointsAt_AFForms_EachFormOfAValueNamesItsPart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  []string
	}{
		{"apistage", []string{"apistage"}},
		{"https://appstage-a012.prg1.zerops.app, apistage", []string{"apistage", "appstage"}},
		{"http://apistage:3000/v1", []string{"apistage"}},
		{"postgres://user:secret@apistage:5432/db", []string{"apistage"}},
		{"https://apistage-a012-3000.prg1.zerops.app/admin?x=1", []string{"apistage"}},
		{"https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app", []string{"apistage"}},
		{"https://appstage-a012.prg1.zerops.app", []string{"appstage"}},
		{"apistage.example.com", nil},
		{"https://apistage2.example.com", nil},
		{"the apistage is down", nil},
		{"postgres://apistage:pw@db:5432/app", nil},
		{"noreply@appstage", nil},
		{"npm i @appstage/ui", nil},
		{"https://apistage-b999-3000.prg1.zerops.app", nil},
	}
	for _, tt := range tests {
		if got := names.PointsAt(tt.value); !slices.Equal(got, tt.want) {
			t.Errorf("PointsAt(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
	// A project Zerops names by its bare subdomain label.
	bare := Names{Parts: names.Parts, SubdomainHost: "a012"}
	for value, want := range map[string][]string{
		"https://apistage-a012-3000.prg1.zerops.app/v1": {"apistage"},
		"https://appstage-a012.prg1.zerops.app":         {"appstage"},
		"https://apistage-b999-3000.prg1.zerops.app":    nil,
	} {
		if got := bare.PointsAt(value); !slices.Equal(got, want) {
			t.Errorf("with a bare label, PointsAt(%q) = %v, want %v", value, got, want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if rest == "" || o.kind == kindHostPort → if rest == "" && o.kind == kindBare || o.kind == kindHostPort
// witness: internal/ops/wiring/wiring.go | if !hostSetting.MatchString(value[:field.from]) { → if true {
// witness: internal/ops/wiring/wiring.go | return word.from + end → return word.to
func TestPointsAt_AFHostPort_AHostAndPortWithNoSchemeNamesItsPart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  []string
	}{
		{"apistage:3000", []string{"apistage"}},
		{"hqstage:4222, apistage:3000", []string{"apistage", "hqstage"}},
		{"apistage:http", nil},
		{"hqstage:4222 apistage.zerops:3000/v1", []string{"apistage", "hqstage"}},
		{"root:secret@tcp(apistage:3306)/app", []string{"apistage"}},
		{"root:secret@apistage:5432/app", []string{"apistage"}},
		{`["apistage:3000","hqstage:4222"]`, []string{"apistage", "hqstage"}},
		{"host=apistage port=5432 dbname=hqstage", []string{"apistage"}},
		{"Server=apistage.zerops;Port=5432;Database=hqstage", []string{"apistage"}},
		{"help@apistage", nil},
		{"kind=apistage", nil},
		{"mysql:host=apistage;port=3306;dbname=hqstage", []string{"apistage"}},
		{"apistage:${PORT}", []string{"apistage"}},
		{"https://assets.example.com/download?tag=apistage:42", nil},
	}
	for _, tt := range tests {
		if got := names.PointsAt(tt.value); !slices.Equal(got, tt.want) {
			t.Errorf("PointsAt(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if every || key == keyHostname || key == keySubdomain { → if true {
func TestPointsAt_AFReference_OnlyAHostnameOrSubdomainReferencePoints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  []string
	}{
		{"http://${apistage_hostname}:3000", []string{"apistage"}},
		{"${appstage_zeropsSubdomain}", []string{"appstage"}},
		{"${apistage_API_TOKEN}", nil},
		{"${apistage_port}", nil},
	}
	for _, tt := range tests {
		if got := names.PointsAt(tt.value); !slices.Equal(got, tt.want) {
			t.Errorf("PointsAt(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

// previews is a change's previews' table: api and app each at its preview
// service, their addresses on the stage's HTTP ports.
var previews = Place{Rows: map[string]Row{
	"apistage": {Host: "apic15", Addresses: map[int]string{3000: "https://apic15-a012-3000.prg1.zerops.app"}, Ports: map[int]int{3000: 3000}},
	"appstage": {Host: "appc15", Addresses: map[int]string{80: "https://appc15-a012.prg1.zerops.app"}, Ports: map[int]int{80: 80}},
}}

// witness: internal/ops/wiring/wiring.go | case kindBare, kindHostPort, kindURLHost: → case kindBare, kindURLHost:
// witness: internal/ops/wiring/wiring.go | if address := row.Addresses[o.port]; address != "" { → if address := row.Addresses[o.port]; false {
// witness: internal/ops/wiring/wiring.go | if o.key == keyHostname && !p.Environment { → if o.key == keyHostname && p.Resolve {
// witness: internal/ops/wiring/wiring.go | if o.key == keySubdomain && !p.Environment { → if o.key == keySubdomain && p.Resolve {
func TestWire_WRForms_EachFormMovesToTheTablesPlace(t *testing.T) {
	t.Parallel()
	tests := []struct{ value, want string }{
		{"apistage", "apic15"},
		{"apistage:3000", "apic15:3000"},
		{"http://apistage:3000/v1", "http://apic15:3000/v1"},
		{"redis://:pw@apistage:3000", "redis://:pw@apic15:3000"},
		{"https://apistage-a012-3000.prg1.zerops.app/admin?x=1", "https://apic15-a012-3000.prg1.zerops.app/admin?x=1"},
		{"https://appstage-a012.prg1.zerops.app,https://example.com", "https://appc15-a012.prg1.zerops.app,https://example.com"},
		{"http://${apistage_hostname}:3000", "http://apic15:3000"},
		{"${apistage_hostname|upper}", "APIC15"},
		{"${appstage_zeropsSubdomain}", "https://appc15-a012.prg1.zerops.app"},
		{"wss://apistage-${zeropsSubdomainHost}-3000.${zeropsLocation}.zerops.app/live", "wss://apic15-a012-3000.prg1.zerops.app/live"},
		{"appstage-a012.prg1.zerops.app", "appc15-a012.prg1.zerops.app"},
		{"https://apistage-${zeropsSubdomainHost}-${PORT}.prg1.zerops.app", "https://apistage-${zeropsSubdomainHost}-${PORT}.prg1.zerops.app"},
		{"https://assets.example.com/download?tag=apistage:3000", "https://assets.example.com/download?tag=apistage:3000"},
	}
	for _, tt := range tests {
		if got := names.Wire(tt.value, previews); got != tt.want {
			t.Errorf("Wire(%q) = %q, want %q", tt.value, got, tt.want)
		}
	}
	draft := Place{Resolve: true, Rows: map[string]Row{
		"apistage": {Host: "node-id-2.runtime.apipool.zerops", Addresses: map[int]string{3000: "https://apipool-a012-4002.prg1.zerops.app"}, Ports: map[int]int{3000: 5173}},
	}}
	for value, want := range map[string]string{
		"http://${apistage_hostname}:3000": "http://node-id-2.runtime.apipool.zerops:5173",
		"${apistage_zeropsSubdomain}":      "https://apipool-a012-4002.prg1.zerops.app",
	} {
		if got := names.Wire(value, draft); got != want {
			t.Errorf("a Draft's Wire(%q) = %q, want %q", value, got, want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if every || key == keyHostname || key == keySubdomain { → if true {
func TestWire_WROtherKey_AReferenceToAnyOtherKeyMovesNothing(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"${apistage_API_TOKEN}", "Bearer ${apistage_API_TOKEN}", "${apistage_port}"} {
		if got := names.Wire(value, previews); got != value {
			t.Errorf("Wire(%q) = %q, want it kept", value, got)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | occurrences := n.scan(value, place.Environment) → occurrences := n.scan(value, false)
// witness: internal/ops/wiring/wiring.go | return "${" + refHost(row.Host) + "_" + o.key + o.ref.Raw[2+len(o.ref.Name):] + beside → return written
// witness: internal/ops/wiring/wiring.go | return row.Host + value[o.hostEnd:o.end] → return written
// witness: internal/ops/wiring/wiring.go | key, ok := strings.CutPrefix(ref.Name, refHost(part)+"_") → key, ok := strings.CutPrefix(ref.Name, part+"_")
// witness: internal/ops/wiring/wiring.go | parts := byLength(n.Parts) → parts := n.Parts
func TestWire_WREnvironment_AGroupTierMovesEveryReference(t *testing.T) {
	t.Parallel()
	tier := Place{Environment: true, Rows: map[string]Row{"apistage": {Host: "api"}, "appstage": {Host: "app"}}}
	tests := []struct{ value, want string }{
		{"${apistage_CHANNEL_KEY}", "${api_CHANNEL_KEY}"},
		{"${apistage_hostname}", "${api_hostname}"},
		{"appstage", "app"},
		{"http://apistage:9000", "http://api:9000"},
		{"https://appstage-${zeropsSubdomainHost}-5173.prg1.zerops.app", "https://app-${zeropsSubdomainHost}-5173.prg1.zerops.app"},
	}
	for _, tt := range tests {
		if got := names.Wire(tt.value, tier); got != tt.want {
			t.Errorf("Wire(%q) = %q, want %q", tt.value, got, tt.want)
		}
	}
	// A reference spells a dashed hostname with `_`, and the longer of two
	// hostnames it could open with is its own.
	dashed := Names{Parts: []string{"api", "api-dev"}}
	pair := Place{Environment: true, Rows: map[string]Row{"api": {Host: "backend"}, "api-dev": {Host: "api"}}}
	for value, want := range map[string]string{
		"${api_dev_port}":        "${api_port}",
		"${api_port}":            "${backend_port}",
		"${api_devtools_x}":      "${backend_devtools_x}",
		"http://api-dev:3000/v1": "http://api:3000/v1",
	} {
		if got := dashed.Wire(value, pair); got != want {
			t.Errorf("Wire(%q) = %q, want %q", value, got, want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if held { → if held || true {
func TestWire_WRUnheld_APartTheTableLacksKeepsItsValue(t *testing.T) {
	t.Parallel()
	only := Place{Rows: map[string]Row{"apistage": previews.Rows["apistage"]}}
	tests := []struct{ value, want string }{
		{"http://hqstage:8080, http://apistage:3000", "http://hqstage:8080, http://apic15:3000"},
		{"${hqstage_hostname}", "${hqstage_hostname}"},
		{"https://appstage-a012.prg1.zerops.app", "https://appstage-a012.prg1.zerops.app"},
	}
	for _, tt := range tests {
		if got := names.Wire(tt.value, only); got != tt.want {
			t.Errorf("Wire(%q) = %q, want %q", tt.value, got, tt.want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if moved, ok := row.Ports[port]; ok { → if moved, ok := row.Ports[port]; ok && false {
func TestWire_WRPort_AStagePortBesideTheHostBecomesTheCopysPort(t *testing.T) {
	t.Parallel()
	draft := Place{Resolve: true, Rows: map[string]Row{"apistage": {Host: "node-id-2.runtime.apipool.zerops", Ports: map[int]int{3000: 5173}}}}
	tests := []struct{ value, want string }{
		{"http://apistage:3000", "http://node-id-2.runtime.apipool.zerops:5173"},
		{"apistage:3000", "node-id-2.runtime.apipool.zerops:5173"},
		{"apistage:9229", "node-id-2.runtime.apipool.zerops:9229"},
	}
	for _, tt := range tests {
		if got := names.Wire(tt.value, draft); got != tt.want {
			t.Errorf("Wire(%q) = %q, want %q", tt.value, got, tt.want)
		}
	}
}

// witness: internal/ops/wiring/wiring.go | if strings.HasSuffix(row.Host, networkSuffix) { → if row.Host == networkSuffix {
func TestWire_WRNetwork_ADraftUsesItsContainersFullHostnameOnce(t *testing.T) {
	t.Parallel()
	const host = "node-id-2.runtime.apipool.zerops"
	draft := Place{Resolve: true, Rows: map[string]Row{"apistage": {Host: host, Ports: map[int]int{3000: 5173}}}}
	for value, want := range map[string]string{
		"http://apistage.zerops:3000/v1":          "http://" + host + ":5173/v1",
		"http://${apistage_hostname}.zerops:3000": "http://" + host + ":5173",
		"apistage.zerops, apistage.zerops:3000":   host + ", " + host + ":5173",
		"http://apistage.zerops.example:3000":     "http://apistage.zerops.example:3000",
		"http://apistage.zerops@other:3000":       "http://apistage.zerops@other:3000",
	} {
		if got := names.Wire(value, draft); got != want {
			t.Errorf("Wire(%q) = %q, want %q", value, got, want)
		}
	}
}
