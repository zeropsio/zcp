package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PreviewRecord is what zcp built into one of a change's preview services:
// the part, the app version, the commit it was built from and the parts its
// wiring named, the parts it calls (docs/spec-mate.md §2.8e). Zerops keeps the
// version, never the commit or the wiring: zcp's record of its own deploy
// is their one source.
type PreviewRecord struct {
	Part         string   `json:"part"`
	AppVersionID string   `json:"appVersionId"`
	Commit       string   `json:"commit"`
	Calls        []string `json:"calls,omitempty"`
	// Setup is the digest of the setup the version deployed with, prepared
	// and wired: an Accept adopts a stage check's version only for the same.
	Setup string `json:"setup,omitempty"`
}

func previewLedgerPath(stateDir string) string { return filepath.Join(stateDir, "previews.json") }

// ReadPreviewRecords is every record, by the preview service's ID. No ledger
// is none.
func ReadPreviewRecords(stateDir string) (map[string]PreviewRecord, error) {
	raw, err := os.ReadFile(previewLedgerPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]PreviewRecord{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the preview records: %w", err)
	}
	records := map[string]PreviewRecord{}
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("decode the preview records: %w", err)
	}
	return records, nil
}

// RecordPreview keeps what a build submitted into the preview service id,
// or, with a nil record, forgets a service that is gone.
func RecordPreview(ctx context.Context, stateDir, id string, record *PreviewRecord) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("record a preview: %w", err)
	}
	release, err := lockKey(ctx, previewLedgerPath(stateDir)+".lock", "preview records", nil)
	if err != nil {
		return fmt.Errorf("record a preview: %w", err)
	}
	defer release()
	records, err := ReadPreviewRecords(stateDir)
	if err != nil {
		records = map[string]PreviewRecord{}
	}
	if record == nil {
		delete(records, id)
	} else {
		records[id] = *record
	}
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("record a preview: %w", err)
	}
	tmp := previewLedgerPath(stateDir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("record a preview: %w", err)
	}
	if err := os.Rename(tmp, previewLedgerPath(stateDir)); err != nil {
		return fmt.Errorf("record a preview: %w", err)
	}
	return nil
}
