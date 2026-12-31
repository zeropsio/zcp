package hq

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// HM-CUTLIST: A list of an application's repositories whose cursor stands still or never ends is an error, never a shorter list; breaks: a repository on the page that never came reads as disconnected.
// witness: internal/hq/repos.go | return nil, errAppReposCut → return repos, nil
func TestAppRepos_HMCutList_ACutListIsNoList(t *testing.T) {
	t.Parallel()
	for name, next := range map[string]func(after string) string{
		"the cursor stands still": func(string) string { return "api" },
		"the list never ends":     func(after string) string { return after + "a" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"repos":[{"name":"api","remote":null}],"next":"`+next(r.URL.Query().Get("after"))+`"}`)
			}))
			t.Cleanup(srv.Close)
			if repos, err := keyedClient(t, srv).AppRepos(context.Background(), "a1"); err == nil {
				t.Errorf("a cut list answers %+v", repos)
			}
		})
	}
}
