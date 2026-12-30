package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/zeropsio/zcp/internal/links"
)

// VersionPages are the pages the deploy source of one app version states for
// its service (docs/spec-mate.md §2.8g). Zerops keeps the version, never the
// tree it was built from: zcp's record of its own deploy is their one source.
type VersionPages struct {
	AppVersionID string             `json:"appVersionId"`
	Pages        links.ServicePages `json:"pages"`
}

// versionPagesKept is how many of a service's newest versions are held: the
// active one stays among them while builds after it fail.
const versionPagesKept = 10

func versionPagesPath(stateDir string) string { return filepath.Join(stateDir, "version-pages.json") }

// ReadVersionPages is every record, by service ID, oldest version first. No
// file is none.
func ReadVersionPages(stateDir string) (map[string][]VersionPages, error) {
	raw, err := os.ReadFile(versionPagesPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return map[string][]VersionPages{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the versions' pages: %w", err)
	}
	records := map[string][]VersionPages{}
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("decode the versions' pages: %w", err)
	}
	return records, nil
}

// RecordVersionPages keeps the pages deployed's source states for setup, the
// service's own, also when the answer to its build was lost: the version may
// run. A joined build read no source: its first submit recorded it.
func RecordVersionPages(ctx context.Context, stateDir, serviceID, setup string, deployed CommitDeployResult) error {
	if deployed.PageFile == nil || deployed.AppVersionID == "" || setup == "" {
		return nil
	}
	record := VersionPages{AppVersionID: deployed.AppVersionID, Pages: links.Project(links.Parse([]byte(*deployed.PageFile)), setup)}
	return writeVersionPages(ctx, stateDir, func(records map[string][]VersionPages) {
		kept := append(slices.DeleteFunc(records[serviceID], func(v VersionPages) bool { return v.AppVersionID == record.AppVersionID }), record)
		records[serviceID] = kept[max(0, len(kept)-versionPagesKept):]
	})
}

// ForgetVersionPages forgets a service that is gone.
func ForgetVersionPages(ctx context.Context, stateDir, serviceID string) error {
	return writeVersionPages(ctx, stateDir, func(records map[string][]VersionPages) { delete(records, serviceID) })
}

func writeVersionPages(ctx context.Context, stateDir string, change func(map[string][]VersionPages)) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("record a version's pages: %w", err)
	}
	path := versionPagesPath(stateDir)
	release, err := lockKey(ctx, path+".lock", "versions' pages", nil)
	if err != nil {
		return fmt.Errorf("record a version's pages: %w", err)
	}
	defer release()
	records, err := ReadVersionPages(stateDir)
	if err != nil {
		records = map[string][]VersionPages{}
	}
	change(records)
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("record a version's pages: %w", err)
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return fmt.Errorf("record a version's pages: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("record a version's pages: %w", err)
	}
	return nil
}
