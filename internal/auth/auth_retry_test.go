// OMIT t.Parallel(): cases use t.Setenv (ZCP_API_KEY).
package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// failingUserInfo answers GetUserInfo with errs in order, then as the Mock.
type failingUserInfo struct {
	*platform.Mock
	mu    sync.Mutex
	errs  []error
	calls int
}

func (f *failingUserInfo) GetUserInfo(ctx context.Context) (*platform.UserInfo, error) {
	f.mu.Lock()
	f.calls++
	var err error
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.Mock.GetUserInfo(ctx)
}

// witness: internal/auth/auth.go | platform.IsTransient(err) && !endsWithin(ctx, wait) { → platform.IsTransient(err) && endsWithin(ctx, wait) {
func TestResolve_AURetry_TransientStartupReadAskedAgainOnce(t *testing.T) {
	unavailable := platform.NewPlatformError(platform.ErrNetworkError, "Service Unavailable", "")
	refused := platform.NewPlatformError(platform.ErrAuthTokenExpired, "token expired", "")
	tests := []struct {
		name      string
		errs      []error
		wantErr   error
		wantCalls int
		wantLine  bool
		within    time.Duration // the caller's time, 0 for none
	}{
		{name: "one transient answer, then the project", errs: []error{unavailable}, wantCalls: 2, wantLine: true},
		{name: "two transient answers fail after one retry", errs: []error{unavailable, unavailable}, wantErr: unavailable, wantCalls: 2, wantLine: true},
		{name: "a caller whose time ends before the retry is told at once", errs: []error{unavailable}, wantErr: unavailable, wantCalls: 1, within: 4 * time.Second},
		{name: "a refusal is not asked again", errs: []error{refused}, wantErr: refused, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ZCP_API_KEY", "test-token")
			t.Setenv("ZCP_API_HOST", "")
			t.Setenv("ZCP_REGION", "")
			client := &failingUserInfo{
				Mock: platform.NewMock().WithUserInfo(testUserInfo()).WithProjects([]platform.Project{testProject()}),
				errs: tt.errs,
			}
			var log bytes.Buffer
			ctx, wait := context.Background(), time.Millisecond
			if tt.within > 0 {
				bounded, cancel := context.WithTimeout(ctx, tt.within)
				defer cancel()
				ctx, wait = bounded, startupRetryWait
			}
			info, err := resolve(ctx, client, wait, &log)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("resolve: %v", err)
				}
				if info.ProjectID != "proj-456" {
					t.Errorf("ProjectID = %q, want proj-456", info.ProjectID)
				}
			} else if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if client.calls != tt.wantCalls {
				t.Errorf("GetUserInfo calls = %d, want %d", client.calls, tt.wantCalls)
			}
			if got := strings.Contains(log.String(), "asking again in"); got != tt.wantLine {
				t.Errorf("retry line = %v, want %v (log %q)", got, tt.wantLine, log.String())
			}
		})
	}
}
