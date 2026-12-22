package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ErrNoAsset is a release asset that is not there (HTTP 404): the release, or its build for this
// platform, does not exist, so asking again changes nothing.
var ErrNoAsset = errors.New("release asset not found")

func openReleaseAsset(ctx context.Context, client *http.Client, target string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("make release asset request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch release asset: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("release asset answered HTTP 404: %w", ErrNoAsset)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("release asset answered HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}
