package mate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const updateLoopback = "http://127.0.0.1:3773/api/mate/update/"

// UpdateReadiness is the loopback updater API payload. Blockers (readiness)
// and Why (a drain answered drained: false) are the Mate's own words on what
// it waits on, opaque to zcp but for the one prefix an operator's forced update
// reads (Overridable); an older Mate sends no Why.
type UpdateReadiness struct {
	Protocol int      `json:"protocol"`
	Version  string   `json:"version"`
	BootID   string   `json:"bootId"`
	Ready    bool     `json:"ready"`
	Blockers []string `json:"blockers"`
	Drained  bool     `json:"drained"`
	Why      string   `json:"why"`
}

// BootFilePath is where a booting Mate reports its progress until it accepts
// commands (ZCP_MATE_BOOT_FILE, §2.1d). Its HTTP server answers nothing before
// then, so this file is the only receipt of a boot still on its way.
func BootFilePath() string { return filepath.Join(Prefix(), "boot.json") }

// bootFile is one receipt in BootFilePath. ReadyAt is when the server came
// to accept commands, "" before.
type bootFile struct {
	Protocol int    `json:"protocol"`
	PID      int    `json:"pid"`
	Progress int64  `json:"progress"`
	Error    string `json:"error,omitempty"`
	ReadyAt  string `json:"readyAt,omitempty"`
}

// UpdateRequest calls Mate's loopback updater API; a non-200 answer is an *UpdateHTTPError.
func UpdateRequest(ctx context.Context, path string, body []byte, out *UpdateReadiness) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, updateLoopback+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("update request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("update %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &UpdateHTTPError{Path: path, Status: resp.StatusCode}
	}
	if out == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(out); err != nil {
		return fmt.Errorf("update %s payload: %w", path, err)
	}
	return nil
}

// ErrNotAnswering is a drain that got no HTTP answer at all: nothing listened or
// the connection broke. A Mate server answers no request before command
// readiness, so a server that does not answer has admitted no work in its boot:
// it is no running Mate to drain. A request that ran into its deadline reached a
// server that may hold work, so it is not this verdict.
var ErrNotAnswering = errors.New("mate does not answer")

// DrainUpdate asks the running Mate to prove idle behind its admission barrier.
// The caller cancels on failure and switches only after this proof succeeds; a
// failure wrapping ErrNotAnswering has no barrier to cancel.
func DrainUpdate(ctx context.Context, version string, automatic, force bool) (UpdateReadiness, error) {
	return DrainUpdateWithin(ctx, version, automatic, force, drainDeadline)
}

// DrainUpdateWithin is DrainUpdate whose Mate waits at most deadline for its work to end.
func DrainUpdateWithin(ctx context.Context, version string, automatic, force bool, deadline time.Duration) (UpdateReadiness, error) {
	body, err := drainBody(version, automatic, force, deadline)
	if err != nil {
		return UpdateReadiness{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, deadline+time.Second)
	defer cancel()
	var drain UpdateReadiness
	if err := UpdateRequest(ctx, "drain", body, &drain); err != nil {
		// net/http reports a request that got no response as *url.Error; an
		// answer it could not use (a status, a payload) is not one.
		var unanswered *url.Error
		if errors.As(err, &unanswered) && !unanswered.Timeout() {
			return drain, fmt.Errorf("drain Mate update: %w: %w", ErrNotAnswering, err)
		}
		return drain, fmt.Errorf("drain Mate update: %w", err)
	}
	if !speaksUpdater(drain.Protocol) || !drain.Drained || drain.BootID == "" {
		return drain, fmt.Errorf("mate did not prove idle before drain deadline")
	}
	return drain, nil
}

// drainDeadline is how long a drain's Mate waits for its work to end; the request's own bound is a
// second more.
const drainDeadline = 10 * time.Minute

// drainBody is a drain request's body for version.
func drainBody(version string, automatic, force bool, deadline time.Duration) ([]byte, error) {
	body, err := json.Marshal(struct {
		Version    string `json:"version"`
		DeadlineMS int    `json:"deadlineMs"`
		Automatic  bool   `json:"automatic"`
		Force      bool   `json:"force,omitempty"`
	}{version, int(deadline / time.Millisecond), automatic, force})
	if err != nil {
		return nil, fmt.Errorf("encode drain request: %w", err)
	}
	return body, nil
}

// UpdateHTTPError is a non-200 answer from the loopback updater API.
type UpdateHTTPError struct {
	Path   string
	Status int
}

func (e *UpdateHTTPError) Error() string {
	return fmt.Sprintf("update %s: HTTP %d", e.Path, e.Status)
}

// readBootFile is the boot file's receipt, when one of protocol 1 is there.
func readBootFile() (bootFile, bool) {
	var f bootFile
	raw, err := os.ReadFile(BootFilePath())
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	return f, err == nil && f.Protocol == 1 && f.PID > 0
}

// speaksUpdater says a loopback answer is of a protocol this zcp reads: 1, or 2 (exit's,
// docs/mate-contract.md, the updater seam).
func speaksUpdater(protocol int) bool { return protocol == 1 || protocol == 2 }

// ExitUpdate is the fenced exit (docs/mate-contract.md, the updater seam): the Mate whose drain answered bootID
// latches exiting and ends gracefully. refused is its 409: another boot, or the drain no longer holds.
func ExitUpdate(ctx context.Context, bootID string) (refused bool, err error) {
	body, err := json.Marshal(struct {
		Protocol int    `json:"protocol"`
		BootID   string `json:"bootId"`
	}{2, bootID})
	if err != nil {
		return false, fmt.Errorf("encode exit request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = UpdateRequest(ctx, "exit", body, nil)
	var answered *UpdateHTTPError
	if errors.As(err, &answered) && answered.Status == http.StatusConflict {
		return true, nil
	}
	return false, err
}

// ReadUpdateReadiness is one loopback readiness read, bounded to 2 s; an answer of a protocol this
// zcp does not read is an error.
func ReadUpdateReadiness(ctx context.Context) (UpdateReadiness, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var r UpdateReadiness
	if err := UpdateRequest(ctx, "readiness", nil, &r); err != nil {
		return r, err
	}
	if !speaksUpdater(r.Protocol) {
		return r, fmt.Errorf("readiness: protocol %d", r.Protocol)
	}
	return r, nil
}

// PostUpdate sends one request to the loopback updater API, bounded to 5 s.
// OpenCommitted is the commit's cancel to a candidate (docs/mate-contract.md, the updater seam): the Mate drops its
// database snapshot and only then reopens; an answer of reopened false means the drop failed and the Mate
// is still a candidate with admission closed.
func OpenCommitted(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, updateLoopback+"cancel", bytes.NewReader([]byte("{}")))
	if err != nil {
		return fmt.Errorf("update request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("update cancel: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &UpdateHTTPError{Path: "cancel", Status: resp.StatusCode}
	}
	var answer struct {
		Reopened *bool `json:"reopened"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer); err == nil && answer.Reopened != nil && !*answer.Reopened {
		return errors.New("the Mate kept admission closed: it could not drop its database snapshot")
	}
	return nil
}

func PostUpdate(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return UpdateRequest(ctx, path, []byte("{}"), nil)
}
