// Tests for: `zcp self` (cmd/zcp/self.go) — the launch token staged on this service.
package main

import (
	"bytes"
	"testing"
)

// TestCLIDispatch_SelfIsAVerb: `zcp self …` is a CLI verb, never MCP serve
// mode — which would wait on stdin for a client that never comes.
func TestCLIDispatch_SelfIsAVerb(t *testing.T) {
	t.Parallel()
	if _, ok := cliDispatch()["self"]; !ok {
		t.Fatal(`"self" is not a CLI verb: run() would fall through to serve mode and wait on stdin`)
	}
}

// selfLiveEnv is a zcp container's live env store: its own service, its
// project, and the project's key and API host.
func selfLiveEnv() map[string]string {
	return map[string]string{
		"serviceId":    "svc-zcp-1",
		"projectId":    "proj-1",
		"hostname":     "zcp",
		"ZCP_API_KEY":  "key-1",
		"ZCP_API_HOST": "https://api.app-prg1.zerops.io",
	}
}

func lookupIn(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

// TestSelfLaunchToken_PrintsTheStagedTokenAlone: `zcp self launch-token
// <launch id>` prints the token that launch staged on this service — read from the live env
// store, where a value staged after the container started lands — and
// nothing else, for a command to take it secret-to-secret
// (docs/spec-workflows.md §10 P-LP-17, P-LP-21); with none staged it prints
// nothing and exits 1.
func TestSelfLaunchToken_PrintsTheStagedTokenAlone(t *testing.T) {
	t.Parallel()
	staged := selfLiveEnv()
	staged["ZCP_LAUNCH_TOKEN_3F2A9C1E"] = "staged-launch-token-1"
	staged["ZCP_LAUNCH_TOKEN"] = "another-launch"

	var out bytes.Buffer
	if code := runSelfCmd([]string{"launch-token", "3f2a9c1e00000000"}, &out, lookupIn(staged)); code != 0 {
		t.Errorf("exit %d, want 0", code)
	}
	if out.String() != "staged-launch-token-1" {
		t.Errorf("stdout = %q, want the staged token alone", out.String())
	}

	var none bytes.Buffer
	if code := runSelfCmd([]string{"launch-token", "3f2a9c1e00000000"}, &none, lookupIn(selfLiveEnv())); code != 1 {
		t.Errorf("exit %d with no token staged, want 1", code)
	}
	if none.String() != "" {
		t.Errorf("stdout = %q with no token staged, want nothing", none.String())
	}
}
