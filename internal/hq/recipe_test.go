// Tests for: hq/recipe.go — a tier of the application's recipe, read from
// `main` of its recipe repository.
package hq

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestClient_RecipeTier_ReadsTheTierFromHQ(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		answer string
		want   RecipeTier
	}{
		{
			name:   "present",
			answer: `{"state":"present","importYaml":"services: []\n","mainHead":"1111111111111111111111111111111111111111"}`,
			want:   RecipeTier{State: RecipePresent, ImportYAML: "services: []\n", MainHead: "1111111111111111111111111111111111111111"},
		},
		{name: "absent", answer: `{"state":"absent"}`, want: RecipeTier{State: RecipeAbsent}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client, calls := answering(t, tt.answer)
			got, err := client.RecipeTier(context.Background(), RecipeTierMate)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tier = %+v, want %+v", got, tt.want)
			}
			if len(*calls) != 1 || (*calls)[0].Method != http.MethodGet || (*calls)[0].Path != "/api/mate/recipe/mate" || (*calls)[0].Authorization != "Project good" {
				t.Errorf("calls = %+v, want one GET /api/mate/recipe/mate as the Mate", *calls)
			}
		})
	}
}

// TestClient_RepoExists_AsksGitWithoutMakingIt: whether a repository is in
// the application is git's own first ask of a clone, under the key — found, or
// not found; any other answer is an error, never "absent".
func TestClient_RepoExists_AsksGitWithoutMakingIt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		want    bool
		wantErr bool
	}{
		{"found", http.StatusOK, true, false},
		{"not found", http.StatusNotFound, false, false},
		{"refused", http.StatusForbidden, false, true},
		{"a standby", http.StatusServiceUnavailable, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = r.Method + " " + r.URL.RequestURI() + " " + r.Header.Get("Authorization")
				w.WriteHeader(tt.status)
			}))
			t.Cleanup(srv.Close)
			got, err := keyedClient(t, srv).RepoExists(context.Background(), "app-1", "web")
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("RepoExists = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
			if want := "GET /git/org-1/app-1/web.git/info/refs?service=git-upload-pack Project good"; asked != want {
				t.Errorf("asked %q, want %q", asked, want)
			}
		})
	}
}

// TestRepoExists_AsksTheOrganisationNamedAddress: the ask goes to
// /git/<orgId>/<appId>/<repo>.git; a Mate with no organisation asks nothing.
func TestRepoExists_AsksTheOrganisationNamedAddress(t *testing.T) {
	t.Parallel()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	if _, err := keyedClient(t, srv).RepoExists(context.Background(), "app-1", "web"); err != nil {
		t.Fatal(err)
	}
	orgless, err := Open(srv.Client(), Identity{Origin: srv.URL, Key: "good", ProjectID: "p-mate"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orgless.RepoExists(context.Background(), "app-1", "web"); err == nil {
		t.Error("RepoExists with no organisation answered without an error")
	}
	if want := []string{"/git/org-1/app-1/web.git/info/refs"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

// witness: internal/hq/recipe.go | !wanted[ask.Hostname] → false
func TestClient_MSServices_OnlyTheNamedServicesGetAnAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"asks":[{"hostname":"redis","id":"one","answer":"create"}]}`, true},
		{`{"asks":[{"hostname":"cache","id":"one","answer":"create"}]}`, false},
		{`{"asks":[{"hostname":"redis","id":"one","answer":"later"}]}`, false},
		{`{"asks":[]}`, false},
	} {
		client, err := Open(doerFunc(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPut || r.URL.Path != "/api/mate/services" || r.Header.Get("Authorization") != "Project good" || string(body) != `{"application":"app","recipe":"head","needs":["redis"],"failed":[]}` {
				t.Errorf("request %s %s %s: %v", r.Method, r.URL.Path, body, err)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}), Identity{Origin: "https://hq.example", ProjectID: "project", Key: "good"})
		if err != nil {
			t.Fatal(err)
		}
		asks, err := client.Services(t.Context(), ServiceNeeds{Application: "app", Recipe: "head", Needs: []string{"redis"}})
		if (err == nil) != tc.valid || tc.valid && (len(asks) != 1 || asks[0].ID != "one" || asks[0].Answer != "create") {
			t.Errorf("%s answered %+v, %v", tc.body, asks, err)
		}
	}
}
