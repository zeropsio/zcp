package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/classify_envs.go | if b == "" { → if b == "" { choices[key] = topology.SecretClassPlainConfig
func TestEnvChoices_ECLaunch_UnansweredBucketStillPrompts(t *testing.T) {
	call := launchCalls(t, pLP3MockClient())
	input := pLP3CompleteInput()
	input.EnvClassifications = nil
	first := decodeLaunchResp(t, []byte(call(input)))
	if len(first.Classifications) != 1 {
		t.Fatalf("expected one launch choice, got %v", first.Classifications)
	}
	row := first.Classifications[0]
	for _, tc := range []struct{ answer, status string }{
		{string(row.CurrentBucket), "classify-prompt"},
		{"exclude", "ready-to-launch"},
		{" ", "classify-prompt"},
	} {
		input.EnvClassifications = map[string]string{row.Key: tc.answer}
		if got := decodeLaunchResp(t, []byte(call(input))); string(got.Status) != tc.status {
			t.Errorf("launch with %q returned %q, want %q", tc.answer, got.Status, tc.status)
		}
	}
}

// witness: internal/tools/classify_envs.go | choices[key] = topology.SecretClassification(b) → choices[key] = topology.SecretClassification(bucket)
func TestEnvChoices_ECExport_ExcludesTheReviewedVariable(t *testing.T) {
	t.Parallel()
	client := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", true), managedService()},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)
	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)
	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       canonicalLaunchTestRemoteURL,
	}}
	for _, answer := range []string{" exclude ", "plain-config", "exclude"} {
		input := WorkflowInput{Workflow: "export", TargetService: "appdev", EnvClassifications: map[string]string{"LOG_LEVEL": answer}}
		result, _, err := handleExport(t.Context(), "proj1", nil, client, input, ssh, dir, runtime.Info{InContainer: true})
		if err != nil {
			t.Fatal(err)
		}
		body := decodeExportJSON(t, result)
		bundle, _ := body["bundle"].(map[string]any)
		yaml, _ := bundle["importYaml"].(string)
		if body["status"] != "publish-ready" || yaml == "" || strings.Contains(yaml, "LOG_LEVEL") != (answer == "plain-config") {
			t.Errorf("export with %q returned %v and import YAML %q", answer, body["status"], yaml)
		}
	}
}
