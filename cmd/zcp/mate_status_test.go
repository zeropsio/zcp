package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
)

// releaseAnswers answers each manifest read with the next status: 200 with
// a valid stable.json, any other with no body.
type releaseAnswers struct{ statuses *[]int }

func (a releaseAnswers) RoundTrip(req *http.Request) (*http.Response, error) {
	status := (*a.statuses)[0]
	*a.statuses = (*a.statuses)[1:]
	body := ""
	if status == http.StatusOK {
		body = `{"version":"` + mate.MinimumMateVersion + `","asset":"mate.tgz","url":"https://github.com/zeropsio/mate/releases/download/v` +
			mate.MinimumMateVersion + `/mate.tgz","sha256":"` + strings.Repeat("a", 64) + `","size":1,"contract":2,"publishedAt":"2026-12-11T10:00:00Z"}`
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// witness: cmd/zcp/mate.go | result.Error = read.Failure → result.Error = ""
// witness: internal/mate/manifest.go | read.Failure, read.FailedAt = err.Error(), time.Now().UTC() → read.Failure, read.FailedAt = "", time.Now().UTC()
func TestMateStatus_MSTFailedRead_SaysItCouldNotCheck(t *testing.T) {
	// non-parallel: HOME and the manifest URL are process environment.
	home := t.TempDir()
	t.Setenv("HOME", home)
	seedInstalledBundle(t, home, mate.MinimumMateVersion)
	t.Setenv("ZCP_MATE_MANIFEST_URL", "https://github.com/zeropsio/mate/releases/latest/download/stable.json")
	statuses := []int{http.StatusOK, http.StatusTooManyRequests}
	client := &http.Client{Transport: releaseAnswers{&statuses}}
	if _, err := mate.DesiredRelease(context.Background(), client); err != nil {
		t.Fatalf("good read: %v", err)
	}
	if _, err := mate.DesiredRelease(context.Background(), client); err == nil {
		t.Fatal("a 429 read succeeded")
	}
	stdout := captureStdout(t, func() {
		if got := runMateCmd([]string{"status", "--json", "--local"}); got != 0 {
			t.Fatalf("status = %d, want 0", got)
		}
	})
	var got mateStatusResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &got); err != nil {
		t.Fatalf("status JSON %q: %v", stdout, err)
	}
	if !strings.Contains(got.Error, "couldn't check: github.com answered HTTP 429") || got.Latest != "" || got.UpdateAvailable {
		t.Errorf("status error %q, latest %q, updateAvailable %t; want couldn't check naming the 429 and no latest", got.Error, got.Latest, got.UpdateAvailable)
	}
	if got.LastRead == nil || got.LastRead.Version != mate.MinimumMateVersion || got.LastRead.At.IsZero() {
		t.Errorf("lastRead = %+v, want the good read's version and time", got.LastRead)
	}
}
