package workflow

import (
	"os"
	"path/filepath"
	"testing"
)

// witness: internal/workflow/service_meta.go | !strings.HasSuffix(name, verifiedEvidenceSuffix) → !strings.HasPrefix(name, verifiedEvidenceSuffix)
func TestListServiceMetas_METARECORDSONLY_EvidenceIsNoPair(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		evidence string // the file beside the record; "" is none
	}{
		{"never verified", ""},
		{"verified", `{"prod":{"setupName":"prod","targetHostname":"appstage","verifiedAt":"t"}}`},
		{"a setup named like a field of the record", `{"stages":{"setupName":"stages","targetHostname":"appdev","verifiedAt":"t"}}`},
		{"a setup named hostname", `{"hostname":{"setupName":"hostname","targetHostname":"appdev","verifiedAt":"t"}}`},
		{"a torn file", `{"prod":{"setupName":"pr`},
		{"an empty file", " "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seedEvidenceMeta(t, dir)
			sidecar := filepath.Join(dir, "services", "appdev.verified.json")
			if tt.evidence != "" {
				if err := os.WriteFile(sidecar, []byte(tt.evidence), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := MigrateServiceMetas(dir); err != nil {
				t.Errorf("the start's migration = %v, want no error", err)
			}
			metas, err := ListServiceMetas(dir)
			if err != nil {
				t.Fatalf("the list = %v, want the one pair", err)
			}
			if len(metas) != 1 || metas[0].Hostname != "appdev" {
				t.Errorf("the list holds %d pairs %+v, want appdev alone", len(metas), metas)
			}
			if tt.evidence == "" {
				return
			}
			if kept, err := os.ReadFile(sidecar); err != nil || string(kept) != tt.evidence {
				t.Errorf("the evidence is %q (%v), want it as it was", kept, err)
			}
		})
	}
}

// A folder in the lock's place makes the lock impossible to take, so a write
// that happens all the same did not ask for it.
// witness: internal/workflow/verified_evidence.go | return withFileLock(filepath.Join(stateDir, serviceMetaLockName), func() error { → return withFileLock(filepath.Join(stateDir, serviceMetaLockName+".own"), func() error {
func TestRecordVerifiedSetup_METAEVIDENCELOCK_WritesOnlyUnderTheRecordsLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedEvidenceMeta(t, dir)
	if err := os.Mkdir(filepath.Join(dir, serviceMetaLockName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RecordVerifiedSetup(dir, "appstage", VerifiedSetupEvidence{SetupName: "prod", TargetHostname: "appstage", VerifiedAt: "t"}); err == nil {
		t.Error("evidence was recorded without the records' lock")
	}
	if left := verifiedSidecars(t, dir); len(left) != 0 {
		t.Errorf("sidecars written without the records' lock: %v", left)
	}
}
