package ops

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// A public repository's setup is told by the hostname, by being the only one,
// or by the service's type; a git host that did not answer is an error, never
// a repository without the file.
//
// witness: internal/ops/bundle/group.go | (version == "" || version == "latest" || version == liveVersion) → version == liveVersion
func TestReadPublicBuildSetup_EXPublicSetup_IsToldByNameNumberOrType(t *testing.T) {
	// non-parallel: the reader of public repositories is the package's.
	const two = "zerops:\n  - setup: prod\n    run:\n      base: static\n  - setup: dev\n    run:\n      base: nodejs@24\n      os: ubuntu\n"
	down := errors.New("raw git fetch: HTTP 502")
	tests := []struct {
		name, body, hostname, serviceType string
		yml                               bool
		err                               error
		want                              PublicBuildSetup
		wantErr                           bool
	}{
		{name: "named like the hostname", body: two, hostname: "prod", serviceType: "static"},
		{name: "the only one", body: "zerops:\n  - setup: app\n", hostname: "imgproxy", serviceType: "go@1", want: PublicBuildSetup{Name: "app"}},
		{name: "the only one of its type", body: two, hostname: "imgproxy", serviceType: "alpine/static@1.0", want: PublicBuildSetup{Name: "prod"}},
		{name: "the only one of its type, on its OS", body: two, hostname: "imgproxy", serviceType: "ubuntu/nodejs@24", want: PublicBuildSetup{Name: "dev"}},
		{name: "a zerops.yml", body: "zerops:\n  - setup: app\n", yml: true, hostname: "imgproxy", serviceType: "go@1", want: PublicBuildSetup{Name: "app"}},
		{name: "none of its type", body: two, hostname: "imgproxy", serviceType: "go@1", want: PublicBuildSetup{Unknown: []string{"prod", "dev"}}},
		{name: "no file there", err: fmt.Errorf("HTTP 404: %w", errRawYamlAbsent), hostname: "imgproxy", serviceType: "static", want: PublicBuildSetup{Unread: true}},
		{name: "no answer", err: down, hostname: "imgproxy", serviceType: "static", wantErr: true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reads := 0
			t.Cleanup(OverridePublicBuildYamlForTest(func(_ context.Context, rawURL string) (string, error) {
				if tt.yml && !strings.HasSuffix(rawURL, ".yml") {
					return "", errRawYamlAbsent
				}
				reads++
				return tt.body, tt.err
			}))
			shape := ServiceShape{PublicGitURL: "https://github.com/acme/tool", AppVersionID: fmt.Sprint("av-setup-", i)}
			for range 2 {
				got, err := ReadPublicBuildSetup(t.Context(), shape, tt.hostname, tt.serviceType)
				if (err != nil) != tt.wantErr || !reflect.DeepEqual(got, tt.want) {
					t.Errorf("setup = %+v, %v, want %+v, an error %v", got, err, tt.want, tt.wantErr)
				}
			}
			if want := map[bool]int{true: 1, false: 2}[tt.err == nil]; reads < want || tt.err == nil && reads != want {
				t.Errorf("%d reads of one version's file, want %d", reads, want)
			}
		})
	}
}
