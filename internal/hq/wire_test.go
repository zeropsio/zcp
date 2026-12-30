package hq

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"
)

func checkWire(t *testing.T, req *http.Request, want ...string) {
	t.Helper()
	if got := req.Header.Values("X-HQ-Wire"); !slices.Equal(got, want) {
		t.Errorf("ASSERTION: %s %s sent X-HQ-Wire %q, want %q", req.Method, req.URL.Path, got, want)
	}
}

// witness: internal/hq/client.go | const WireNumber = 17 → const WireNumber = 18
// witness: internal/hq/client.go | setWire(req) →
func TestRecordedAnswers_RAWire_EachHQRequest(t *testing.T) {
	t.Parallel()
	var paths []string
	client, err := Open(doerFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		checkWire(t, req, "17")
		if len(paths) == 1 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}
		return nil, context.Canceled
	}), Identity{Origin: "https://hq.example", ProjectID: "project", Key: "key"})
	if err != nil {
		t.Fatal(err)
	}
	client.call.pause = func(context.Context, time.Duration) error { return nil }
	_, _ = client.EnsureRepo(t.Context(), "repo")
	_, _ = client.Attach(t.Context(), 1, []byte("image"))
	_, _ = client.PublishArtifact(t.Context(), ArtifactUpload{Files: []ArtifactFile{{Path: "index.html"}}})
	want := []string{"/api/mate/repos", "/api/mate/repos", "/api/mate/changes/1/attachments", "/api/mate/artifacts"}
	if !slices.Equal(paths, want) {
		t.Fatalf("got requests %v, want %v", paths, want)
	}
}

// witness: internal/hq/observation.go | setWire(req) →
func TestObserveClient_OBWire_OneNumber(t *testing.T) {
	t.Parallel()
	sent := false
	client, err := OpenObservation(doerFunc(func(req *http.Request) (*http.Response, error) {
		sent = true
		checkWire(t, req, "17")
		return nil, context.Canceled
	}), Identity{Origin: "https://hq.example", ProjectID: "project", Key: "key"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = client.sendObservation(t.Context(), ObservationRequest{Action: "environments"}, "proof")
	if !sent {
		t.Fatal("observation did not send a request")
	}
}

func (f doerFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// witness: internal/hq/project.go | setWire(req) →
func TestRecordedAnswers_RAProbeWire_OnlyHQ(t *testing.T) {
	t.Parallel()
	id := Identity{Origin: "https://hq.example", ProjectID: "project", OrgID: "org", Key: "key"}
	var probes, outside int
	doer := doerFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "hq.example" {
			probes++
			checkWire(t, req, "17")
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
		outside++
		checkWire(t, req)
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	client, err := Open(doer, id)
	if err != nil {
		t.Fatal(err)
	}
	project, err := OpenProject(doer, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.RepoExists(t.Context(), "app", "repo"); err != nil {
		t.Fatal(err)
	}
	if err := project.ProbeRepo(t.Context(), id.Origin+"/git/org/app/repo.git"); err != nil {
		t.Fatal(err)
	}
	if err := RevokeGitHubToken(t.Context(), doer, "https://outside.example", "token"); err != nil {
		t.Fatal(err)
	}
	if probes != 2 || outside != 1 {
		t.Fatalf("got %d probes and %d outside requests, want 2 and 1", probes, outside)
	}

	shared := &http.Client{Transport: doerFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "hq.example" {
			t.Errorf("probe followed a redirect to %s", req.URL.Host)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
		checkWire(t, req, "17")
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://outside.example/"}}, Body: http.NoBody}, nil
	})}
	redirected, err := Open(shared, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := redirected.RepoExists(t.Context(), "app", "repo"); err == nil || shared.CheckRedirect != nil {
		t.Error("probe accepted a redirect or changed the shared client")
	}
}
