package platform_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// movingAPI is a Zerops API whose project moves to another org and whose
// keys are replaced: the claim of a pool item while its service runs.
type movingAPI struct {
	mu       sync.Mutex
	owner    string          // the org owning "proj"
	valid    map[string]bool // keys Zerops accepts
	searched []string        // "<key> <clientId>" of every search
}

func (a *movingAPI) set(owner string, valid ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.owner = owner
	a.valid = map[string]bool{}
	for _, k := range valid {
		a.valid[k] = true
	}
}

func (a *movingAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !a.valid[key] {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"unauthorized","message":"Unauthorized."}}`)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/rest/public/")
	switch {
	case path == "project/proj":
		fmt.Fprintf(w, `{"id":"proj","clientId":%q,"name":"p","status":"ACTIVE"}`, a.owner)
	case strings.HasSuffix(path, "/search"):
		var body struct {
			Search []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"search"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, term := range body.Search {
			if term.Name == "clientId" {
				a.searched = append(a.searched, key+" "+term.Value)
			}
		}
		fmt.Fprint(w, `{"items":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// witness: internal/platform/zerops_pushes.go | z.BindProject(projectID, project.ClientID) → _ = project
// witness: internal/platform/zerops_pushes.go | pe.APICode != "" && !IsTransient(err) { → pe.APICode != "" && IsTransient(err) {
func TestKeyedProjectClient_KPFollow_FollowsTheReplacedKeyAndTheProjectsNewOrgAndRefusesARevokedKey(t *testing.T) {
	t.Parallel()
	api := &movingAPI{}
	api.set("org-pool", "pool-key")
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	var keyMu sync.Mutex
	key := "pool-key"
	live := func() string { keyMu.Lock(); defer keyMu.Unlock(); return key }
	ctx := context.Background()

	client, err := platform.NewKeyedProjectClientOn(ctx, live, srv.URL, "proj", testhttp.Client(srv))
	if err != nil {
		t.Fatalf("NewKeyedProjectClient: %v", err)
	}

	// The claim: the project moves to its owner's org, the pool key is revoked
	// and the owner's key written, while the client lives on.
	api.set("org-owner", "owner-key")
	keyMu.Lock()
	key = "owner-key"
	keyMu.Unlock()

	org, err := client.CurrentOrg(ctx)
	if err != nil || org != "org-owner" {
		t.Fatalf("CurrentOrg = %q, %v; want org-owner", org, err)
	}
	if _, err := client.ListServiceAppVersionNames(ctx, "proj", "svc"); err != nil {
		t.Fatalf("ListServiceAppVersionNames: %v", err)
	}
	api.mu.Lock()
	searched := append([]string(nil), api.searched...)
	api.mu.Unlock()
	if len(searched) != 1 || searched[0] != "owner-key org-owner" {
		t.Errorf("searches %q, want one under the owner's key in the owner's org", searched)
	}

	// The owner revokes the key: the org read is a refusal, tried again at
	// the refused pace rather than every few seconds.
	api.set("org-owner")
	if _, err := client.CurrentOrg(ctx); err == nil || !strings.HasPrefix(err.Error(), "refused: ") {
		t.Errorf("CurrentOrg under a revoked key = %v, want a refusal", err)
	}
}
