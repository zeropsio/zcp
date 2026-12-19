package platform

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// witness: internal/platform/zerops_errors.go | if mapped == nil || !errors.As(mapped, &pe) || writeSettled(err, pe) { → if true {
func TestErrorClass_E16_AWriteWhoseAnswerWasLostIsUncertainNeverResent(t *testing.T) {
	t.Parallel()
	hangs := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	gateway := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
	}
	serverError := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internalServerError","message":"internal error"}}`))
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		call    func(ctx context.Context, z *ZeropsClient) error
		op, obj string
	}{
		{"a start that timed out", hangs, func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.StartService(ctx, "svc-1")
			return err
		}, "start service svc-1", "service svc-1"},
		{"an import that timed out", hangs, func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.ImportServices(ctx, "proj-1", "services: []")
			return err
		}, "import services into project proj-1", "project proj-1"},
		{"a variable a gateway answered 502", gateway, func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.CreateProjectEnv(ctx, "proj-1", "KEY", "v", false)
			return err
		}, "create project variable KEY in project proj-1", "project proj-1"},
		{"a token mint Zerops answered 500", serverError, func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.MintDelegatedLaunchTokenIn(ctx, "org-1", "launch")
			return err
		}, "mint token launch in organization org-1", "the tokens of organization org-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The hanging handler ends when the case does: srv.Close waits
			// for its handlers, and the 5 s hold would otherwise be waited out.
			release, stop := context.WithCancel(context.Background())
			srv := httptest.NewUnstartedServer(tt.handler)
			srv.Config.BaseContext = func(net.Listener) context.Context { return release }
			srv.Start()
			t.Cleanup(srv.Close)
			t.Cleanup(stop)
			z, err := NewZeropsClient("fake-token", srv.URL)
			if err != nil {
				t.Fatalf("NewZeropsClient: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			err = tt.call(ctx, z)
			var pe *PlatformError
			if !errors.As(err, &pe) || pe.Code != ErrZeropsWriteUncertain {
				t.Fatalf("error = %v, want code %s", err, ErrZeropsWriteUncertain)
			}
			if IsTransient(err) || !IsUncertain(err) || ClassOf(err) != "" {
				t.Errorf("IsTransient = %v, IsUncertain = %v, ClassOf = %q; want false, true, none", IsTransient(err), IsUncertain(err), ClassOf(err))
			}
			if !strings.Contains(pe.Message, tt.op) {
				t.Errorf("message %q does not name %q", pe.Message, tt.op)
			}
			if !strings.Contains(pe.Suggestion, "Read the current state of "+tt.obj) || strings.Contains(strings.ToLower(pe.Suggestion), "retry") {
				t.Errorf("suggestion %q: want it to read %s's state first and never retry", pe.Suggestion, tt.obj)
			}
		})
	}
}

// witness: internal/platform/zerops_errors.go | return op.Op == "dial" → return false
func TestErrorClass_E17_AWriteNeverSentOrRefusedKeepsItsCode(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"projectImportInvalidYaml","message":"invalid yaml"}}`))
	}))
	t.Cleanup(refused.Close)
	tests := []struct {
		name        string
		url         string
		wantCode    string
		wantAPICode string
	}{
		{"nothing listened", closedURL, ErrNetworkError, ""},
		{"Zerops refused it", refused.URL, ErrAPIError, "projectImportInvalidYaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			z, err := NewZeropsClient("fake-token", tt.url)
			if err != nil {
				t.Fatalf("NewZeropsClient: %v", err)
			}
			_, err = z.ImportServices(context.Background(), "proj-1", "services: []")
			var pe *PlatformError
			if !errors.As(err, &pe) || IsUncertain(err) {
				t.Fatalf("error = %v, want a settled answer", err)
			}
			if pe.Code != tt.wantCode || pe.APICode != tt.wantAPICode {
				t.Errorf("code = %s (api %q), want %s (api %q)", pe.Code, pe.APICode, tt.wantCode, tt.wantAPICode)
			}
		})
	}
}
