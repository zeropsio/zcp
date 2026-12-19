package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

const redactedExport = `project:
  name: shop
  vault:
    APP_KEY:
      value: REDACTED
      sensitive: true
    REGION: eu
services:
  - hostname: api
    type: nodejs@22
    vault:
      JWT_SECRET:
        value: REDACTED
        sensitive: true
      PORT_NAME: web
    envSecrets:
      OLD_TOKEN: REDACTED
`

// witness: internal/ops/import.go | if err := refuseRedacted(doc); err != nil { → if err := refuseRedacted(doc); false && err != nil {
func TestImport_IMRedacted_AMaskedValueIsRefusedBeforeAnythingIsApplied(t *testing.T) {
	t.Parallel()
	mock := importMock()
	_, err := Import(context.Background(), mock, "proj-1", redactedExport, "", false, "")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidImportYml {
		t.Fatalf("want %s, got %v", platform.ErrInvalidImportYml, err)
	}
	for _, key := range []string{"project.vault.APP_KEY", "services[api].vault.JWT_SECRET", "services[api].envSecrets.OLD_TOKEN"} {
		if !strings.Contains(pe.Message, key) {
			t.Errorf("message names %s: %s", key, pe.Message)
		}
	}
	if strings.Contains(pe.Message, "REGION") || strings.Contains(pe.Message, "PORT_NAME") {
		t.Errorf("a real value is not named: %s", pe.Message)
	}
	if !strings.Contains(pe.Suggestion, "generateRandomString") {
		t.Errorf("suggestion says what to do: %s", pe.Suggestion)
	}
	if mock.CapturedImportYAML != "" || len(mock.CapturedProjectEnvCreations) != 0 {
		t.Errorf("nothing is imported, not even the project block: %q %v", mock.CapturedImportYAML, mock.CapturedProjectEnvCreations)
	}
}

// witness: internal/ops/export.go | result.RedactedNotice = RedactedNotice(redacted) → result.RedactedNotice = ""
func TestExportProject_EXRedacted_TheExportNamesEachMaskedValue(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "shop", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}}).
		WithExportYAML(redactedExport)
	result, err := ExportProject(context.Background(), mock, "proj-1")
	if err != nil {
		t.Fatalf("ExportProject: %v", err)
	}
	want := []string{"project.vault.APP_KEY", "services[api].envSecrets.OLD_TOKEN", "services[api].vault.JWT_SECRET"}
	if strings.Join(result.Redacted, ",") != strings.Join(want, ",") {
		t.Errorf("Redacted = %v, want %v", result.Redacted, want)
	}
	if !strings.Contains(result.RedactedNotice, "REDACTED") || !strings.Contains(result.RedactedNotice, "generateRandomString") {
		t.Errorf("notice says what to do: %s", result.RedactedNotice)
	}

	clean := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "shop", Status: "ACTIVE"}).
		WithExportYAML("project:\n  name: shop\nservices:\n  - hostname: api\n    type: nodejs@22\n")
	result, err = ExportProject(context.Background(), clean, "proj-1")
	if err != nil {
		t.Fatalf("ExportProject: %v", err)
	}
	if len(result.Redacted) != 0 || result.RedactedNotice != "" {
		t.Errorf("an export without masks carries no notice: %v %q", result.Redacted, result.RedactedNotice)
	}
}

// witness: internal/ops/export.go | if notice := RedactedNotice(redacted); notice != "" { → if notice := RedactedNotice(redacted); false && notice != "" {
func TestExportService_EXRedacted_TheServiceExportSaysItAbove(t *testing.T) {
	t.Parallel()
	serviceYAML := "services:\n  - hostname: api\n    type: nodejs@22\n    vault:\n      JWT_SECRET:\n        value: REDACTED\n        sensitive: true\n"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}}).
		WithServiceExportYAML(serviceYAML)
	got, err := ExportService(context.Background(), mock, "proj-1", "api")
	if err != nil {
		t.Fatalf("ExportService: %v", err)
	}
	if !strings.HasPrefix(got, "# ") || !strings.Contains(got, "services[api].vault.JWT_SECRET") || !strings.HasSuffix(got, serviceYAML) {
		t.Errorf("a comment above the YAML names the masked value:\n%s", got)
	}
}
