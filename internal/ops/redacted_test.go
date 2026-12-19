package ops

import (
	"context"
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

// witness: internal/ops/import.go | if notice := redactedImportWarning(redacted); notice != "" { → if notice := redactedImportWarning(redacted); false && notice != "" {
func TestImport_IMRedacted_AnImportWithMaskedValuesGoesThroughAndNamesThem(t *testing.T) {
	t.Parallel()
	mock := importMock()
	result, err := Import(context.Background(), mock, "proj-1", strings.Replace(redactedExport, "  name: shop\n", "", 1), "", false, "")
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if mock.CapturedImportYAML == "" || len(mock.CapturedProjectEnvCreations) == 0 {
		t.Fatalf("the import goes through, project block included: %q %v", mock.CapturedImportYAML, mock.CapturedProjectEnvCreations)
	}
	var notice string
	for _, w := range result.Warnings {
		if strings.Contains(w, "REDACTED") {
			notice = w
		}
	}
	for _, key := range []string{"project.vault.APP_KEY", "services[api].vault.JWT_SECRET", "services[api].envSecrets.OLD_TOKEN"} {
		if !strings.Contains(notice, key) {
			t.Errorf("warning names %s: %q", key, notice)
		}
	}
	if strings.Contains(notice, "REGION") || strings.Contains(notice, "PORT_NAME") {
		t.Errorf("a real value is not named: %s", notice)
	}
	if !strings.Contains(notice, "not the real value") || !strings.Contains(notice, "generateRandomString") {
		t.Errorf("warning says what REDACTED is and what to do: %s", notice)
	}

	clean := importMock()
	result, err = Import(context.Background(), clean, "proj-1", "services:\n  - hostname: api\n    type: nodejs@22\n", "", false, "")
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "REDACTED") {
			t.Errorf("an import without masks warns of none: %s", w)
		}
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
func TestExportService_EXRedactedSvc_TheServiceExportSaysItAbove(t *testing.T) {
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
