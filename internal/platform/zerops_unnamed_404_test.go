package platform

import (
	"errors"
	"net/http"
	"testing"

	"github.com/zeropsio/zerops-go/apiError"
)

// witness: internal/platform/zerops_errors.go | code != http.StatusNotFound && code < http.StatusInternalServerError → code < http.StatusInternalServerError
// witness: internal/platform/zerops_errors.go | if len(meta) == 0 && !strings.HasSuffix(errCode, "NotFound") { → if false {
func TestMapAPIError_E20_OnlyANamedNotFoundIsGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, code, entity, want string }{
		{"service named gone", "serviceStackNotFound", "service", ErrServiceNotFound},
		{"process named gone", "processNotFound", "process", ErrProcessNotFound},
		{"no code", "", "service", ErrAPIError},
		{"no code, a process", "", "process", ErrAPIError},
		{"the API's word for an unknown address", "notFound", "service", ErrAPIError},
		{"a code zcp does not know", "somethingElse", "service", ErrAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			answer := apiError.Error{HttpStatusCode: http.StatusNotFound, ErrorCode: tc.code, Message: "not found"}
			err := mapSDKError(answer, tc.entity)
			var pe *PlatformError
			if !errors.As(err, &pe) || pe.Code != tc.want {
				t.Fatalf("mapped to %+v, want code %s", err, tc.want)
			}
			unread := tc.want == ErrAPIError
			if IsTransient(err) != unread || (ClassOf(err) == ClassUnreachable) != unread {
				t.Errorf("IsTransient = %v, class %q, want could not be checked %v", IsTransient(err), ClassOf(err), unread)
			}
			if unread && pe.Suggestion != unnamed404Suggestion {
				t.Errorf("suggestion %q does not say it could not be checked", pe.Suggestion)
			}
			page := errors.New("404 Not Found: <html>")
			if !IsTransient(mapSDKError(page, tc.entity)) || !IsUncertain(mapWriteError(page, tc.entity, "stop it", "it")) {
				t.Error("a gateway's 404 page reads as the platform's answer")
			}
			if IsUncertain(mapWriteError(answer, tc.entity, "stop it", "it")) != unread {
				t.Errorf("a write answered %q: uncertain = %v, want %v", tc.code, !unread, unread)
			}
		})
	}
}
