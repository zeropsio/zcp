package ops

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
)

// overlayGroup is branch feat of one application leasing webpool-3 and
// apipool-2, each with its stable number.
func overlayGroup() []LeaseTargetInfo {
	return []LeaseTargetInfo{
		{Alias: "webpool-3", Pool: "webpool", ContainerHostname: "node-id-3.runtime.webpool.zerops", Branch: "feat", StableNumber: 3},
		{Alias: "apipool-2", Pool: "apipool", ContainerHostname: "node-id-2.runtime.apipool.zerops", Branch: "feat", StableNumber: 2},
	}
}

// overlayFacts: web's stage serves HTTP on 80, api's on 8080; the api lease's
// Preview server listens on 3001, web's on 5173, each checkout's preview port
// base 8000; adminstage is a part the branch does not lease.
func overlayFacts() draftFacts {
	decl := func(pool string, port int) *devsup.Declaration {
		return &devsup.Declaration{Version: 1, PreviewPortBase: 8000, Servers: []devsup.Server{{Name: "dev", Port: port, Command: "run", Service: pool, Preview: true}}}
	}
	return draftFacts{
		parts:         map[string]string{"webpool": "webstage", "apipool": "apistage", "adminpool": "adminstage"},
		stagePorts:    map[string][]int{"webstage": {80}, "apistage": {8080}, "adminstage": {80}},
		subdomainHost: "abc1.prg1.zerops.app",
		declarations:  map[string]*devsup.Declaration{"webpool-3": decl("webpool", 5173), "apipool-2": decl("apipool", 3001)},
		previewURL: func(pool string, port int) string {
			return fmt.Sprintf("https://%s-abc1-%d.prg1.zerops.app", pool, port)
		},
	}
}

// WR-VALUES — A lease's overlay is each of its values pointing at a part its
// branch leases, wired in the form it was written: a host, a host and its
// stage port, a hostname reference and a public address move to that lease's
// container, Preview server port and preview URL; a value pointing at no part
// is not set.
// witness: internal/ops/lease_overlay.go | row.Ports[port] = preview.Port → row.Ports[port] = port
func TestLeaseOverlay_WRValues_EachValuePointingAtALeasedPartIsWiredInItsForm(t *testing.T) {
	t.Parallel()
	values := map[string]string{
		"API_HOST":   "apistage",
		"API_URL":    "http://apistage:8080/v1",
		"API_REF":    "${apistage_hostname}",
		"API_SUB":    "${apistage_zeropsSubdomain}",
		"PUBLIC_API": "https://apistage-${zeropsSubdomainHost}-8080.prg1.zerops.app/x",
		"CORS":       "https://webstage-abc1.prg1.zerops.app,https://other.example.com",
		"DB_URL":     "postgres://db:5432/app",
	}
	r := draftTableOf(overlayGroup(), overlayFacts()).reach(leaseValues{all: values}, "feat")
	want := map[string]string{
		"API_HOST":   "node-id-2.runtime.apipool.zerops",
		"API_URL":    "http://node-id-2.runtime.apipool.zerops:3001/v1",
		"API_REF":    "node-id-2.runtime.apipool.zerops",
		"API_SUB":    "https://apipool-abc1-8002.prg1.zerops.app",
		"PUBLIC_API": "https://apipool-abc1-8002.prg1.zerops.app/x",
		"CORS":       "https://webpool-abc1-8003.prg1.zerops.app,https://other.example.com",
	}
	if !maps.Equal(r.overlay, want) {
		t.Errorf("overlay = %v\nwant      %v", r.overlay, want)
	}
	if got := r.Set["PUBLIC_API"]; !slices.Equal(got, []PartReach{{Part: "apistage", At: "https://apipool-abc1-8002.prg1.zerops.app"}}) {
		t.Errorf("PUBLIC_API reaches %v, want apistage at the api lease's preview URL", got)
	}
	if len(r.LeftToContainerEnv) != 0 {
		t.Errorf("left to the container: %v, want none", r.LeftToContainerEnv)
	}
}

// WR-LEFTKEY — A value that points at a part the branch does not lease, or
// that still reads a reference only the platform resolves (a secret or a port
// of a part), is left to the container's own value and named, never set
// with a literal reference.
// witness: internal/ops/lease_overlay.go | case len(topology.FindEnvRefs(wired)) > 0: → case len(topology.FindEnvRefs(wired)) > 1:
func TestLeaseOverlay_WRLeftKey_AReferenceToAnyOtherKeyIsLeftToTheContainer(t *testing.T) {
	t.Parallel()
	values := map[string]string{
		"API_TOKEN": "${apistage_API_TOKEN}",
		"API_URL":   "http://${apistage_hostname}:${apistage_PORT}",
		"ADMIN":     "http://adminstage:80",
	}
	r := draftTableOf(overlayGroup(), overlayFacts()).reach(leaseValues{all: values}, "feat")
	if len(r.overlay) != 0 {
		t.Errorf("overlay = %v, want nothing set", r.overlay)
	}
	if !slices.Equal(r.LeftToContainerEnv, []string{"ADMIN", "API_URL"}) {
		t.Errorf("left to the container = %v, want ADMIN and API_URL (API_TOKEN points at no part)", r.LeftToContainerEnv)
	}
}

// zeropsYamlSSH answers a read of a checkout's zerops.yaml with body.
type zeropsYamlSSH struct{ body string }

func (s zeropsYamlSSH) ExecSSH(context.Context, string, string) ([]byte, error) {
	return []byte("@@zcp-file zerops.yaml\n" + s.body), nil
}

func (s zeropsYamlSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

func (s zeropsYamlSSH) ExecSSHBackground(ctx context.Context, host, command string, _ time.Duration) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// WR-SETUP — A lease's own values are the lists of the setup its pool
// deploys, its pair's PrimarySetupName, as a build reads a pool's values;
// the pool's hostname names the setup only where none is recorded.
// witness: internal/ops/lease_overlay.go | setup := o.poolParts.setup(lease.Pool) → setup := lease.Pool
func TestLeaseOverlay_WRSetup_ThePoolsDeployedSetupGivesItsValues(t *testing.T) {
	t.Parallel()
	// A pair migrated onto a pool keeps its dev setup's name, app.
	body := `zerops:
  - setup: app
    run:
      envVariables:
        API_URL: http://apistage:8080
  - setup: webpool
    run:
      envVariables:
        API_URL: http://elsewhere:8080
`
	o := overlayReads{ssh: zeropsYamlSSH{body: body}, poolParts: func() map[string]PoolServes {
		return map[string]PoolServes{"webpool": {Part: "webstage", Setup: "app"}}
	}}
	values, err := o.leaseValues(t.Context(), LeaseTargetInfo{Alias: "webpool-3", Pool: "webpool"})
	if err != nil {
		t.Fatal(err)
	}
	if got := values.all["API_URL"]; got != "http://apistage:8080" {
		t.Errorf("API_URL = %q, want the app setup's", got)
	}
}

// overlayParts is the parts of the wiring tests' pools.
func overlayParts() map[string]PoolServes {
	return poolServing(map[string]string{"hqpool": "hqstage", "webpool": "webstage", "apipool": "apistage"})
}

// poolServing is each pool's part with no setup recorded: each pool deploys
// the setup named after it.
func poolServing(parts map[string]string) map[string]PoolServes {
	out := map[string]PoolServes{}
	for pool, part := range parts {
		out[pool] = PoolServes{Part: part}
	}
	return out
}

// overlayClient answers the wiring tests' project: each pool (no deploy, so no
// variable the zerops.yaml owns) and each part's stage on its HTTP port.
func overlayClient() *platform.Mock {
	services := make([]platform.ServiceStack, 0, 2*len(overlayParts()))
	for pool, serves := range overlayParts() {
		stage := serves.Part
		services = append(services,
			platform.ServiceStack{ID: "svc-" + pool[:len(pool)-len("pool")], Name: pool, ProjectID: "p1",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
			platform.ServiceStack{ID: "stage-" + stage, Name: stage, ProjectID: "p1",
				Ports:                []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}})
	}
	return platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test", SubdomainHost: "abc1.prg1.zerops.app"}).
		WithServices(services)
}

// overlayYAML is a zerops.yaml whose pool setups each read the other parts by
// host: webpool reads hq's, api's and its own; hqpool reads web's.
const overlayYAML = `zerops:
  - setup: webpool
    run:
      envVariables:
        HQ_HOST: hqstage
        API_HOST: apistage
        SELF_HOST: webstage
  - setup: hqpool
    run:
      envVariables:
        WEB_HOST: webstage
`
