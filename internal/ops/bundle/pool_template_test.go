package bundle

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// PT-STANZA-SSH — A part's dev pool is imported with its sshIsolation
// admitting the zcp service among its service variables.
// witness: internal/ops/bundle/pool_template.go | Vault:                 map[string]string{PoolSSHIsolationKey: PoolSSHIsolation(p.ZcpHostname)}, → Vault:                 map[string]string{},
func TestPoolStanza_PTStanzaSSH_AdmitsZcpOverSSH(t *testing.T) {
	t.Parallel()
	out, err := PoolStanza{Hostname: "apppool", ZcpHostname: "zcp"}.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var doc struct {
		Services []struct {
			Hostname string            `yaml:"hostname"`
			Vault    map[string]string `yaml:"vault"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stanza does not decode: %v\n%s", err, out)
	}
	if len(doc.Services) != 1 || doc.Services[0].Hostname != "apppool" {
		t.Fatalf("stanza services = %+v, want the one pool apppool", doc.Services)
	}
	if got := doc.Services[0].Vault["sshIsolation"]; got != "vpn service@zcp" {
		t.Errorf("pool sshIsolation = %q, want %q", got, "vpn service@zcp")
	}
}

// PT-STANZA-RAM — A part's dev pool is imported with at least 0.5 GB minRam.
// witness: internal/ops/bundle/pool_template.go | return ApplyResourceFloor(serviceType, vertical) → return vertical
func TestPoolStanza_PTStanzaRAM_BornWithTheMinimum(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		vertical *Scaling
		min, max float64
	}{
		{"no scale", nil, 0.5, 0},
		{"a lower minimum and maximum", &Scaling{MinRAM: 0.125, MaxRAM: 0.25}, 0.5, 0.5},
		{"a higher minimum", &Scaling{MinRAM: 4, MaxRAM: 16}, 4, 16},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := PoolStanza{Hostname: "apppool", ZcpHostname: "zcp", Vertical: tt.vertical}.Render()
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			var doc struct {
				Services []struct {
					Vertical struct {
						MinRAM float64 `yaml:"minRam"`
						MaxRAM float64 `yaml:"maxRam"`
					} `yaml:"verticalAutoscaling"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(out), &doc); err != nil || len(doc.Services) != 1 {
				t.Fatalf("stanza does not decode to one pool: %v\n%s", err, out)
			}
			if got := doc.Services[0].Vertical; got.MinRAM != tt.min || got.MaxRAM != tt.max {
				t.Errorf("pool RAM = %+v, want %g..%g", got, tt.min, tt.max)
			}
		})
	}
}
