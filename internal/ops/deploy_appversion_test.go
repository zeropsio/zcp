// Tests for: ops/deploy_appversion.go — RedeployLastAppVersion, the ONLY
// in-place recovery for a never-activated buildFromGit service (docs/
// spec-workflows.md §8 R2).
package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestRedeployLastAppVersion_UserDataYaml_PollsToDeployed pins the happy
// path: the newest DEPLOY_FAILED appVersion's ZEROPS_YAML blob is sent
// verbatim (yaml source #1), the platform's returned stack.deploy process
// is polled to FINISHED, and the result reports DEPLOYED.
func TestRedeployLastAppVersion_UserDataYaml_PollsToDeployed(t *testing.T) {
	t.Parallel()

	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Sequence: 2},
		}).
		WithAppVersionZeropsYaml("av-2", "run:\n  start: npm start\n").
		WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy"}).
		WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy"})

	result, err := followed(client)(RedeployLastAppVersion(context.Background(), client, "p-1", "api", "prod"))
	if err != nil {
		t.Fatalf("RedeployLastAppVersion: %v", err)
	}
	if !result.Status.Runs() {
		t.Errorf("Status = %q, want the version running", result.Status)
	}
	if result.ServiceStackID != "s1" {
		t.Errorf("ServiceStackID = %q, want s1", result.ServiceStackID)
	}

	if len(client.CapturedRedeployAppVersion) != 1 {
		t.Fatalf("CapturedRedeployAppVersion len = %d, want 1", len(client.CapturedRedeployAppVersion))
	}
	got := client.CapturedRedeployAppVersion[0]
	if got.AppVersionID != "av-2" {
		t.Errorf("AppVersionID = %q, want av-2", got.AppVersionID)
	}
	if got.ZeropsYaml != "run:\n  start: npm start\n" {
		t.Errorf("ZeropsYaml = %q, want the ZEROPS_YAML blob verbatim", got.ZeropsYaml)
	}
	if got.Setup != "prod" {
		t.Errorf("Setup = %q, want prod", got.Setup)
	}
}

// TestRedeployLastAppVersion_ArchiveFallback pins the yaml cascade's second
// source: when the appVersion carries no ZEROPS_YAML blob, the app-code
// archive is fetched and its zerops.yaml extracted. archiveYamlFetcher is
// swapped for a stub so the test never performs real HTTP+zip — package-
// level var, not parallel-safe, restored via t.Cleanup.
func TestRedeployLastAppVersion_ArchiveFallback(t *testing.T) {
	orig := archiveYamlFetcher
	archiveYamlFetcher = func(_ context.Context, url string) (string, error) {
		if url != "https://example.test/archive.zip" {
			t.Errorf("archiveYamlFetcher got url %q", url)
		}
		return "run:\n  start: from-archive\n", nil
	}
	t.Cleanup(func() { archiveYamlFetcher = orig })

	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Sequence: 2},
		}).
		WithAppVersionAppCode("av-2", "https://example.test/archive.zip").
		WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy"}).
		WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy"})

	result, err := followed(client)(RedeployLastAppVersion(context.Background(), client, "p-1", "api", "prod"))
	if err != nil {
		t.Fatalf("RedeployLastAppVersion: %v", err)
	}
	if !result.Status.Runs() {
		t.Errorf("Status = %q, want the version running", result.Status)
	}
	if len(client.CapturedRedeployAppVersion) != 1 {
		t.Fatalf("CapturedRedeployAppVersion len = %d, want 1", len(client.CapturedRedeployAppVersion))
	}
	if got := client.CapturedRedeployAppVersion[0].ZeropsYaml; got != "run:\n  start: from-archive\n" {
		t.Errorf("ZeropsYaml = %q, want the archive-extracted text", got)
	}
}

// TestRedeployLastAppVersion_NoYaml_Errors pins the exhausted-cascade case:
// neither the ZEROPS_YAML blob nor the app-code archive yields yaml text —
// RedeployLastAppVersion errors naming both attempts, and never calls
// RedeployAppVersion (nothing to send).
func TestRedeployLastAppVersion_NoYaml_Errors(t *testing.T) {
	t.Parallel()

	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Sequence: 2},
		})
		// No WithAppVersionZeropsYaml, no WithAppVersionAppCode — both
		// cascade steps miss.

	_, err := RedeployLastAppVersion(context.Background(), client, "p-1", "api", "prod")
	if err == nil {
		t.Fatal("expected an error naming both yaml-source attempts, got nil")
	}
	if !strings.Contains(err.Error(), "ZEROPS_YAML") || !strings.Contains(err.Error(), "archive") {
		t.Errorf("error = %q, want it to name both the ZEROPS_YAML blob and the archive attempt", err.Error())
	}
	if len(client.CapturedRedeployAppVersion) != 0 {
		t.Errorf("RedeployAppVersion was called with no yaml resolved: %+v", client.CapturedRedeployAppVersion)
	}
}

// An appVersion with no stored zerops.yaml (an SSH push stores none) cannot
// be redeployed in place: the refusal is a coded "rebuild required" that names
// the rebuild, not an UNKNOWN error the agent retries.
func TestRedeployLastAppVersion_AVersionWithNoStoredYamlIsACodedRebuildRequired(t *testing.T) {
	t.Parallel()

	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("ACTIVE")}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "CLI", Sequence: 2},
		})

	_, err := RedeployLastAppVersion(context.Background(), client, "p-1", "api", "")

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a coded platform error", err)
	}
	if pe.Code != platform.ErrPrerequisiteMissing || !strings.Contains(pe.Message, "rebuild required") {
		t.Errorf("code %s message %q, want %s naming a rebuild", pe.Code, pe.Message, platform.ErrPrerequisiteMissing)
	}
	if !strings.Contains(pe.Suggestion, "zerops_deploy") || !strings.Contains(pe.Suggestion, "without appVersion") {
		t.Errorf("suggestion %q, want the rebuild command: zerops_deploy without appVersion", pe.Suggestion)
	}
}

// TestRedeployLastAppVersion_NewestStatus_Table pins which newest-appVersion
// statuses RedeployLastAppVersion will act on (docs/spec-workflows.md §8 R2 /
// §12.6 GF-8). Live-verified 2026-09-14: the platform 400s
// (`appVersionInvalidStatus`) a PUT /app-version/{id}/deploy against the
// CURRENTLY ACTIVE version — so ACTIVE is never a redeployable "newest"
// status here, unlike the pre-fix code that let it through. DEPLOY_FAILED
// (the R2 recovery case) still proceeds unchanged.
func TestRedeployLastAppVersion_NewestStatus_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        string
		wantProceeds  bool
		wantErrSubstr string
	}{
		{"deploy_failed_proceeds", platform.BuildStatusDeployFailed.String(), true, ""},
		{"active_refused", "ACTIVE", false, "ACTIVE"},
		{"building_refused", platform.BuildStatusBuilding.String(), false, platform.BuildStatusBuilding.String()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}}).
				WithServiceAppVersions("s1", []platform.AppVersionEvent{
					{ID: "av-2", ServiceStackID: "s1", Status: platform.ReadVersionStatus(tt.status), Source: "GIT", Sequence: 2},
				}).
				WithAppVersionZeropsYaml("av-2", "run:\n  start: npm start\n").
				WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy"}).
				WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy"})

			_, err := RedeployLastAppVersion(context.Background(), client, "p-1", "api", "prod")
			if tt.wantProceeds {
				if err != nil {
					t.Fatalf("RedeployLastAppVersion: %v", err)
				}
				if len(client.CapturedRedeployAppVersion) != 1 {
					t.Fatalf("CapturedRedeployAppVersion len = %d, want 1", len(client.CapturedRedeployAppVersion))
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error refusing the newest status, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Errorf("err = %q, want it to name the status %q", err.Error(), tt.wantErrSubstr)
			}
			if len(client.CapturedRedeployAppVersion) != 0 {
				t.Errorf("RedeployAppVersion must not be called when the newest status is refused: %+v", client.CapturedRedeployAppVersion)
			}
		})
	}
}

// TestRawZeropsYamlURL_Table pins the git-source → raw zerops.yaml URL
// mapping (yaml cascade step 3): the platform exposes only the repo URL and
// branch of a GIT appVersion, never its zerops.yaml or setup name.
func TestRawZeropsYamlURL_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, gitURL, branch, want string
		wantErr                    bool
	}{
		{"github", "https://github.com/zerops-recipe-apps/nodejs-hello-world-app", "main", "https://raw.githubusercontent.com/zerops-recipe-apps/nodejs-hello-world-app/main/zerops.yaml", false},
		{"github_dot_git", "https://github.com/org/repo.git", "dev", "https://raw.githubusercontent.com/org/repo/dev/zerops.yaml", false},
		{"github_empty_branch_defaults_main", "https://github.com/org/repo", "", "https://raw.githubusercontent.com/org/repo/main/zerops.yaml", false},
		{"gitlab", "https://gitlab.com/org/repo", "main", "https://gitlab.com/org/repo/-/raw/main/zerops.yaml", false},
		{"unknown_host", "https://bitbucket.org/org/repo", "main", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := rawZeropsYamlURL(tt.gitURL, tt.branch)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("url = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRedeployLastAppVersion_GitSourceFallback_SetupFromYaml pins cascade
// step 3 (raw zerops.yaml from publicGitSource when neither the ZEROPS_YAML
// blob nor the app-code archive carries it — live-verified 2026-09-14 on a
// buildFromGit DEPLOY_FAILED appVersion) and the setup resolution from that
// yaml when the caller passes none. rawGitYamlFetcher is a package var
// (not parallel-safe), restored via t.Cleanup.
func TestRedeployLastAppVersion_GitSourceFallback_SetupFromYaml(t *testing.T) {
	const wantURL = "https://raw.githubusercontent.com/zerops-recipe-apps/nodejs-hello-world-app/main/zerops.yaml"
	tests := []struct {
		name      string
		yaml      string
		setup     string
		wantSetup string
		wantErr   string
	}{
		{"single_setup", "zerops:\n  - setup: prod\n    run:\n      start: node dist/main.js\n", "", "prod", ""},
		{"setup_matching_hostname", "zerops:\n  - setup: dev\n    run:\n      start: a\n  - setup: api\n    run:\n      start: b\n", "", "api", ""},
		{"explicit_setup_wins", "zerops:\n  - setup: dev\n    run:\n      start: a\n  - setup: prod\n    run:\n      start: b\n", "prod", "prod", ""},
		{"ambiguous_lists_setups", "zerops:\n  - setup: dev\n    run:\n      start: a\n  - setup: prod\n    run:\n      start: b\n", "", "", "setup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := rawGitYamlFetcher
			rawGitYamlFetcher = func(_ context.Context, url string) (string, error) {
				if url != wantURL {
					t.Errorf("rawGitYamlFetcher got url %q, want %q", url, wantURL)
				}
				return tt.yaml, nil
			}
			t.Cleanup(func() { rawGitYamlFetcher = orig })

			client := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}}).
				WithServiceAppVersions("s1", []platform.AppVersionEvent{
					{ID: "av-3", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Sequence: 3,
						PublicGitSource: &platform.AppVersionGitSource{GitURL: "https://github.com/zerops-recipe-apps/nodejs-hello-world-app", BranchName: "main"}},
				}).
				WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy"}).
				WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy"})

			result, err := followed(client)(RedeployLastAppVersion(context.Background(), client, "p-1", "api", tt.setup))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "dev") || !strings.Contains(err.Error(), "prod") {
					t.Fatalf("err = %v, want one naming the setups and %q", err, tt.wantErr)
				}
				if len(client.CapturedRedeployAppVersion) != 0 {
					t.Fatalf("RedeployAppVersion must not be called on an ambiguous setup")
				}
				return
			}
			if err != nil {
				t.Fatalf("RedeployLastAppVersion: %v", err)
			}
			if !result.Status.Runs() {
				t.Errorf("Status = %q, want the version running", result.Status)
			}
			if len(client.CapturedRedeployAppVersion) != 1 {
				t.Fatalf("CapturedRedeployAppVersion len = %d, want 1", len(client.CapturedRedeployAppVersion))
			}
			got := client.CapturedRedeployAppVersion[0]
			if got.ZeropsYaml != tt.yaml {
				t.Errorf("ZeropsYaml = %q, want the raw git text", got.ZeropsYaml)
			}
			if got.Setup != tt.wantSetup {
				t.Errorf("Setup = %q, want %q", got.Setup, tt.wantSetup)
			}
		})
	}
}

// followed waits for the end of what a started re-activation answered.
func followed(client platform.Client) func(*Reactivation, error) (*platform.AppVersionEvent, error) {
	return func(put *Reactivation, err error) (*platform.AppVersionEvent, error) {
		if err != nil {
			return nil, err
		}
		version, _, err := put.Follow(context.Background(), client)
		return version, err
	}
}
