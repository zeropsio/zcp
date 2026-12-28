// Tests for: internal/state/leases (leases_SENTENCES.md).
package leases

import (
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/scopes.go | folder + "/pools" → folder
func TestTokenScope_EHScope_ThePoolKeepsOnlyItsHostBesideTheLeases(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	const name = "leases/pools/1pool.token-scope.json"
	const raw = `{"scope":"Git.example:8443"}`
	if err := disk.Create(dir, name, []byte(raw), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
		t.Fatal(err)
	}
	host, err := TokenScope(dir, "1pool")
	if err != nil || host != "Git.example:8443" {
		t.Fatalf("scope = %q, %v", host, err)
	}
	if err := disk.Remove(dir, name); err != nil {
		t.Fatal(err)
	}
	if err := StoreTokenScope(dir, "1pool", host); err != nil {
		t.Fatal(err)
	}
	if got, err := disk.Read(dir, name); err != nil || string(got) != raw {
		t.Errorf("scope = %s, %v, want %s", got, err, raw)
	}
	if info, err := disk.Info(dir, name); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("scope = %v, %v, want mode 0600", info, err)
	}
	if records, err := All(dir); err != nil || len(records) != 0 {
		t.Errorf("the lease list includes a scope: %+v, %v", records, err)
	}
	for _, pool := range []string{"", "../1pool", "Other", "a-b"} {
		if err := StoreTokenScope(dir, pool, host); err == nil {
			t.Errorf("stored a scope for %q", pool)
		}
	}
}

// witness: internal/state/leases/scopes.go | json.Unmarshal(data, &rec); err != nil → json.Unmarshal(data, &rec); err != nil && rec.Scope == ""
func TestTokenScope_EHUnbound_NoHostFromAnUnreadableRecord(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	const name = "leases/pools/pool.token-scope.json"
	if got, _ := TokenScope(dir, "pool"); got != "" {
		t.Errorf("missing scope = %q", got)
	}
	for _, raw := range []string{"", `{"scope":"git"`, `{"scope":42}`, `{"scope":"git","scope":42}`, `{"scope":""}`, "{}", "null"} {
		if err := disk.Create(dir, name, []byte(raw), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
			t.Fatal(err)
		}
		if got, _ := TokenScope(dir, "pool"); got != "" {
			t.Errorf("scope of %q = %q", raw, got)
		}
		if err := disk.Remove(dir, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Folder(dir, name, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, _ := TokenScope(dir, "pool"); got != "" {
		t.Errorf("scope from a directory = %q", got)
	}
}
