package ops

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/setup_containers.go | why += " " + text → why += ""
// witness: internal/ops/setup_containers.go | if text := strings.TrimSpace(item); text == "" || → if text := strings.TrimSpace(item); text == "" &&
// witness: internal/ops/setup_containers.go | strings.Cut(" "+m[1], " #") → strings.Cut(m[1], " #")
func TestSetupContainers_SCRead_TheSharedCases_ReadAsTheTableSays(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/setup_containers.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name    string   `json:"name"`
		File    []string `json:"file"`
		Setup   string   `json:"setup"`
		Said    bool     `json:"said"`
		One     bool     `json:"one"`
		Why     string   `json:"why"`
		Preview int      `json:"preview"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the table holds no case")
	}
	for _, tt := range cases {
		for ending, sep := range map[string]string{"LF": "\n", "CRLF": "\r\n"} {
			t.Run(tt.Name+"/"+ending, func(t *testing.T) {
				t.Parallel()
				body := strings.Join(tt.File, sep) + sep
				if got, want := SetupContainers(body, tt.Setup), (ContainersNote{Said: tt.Said, One: tt.One, Why: tt.Why}); got != want {
					t.Errorf("note %+v, want %+v", got, want)
				}
				if got := PreviewContainers(body, tt.Setup); got != tt.Preview {
					t.Errorf("a Preview runs %d containers, want %d", got, tt.Preview)
				}
			})
		}
	}
}

// witness: internal/ops/pool_template.go | stages[p.Part] = true → stages[p.Pool] = true
func TestSeedFiles_SCSeed_EveryPart_IsBornForSeveralAndItsPoolSaysNothing(t *testing.T) {
	t.Parallel()
	files, err := SeedFiles([]PoolPart{
		{Part: "app", Pool: "apppool", Stage: "appstage", DevType: "nodejs@24", StageType: "nodejs@24"},
		{Part: "api", Pool: "apipool", Stage: "apistage", DevType: "go@1", StageType: "go@1"},
	}, seedCatalog())
	if err != nil {
		t.Fatal(err)
	}
	body := files["zerops.yaml"]
	if setups := seedSetupsOf(t, files); len(setups) != 4 {
		t.Fatalf("the seed holds setups %v, want four", setups)
	}
	for setup, want := range map[string]ContainersNote{"app": {Said: true}, "api": {Said: true}, "apppool": {}, "apipool": {}} {
		if got := SetupContainers(body, setup); got != want {
			t.Errorf("setup %s: note %+v, want %+v in:\n%s", setup, got, want, body)
		}
	}
}

type notedSource struct{ yaml string }

func (s notedSource) Open(context.Context, string, string) (CommitSource, error) {
	return CommitSource{Archive: io.NopCloser(strings.NewReader("source")), ZeropsYaml: s.yaml}, nil
}

type countedClient struct {
	*platform.Mock
	asked []platform.AutoscalingParams
	built bool
}

func (c *countedClient) SetAutoscaling(ctx context.Context, id string, p platform.AutoscalingParams) (*platform.Process, error) {
	if !c.built {
		c.asked = append(c.asked, p)
	}
	return c.Mock.SetAutoscaling(ctx, id, p)
}

func (c *countedClient) BuildAndDeployAppVersion(ctx context.Context, id, config, setup string) (*platform.Process, error) {
	c.built = true
	return c.Mock.BuildAndDeployAppVersion(ctx, id, config, setup)
}

// witness: internal/ops/commit_deploy.go | if SetupContainers(opened.ZeropsYaml, req.Setup).One { → if SetupContainers(opened.ZeropsYaml, req.Setup).Said {
func TestCommitDeploy_SCHold_TheBuiltFilesNote_SetsTheContainersBeforeTheBuild(t *testing.T) {
	t.Parallel()
	const (
		several = "zerops:\n  # containers: several\n  - setup: app\n"
		one     = "zerops:\n  # containers: one, because it polls.\n  - setup: app\n"
		none    = "zerops:\n  - setup: app\n"
	)
	for _, tt := range []struct {
		name, yaml, serviceType string
		preview                 bool
		minNow, maxNow          int32
		want                    int32 // 0: nothing is sent
	}{
		{name: "a Preview turned to one", yaml: one, preview: true, minNow: 2, maxNow: 2, want: 1},
		{name: "a Preview turned to several", yaml: several, preview: true, minNow: 1, maxNow: 1, want: 2},
		{name: "a Preview without a note", yaml: none, preview: true, minNow: 2, maxNow: 2, want: 1},
		{name: "a Preview already there", yaml: several, preview: true, minNow: 2, maxNow: 2},
		{name: "a main's preview of one", yaml: one, minNow: 1, maxNow: 10, want: 1},
		{name: "a main's preview of several", yaml: several, minNow: 1, maxNow: 10},
		{name: "a main's preview without a note", yaml: none, minNow: 1, maxNow: 10},
		{name: "a pool", yaml: one, serviceType: "swarm@1", minNow: 1, maxNow: 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			serviceType := tt.serviceType
			if serviceType == "" {
				serviceType = "nodejs@24"
			}
			held := &platform.CustomAutoscaling{HorizontalMinCount: tt.minNow, HorizontalMaxCount: tt.maxNow, MinRAM: 4, MaxRAM: 8}
			client := &countedClient{Mock: platform.NewMock().WithService(&platform.ServiceStack{
				ID: "svc", ProjectID: "project", Name: "app", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: serviceType},
				CurrentAutoscaling:   held, CustomAutoscaling: held,
			})}
			req := CommitDeployRequest{ServiceID: "svc", Hostname: "app", Setup: "app", Repository: "app/code", Commit: "abc123"}
			var err error
			if tt.preview {
				_, _, err = PreparePreview(t.Context(), client, "project", notedSource{tt.yaml}, req, "", true)
			} else {
				_, err = CommitDeploy(t.Context(), client, notedSource{tt.yaml}, req)
			}
			if err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if tt.want == 0 {
				if len(client.asked) != 0 {
					t.Fatalf("sent %+v before the build, want nothing", client.asked)
				}
				return
			}
			if len(client.asked) != 1 {
				t.Fatalf("sent %d scalings before the build, want 1", len(client.asked))
			}
			sent := client.asked[0]
			if sent.HorizontalMinCount == nil || sent.HorizontalMaxCount == nil || *sent.HorizontalMinCount != tt.want || *sent.HorizontalMaxCount != tt.want {
				t.Errorf("sent %v to %v containers, want %d", sent.HorizontalMinCount, sent.HorizontalMaxCount, tt.want)
			}
			if sent.VerticalMinRAM == nil || *sent.VerticalMinRAM != 4 {
				t.Errorf("the memory the service had is not kept: %+v", sent)
			}
		})
	}
}
