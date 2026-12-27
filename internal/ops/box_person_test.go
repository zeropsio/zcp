package ops

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/box.go | r.Status = BoxSetupNeedsPerson → r.Status = BoxSetupFailed
// witness: internal/ops/box.go | errors.As(err, &pe) && pe.APICode == boxAPICodeNotInSudo → errors.As(err, &pe) && pe.APICode == boxAPICodeNotFound
func TestBoxSetup_BXPerson_NamesThePersonsSteps(t *testing.T) {
	t.Parallel()
	const open = "https://box.zerops.io/workspace/" + testBoxID
	tests := []struct {
		name   string
		access bool
		env    string
		want   []string
	}{
		{"public address known", true, "https://box1-9107-8080.prg1.zerops.app\nhttps://" + testBoxIngress,
			[]string{open, "password", "Pull the default image", "Add a domain", testBoxIngress, "form dash"}},
		{"public address not written yet", true, "",
			[]string{open, "Pull the default image", "zerops_box action=status serviceHostname=box1", "form dash"}},
		{"public access off", false, "",
			[]string{open, "Pull the default image", "zerops_subdomain action=enable serviceHostname=box1", "form dash"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := testBoxService()
			svc.SubdomainAccess = tt.access
			mock := testBoxMock(svc).
				WithServiceEnv(testBoxID, []platform.ServiceEnvVar{{Key: "zeropsSubdomain", Content: tt.env}}).
				WithError("MintBoxAccess", &platform.PlatformError{Code: platform.ErrPermissionDenied, APICode: "notInSudoMode",
					Message: "Re-authentication via password or any 2FA method is required to perform this action."})
			fake := &fakeBox{}
			setup, err := testBoxSetup(t, testBoxDeps(mock, fake), testBoxHost)
			if err != nil {
				t.Fatalf("BoxSetup: %v", err)
			}
			if setup.Status != BoxSetupNeedsPerson {
				t.Errorf("status = %s, want %s", setup.Status, BoxSetupNeedsPerson)
			}
			status, err := BoxStatus(context.Background(), testBoxDeps(mock, fake), testBoxHost)
			if err != nil {
				t.Fatalf("BoxStatus: %v", err)
			}
			for tool, result := range map[string]any{"setup": setup, "status": status} {
				b, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				text := strings.ReplaceAll(string(b), `\"`, `"`)
				for _, want := range append(tt.want, "signed-in person", "everything else in the project stands", "Do not ask them for another token") {
					if !strings.Contains(text, want) {
						t.Errorf("%s does not say %q: %s", tool, want, text)
					}
				}
				for _, not := range []string{"ZCP_API_KEY", "sudo: true"} {
					if strings.Contains(text, not) {
						t.Errorf("%s asks for a key in sudo mode (%q): %s", tool, not, text)
					}
				}
			}
			if n := len(fake.callList()); n != 2 {
				t.Errorf("the workspace was asked %d times, want once per call", n)
			}
		})
	}
}
