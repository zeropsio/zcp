package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/zeropsio/zcp/internal/tools"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: cmd/zcp/origin.go | case errors.As(err, &refusal): → case false && errors.As(err, &refusal):
func TestOrigin_OriginAnswered_TheTellAnswersByExitCode(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: "https://gitlab.com/acme/shop", Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	dir := func() (string, error) { return stateDir, nil }
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{name: "ended", args: []string{"answered", "--repo", "app", "--url", "https://gitlab.com/acme/shop", "--json"}, want: `{"repo":"app","url":"https://gitlab.com/acme/shop","ended":true}`},
		{name: "again", args: []string{"answered", "--repo", "app", "--url", "https://gitlab.com/acme/shop", "--json"}, want: `{"repo":"app","url":"https://gitlab.com/acme/shop","ended":false}`},
		{name: "on GitHub", args: []string{"answered", "--repo", "app", "--url", "https://github.com/acme/shop", "--json"}, code: tools.LeaseReleaseExitRefused, want: "refused"},
		{name: "no json", args: []string{"answered", "--repo", "app", "--url", "https://gitlab.com/acme/shop"}, code: tools.LeaseReleaseExitFailed, want: "error"},
	}
	for _, tt := range tests { // in order: "again" reads what "ended" left
		var out bytes.Buffer
		if code := runOriginCmd(tt.args, &out, dir); code != tt.code {
			t.Fatalf("%s: exit %d, want %d: %s", tt.name, code, tt.code, out.String())
		}
		var got map[string]any
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%s: %q: %v", tt.name, out.String(), err)
		}
		if tt.code == 0 {
			if s := bytes.TrimSpace(out.Bytes()); string(s) != tt.want {
				t.Errorf("%s: %s, want %s", tt.name, s, tt.want)
			}
		} else if _, ok := got[tt.want]; !ok {
			t.Errorf("%s: %s lacks %q", tt.name, out.String(), tt.want)
		}
	}
}

// witness: cmd/zcp/mate.go | mateCapabilityServingAsk, mateCapabilityOriginAnswered) → mateCapabilityServingAsk)
func TestCapabilities_CapOriginAnswered_ListsTheOriginTell(t *testing.T) {
	t.Parallel()
	found := false
	for _, c := range mateCapabilities() {
		found = found || c == "origin-answered"
	}
	if !found {
		t.Fatalf("capabilities %v lack origin-answered", mateCapabilities())
	}
}
