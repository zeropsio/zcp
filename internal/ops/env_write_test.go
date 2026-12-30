// Tests for: ops/env.go — what a refused or an empty write leaves (env_write_SENTENCES.md).
package ops

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// envWriteMock is a project that holds HELD, hidden, in the Shared vault and
// on the service api, with OTHER beside it.
func envWriteMock() *platform.Mock {
	return platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", ProjectID: "proj-1"}}).
		WithServiceEnv("svc-1", []platform.ServiceEnvVar{
			{ID: "s-held", Key: "HELD", Content: "kept", Type: platform.ServiceEnvUser, Sensitive: true},
			{ID: "s-other", Key: "OTHER", Content: "kept", Type: platform.ServiceEnvUser},
		}).
		WithProjectEnv([]platform.ProjectEnvVar{
			{ID: "p-held", Key: "HELD", Content: "kept", Sensitive: true},
			{ID: "p-other", Key: "OTHER", Content: "kept"},
		})
}

// heldRow is the id, value and flag of HELD in the vault scope names.
func heldRow(t *testing.T, client platform.Client, project bool) (id, value string, sensitive bool) {
	t.Helper()
	if project {
		envs, err := client.GetProjectEnv(t.Context(), "proj-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, env := range envs {
			if env.Key == "HELD" {
				return env.ID, env.Content, env.Sensitive
			}
		}
		return "", "", false
	}
	envs, err := client.GetServiceEnv(t.Context(), "svc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range envs {
		if env.Key == "HELD" {
			return env.ID, env.Content, env.Sensitive
		}
	}
	return "", "", false
}

// witness: internal/ops/env.go | proc, err = client.UpdateServiceEnvVar(ctx, id, → _, _ = client.DeleteUserData(ctx, id); proc, err = client.UpdateServiceEnvVar(ctx, id,
// witness: internal/ops/env.go | proc, err = client.UpdateProjectEnv(ctx, held.ID, → _, _ = client.DeleteProjectEnv(ctx, held.ID); proc, err = client.UpdateProjectEnv(ctx, held.ID,
func TestEnvWrite_EWRefused_TheValueTheKeyHadStays(t *testing.T) {
	t.Parallel()
	hidden := true
	for _, tc := range []struct {
		name    string
		project bool
		write   func(ctx context.Context, client platform.Client) error
	}{
		{"a service's variable", false, func(ctx context.Context, client platform.Client) error {
			_, err := EnvSet(ctx, client, "proj-1", "api", false, []string{"HELD=after"}, &hidden)
			return err
		}},
		{"a service's variable by the service's id", false, func(ctx context.Context, client platform.Client) error {
			_, err := EnvSetService(ctx, client, "svc-1", "HELD", "after", true)
			return err
		}},
		{"a Shared variable", true, func(ctx context.Context, client platform.Client) error {
			_, err := EnvSet(ctx, client, "proj-1", "", true, []string{"HELD=after"}, &hidden)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := envWriteMock()
			refused := platform.NewPlatformError(platform.ErrInvalidParameter, "Content is not valid.", "")
			for _, method := range []string{"UpdateServiceEnvVar", "CreateServiceEnvVar", "UpdateProjectEnv", "CreateProjectEnv"} {
				client.WithError(method, refused)
			}
			if err := tc.write(t.Context(), client); err == nil {
				t.Fatal("the refused write reported no error")
			}
			if n := client.CallCount("DeleteUserData") + client.CallCount("DeleteProjectEnv"); n != 0 {
				t.Errorf("%d deletes, want none before the new value is stored", n)
			}
			wantID := map[bool]string{false: "s-held", true: "p-held"}[tc.project]
			if id, value, sensitive := heldRow(t, client, tc.project); id != wantID || value != "kept" || !sensitive {
				t.Errorf("HELD = %q %q hidden %t, want its own row and value, hidden", id, value, sensitive)
			}

			for _, method := range []string{"UpdateServiceEnvVar", "CreateServiceEnvVar", "UpdateProjectEnv", "CreateProjectEnv"} {
				client.WithError(method, nil)
			}
			if err := tc.write(t.Context(), client); err != nil {
				t.Fatal(err)
			}
			if id, value, sensitive := heldRow(t, client, tc.project); id != wantID || value != "after" || !sensitive {
				t.Errorf("HELD = %q %q hidden %t, want the new value in its row, hidden", id, value, sensitive)
			}
		})
	}
}

// refusesDelete refuses the delete of one row.
type refusesDelete struct {
	platform.Client
	id string
}

func (c refusesDelete) refuse(id string) error {
	if id == c.id {
		return platform.NewPlatformError(platform.ErrAPIError, "refused", "")
	}
	return nil
}

func (c refusesDelete) DeleteUserData(ctx context.Context, id string) (*platform.Process, error) {
	if err := c.refuse(id); err != nil {
		return nil, err
	}
	return c.Client.DeleteUserData(ctx, id)
}

func (c refusesDelete) DeleteProjectEnv(ctx context.Context, id string) (*platform.Process, error) {
	if err := c.refuse(id); err != nil {
		return nil, err
	}
	return c.Client.DeleteProjectEnv(ctx, id)
}

// witness: internal/ops/env.go | return &EnvSetResult{Process: lastProc, Stored: stored, Scope: EnvRequestScopeService, ServiceHostname: svc.Name} → _ = lastProc; return nil
// witness: internal/ops/env.go | written := func() *EnvSetResult { return &EnvSetResult{Process: lastProc, Stored: stored} } → written := func() *EnvSetResult { _ = lastProc; return nil }
// witness: internal/ops/env.go | return nil, absent(key) → continue
func TestEnvWrite_EWPrefix_ARefusalNamesWhatChangedBefore(t *testing.T) {
	t.Parallel()
	for name, project := range map[string]bool{"a service": false, "Shared": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := map[bool]string{false: "api", true: ""}[project]
			client := envWriteMock()
			refused := platform.NewPlatformError(platform.ErrInvalidParameter, "Content is not valid.", "")
			client.WithError("UpdateServiceEnvVar", refused).WithError("UpdateProjectEnv", refused)

			set, err := EnvSet(t.Context(), client, "proj-1", host, project, []string{"FIRST=1", "HELD=after", "LAST=1"}, nil)
			if err == nil || set == nil || len(set.Stored) != 1 || set.Stored[0].Key != "FIRST" || set.Process == nil || set.ServiceHostname != host {
				t.Errorf("set = %+v, %v; want the refusal beside FIRST, its process and its vault", set, err)
			}

			deletes := refusesDelete{Client: client, id: map[bool]string{false: "s-held", true: "p-held"}[project]}
			deleted, err := EnvDelete(t.Context(), deletes, "proj-1", host, project, []string{"OTHER", "HELD"})
			if err == nil || deleted == nil || !slices.Equal(deleted.Deleted, []string{"OTHER"}) || deleted.Process == nil {
				t.Errorf("delete = %+v, %v; want the refusal beside OTHER and its process", deleted, err)
			}

			client = envWriteMock()
			_, err = EnvDelete(t.Context(), client, "proj-1", host, project, []string{"HELD", "MISSING"})
			if n := client.CallCount("DeleteUserData") + client.CallCount("DeleteProjectEnv"); err == nil || n != 0 {
				t.Errorf("a delete that names an absent key: %v after %d deletes, want a refusal and none", err, n)
			}
		})
	}
}

// witness: internal/ops/env.go | Empty: p.Value == "", → Empty: false,
func TestEnvWrite_EWEmpty_AnEmptyValueIsMarkedEmpty(t *testing.T) {
	t.Parallel()
	for name, project := range map[string]bool{"a service": false, "Shared": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := map[bool]string{false: "api", true: ""}[project]
			for pair, want := range map[string]bool{"HELD=": true, "NEW=": true, "HELD=x": false, "NEW=x": false} {
				set, err := EnvSet(t.Context(), envWriteMock(), "proj-1", host, project, []string{pair}, nil)
				if err != nil {
					t.Fatal(err)
				}
				answer, err := json.Marshal(set)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(string(answer), `"empty":true`); got != want {
					t.Errorf("%s answers %s, want empty marked %t", pair, answer, want)
				}
			}
		})
	}
}

// witness: internal/ops/env.go | hasAPICode(err, apiCodeUserDataDuplicateKey) || hasAPICode(err, apiCodeRecordReadOnly) → hasAPICode(err, apiCodeUserDataDuplicateKey)
func TestEnvWrite_EWYaml_AVariableZeropsYamlOwnsPointsThere(t *testing.T) {
	t.Parallel()
	readOnly := platform.NewPlatformError(platform.ErrInvalidParameter, "Record is read only.", "")
	readOnly.APICode = "recordIsReadOnly"
	for name, write := range map[string]func(platform.Client) error{
		"a set": func(client platform.Client) error {
			_, err := EnvSet(t.Context(), client, "proj-1", "api", false, []string{"HELD=x"}, nil)
			return err
		},
		"zcp's own write": func(client platform.Client) error {
			_, err := EnvSetService(t.Context(), client, "svc-1", "HELD", "x", true)
			return err
		},
	} {
		if err := write(envWriteMock().WithError("UpdateServiceEnvVar", readOnly)); err == nil || !strings.Contains(err.Error(), "zerops.yaml") {
			t.Errorf("%s = %v, want a refusal that points at zerops.yaml", name, err)
		}
	}
}
