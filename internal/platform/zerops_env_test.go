// Tests for: internal/platform/zerops_env.go — service userData writes
// under the platform's 2026-08 model (docs/spec-zerops-env-lifecycle.md
// §1/§7): sensitive is a REQUIRED write-side flag the pinned SDK body
// doesn't carry, so CreateServiceEnvVar hand-rolls the POST on the SDK's
// own authorized transport (sdkBase.Post) instead of the SDK's generated
// per-endpoint handler.
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testhttp"
)

// ---------------------------------------------------------------------------
// CreateServiceEnvVar (hand-rolled POST /service-stack/{id}/user-data)
// ---------------------------------------------------------------------------

// TestCreateServiceEnvVar_SendsSensitiveInBody pins the wire shape: the
// hand-rolled POST hits the real platform path with a bearer-authorized
// request and a JSON body carrying sensitive PRESENT (never omitted, even
// when false — the platform requires the field on every write, spec §1).
func TestCreateServiceEnvVar_SendsSensitiveInBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		sensitive bool
	}{
		{name: "sensitive true", sensitive: true},
		{name: "sensitive false", sensitive: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotMethod, gotPath, gotAuth string
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				_ = json.NewDecoder(r.Body).Decode(&gotBody)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":"proc-1","status":"PENDING","actionName":"stack.updateUserData"}`))
			}))
			t.Cleanup(srv.Close)

			z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))

			proc, err := z.CreateServiceEnvVar(context.Background(), "svc-1", "NODE_ENV", "production", tt.sensitive)
			if err != nil {
				t.Fatalf("CreateServiceEnvVar: %v", err)
			}

			if gotMethod != http.MethodPost {
				t.Errorf("method = %q, want POST", gotMethod)
			}
			if gotPath != "/api/rest/public/service-stack/svc-1/user-data" {
				t.Errorf("path = %q, want /api/rest/public/service-stack/svc-1/user-data", gotPath)
			}
			if gotAuth != "Bearer fake-token" {
				t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer fake-token")
			}
			if gotBody["key"] != "NODE_ENV" {
				t.Errorf("body key = %v, want NODE_ENV", gotBody["key"])
			}
			if gotBody["content"] != "production" {
				t.Errorf("body content = %v, want production", gotBody["content"])
			}
			gotSensitive, present := gotBody["sensitive"]
			if !present {
				t.Fatal(`body missing "sensitive" field`)
			}
			if gotSensitive != tt.sensitive {
				t.Errorf("body sensitive = %v, want %v", gotSensitive, tt.sensitive)
			}
			if proc == nil || proc.ID != "proc-1" {
				t.Errorf("CreateServiceEnvVar Process = %+v, want ID=proc-1", proc)
			}
		})
	}
}

// TestCreateServiceEnvVar_DuplicateKey_PreservesAPICode pins that a
// userDataDuplicateKey 400 (the key already exists — e.g. it's owned by a
// yaml-baked run.envVariables record) maps to a *PlatformError carrying the
// raw APICode, so ops.EnvSet can translate it into actionable guidance.
func TestCreateServiceEnvVar_DuplicateKey_PreservesAPICode(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"userDataDuplicateKey","message":"UserData key 'NODE_ENV' is not unique in service stack frame of reference.","meta":[{"error":"UserData key 'NODE_ENV' is not unique in service stack frame of reference.","code":"userDataDuplicateKey","metadata":null}]}}`))
	}))
	t.Cleanup(srv.Close)

	z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))
	var err error

	_, err = z.CreateServiceEnvVar(context.Background(), "svc-1", "NODE_ENV", "production", true)
	if err == nil {
		t.Fatal("expected error for duplicate key")
	}
	var pe *PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.APICode != "userDataDuplicateKey" {
		t.Errorf("APICode = %q, want %q", pe.APICode, "userDataDuplicateKey")
	}
}

// TestUserDataWrite_MalformedResponses_ArePlatformErrorsWithoutBody pins the
// "never echo the raw response" rule (CLAUDE.md "Credentials are
// user-owned" trap): a response that fails to decode as JSON — on either
// the success (<300) or error (>=300) branch — must map to a generic
// PlatformError whose Cause records the decode failure, never the response
// bytes. A submitted credential value could be echoed back verbatim in a
// broken/proxied error body, so the raw bytes must never reach any
// PlatformError field or err.Error().
func TestUserDataWrite_MalformedResponses_ArePlatformErrorsWithoutBody(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL-SECRET-42"
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "200 non-JSON body", status: http.StatusOK, body: "not json " + sentinel},
		{name: "502 HTML body", status: http.StatusBadGateway, body: "<html><body>Bad Gateway " + sentinel + "</body></html>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)

			z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))
			var err error

			_, err = z.CreateServiceEnvVar(context.Background(), "svc-1", "NODE_ENV", "production", true)
			if err == nil {
				t.Fatal("expected error for malformed response")
			}
			var pe *PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("expected *PlatformError, got %T: %v", err, err)
			}
			if pe.Code != ErrAPIError {
				t.Errorf("Code = %q, want %q", pe.Code, ErrAPIError)
			}

			if strings.Contains(err.Error(), sentinel) {
				t.Errorf("err.Error() leaked the raw response body: %v", err)
			}
			if strings.Contains(pe.Message, sentinel) {
				t.Errorf("PlatformError.Message leaked the raw response body: %q", pe.Message)
			}
			if strings.Contains(pe.Suggestion, sentinel) {
				t.Errorf("PlatformError.Suggestion leaked the raw response body: %q", pe.Suggestion)
			}
			if strings.Contains(pe.Diagnostic, sentinel) {
				t.Errorf("PlatformError.Diagnostic leaked the raw response body: %q", pe.Diagnostic)
			}
			if pe.Cause != nil && strings.Contains(pe.Cause.Error(), sentinel) {
				t.Errorf("PlatformError.Cause leaked the raw response body: %v", pe.Cause)
			}
		})
	}
}

// TestCreateServiceEnvVar_RefusalEchoingTheValue_SurfacesWithoutIt: a
// well-formed refusal of a secret's write may echo the value it was sent — in
// its message, its code or its field-level meta. The error carries the
// refusal's words and codes without the value: zcp's own writes (the Mate
// credential, a dev's secrets) put values there no caller ever saw.
func TestCreateServiceEnvVar_RefusalEchoingTheValue_SurfacesWithoutIt(t *testing.T) {
	t.Parallel()
	const secret = "the-" + "submitted-secret-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"userDataInvalidContent","message":"Content '` + secret + `' is not valid.",` +
			`"meta":[{"code":"invalidContent","error":"content ` + secret + ` rejected","metadata":{"content":["` + secret + `"]}}]}}`))
	}))
	t.Cleanup(srv.Close)
	z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))
	var err error

	_, err = z.CreateServiceEnvVar(context.Background(), "svc-1", "GIT_TOKEN", secret, true)
	var pe *PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PlatformError", err)
	}
	meta := fmt.Sprintf("%+v", pe.APIMeta)
	for what, text := range map[string]string{"err.Error()": err.Error(), "APIMeta": meta, "Subcode": pe.Subcode, "Suggestion": pe.Suggestion, "Message": pe.Message} {
		if strings.Contains(text, secret) {
			t.Errorf("%s carries the submitted value: %s", what, text)
		}
	}
	if pe.APICode != "userDataInvalidContent" || !strings.Contains(pe.Message, "is not valid") {
		t.Errorf("APICode %q / Message %q: want the refusal's own code and words", pe.APICode, pe.Message)
	}
}

// witness: internal/platform/zerops_env.go | if !sensitive → if true || !sensitive
func TestEnvWrites_E23_ARefusalNeverShowsTheHiddenValue(t *testing.T) {
	t.Parallel()
	const secret = "the-" + "submitted-secret-value"
	refusal := `{"error":{"code":"userDataInvalidContent","message":"Content '` + secret + `' is not valid.",` +
		`"meta":[{"code":"invalidContent","error":"content ` + secret + ` rejected","metadata":{"content":["` + secret + `"]}}]}}`
	for writer, write := range map[string]func(ctx context.Context, z *ZeropsClient) error{
		"UpdateServiceEnvVar": func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.UpdateServiceEnvVar(ctx, "row-1", "GIT_TOKEN", secret, true)
			return err
		},
		"CreateProjectEnv": func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.CreateProjectEnv(ctx, "proj-1", "GIT_TOKEN", secret, true)
			return err
		},
		"UpdateProjectEnv": func(ctx context.Context, z *ZeropsClient) error {
			_, err := z.UpdateProjectEnv(ctx, "row-1", "GIT_TOKEN", secret, true)
			return err
		},
	} {
		for kind, body := range map[string]string{"a refusal": refusal, "a page that is no JSON": "<html>" + secret + "</html>"} {
			t.Run(writer+", "+kind, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(body))
				}))
				t.Cleanup(srv.Close)

				err := write(t.Context(), NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv)))

				var pe *PlatformError
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v, want a *PlatformError", err)
				}
				if all := fmt.Sprintf("%v %+v", err, *pe); strings.Contains(all, secret) {
					t.Errorf("the error carries the submitted value: %s", all)
				}
				if kind == "a refusal" && (pe.APICode != "userDataInvalidContent" || !strings.Contains(pe.Message, "is not valid")) {
					t.Errorf("APICode %q / Message %q: want the refusal's own code and words", pe.APICode, pe.Message)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// Env reads carry when each row last changed
// ---------------------------------------------------------------------------

// TestEnvReads_CarryWhenEachRowLastChanged: a value the person replaces in
// place keeps its row's id, so only the row's lastUpdate tells a request that
// the vault was written since it asked (docs/spec-mate.md §5.8). Both reads
// carry it; the value itself is never needed for that.
func TestEnvReads_CarryWhenEachRowLastChanged(t *testing.T) {
	t.Parallel()
	const changed = "2026-10-26T20:56:09.123Z"
	want, err := time.Parse(time.RFC3339Nano, changed)
	if err != nil {
		t.Fatal(err)
	}
	row := `{"id":"row-1","key":"KIOSK_GOOGLE_CLIENT_ID","content":"REDACTED","type":"USER","sensitive":true,` +
		`"created":"2026-10-25T08:46:00Z","lastUpdate":"` + changed + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/rest/public/service-stack/svc-1/env":
			_, _ = w.Write([]byte(`{"items":[` + row + `]}`))
		case "/api/rest/public/project/proj-1/env":
			_, _ = w.Write([]byte(`{"items":[` + row + `]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))

	svcEnvs, err := z.GetServiceEnv(context.Background(), "svc-1")
	if err != nil {
		t.Fatalf("GetServiceEnv: %v", err)
	}
	projEnvs, err := z.GetProjectEnv(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("GetProjectEnv: %v", err)
	}
	if len(svcEnvs) != 1 || !svcEnvs[0].GetLastUpdate().Equal(want) {
		t.Errorf("service env = %+v, want one row changed at %s", svcEnvs, changed)
	}
	if len(projEnvs) != 1 || !projEnvs[0].GetLastUpdate().Equal(want) {
		t.Errorf("project env = %+v, want one row changed at %s", projEnvs, changed)
	}
}
