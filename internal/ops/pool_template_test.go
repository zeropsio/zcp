package ops

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// seedSetupsOf decodes the seed's zerops.yaml into its setups by name.
func seedSetupsOf(t *testing.T, files map[string]string) map[string]seedSetup {
	t.Helper()
	var doc seedDoc
	if err := yaml.Unmarshal([]byte(files["zerops.yaml"]), &doc); err != nil {
		t.Fatalf("seed zerops.yaml does not decode: %v", err)
	}
	setups := map[string]seedSetup{}
	for _, s := range doc.Zerops {
		setups[s.Setup] = s
	}
	return setups
}

// seedCatalog is the literal catalog used by the seed's decision cases.
func seedCatalog() *schema.Schemas {
	return &schema.Schemas{ZeropsYml: &schema.ZeropsYmlSchema{
		BuildBases: []string{"alpine/nodejs@9", "alpine/nodejs@22", "alpine/nodejs@24", "alpine/nodejs@latest", "ubuntu/nodejs@24", "alpine/php@8.3", "alpine/php@8.4", "ubuntu/php@8.4", "alpine/php@latest", "go@1"},
		RunBases:   []string{"alpine/nodejs@22", "alpine/nodejs@24", "ubuntu/nodejs@24", "go@1", "static", "alpine/static@1.0", "ubuntu/static", "alpine/nginx@1.22", "alpine/php-nginx@8.4", "alpine/php-nginx@8.4+1.22", "ubuntu/php-apache@8.4", "alpine/php-apache@latest", "alpine/php-nginx@8.5"},
	}}
}

// witness: internal/ops/pool_template.go | bases.poolRun = base → bases.poolRun = typ
func TestPoolTemplate_PTSeedBases_EachTypeTakesItsTablesBases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		typ, build, poolRun, stageRun string
		field, missing                string
	}{
		{typ: "alpine/static@1.0", build: "alpine/nodejs@24", poolRun: "alpine/nodejs@24", stageRun: "alpine/static@1.0"},
		{typ: "static", build: "nodejs@24", poolRun: "nodejs@24", stageRun: "static"},
		{typ: "ubuntu/static", build: "ubuntu/nodejs@24", poolRun: "ubuntu/nodejs@24", stageRun: "ubuntu/static"},
		{typ: "alpine/nginx@1.22", build: "alpine/nodejs@24", poolRun: "alpine/nodejs@24", stageRun: "alpine/nginx@1.22"},
		{typ: "php-nginx@8.4", build: "php@8.4", poolRun: "php-nginx@8.4", stageRun: "php-nginx@8.4"},
		{typ: "alpine/php-nginx@8.4+1.22", build: "alpine/php@8.4", poolRun: "alpine/php-nginx@8.4+1.22", stageRun: "alpine/php-nginx@8.4+1.22"},
		{typ: "ubuntu/php-apache@8.4", build: "ubuntu/php@8.4", poolRun: "ubuntu/php-apache@8.4", stageRun: "ubuntu/php-apache@8.4"},
		{typ: "alpine/php-apache@latest", build: "alpine/php@latest", poolRun: "alpine/php-apache@latest", stageRun: "alpine/php-apache@latest"},
		{typ: "go@1", build: "go@1", poolRun: "go@1", stageRun: "go@1"},
		{typ: "nodejs@24", build: "nodejs@24", poolRun: "nodejs@24", stageRun: "nodejs@24"},
		{typ: "alpine/php-nginx@8.5", field: "build.base", missing: "alpine/php@8.5"},
		{typ: "rust@1", field: "build.base", missing: "rust@1"},
		{typ: "nodejs@9", field: "run.base", missing: "nodejs@9"},
		{typ: "php-nginx", field: "build.base"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			t.Parallel()
			files, err := SeedFiles([]PoolPart{{Part: "app", Pool: "apppool", Stage: "appstage", DevType: tc.typ, StageType: tc.typ}}, seedCatalog())
			if tc.field != "" {
				var baseErr *SeedBaseError
				if !errors.As(err, &baseErr) {
					t.Fatalf("SeedFiles error = %v, want SeedBaseError", err)
				}
				if baseErr.Part != "app" || baseErr.Type != tc.typ || baseErr.Field != tc.field || baseErr.Base != tc.missing || len(files) != 0 {
					t.Errorf("error = %+v, files = %v; want app, %q, %q, %q and no files", baseErr, files, tc.typ, tc.field, tc.missing)
				}
				return
			}
			if err != nil {
				t.Fatalf("SeedFiles: %v", err)
			}
			setups := seedSetupsOf(t, files)
			pool, stage := setups["apppool"], setups["app"]
			if pool.Build.Base != tc.build || pool.Run.Base != tc.poolRun || stage.Build.Base != tc.build || stage.Run.Base != tc.stageRun {
				t.Errorf("bases = (%q, %q, %q, %q), want (%q, %q, %q, %q)", pool.Build.Base, pool.Run.Base, stage.Build.Base, stage.Run.Base, tc.build, tc.poolRun, tc.build, tc.stageRun)
			}
		})
	}
	noConcrete := &schema.Schemas{ZeropsYml: &schema.ZeropsYmlSchema{BuildBases: []string{"nodejs@latest"}, RunBases: []string{"static"}}}
	files, err := SeedFiles([]PoolPart{{Part: "web", Pool: "webpool", DevType: "static", StageType: "static"}}, noConcrete)
	var baseErr *SeedBaseError
	if !errors.As(err, &baseErr) || baseErr.Part != "web" || baseErr.Field != "build.base" || baseErr.Base != "" || len(files) != 0 {
		t.Errorf("no concrete Node.js: files = %v, error = %v", files, err)
	}
}

// witness: internal/ops/pool_template.go | bases.build = phpBase → bases.build = typ + phpBase[:0]
func TestPoolTemplate_PTSeedWeb_EveryWebServerTypeZeropsOffers(t *testing.T) {
	t.Parallel()
	catalog := schema.Embedded()
	if catalog == nil || catalog.ImportYml == nil {
		t.Fatal("embedded import catalog missing")
	}
	count := 0
	for _, typ := range catalog.ImportYml.ServiceTypes {
		class := topology.RuntimeClassFor(typ)
		if class != topology.RuntimeStatic && class != topology.RuntimeImplicitWeb {
			continue
		}
		count++
		files, err := SeedFiles([]PoolPart{{Part: "web", Pool: "webpool", DevType: typ, StageType: typ}}, catalog)
		if err != nil {
			t.Errorf("type %q: %v", typ, err)
			continue
		}
		for _, setup := range seedSetupsOf(t, files) {
			if !catalog.HasBuildBase(setup.Build.Base) || !catalog.HasRunBase(setup.Run.Base) {
				t.Errorf("type %q setup %q: unlisted build %q or run %q", typ, setup.Setup, setup.Build.Base, setup.Run.Base)
			}
		}
	}
	if count == 0 {
		t.Error("embedded catalog contains no web-server type")
	}
}

// PT-SEED-POOL — A seed gives each part a pool setup named after its pool
// that builds and runs on the part's toolchain and starts `zcp-devsup run`,
// with no download.
// witness: internal/ops/pool_template.go | Base:  bases.poolRun, → Base:  "swarm@1",
func TestPoolTemplate_PTSeedPool_PoolSetupOnPartTypeUnderSupervisor(t *testing.T) {
	t.Parallel()
	files, err := SeedFiles([]PoolPart{{Part: "app", Pool: "apppool", Stage: "appstage", DevType: "nodejs@22", StageType: "nodejs@22"}}, seedCatalog())
	if err != nil {
		t.Fatalf("SeedFiles: %v", err)
	}
	pool, ok := seedSetupsOf(t, files)["apppool"]
	if !ok {
		t.Fatalf("seed has no setup %q:\n%s", "apppool", files["zerops.yaml"])
	}
	if pool.Build.Base != "nodejs@22" || pool.Run.Base != "nodejs@22" {
		t.Errorf("pool setup bases = build %q, run %q, want nodejs@22 for both", pool.Build.Base, pool.Run.Base)
	}
	if pool.Run.Start != "zcp-devsup run" {
		t.Errorf("pool setup run.start = %q, want %q", pool.Run.Start, "zcp-devsup run")
	}
	if len(pool.Run.PrepareCommands) != 0 {
		t.Errorf("pool setup prepareCommands = %q, want none", pool.Run.PrepareCommands)
	}
}

// PT-SEED-PORTS — A seed's pool setup declares exactly the ports
// previewPortBase + 1 … previewPortBase + maxContainers, each with
// httpSupport.
// witness: internal/ops/pool_template.go | for port := previewPortBase + 1; → for port := previewPortBase;
func TestPoolTemplate_PTSeedPorts_ExactlyOnePreviewPortPerContainer(t *testing.T) {
	t.Parallel()
	files, err := SeedFiles([]PoolPart{{Part: "app", Pool: "apppool", Stage: "appstage", DevType: "nodejs@22", StageType: "nodejs@22", MaxContainers: 5}}, seedCatalog())
	if err != nil {
		t.Fatalf("SeedFiles: %v", err)
	}
	pool := seedSetupsOf(t, files)["apppool"]
	want := []seedPort{
		{Port: 4001, HTTPSupport: true}, {Port: 4002, HTTPSupport: true}, {Port: 4003, HTTPSupport: true},
		{Port: 4004, HTTPSupport: true}, {Port: 4005, HTTPSupport: true},
	}
	if !slices.Equal(pool.Run.Ports, want) {
		t.Errorf("pool setup run.ports = %v, want %v", pool.Run.Ports, want)
	}
}

// witness: internal/ops/pool_template.go | if topology.RuntimeClassFor(p.DevType) == topology.RuntimeStatic { → if topology.RuntimeClassFor(p.DevType) != topology.RuntimeStatic {
func TestPoolTemplate_PTSeedPreview_StaticPoolsGetPreviewServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		parts []PoolPart
		want  []devsup.Server
	}{
		{
			name:  "static",
			parts: []PoolPart{{Part: "web", Pool: "webpool", DevType: "static", StageType: "static"}},
			want:  []devsup.Server{{Name: "webpool", Service: "webpool", Port: 3999, Cwd: ".", Preview: true, Command: "npx --yes node-http-server@9.0.2 --port 3999"}},
		},
		{
			name:  "node unchanged",
			parts: []PoolPart{{Part: "api", Pool: "apipool", DevType: "nodejs@22", StageType: "nodejs@22"}},
			want:  []devsup.Server{},
		},
		{
			name:  "mixed parts",
			parts: []PoolPart{{Part: "web", Pool: "webpool", DevType: "static", StageType: "static"}, {Part: "api", Pool: "apipool", DevType: "nodejs@22", StageType: "nodejs@22"}, {Part: "docs", Pool: "docspool", DevType: "alpine/nginx@1.22", StageType: "alpine/nginx@1.22"}},
			want: []devsup.Server{
				{Name: "webpool", Service: "webpool", Port: 3999, Cwd: ".", Preview: true, Command: "npx --yes node-http-server@9.0.2 --port 3999"},
				{Name: "docspool", Service: "docspool", Port: 3998, Cwd: ".", Preview: true, Command: "npx --yes node-http-server@9.0.2 --port 3998"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files, err := SeedFiles(tc.parts, seedCatalog())
			if err != nil {
				t.Fatalf("SeedFiles: %v", err)
			}
			decl, err := devsup.ParseDeclaration([]byte(files[devsup.DeclarationPath]))
			if err != nil {
				t.Fatalf("parse seed declaration: %v", err)
			}
			if !slices.Equal(decl.Servers, tc.want) {
				t.Errorf("servers = %+v, want %+v", decl.Servers, tc.want)
			}
		})
	}
}

// PT-SEED-STAGE — A seed gives each part a stage setup named after the part
// that builds and deploys one placeholder page, never the checkout, on the
// resolved stage type, with the idle start for a runtime that takes a start
// command and none for a static one.
// witness: internal/ops/pool_template.go | if topology.RuntimeClassFor(p.StageType) == topology.RuntimeDynamic { → if topology.RuntimeClassFor(p.StageType) != topology.RuntimeDynamic {
// witness: internal/ops/pool_template.go | Run: seedRun{Base: p.StageType}, → Run: seedRun{Base: p.DevType},
// witness: internal/ops/pool_template.go | DeployFiles: stagePlaceholderDir + "/~", → DeployFiles: "./",
// witness: internal/ops/pool_template.go | Cache:       true, → Cache:       false,
func TestPoolTemplate_PTSeedStage_StageSetupDeploysAPlaceholderNotTheCheckout(t *testing.T) {
	t.Parallel()
	files, err := SeedFiles([]PoolPart{
		{Part: "api", Pool: "apipool", Stage: "apistage", DevType: "nodejs@22", StageType: "nodejs@22"},
		{Part: "web", Pool: "webpool", Stage: "webstage", DevType: "static", StageType: "static"},
		{Part: "site", Pool: "sitepool", Stage: "sitestage", DevType: "nodejs@22", StageType: "static"},
		{Part: "shop", Pool: "shoppool", Stage: "shopstage", DevType: "php-nginx@8.4", StageType: "php-nginx@8.4"},
	}, seedCatalog())
	if err != nil {
		t.Fatalf("SeedFiles: %v", err)
	}
	setups := seedSetupsOf(t, files)
	if !strings.Contains(files["zerops.yaml"], "cache: true # Keep: ") {
		t.Errorf("no stage setup says why it keeps its build container:\n%s", files["zerops.yaml"])
	}
	const deployed, page = ".zcp/stage-placeholder/~", "> .zcp/stage-placeholder/index.html"
	for _, tc := range []struct{ part, build, run, start string }{
		{part: "api", build: "nodejs@22", run: "nodejs@22", start: "zsc noop --silent"},
		{part: "web", build: "nodejs@24", run: "static", start: ""},
		{part: "site", build: "nodejs@22", run: "static", start: ""},
		{part: "shop", build: "php@8.4", run: "php-nginx@8.4", start: ""},
	} {
		stage, ok := setups[tc.part]
		if !ok {
			t.Fatalf("seed has no stage setup %q:\n%s", tc.part, files["zerops.yaml"])
		}
		if stage.Build.Base != tc.build || stage.Run.Base != tc.run {
			t.Errorf("stage %q = build %q, run %q; want %q, %q", tc.part, stage.Build.Base, stage.Run.Base, tc.build, tc.run)
		}
		if stage.Build.DeployFiles != deployed || len(stage.Build.BuildCommands) != 1 || !strings.HasSuffix(stage.Build.BuildCommands[0], page) {
			t.Errorf("stage %q deploys %q built by %q; want only the placeholder page, %q written by its build", tc.part, stage.Build.DeployFiles, stage.Build.BuildCommands, deployed)
		}
		if !stage.Build.Cache {
			t.Errorf("stage %q does not keep its build container:\n%s", tc.part, files["zerops.yaml"])
		}
		if stage.Run.Start != tc.start {
			t.Errorf("stage %q run.start = %q, want %q", tc.part, stage.Run.Start, tc.start)
		}
	}
}

// PT-CHECK-MISSING — A main holding code without the parts' setups is
// refused naming each part's missing pool setup, each missing stage setup and
// the missing dev-server declaration.
// witness: internal/ops/pool_template.go | if doc.FindEntry(p.Part) == nil { → if doc.FindEntry(p.Part) != nil {
func TestPoolTemplate_PTCheckMissing_CodeWithoutSetups_NamesEachGap(t *testing.T) {
	t.Parallel()
	const code = "zerops:\n  - setup: prod\n    build:\n      base: nodejs@22\n    run:\n      base: nodejs@22\n      start: node server.js\n"
	lacks := CheckPoolSetups(code, "", []PoolPart{
		{Part: "api", Pool: "apipool", Stage: "apistage"},
		{Part: "web", Pool: "webpool", Stage: "webstage"},
	}).All()
	for _, name := range []string{`"apipool"`, `"api"`, `"webpool"`, `"web"`, devsup.DeclarationPath} {
		if !slices.ContainsFunc(lacks, func(line string) bool { return strings.Contains(line, name) }) {
			t.Errorf("no gap names %s; gaps:\n%s", name, strings.Join(lacks, "\n"))
		}
	}
}

// PT-CHECK-SEED — The seed's own two files pass the setup check, so a plan
// sent again on a seeded main writes nothing and is never refused.
// witness: internal/ops/pool_template.go | PreviewPortBase: SeedPreviewPortBase, → PreviewPortBase: 0,
func TestPoolTemplate_PTCheckSeed_SeedPassesTheCheck(t *testing.T) {
	t.Parallel()
	parts := []PoolPart{
		{Part: "api", Pool: "apipool", Stage: "apistage", DevType: "nodejs@22", StageType: "nodejs@22", MaxContainers: 4},
		{Part: "web", Pool: "webpool", Stage: "webstage", DevType: "static", StageType: "static"},
	}
	files, err := SeedFiles(parts, seedCatalog())
	if err != nil {
		t.Fatalf("SeedFiles: %v", err)
	}
	if len(files) != 2 {
		t.Errorf("seed files = %d, want 2 (zerops.yaml and %s)", len(files), devsup.DeclarationPath)
	}
	if lacks := CheckPoolSetups(files["zerops.yaml"], files[devsup.DeclarationPath], parts).All(); len(lacks) != 0 {
		t.Errorf("the seed lacks:\n%s", strings.Join(lacks, "\n"))
	}
}

// webPoolYAML is a main's zerops.yaml that holds the part web's stage setup
// and its pool setup with ports, the text of its run.ports items.
func webPoolYAML(ports string) string {
	return "zerops:\n  - setup: web\n    run:\n      base: nodejs@22\n  - setup: webpool\n    run:\n      base: nodejs@22\n      ports: [" + ports + "]\n      start: " + DevsupStart + "\n"
}

const webPoolDeclaration = `{"version": 1, "previewPortBase": 4000, "servers": []}`

var webPoolPart = PoolPart{Part: "web", Pool: "webpool", Stage: "webstage"}

// PT-PORTS — A pool setup runs a pool of as many containers as it opens
// preview ports, and lacks one only when its first is missing or a declared
// one has no httpSupport.
// witness: internal/ops/pool_preview_ports.go | broken := setupPreviewPorts(entry, base) == 0 → broken := setupPreviewPorts(entry, base) < maxContainers
// witness: internal/ops/pool_preview_ports.go | broken = broken || !withHTTP && port > base → broken = broken || withHTTP && port > base
// witness: internal/ops/pool_preview_ports.go | withHTTP[base+opens+1] { → withHTTP[base+opens] {
func TestPoolTemplate_PTPorts_ThePoolIsAsLargeAsItsPreviewPorts(t *testing.T) {
	t.Parallel()
	const p1, p2, p3 = "{port: 4001, httpSupport: true}", "{port: 4002, httpSupport: true}", "{port: 4003, httpSupport: true}"
	for _, tt := range []struct {
		name, ports string
		opens       int
		gap         string // what the pool's gap names; "" for none
	}{
		{"three of the ten a pool can hold", p1 + ", " + p2 + ", " + p3, 3, ""},
		{"one", p1, 1, ""},
		{"a port of its own beside them", "{port: 3000}, " + p1 + ", " + p2, 2, ""},
		{"none", "", 0, "4001"},
		{"the first missing", p2 + ", " + p3, 0, "4001"},
		{"one without httpSupport", p1 + ", {port: 4002}, " + p3, 1, "4002 without httpSupport"},
	} {
		body := webPoolYAML(tt.ports)
		if got := SetupPreviewPorts(body, webPoolDeclaration, "webpool"); got != tt.opens {
			t.Errorf("%s: %d containers have a preview port, want %d", tt.name, got, tt.opens)
		}
		gaps := strings.Join(CheckPoolSetups(body, webPoolDeclaration, []PoolPart{webPoolPart}).All(), " ")
		if (gaps == "") != (tt.gap == "") || !strings.Contains(gaps, tt.gap) {
			t.Errorf("%s: gaps = %q, want %q named", tt.name, gaps, tt.gap)
		}
	}
}

// PT-APART — What main lacks for a part's pool is never held against its
// stage, nor the reverse; a zerops.yaml that is missing or does not parse is
// held against both.
// witness: internal/ops/pool_template.go | gaps.Stage = append(gaps.Stage, fmt.Sprintf( → gaps.Pool = append(gaps.Pool, fmt.Sprintf(
// witness: internal/ops/pool_template.go | append(gaps.Pool, whole), append(gaps.Stage, whole) → append(gaps.Pool, whole), gaps.Stage
func TestPoolTemplate_PTApart_EachServiceNeedsItsOwnSetupAlone(t *testing.T) {
	t.Parallel()
	const port = "{port: 4001, httpSupport: true}"
	for _, tt := range []struct {
		name, body, declaration string
		pool, stage             bool
	}{
		{"both setups", webPoolYAML(port), webPoolDeclaration, false, false},
		{"a pool setup without ports", webPoolYAML(""), webPoolDeclaration, true, false},
		{"no declaration", webPoolYAML(port), "", true, false},
		{"no stage setup", strings.Replace(webPoolYAML(port), "setup: web\n", "setup: other\n", 1), webPoolDeclaration, false, true},
		{"no zerops.yaml", "", webPoolDeclaration, true, true},
		{"a zerops.yaml that does not parse", "zerops: [", webPoolDeclaration, true, true},
	} {
		gaps := CheckPoolSetups(tt.body, tt.declaration, []PoolPart{webPoolPart})
		if (len(gaps.Pool) > 0) != tt.pool || (len(gaps.Stage) > 0) != tt.stage {
			t.Errorf("%s: gaps = %+v, want one of the pool %t, of the stage %t", tt.name, gaps, tt.pool, tt.stage)
		}
	}
}

// PT-FIT — A pool with no build is held at the preview ports its setup opens
// and never raised to them; a built one keeps its maximum.
// witness: internal/ops/pool_preview_ports.go | if opens <= 0 || pool.HasDeployedCode() || → if opens <= 0 ||
// witness: internal/ops/pool_preview_ports.go | PoolMaxContainers(*pool, devsup.PoolContainerCeiling) <= opens { → PoolMaxContainers(*pool, devsup.PoolContainerCeiling) == opens {
func TestPoolTemplate_PTFit_ANewPoolIsHeldAtItsPreviewPorts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		built bool
		most  int32
		opens int
		want  int32 // 0: nothing is sent
	}{
		{name: "ten containers, three ports", most: 10, opens: 3, want: 3},
		{name: "as many ports as containers", most: 3, opens: 3},
		{name: "more ports than containers", most: 3, opens: 10},
		{name: "ports not read", most: 10},
		{name: "a built pool, whose containers may be leased", built: true, most: 10, opens: 3},
	} {
		pool := &platform.ServiceStack{ID: "svc-pool", Name: "webpool", CustomAutoscaling: &platform.CustomAutoscaling{HorizontalMaxCount: tt.most, MinRAM: 4}}
		if tt.built {
			pool.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v1", Built: true}
		}
		client := &countedClient{Mock: platform.NewMock().WithService(pool)}
		if err := FitPoolToPorts(t.Context(), client, "svc-pool", tt.opens); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		var sent int32
		for _, asked := range client.asked {
			sent = *asked.HorizontalMaxCount
			if asked.VerticalMinRAM == nil || *asked.VerticalMinRAM != 4 {
				t.Errorf("%s: the pool's memory is not kept: %+v", tt.name, asked)
			}
		}
		if sent != tt.want {
			t.Errorf("%s: held at %d, want %d", tt.name, sent, tt.want)
		}
	}
}

// PT-SEED-UNBORN — A repository with no main is never seeded and a main
// holding a file is never written: only HQ's own empty first commit takes
// the seed.
// witness: internal/ops/pool_template.go | case !found: → case found:
func TestPoolTemplate_PTSeedUnborn_OnlyHQsEmptyFirstCommitIsSeeded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		found bool
		paths []string
		want  SeedMain
	}{
		{"no main", false, nil, SeedMainUnborn},
		{"HQ's empty first commit", true, nil, SeedMainEmpty},
		{"main holding code", true, []string{"index.js"}, SeedMainWritten},
	}
	for _, tt := range tests {
		if got := SeedMainOf(tt.found, tt.paths); got != tt.want {
			t.Errorf("%s: SeedMainOf = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// seedFileSet is a seed's files by path: the paths are what SeedOnto reads.
var seedFileSet = map[string]string{"zerops.yaml": "zerops: []\n", ".zcp/dev-servers.json": "{}\n"}

// PT-SEED-FOREIGN — The seed is written only onto a change opened for it:
// another open change HQ hands back, or a seed change whose head holds other
// files, is refused and written nothing.
// witness: internal/ops/pool_template.go | case !c.Created && c.Title != SeedTitle: → case !c.Created && c.Title == SeedTitle:
func TestPoolTemplate_PTSeedForeign_AnotherChangeIsWrittenNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change SeedChange
	}{
		{"the Mate's default change, nothing pushed yet", SeedChange{Title: "Mate change"}},
		{"the Mate's change of code", SeedChange{Title: "Add the API", HeadFound: true, HeadTree: "t-code", HeadPaths: []string{"index.js", "zerops.yaml"}}},
		{"a seed change a push added code to", SeedChange{Title: SeedTitle, HeadFound: true, HeadTree: "t-more", HeadPaths: []string{".zcp/dev-servers.json", "index.js", "zerops.yaml"}}},
	}
	for _, tt := range tests {
		if got := SeedOnto(tt.change, "t-seed", seedFileSet); got != SeedWriteRefused {
			t.Errorf("%s: SeedOnto = %d, want SeedWriteRefused (%d)", tt.name, got, SeedWriteRefused)
		}
	}
}

// PT-SEED-RESENT — A plan sent again after a stop reuses its open seed
// change: a head that is the seed already is written nothing, a head holding
// the seed's files with other content gets one commit on it.
// witness: internal/ops/pool_template.go | case c.HeadTree == seedTree: → case c.HeadTree != seedTree:
func TestPoolTemplate_PTSeedResent_OwnOpenChangeIsReused(t *testing.T) {
	t.Parallel()
	seedPaths := []string{".zcp/dev-servers.json", "zerops.yaml"}
	tests := []struct {
		name   string
		change SeedChange
		want   SeedWrite
	}{
		{"opened now", SeedChange{Created: true, Title: SeedTitle}, SeedWriteRoot},
		{"own change, nothing pushed before the stop", SeedChange{Title: SeedTitle}, SeedWriteRoot},
		{"own change, the seed pushed before the stop", SeedChange{Title: SeedTitle, HeadFound: true, HeadTree: "t-seed", HeadPaths: seedPaths}, SeedWriteNothing},
		{"own change, an older template's seed", SeedChange{Title: SeedTitle, HeadFound: true, HeadTree: "t-older", HeadPaths: seedPaths}, SeedWriteOnHead},
	}
	for _, tt := range tests {
		if got := SeedOnto(tt.change, "t-seed", seedFileSet); got != tt.want {
			t.Errorf("%s: SeedOnto = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// PT-SEED-ORPHAN — A seed change HQ did not land is closed once main was
// written by another, and left as it is when main holds the seed's landing.
// witness: internal/ops/pool_template.go | return mainWritten && !seedOnMain → return mainWritten
func TestPoolTemplate_PTSeedOrphan_ClosedOnlyWhenAnotherWroteMain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                    string
		mainWritten, seedOnMain bool
		want                    bool
	}{
		{"another wrote main", true, false, true},
		{"Core landed the seed, its answer lost", true, true, false},
		{"main still empty", false, false, false},
	}
	for _, tt := range tests {
		if got := SeedOrphaned(tt.mainWritten, tt.seedOnMain); got != tt.want {
			t.Errorf("%s: SeedOrphaned = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// PT-SEED-LEFT-OPEN — A plan sent again onto a main another wrote closes the
// seed change an earlier run left open, and closes no other change.
// witness: internal/ops/pool_template.go | return state == hq.ChangeOpen && title == SeedTitle → return state == hq.ChangeOpen || title == SeedTitle
func TestPoolTemplate_PTSeedLeftOpen_ClosedOnAMainAnotherWrote(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		title, state string
		onMain       bool
		want         bool
	}{
		{"the seed change left open, main written by a person's change", SeedTitle, hq.ChangeOpen, false, true},
		{"the Mate's open change of code", "Add the API", hq.ChangeOpen, false, false},
		{"the seed change merged", SeedTitle, hq.ChangeMerged, true, false},
		{"the seed change closed", SeedTitle, hq.ChangeClosed, false, false},
	}
	for _, tt := range tests {
		if got := SeedLeftOpen(tt.title, tt.state) && SeedOrphaned(true, tt.onMain); got != tt.want {
			t.Errorf("%s: closed = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// PT-SEED-LANDED-BENEATH — Closing a seed change HQ answers no longer open
// (landed beneath a change on top of it, or closed meanwhile) settles the
// seed; any other answer fails the plan.
// witness: internal/ops/pool_template.go | refused.Reason == "change_not_open" → refused.Reason == "change_not_found"
func TestPoolTemplate_PTSeedLandedBeneath_NotOpenIsSettled(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"closed now", nil, true},
		{"merged beneath a later change", fmt.Errorf("close: %w", &hq.RefusedError{Status: http.StatusConflict, Code: "conflict", Reason: "change_not_open"}), true},
		{"not the Mate's own", &hq.RefusedError{Status: http.StatusForbidden, Code: "forbidden"}, false},
		{"HQ did not answer", errors.New("connection reset"), false},
	}
	for _, tt := range tests {
		if got := SeedCloseDone(tt.err); got != tt.want {
			t.Errorf("%s: SeedCloseDone = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// PT-SEED-SERVES — A stage setup is told from the template's own placeholder:
// the seed's stage setup, however the file writes its folder, builds no part,
// and a person's setup does; a file without the setup builds none.
// witness: internal/ops/pool_template.go | return strings.HasPrefix(strings.TrimPrefix(f, "./"), stagePlaceholderDir) → return strings.HasPrefix(f, "nowhere")
func TestPoolTemplate_PTSeedServes_ThePlaceholderIsNoBuildOfThePart(t *testing.T) {
	t.Parallel()
	seed, err := SeedFiles([]PoolPart{{Part: "app", Pool: "apppool", DevType: "nodejs@22", StageType: "nodejs@22"}}, schema.Embedded())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, yaml string
		want       bool
	}{
		{"the seed's own setup", seed["zerops.yaml"], false},
		{"a person's setup", "zerops:\n  - setup: app\n    build:\n      deployFiles: [dist, package.json]\n", true},
		{"a person's setup of the whole checkout", "zerops:\n  - setup: app\n    build:\n      deployFiles: ./\n", true},
		{"no such setup", "zerops:\n  - setup: api\n    build:\n      deployFiles: ./\n", false},
	} {
		if got, err := StageSetupBuildsPart(tt.yaml, "app"); err != nil || got != tt.want {
			t.Errorf("%s: builds = %v (%v), want %v", tt.name, got, err, tt.want)
		}
		wantNames := []string(nil)
		if tt.name == "the seed's own setup" {
			wantNames = []string{"app"}
		}
		if got := PlaceholderSetups(tt.yaml); !slices.Equal(got, wantNames) {
			t.Errorf("%s: placeholder setups = %v, want %v", tt.name, got, wantNames)
		}
	}
}
