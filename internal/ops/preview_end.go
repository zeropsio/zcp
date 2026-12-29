package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

// previewEnds is the state directory's folder of the ends of Preview builds HQ has not answered, one file a build.
const previewEnds = "preview-ends"

// previewEndKept is how long an end HQ never answered stays: HQ ends a build it hears nothing of within hours.
const previewEndKept = 48 * time.Hour

func previewEndPath(stateDir, buildID string) string {
	return filepath.Join(stateDir, previewEnds, strings.ReplaceAll(buildID, string(filepath.Separator), "_")+".json")
}

// PreviewEnd is a kept end: the finish HQ is to get, and when the run first saw it.
type PreviewEnd struct {
	hq.PreviewBuildFinish
	// SeenAt is zero in a file of a zcp that did not write it.
	SeenAt time.Time `json:"seenAt,omitzero"`
	// HQ's git needs the organisation to read a missing tree while Zerops is away.
	OrgID string `json:"orgId,omitempty"`
}

// KeepPreviewEnd records the end HQ is to get, so a restarted zcp sends the same one.
func KeepPreviewEnd(stateDir, buildID string, end PreviewEnd) error {
	data, err := json.Marshal(end)
	if err != nil {
		return fmt.Errorf("encode the end of Preview build %s: %w", buildID, err)
	}
	dir := filepath.Join(stateDir, previewEnds)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("keep the end of Preview build %s: %w", buildID, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > previewEndKept {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	if err := atomicWriteFile(previewEndPath(stateDir, buildID), data); err != nil {
		return fmt.Errorf("keep the end of Preview build %s: %w", buildID, err)
	}
	return nil
}

// KeptPreviewEnd is the unanswered end of a build's take, nil when none is kept.
func KeptPreviewEnd(stateDir, buildID, takeID string) (*PreviewEnd, error) {
	raw, err := os.ReadFile(previewEndPath(stateDir, buildID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // no end kept
	}
	if err != nil {
		return nil, fmt.Errorf("read the kept end of Preview build %s: %w", buildID, err)
	}
	var end PreviewEnd
	if err := json.Unmarshal(raw, &end); err != nil {
		return nil, fmt.Errorf("decode the kept end of Preview build %s: %w", buildID, err)
	}
	if end.TakeID != takeID {
		return nil, nil //nolint:nilnil // another take's end
	}
	return &end, nil
}

// ForgetPreviewEnd drops the kept end of a build HQ answered.
func ForgetPreviewEnd(stateDir, buildID string) error {
	if err := os.Remove(previewEndPath(stateDir, buildID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("forget the end of Preview build %s: %w", buildID, err)
	}
	return nil
}
