// Tests for: ops/pool_migrate_image.go — the image step's checks of a part's
// pool setup in the commit its deploy ships, and of the app version the pool
// runs (docs/spec-workflows.md §13 PM-11). The read runs the real script
// against a real git repository in t.TempDir(); the checks are table-driven
// over what that read returns.
package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// imageDevsupLine is the zcp-devsup install line a dev setup under the
// supervisor carries.
var imageDevsupLine = DevsupPrepareCommand("https://github.com/zeropsio/zcp/releases/download/v1.2.3/" + DevsupAsset)

// imageReadyYAML is a zerops.yaml whose pool setup passes every check for a
// pool of three containers and a previewPortBase of 4000.
func imageReadyYAML() string {
	return `zerops:
  - setup: appdev
    build:
      base: nodejs@22
      buildCommands:
        - zsc noop
      deployFiles: ./
    run:
      base: nodejs@22
      prepareCommands:
        - "` + strings.ReplaceAll(imageDevsupLine, `"`, `\"`) + `"
      start: zcp-devsup run
  - setup: apppool
    build:
      base: nodejs@22
      addToRunPrepare:
        - package.json
        - package-lock.json
    run:
      base: nodejs@22
      ports:
        - port: 4001
          httpSupport: true
        - port: 4002
          httpSupport: true
        - port: 4003
          httpSupport: true
      prepareCommands:
        - "` + strings.ReplaceAll(imageDevsupLine, `"`, `\"`) + `"
        - cp package.json package-lock.json /var/www/ && cd /var/www && npm ci
      start: zcp-devsup run
`
}

const imageDeclaration = `{"version": 1, "previewPortBase": 4000, "servers": [{"name": "web", "port": 3000, "command": "npm run dev"}]}`

const imageHead = "1111111111111111111111111111111111111111"

// imagePool is the part's pool as the direct service list reads it: at most
// max containers, running active (nil for none).
func imagePool(maxContainers int32, active *platform.ActiveAppVersionDigest) platform.ServiceStack {
	return platform.ServiceStack{
		ID:   "svc-pool",
		Name: "apppool",
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER",
		},
		Status:             platform.ReadServiceStatus("ACTIVE"),
		CurrentAutoscaling: &platform.CustomAutoscaling{HorizontalMinCount: 0, HorizontalMaxCount: maxContainers},
		ActiveAppVersion:   active,
	}
}

// imageBuilt is an app version created at created that carries a build.
func imageBuilt(created string) *platform.ActiveAppVersionDigest {
	return &platform.ActiveAppVersionDigest{ID: "av-1", Created: created, Source: "CLI", Built: true}
}

func imageInput(pool platform.ServiceStack) PoolMigrateImageInput {
	return PoolMigrateImageInput{
		Dev:                   "appdev",
		Root:                  "/var/www",
		Head:                  PoolMigrateTree{Path: "/var/www", Head: imageHead, Branch: "main"},
		Pool:                  pool,
		DevSetup:              "appdev",
		FallbackMaxContainers: 3,
	}
}

// imageRead is what the commit holds: the config file under name with its
// last change at changed, and the declaration ("" for none).
func imageRead(name, config, declaration, changed string) poolMigrateCommitRead {
	r := poolMigrateCommitRead{configFile: name, config: config, configChangedAt: changed}
	if declaration != "" {
		r.declaration, r.hasDeclaration = declaration, true
	}
	return r
}

func imageReadyRead() poolMigrateCommitRead {
	return imageRead("zerops.yaml", imageReadyYAML(), imageDeclaration, "2026-10-24T10:00:00+02:00")
}

func imageChecks(list []PoolMigrateImageCheck) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.Check)
	}
	return out
}

func imageMessage(list []PoolMigrateImageCheck, check string) string {
	for _, c := range list {
		if c.Check == check {
			return c.Message
		}
	}
	return ""
}

func TestPoolMigrateImage_SetupChecks_ReadySetup_NothingMissing(t *testing.T) {
	t.Parallel()
	got := checkPoolMigrateImage(imageInput(imagePool(3, nil)), imageReadyRead())

	if len(got.Missing) != 0 || len(got.Findings) != 0 {
		t.Fatalf("missing %v findings %v, want none for a ready setup", got.Missing, got.Findings)
	}
	want := PoolMigrateImage{
		Commit: imageHead, Branch: "main", File: "zerops.yaml", Setup: "apppool",
		PreviewPortBase: 4000, MaxContainers: 3,
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("image = %+v\nwant    %+v", *got, want)
	}
}

func TestPoolMigrateImage_SetupChecks_EachGapNamed(t *testing.T) {
	t.Parallel()
	ready := imageReadyYAML()
	devPart, poolPart, _ := strings.Cut(ready, "  - setup: apppool")
	poolSetup := "  - setup: apppool" + poolPart
	tests := []struct {
		name      string
		read      poolMigrateCommitRead
		head      string
		wantCheck string
		// wantIn are phrases the message names.
		wantIn []string
	}{
		{
			name: "no commit yet", head: "0000000000000000000000000000000000000000",
			wantCheck: PoolMigrateImageCommit, wantIn: []string{"no commit"},
		},
		{
			name: "the commit is gone", read: poolMigrateCommitRead{noCommit: true},
			wantCheck: PoolMigrateImageCommit, wantIn: []string{"1111111111"},
		},
		{
			name: "no config file", read: poolMigrateCommitRead{declaration: imageDeclaration, hasDeclaration: true},
			wantCheck: PoolMigrateImageConfig, wantIn: []string{"zerops.yaml", "1111111111"},
		},
		{
			name:      "the config file does not parse",
			read:      imageRead("zerops.yaml", "zerops:\n  - setup: [\n", imageDeclaration, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImageConfig, wantIn: []string{"zerops.yaml"},
		},
		{
			name:      "no pool setup",
			read:      imageRead("zerops.yml", strings.Replace(ready, "setup: apppool", "setup: worker", 1), imageDeclaration, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImageSetup, wantIn: []string{`"apppool"`, "appdev, worker", "zerops.yml"},
		},
		{
			name:      "run.start is not the supervisor",
			read:      imageRead("zerops.yaml", strings.Replace(ready, "        - cp package.json package-lock.json /var/www/ && cd /var/www && npm ci\n      start: zcp-devsup run", "        - cp package.json package-lock.json /var/www/ && cd /var/www && npm ci\n      start: npm run dev", 1), imageDeclaration, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImageStart, wantIn: []string{"npm run dev", "zcp-devsup run"},
		},
		{
			name:      "no install line",
			read:      imageRead("zerops.yaml", devPart+strings.Replace(poolSetup, "        - \""+strings.ReplaceAll(imageDevsupLine, `"`, `\"`)+"\"\n", "", 1), imageDeclaration, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImageInstall, wantIn: []string{"zcp-devsup", `"appdev"`, imageDevsupLine},
		},
		{
			name:      "no declaration",
			read:      imageRead("zerops.yaml", ready, "", "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImagePreviewBase, wantIn: []string{".zcp/dev-servers.json", "previewPortBase"},
		},
		{
			name:      "the declaration does not parse",
			read:      imageRead("zerops.yaml", ready, `{"version": 1, "servers": [{"name": "web", "command": "a"}, {"name": "web", "command": "b"}]}`, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImagePreviewBase, wantIn: []string{".zcp/dev-servers.json", "twice"},
		},
		{
			name:      "previewPortBase unset",
			read:      imageRead("zerops.yaml", ready, `{"version": 1, "servers": []}`, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImagePreviewBase, wantIn: []string{"previewPortBase"},
		},
		{
			name: "preview ports missing or without httpSupport",
			read: imageRead("zerops.yaml",
				strings.Replace(strings.Replace(ready, "        - port: 4003\n          httpSupport: true\n", "", 1), "        - port: 4002\n          httpSupport: true\n", "        - port: 4002\n", 1),
				imageDeclaration, "2026-10-24T10:00:00Z"),
			wantCheck: PoolMigrateImagePreviewPorts, wantIn: []string{"4003", "4002", "httpSupport: true", "3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := imageInput(imagePool(3, nil))
			if tt.head != "" {
				in.Head.Head = tt.head
			}
			got := checkPoolMigrateImage(in, tt.read)
			if checks := imageChecks(got.Missing); !slices.Contains(checks, tt.wantCheck) {
				t.Fatalf("missing = %v, want %s", checks, tt.wantCheck)
			}
			msg := imageMessage(got.Missing, tt.wantCheck)
			for _, want := range tt.wantIn {
				if !strings.Contains(msg, want) {
					t.Errorf("%s message %q does not name %q", tt.wantCheck, msg, want)
				}
			}
			if got.Done {
				t.Error("a setup with a gap is never done")
			}
		})
	}
}

// TestPoolMigrateImage_InstallMissing_DevSetupWithoutOne_PrintsTheLine: a pool
// setup without the zcp-devsup install line, in a repository whose dev setup
// carries none either, is told the whole line to add — never pointed at a
// line it cannot see. A Mate spent five minutes and a redeploy finding it in the
// zcp binary (2026-10-27).
func TestPoolMigrateImage_InstallMissing_DevSetupWithoutOne_PrintsTheLine(t *testing.T) {
	t.Parallel()
	quoted := "        - \"" + strings.ReplaceAll(imageDevsupLine, `"`, `\"`) + "\"\n"
	config := strings.ReplaceAll(imageReadyYAML(), quoted, "")
	if strings.Contains(config, DevsupAsset) {
		t.Fatalf("the fixture still installs zcp-devsup:\n%s", config)
	}
	got := checkPoolMigrateImage(imageInput(imagePool(3, nil)), imageRead("zerops.yaml", config, imageDeclaration, "2026-10-24T10:00:00Z"))
	msg := imageMessage(got.Missing, PoolMigrateImageInstall)
	if want := DevsupPrepareCommand("https://github.com/zeropsio/zcp/releases/latest/download/" + DevsupAsset); !strings.Contains(msg, want) {
		t.Errorf("install message = %q, want the whole line to add: %s", msg, want)
	}
}

// TestPoolsAndBoxTheme_DevPoolSetup_CarriesTheInstallLine: the dev-pool
// setup the theme shows installs zcp-devsup with the line zcp itself writes,
// never a placeholder an agent has to fill from elsewhere.
func TestPoolsAndBoxTheme_DevPoolSetup_CarriesTheInstallLine(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("..", "knowledge", "themes", "pools-and-box.md"))
	if err != nil {
		t.Fatal(err)
	}
	theme := string(body)
	if strings.Contains(theme, "<install zcp-devsup>") {
		t.Error("the theme's pool setup still says <install zcp-devsup>")
	}
	if want := DevsupPrepareCommand("https://github.com/zeropsio/zcp/releases/latest/download/" + DevsupAsset); !strings.Contains(theme, want) {
		t.Errorf("the theme's pool setup does not carry the install line %s", want)
	}
}

// TestPoolMigrateImage_SetupChecks_DependencyRule_FindingsNeverHoldTheDeploy
// pins the dependency rule as findings: the image bakes the dependencies into
// /var/www in run.prepareCommands from the files build.addToRunPrepare lists —
// every file the install reads, a workspace monorepo's member manifests and
// workspace definition included — and what build.deployFiles ships is wiped
// by every reset — each named, none keeping the deploy from being named.
func TestPoolMigrateImage_SetupChecks_DependencyRule_FindingsNeverHoldTheDeploy(t *testing.T) {
	t.Parallel()
	ready := imageReadyYAML()
	noLockfile := strings.Replace(ready, "      addToRunPrepare:\n        - package.json\n        - package-lock.json\n", "", 1)
	notBaked := strings.Replace(ready, "        - cp package.json package-lock.json /var/www/ && cd /var/www && npm ci\n", "", 1)
	shipped := strings.Replace(notBaked, "      addToRunPrepare:", "      buildCommands:\n        - npm ci\n      deployFiles:\n        - ./\n      addToRunPrepare:", 1)
	tests := []struct {
		name        string
		config      string
		declaration string
		want        []string
		wantIn      map[string][]string
		wantNotIn   map[string][]string
	}{
		{
			name: "no lockfile in addToRunPrepare", config: noLockfile, declaration: imageDeclaration,
			want:   []string{PoolMigrateImageDepsLockfile},
			wantIn: map[string][]string{PoolMigrateImageDepsLockfile: {"build.addToRunPrepare", "every file the dependency install reads", "lockfile", "every member's manifest", "the workspace definition"}},
		},
		{
			name: "nothing baked into /var/www", config: notBaked, declaration: imageDeclaration,
			want:      []string{PoolMigrateImageDepsBaked},
			wantIn:    map[string][]string{PoolMigrateImageDepsBaked: {"/var/www", "run.prepareCommands"}},
			wantNotIn: map[string][]string{PoolMigrateImageDepsBaked: {"deployFiles"}},
		},
		{
			name: "dependencies only in deployFiles", config: shipped, declaration: imageDeclaration,
			want:   []string{PoolMigrateImageDepsBaked},
			wantIn: map[string][]string{PoolMigrateImageDepsBaked: {"build.deployFiles", "wiped by every reset"}},
		},
		{
			name: "a branch prepare installs them instead", config: notBaked,
			declaration: `{"version": 1, "previewPortBase": 4000, "prepare": "npm ci", "servers": []}`,
			want:        []string{PoolMigrateImageDepsBaked},
			wantIn:      map[string][]string{PoolMigrateImageDepsBaked: {"npm ci", "every acquire"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkPoolMigrateImage(imageInput(imagePool(3, nil)), imageRead("zerops.yaml", tt.config, tt.declaration, "2026-10-24T10:00:00Z"))
			if len(got.Missing) != 0 {
				t.Fatalf("missing = %v: the dependency rule never holds the deploy", got.Missing)
			}
			if checks := imageChecks(got.Findings); !reflect.DeepEqual(checks, tt.want) {
				t.Fatalf("findings = %v, want %v", checks, tt.want)
			}
			for check, phrases := range tt.wantIn {
				msg := imageMessage(got.Findings, check)
				for _, p := range phrases {
					if !strings.Contains(msg, p) {
						t.Errorf("%s message %q does not name %q", check, msg, p)
					}
				}
			}
			for check, phrases := range tt.wantNotIn {
				msg := imageMessage(got.Findings, check)
				for _, p := range phrases {
					if strings.Contains(msg, p) {
						t.Errorf("%s message %q names %q", check, msg, p)
					}
				}
			}
		})
	}
}

func TestPoolMigrateImage_SetupChecks_PreviewPortsFollowMaxContainers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		pool        platform.ServiceStack
		wantMax     int
		wantMissing bool
	}{
		{name: "three containers, three ports", pool: imagePool(3, nil), wantMax: 3},
		{name: "five containers, three ports", pool: imagePool(5, nil), wantMax: 5, wantMissing: true},
		{name: "a maximum over ten holds ten", pool: imagePool(12, nil), wantMax: 10, wantMissing: true},
		{name: "unread maximum takes the fallback", pool: func() platform.ServiceStack {
			p := imagePool(0, nil)
			p.CurrentAutoscaling = nil
			return p
		}(), wantMax: 3},
		{name: "two containers need two of the three", pool: imagePool(2, nil), wantMax: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkPoolMigrateImage(imageInput(tt.pool), imageReadyRead())
			if got.MaxContainers != tt.wantMax {
				t.Errorf("maxContainers = %d, want %d", got.MaxContainers, tt.wantMax)
			}
			if has := slices.Contains(imageChecks(got.Missing), PoolMigrateImagePreviewPorts); has != tt.wantMissing {
				t.Errorf("preview-ports missing = %v, want %v (%v)", has, tt.wantMissing, got.Missing)
			}
			if tt.wantMissing && !strings.Contains(imageMessage(got.Missing, PoolMigrateImagePreviewPorts), "4004") {
				t.Errorf("message %q does not name the first port the pool lacks", imageMessage(got.Missing, PoolMigrateImagePreviewPorts))
			}
		})
	}
}

// TestPoolMigrateImage_Done_PoolRunsAnImageNewerThanTheSetup pins when the
// image step is done: the pool runs an app version with code, created at or
// after the commit's last change of its config file, and the setup passes
// every check.
// TestPoolMigrateImage_SetupChecks_SeveralParts_DeclarationNamesEachPartsPool
// pins the multi-part check: in a repository whose parts each move onto a
// pool of their own, a pool container's supervisor runs the entries naming
// its pool and those naming none, so the commit's declaration must give the
// part's dev servers its pool as `service` and leave no entry to every part's
// leases or to a service no part's pool is. A single part's pool runs every
// entry naming it or no service, so only an entry naming another service —
// the dev service a variant-B dev writes on each entry — fails it.
func TestPoolMigrateImage_SetupChecks_SeveralParts_DeclarationNamesEachPartsPool(t *testing.T) {
	t.Parallel()
	parts := []string{"apppool", "apipool"}
	decl := func(servers string) string {
		return `{"version": 1, "previewPortBase": 4000, "servers": [` + servers + `]}`
	}
	tests := []struct {
		name   string
		parts  []string
		decl   string
		wantIn []string // empty: no service check missing
	}{
		{
			name:  "every entry names its part's pool",
			parts: parts,
			decl:  decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "apppool"}, {"name": "api", "port": 8080, "command": "go run .", "service": "apipool"}`),
		},
		{
			name:   "no entry names this part's pool",
			parts:  parts,
			decl:   decl(`{"name": "api", "port": 8080, "command": "go run .", "service": "apipool"}`),
			wantIn: []string{`"service": "apppool"`, "runs none"},
		},
		{
			name:   "an entry names no service",
			parts:  parts,
			decl:   decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "apppool"}, {"name": "docs", "port": 3001, "command": "npm run docs"}`),
			wantIn: []string{"docs", "every part's"},
		},
		{
			name:   "an entry names a service no part's pool is",
			parts:  parts,
			decl:   decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "apppool"}, {"name": "api", "port": 8080, "command": "go run .", "service": "appdev"}`),
			wantIn: []string{"api", "appdev", "apppool, apipool"},
		},
		{
			name:  "a single part runs every entry naming no service",
			parts: nil,
			decl:  decl(`{"name": "web", "port": 3000, "command": "npm run dev"}`),
		},
		{
			name:  "a single part runs every entry naming its pool",
			parts: nil,
			decl:  decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "apppool"}`),
		},
		{
			// A variant-B dev writes service=<its hostname> on every entry
			// it declares; the pool's supervisor would run none of them.
			name:   "a single part whose entries name the dev service",
			parts:  nil,
			decl:   decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "appdev"}, {"name": "worker", "command": "npm run worker", "service": "workerdev"}`),
			wantIn: []string{"web (service appdev)", "worker (service workerdev)", `"service": "apppool"`, "no lease"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := imageInput(imagePool(3, nil))
			in.PartPools = tt.parts
			got := checkPoolMigrateImage(in, imageRead("zerops.yaml", imageReadyYAML(), tt.decl, "2026-10-24T10:00:00+02:00"))
			msg := imageMessage(got.Missing, PoolMigrateImageService)
			if len(tt.wantIn) == 0 {
				if len(got.Missing) != 0 {
					t.Fatalf("missing %v, want none", got.Missing)
				}
				return
			}
			if checks := imageChecks(got.Missing); !slices.Equal(checks, []string{PoolMigrateImageService}) {
				t.Fatalf("missing %v, want only the service check", checks)
			}
			for _, want := range tt.wantIn {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not name %q", msg, want)
				}
			}
		})
	}
}

// TestPoolMigrateImage_SetupChecks_SiblingPartsPools_RunTheirOwnServers pins
// the service check in a monorepo whose other parts moved onto pools of their
// own before this one: the repository's one declaration names each part's
// pool on its servers, and a pool container's supervisor runs the entries
// naming its pool, so a server naming a sibling part's pool is that pool's —
// never a finding of this part's commit. The dev service's own hostname, a
// stage, and a hostname that is no sibling's pool still fail it, and without
// sibling pools a server naming another pool still fails a single part, as
// before (a job runner, 2026-10-28: six parts on apipool, edgepool, … and
// the runner held on its servers' `"service": "runnerpool"` for the other
// six's servers).
func TestPoolMigrateImage_SetupChecks_SiblingPartsPools_RunTheirOwnServers(t *testing.T) {
	t.Parallel()
	siblings := []string{"apipool", "edgepool"}
	decl := func(servers string) string {
		return `{"version": 1, "previewPortBase": 4000, "servers": [` + servers + `]}`
	}
	const (
		web  = `{"name": "web", "port": 3000, "command": "npm run dev", "service": "apppool"}`
		api  = `{"name": "api", "port": 8080, "command": "go run .", "service": "apipool"}`
		edge = `{"name": "edge", "port": 8081, "command": "go run ./edge", "service": "edgepool"}`
	)
	tests := []struct {
		name     string
		parts    []string
		siblings []string
		decl     string
		wantIn   []string // empty: no service check missing
		wantOut  []string
	}{
		{
			name:     "a single part's servers beside the sibling parts' servers",
			siblings: siblings,
			decl:     decl(web + ", " + api + ", " + edge),
		},
		{
			name:     "a single part's servers naming no service beside the sibling parts' servers",
			siblings: siblings,
			decl:     decl(`{"name": "web", "port": 3000, "command": "npm run dev"}, ` + api),
		},
		{
			// A variant-B dev writes its own hostname on every entry; no
			// sibling's pool runs it.
			name:     "a single part's server naming the dev service",
			siblings: siblings,
			decl:     decl(`{"name": "web", "port": 3000, "command": "npm run dev", "service": "appdev"}, ` + api),
			wantIn:   []string{"web (service appdev)", `"service": "apppool"`, "apipool, edgepool", "no lease"},
			wantOut:  []string{"api (service apipool)"},
		},
		{
			name:     "a single part's server naming a hostname no sibling's pool is",
			siblings: siblings,
			decl:     decl(web + `, {"name": "docs", "port": 3001, "command": "npm run docs", "service": "docspool"}, ` + api),
			wantIn:   []string{"docs (service docspool)", `"service": "apppool"`},
			wantOut:  []string{"api (service apipool)"},
		},
		{
			name:     "a single part's server naming a sibling part's stage",
			siblings: siblings,
			decl:     decl(web + `, {"name": "api", "port": 8080, "command": "go run .", "service": "apistage"}`),
			wantIn:   []string{"api (service apistage)"},
		},
		{
			name:   "a single part without sibling pools, a server naming another pool",
			decl:   decl(web + ", " + api),
			wantIn: []string{"api (service apipool)", `"service": "apppool"`, "no lease"},
		},
		{
			name:     "several parts' servers beside the sibling parts' servers",
			parts:    []string{"apppool", "webpool"},
			siblings: siblings,
			decl:     decl(web + `, {"name": "front", "port": 3002, "command": "npm run front", "service": "webpool"}, ` + api),
		},
		{
			name:     "several parts, a server naming a hostname no part's or sibling's pool is",
			parts:    []string{"apppool", "webpool"},
			siblings: siblings,
			decl:     decl(web + `, {"name": "front", "port": 3002, "command": "npm run front", "service": "webpool"}, {"name": "docs", "port": 3001, "command": "npm run docs", "service": "docspool"}, ` + api),
			wantIn:   []string{"docs", "docspool", "apppool, webpool"},
			wantOut:  []string{"api (service apipool)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := imageInput(imagePool(3, nil))
			in.PartPools = tt.parts
			in.SiblingPools = tt.siblings
			got := checkPoolMigrateImage(in, imageRead("zerops.yaml", imageReadyYAML(), tt.decl, "2026-10-24T10:00:00+02:00"))
			msg := imageMessage(got.Missing, PoolMigrateImageService)
			if len(tt.wantIn) == 0 {
				if len(got.Missing) != 0 {
					t.Fatalf("missing %v, want none", got.Missing)
				}
				return
			}
			if checks := imageChecks(got.Missing); !slices.Equal(checks, []string{PoolMigrateImageService}) {
				t.Fatalf("missing %v, want only the service check", got.Missing)
			}
			for _, want := range tt.wantIn {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not name %q", msg, want)
				}
			}
			for _, unwanted := range tt.wantOut {
				if strings.Contains(msg, unwanted) {
					t.Errorf("message %q names %q, a sibling part's server its pool runs", msg, unwanted)
				}
			}
		})
	}
}

func TestPoolMigrateImage_Done_PoolRunsAnImageNewerThanTheSetup(t *testing.T) {
	t.Parallel()
	placeholder := &platform.ActiveAppVersionDigest{ID: "av-0", Created: "2026-10-24T09:00:00Z", Source: platform.AppVersionSourceNone}
	tests := []struct {
		name         string
		active       *platform.ActiveAppVersionDigest
		read         poolMigrateCommitRead
		wantDeployed bool
		wantCurrent  bool
		wantDone     bool
	}{
		{name: "the pool runs nothing", read: imageReadyRead()},
		{name: "the startWithoutCode placeholder", active: placeholder, read: imageReadyRead()},
		{name: "built before the setup changed", active: imageBuilt("2026-10-24T07:59:59Z"), read: imageReadyRead(), wantDeployed: true},
		{name: "built after the setup changed", active: imageBuilt("2026-10-24T08:00:05.123Z"), read: imageReadyRead(), wantDeployed: true, wantCurrent: true, wantDone: true},
		{name: "built the second it changed", active: imageBuilt("2026-10-24T08:00:00Z"), read: imageReadyRead(), wantDeployed: true, wantCurrent: true, wantDone: true},
		{
			name: "current but the setup has a gap", active: imageBuilt("2026-10-24T09:00:00Z"),
			read:         imageRead("zerops.yaml", strings.Replace(imageReadyYAML(), "start: zcp-devsup run\n", "start: npm start\n", 2), imageDeclaration, "2026-10-24T10:00:00+02:00"),
			wantDeployed: true, wantCurrent: true,
		},
		{name: "created time unreadable", active: imageBuilt(""), read: imageReadyRead(), wantDeployed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkPoolMigrateImage(imageInput(imagePool(3, tt.active)), tt.read)
			if (got.Deployed != nil) != tt.wantDeployed {
				t.Fatalf("deployed = %+v, want present=%v", got.Deployed, tt.wantDeployed)
			}
			if got.Deployed != nil {
				if got.Deployed.Current != tt.wantCurrent {
					t.Errorf("deployed.current = %v, want %v (%+v)", got.Deployed.Current, tt.wantCurrent, got.Deployed)
				}
				if got.Deployed.ConfigCommittedAt != "2026-10-24T10:00:00+02:00" {
					t.Errorf("deployed.configCommittedAt = %q", got.Deployed.ConfigCommittedAt)
				}
			}
			if got.Done != tt.wantDone {
				t.Errorf("done = %v, want %v", got.Done, tt.wantDone)
			}
		})
	}
}

// imageOutput is what the image read prints for a commit carrying config and
// the declaration, its config file last changed at changed, and — when
// deployed is set — the config file as it was when the pool's app version was
// created.
func imageOutput(config, declaration, changed, deployed string) string {
	var b strings.Builder
	b.WriteString("zcp-image 1\n")
	fmt.Fprintf(&b, "F %d zerops.yaml\n%s\n", len(config), config)
	fmt.Fprintf(&b, "F %d .zcp/dev-servers.json\n%s\n", len(declaration), declaration)
	fmt.Fprintf(&b, "C %s\n", changed)
	if deployed != "" {
		fmt.Fprintf(&b, "P %d zerops.yaml\n%s\n", len(deployed), deployed)
	}
	b.WriteString("zcp-image-end\n")
	return b.String()
}

// TestPoolMigrateImage_Current_DecidedByThePoolsOwnSetup: a pool's image is
// stale only when its own setup changed after its app version was built — an
// edit of another part's setup in the same zerops.yaml leaves it current.
// A Mate rebuilt five healthy pools after fixing the edge pool's setup, because
// any change of the file made every pool's image step current again
// (2026-10-27).
func TestPoolMigrateImage_Current_DecidedByThePoolsOwnSetup(t *testing.T) {
	t.Parallel()
	ready := imageReadyYAML()
	edge := "  - setup: edgepool\n    run:\n      base: nodejs@22\n      start: zcp-devsup run\n"
	tests := []struct {
		name        string
		config      string
		deployed    string
		wantCurrent bool
	}{
		{name: "another part's setup was added since", config: ready + edge, deployed: ready, wantCurrent: true},
		{name: "another part's setup changed since", config: strings.Replace(ready, "        - zsc noop\n", "        - zsc noop --silent\n", 1), deployed: ready, wantCurrent: true},
		{name: "the pool's own setup changed since", config: ready, deployed: strings.Replace(ready, "npm ci", "npm install", 1)},
		{name: "the pool's setup was not there yet", config: ready, deployed: strings.Replace(ready, "setup: apppool", "setup: worker", 1)},
		{name: "no config file committed by then", config: ready},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The file's last change (08:00Z) is after the build (07:00Z).
			read, err := parsePoolMigrateImageRead(imageOutput(tt.config, imageDeclaration, "2026-10-24T10:00:00+02:00", tt.deployed))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := checkPoolMigrateImage(imageInput(imagePool(3, imageBuilt("2026-10-24T07:00:00Z"))), read)
			if got.Deployed == nil {
				t.Fatalf("deployed = nil, want the pool's app version read")
			}
			if got.Deployed.Current != tt.wantCurrent || got.Done != (tt.wantCurrent && len(got.Missing) == 0) {
				t.Errorf("deployed.current = %v done = %v, want current %v (%+v, missing %v)", got.Deployed.Current, got.Done, tt.wantCurrent, got.Deployed, got.Missing)
			}
		})
	}
}

// imageCommitAt commits everything in root with the committer date at.
func imageCommitAt(t *testing.T, root, at, message string) {
	t.Helper()
	censusGit(t, root, "add", "-A")
	cmd := exec.CommandContext(context.Background(), "git", "commit", "-q", "-m", message)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_COMMITTER_DATE="+at, "GIT_AUTHOR_DATE="+at,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
}

// TestReadPoolMigrateImage_AnotherSetupCommittedAfterTheBuild_StillDone runs
// the real read: the pool setup committed before the pool's app version was
// built, another part's setup committed after it — the pool's image step
// stays done, in the same one round trip.
func TestReadPoolMigrateImage_AnotherSetupCommittedAfterTheBuild_StillDone(t *testing.T) {
	t.Parallel()
	base := censusBase(t)
	root := censusCleanRepo(t, base)
	censusWrite(t, filepath.Join(root, "zerops.yaml"), imageReadyYAML())
	censusWrite(t, filepath.Join(root, ".zcp", "dev-servers.json"), imageDeclaration)
	imageCommitAt(t, root, "2026-10-24T08:00:00Z", "pool setup")
	censusWrite(t, filepath.Join(root, "zerops.yaml"), imageReadyYAML()+"  - setup: edgepool\n    run:\n      base: nodejs@22\n")
	imageCommitAt(t, root, "2026-10-24T10:00:00Z", "the edge pool's setup")
	head := strings.TrimSpace(censusMust(t, root, "rev-parse", "HEAD"))

	in := imageInput(imagePool(3, imageBuilt("2026-10-24T09:00:00.250Z")))
	in.Root, in.Head.Head = root, head
	ssh := &censusLocalSSH{}
	got, err := ReadPoolMigrateImage(context.Background(), ssh, in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Deployed == nil || !got.Deployed.Current || !got.Done {
		t.Fatalf("image = %+v (deployed %+v), want done: only another part's setup changed after the build", got, got.Deployed)
	}
	if len(ssh.calls) != 1 {
		t.Errorf("ssh calls = %v, want one round trip", ssh.calls)
	}

	// The pool's own setup committed after the build makes the step current.
	censusWrite(t, filepath.Join(root, "zerops.yaml"), strings.Replace(imageReadyYAML(), "npm ci", "npm install", 1))
	imageCommitAt(t, root, "2026-10-24T11:00:00Z", "the pool's own setup")
	in.Head.Head = strings.TrimSpace(censusMust(t, root, "rev-parse", "HEAD"))
	got, err = ReadPoolMigrateImage(context.Background(), &censusLocalSSH{}, in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Deployed == nil || got.Deployed.Current || got.Done {
		t.Fatalf("image = %+v (deployed %+v), want the pool's own setup change to need a deploy", got, got.Deployed)
	}
}

func TestPoolMigrateImage_Uncommitted_Named(t *testing.T) {
	t.Parallel()
	in := imageInput(imagePool(3, nil))
	in.Head.Modified = &PoolMigratePaths{Count: 2, Paths: []string{"app.js", "zerops.yaml"}}
	in.Head.Untracked = &PoolMigratePaths{Count: 1, Paths: []string{".zcp/"}}
	got := checkPoolMigrateImage(in, imageReadyRead())
	if want := []string{"zerops.yaml", ".zcp/dev-servers.json"}; !reflect.DeepEqual(got.Uncommitted, want) {
		t.Fatalf("uncommitted = %v, want %v", got.Uncommitted, want)
	}

	in.Head.Modified, in.Head.Untracked = nil, nil
	in.Head.Staged = &PoolMigratePaths{Count: 1, Paths: []string{"lib.js"}}
	if got := checkPoolMigrateImage(in, imageReadyRead()); len(got.Uncommitted) != 0 {
		t.Fatalf("uncommitted = %v, want none", got.Uncommitted)
	}
}

// imageRepo is a repository whose HEAD commits a ready pool setup and its
// declaration, then changes both files in the index and the tree without
// committing them.
func imageRepo(t *testing.T) (base, root, head string) {
	t.Helper()
	base = censusBase(t)
	root = censusCleanRepo(t, base)
	censusWrite(t, filepath.Join(root, "zerops.yaml"), imageReadyYAML())
	censusWrite(t, filepath.Join(root, ".zcp", "dev-servers.json"), imageDeclaration)
	censusGit(t, root, "add", "-A")
	censusGit(t, root, "commit", "-q", "-m", "pool setup")
	head = strings.TrimSpace(censusMust(t, root, "rev-parse", "HEAD"))
	censusAppend(t, filepath.Join(root, "zerops.yaml"), "# staged edit\n")
	censusGit(t, root, "add", "zerops.yaml")
	censusWrite(t, filepath.Join(root, ".zcp", "dev-servers.json"), `{"version": 1, "previewPortBase": 9000, "servers": []}`)
	return base, root, head
}

func censusMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := censusGitRun(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func TestReadPoolMigrateImage_ReadsTheCommitNotTheTree(t *testing.T) {
	t.Parallel()
	_, root, head := imageRepo(t)
	in := imageInput(imagePool(3, nil))
	in.Root, in.Head.Head = root, head
	ssh := &censusLocalSSH{}
	got, err := ReadPoolMigrateImage(context.Background(), ssh, in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got.Missing) != 0 || got.File != "zerops.yaml" || got.PreviewPortBase != 4000 || got.Commit != head {
		t.Fatalf("image = %+v, want the commit's ready setup and its previewPortBase 4000", got)
	}
	if len(ssh.calls) != 1 || ssh.calls[0] != "appdev: "+PoolMigrateImageCommand(root, head, "") {
		t.Fatalf("ssh calls = %v, want one round trip", ssh.calls)
	}

	// The commit's last change of zerops.yaml is when its committer said.
	read, err := parsePoolMigrateImageRead(string(mustExec(t, ssh, PoolMigrateImageCommand(root, head, ""))))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(censusMust(t, root, "log", "-1", "--format=%cI", head, "--", "zerops.yaml")); read.configChangedAt != want {
		t.Errorf("configChangedAt = %q, want %q", read.configChangedAt, want)
	}
	if read.config != imageReadyYAML() || read.declaration != imageDeclaration {
		t.Errorf("the read did not return the commit's files byte for byte")
	}
}

func mustExec(t *testing.T, ssh *censusLocalSSH, command string) []byte {
	t.Helper()
	out, err := ssh.ExecSSH(context.Background(), "appdev", command)
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, out)
	}
	return out
}

func TestReadPoolMigrateImage_ZeropsYmlFallbackAndNoDeclaration(t *testing.T) {
	t.Parallel()
	base := censusBase(t)
	root := censusCleanRepo(t, base)
	censusWrite(t, filepath.Join(root, "zerops.yml"), imageReadyYAML())
	// A directory named like the declaration is no declaration.
	if err := os.MkdirAll(filepath.Join(root, ".zcp", "dev-servers.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	censusWrite(t, filepath.Join(root, ".zcp", "dev-servers.json", "x"), "x\n")
	censusGit(t, root, "add", "-A")
	censusGit(t, root, "commit", "-q", "-m", "legacy name")
	head := strings.TrimSpace(censusMust(t, root, "rev-parse", "HEAD"))

	in := imageInput(imagePool(3, nil))
	in.Root, in.Head.Head = root, head
	got, err := ReadPoolMigrateImage(context.Background(), &censusLocalSSH{}, in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.File != "zerops.yml" {
		t.Errorf("file = %q, want zerops.yml", got.File)
	}
	if checks := imageChecks(got.Missing); !reflect.DeepEqual(checks, []string{PoolMigrateImagePreviewBase}) {
		t.Errorf("missing = %v, want only the declaration", checks)
	}
}

func TestReadPoolMigrateImage_UnknownCommit_Missing(t *testing.T) {
	t.Parallel()
	base := censusBase(t)
	root := censusCleanRepo(t, base)
	in := imageInput(imagePool(3, nil))
	in.Root = root
	got, err := ReadPoolMigrateImage(context.Background(), &censusLocalSSH{}, in)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if checks := imageChecks(got.Missing); !reflect.DeepEqual(checks, []string{PoolMigrateImageCommit}) {
		t.Fatalf("missing = %v, want the commit", checks)
	}
}

func TestReadPoolMigrateImage_NoCommitYet_NoSSH(t *testing.T) {
	t.Parallel()
	in := imageInput(imagePool(3, nil))
	in.Head.Head = ""
	ssh := &censusLocalSSH{}
	got, err := ReadPoolMigrateImage(context.Background(), ssh, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(ssh.calls) != 0 || !slices.Contains(imageChecks(got.Missing), PoolMigrateImageCommit) {
		t.Fatalf("calls %v missing %v, want no ssh and the commit named", ssh.calls, got.Missing)
	}
}

func TestReadPoolMigrateImage_WritesNothing(t *testing.T) {
	t.Parallel()
	base, root, head := imageRepo(t)
	in := imageInput(imagePool(3, nil))
	in.Root, in.Head.Head = root, head
	before := censusSnapshot(t, base)
	for range 2 {
		if _, err := ReadPoolMigrateImage(context.Background(), &censusLocalSSH{}, in); err != nil {
			t.Fatal(err)
		}
	}
	if diff := censusSnapshotDiff(before, censusSnapshot(t, base)); len(diff) > 0 {
		t.Fatalf("the read changed the repository:\n%s", strings.Join(diff, "\n"))
	}
}

func TestReadPoolMigrateImage_SSHFailure_KeepsTheSSHError(t *testing.T) {
	t.Parallel()
	in := imageInput(imagePool(3, nil))
	in.Root = filepath.Join(t.TempDir(), "gone")
	_, err := ReadPoolMigrateImage(context.Background(), &censusLocalSSH{}, in)
	var sshErr *platform.SSHExecError
	if !errors.As(err, &sshErr) {
		t.Fatalf("err = %v, want the ssh error kept", err)
	}
}

// TestReadPoolMigrateImage_ScriptRunsOnlyReadOnlyGit pins the read to git
// subcommands that read objects: nothing in it can move a ref, write an
// object, take a lock or touch the index or the tree.
func TestReadPoolMigrateImage_ScriptRunsOnlyReadOnlyGit(t *testing.T) {
	t.Parallel()
	script := PoolMigrateImageCommand("/var/www", imageHead, "2026-10-24T09:00:00Z")
	readOnly := map[string]bool{"cat-file": true, "log": true}
	matches := regexp.MustCompile(`\bgit\s+([a-z-]+)`).FindAllStringSubmatch(script, -1)
	if len(matches) == 0 {
		t.Fatal("the read runs no git at all")
	}
	for _, m := range matches {
		if !readOnly[m[1]] {
			t.Errorf("the read runs `git %s`, which is not a read-only subcommand", m[1])
		}
	}
	if !strings.Contains(script, "GIT_OPTIONAL_LOCKS=0") {
		t.Error("the read must run git with optional locks off")
	}
	if !strings.HasPrefix(script, "cd '/var/www'") || !strings.Contains(script, "'"+imageHead+"'") {
		t.Errorf("the read must start in the shell-quoted root and name the shell-quoted commit: %q", script)
	}
}

// TestParsePoolMigrateImageRead_CutShortOrFailed_Error pins that a read the
// script could not finish is no read: a failed step, a file cut short, a
// missing end and no header all fail it.
func TestParsePoolMigrateImageRead_CutShortOrFailed_Error(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		out     string
		wantErr string
	}{
		{name: "a step failed", out: "zcp-image 1\nfatal: bad object\nzcp-image-error log\n", wantErr: "bad object"},
		{name: "a file cut short", out: "zcp-image 1\nF 400 zerops.yaml\nzerops:\n", wantErr: "zerops.yaml"},
		{name: "no end", out: "zcp-image 1\nF 3 zerops.yaml\nabc\nC 2026-10-24T10:00:00Z\n", wantErr: "incomplete"},
		{name: "no header", out: "bash: git: command not found\n", wantErr: "command not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := parsePoolMigrateImageRead(tt.out); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one naming %q", err, tt.wantErr)
			}
		})
	}
	// A file whose content holds the framing's own lines is read by its size.
	body := "zcp-image-end\nC 2000-01-01T00:00:00Z\n"
	out := fmt.Sprintf("zcp-image 1\nF %d zerops.yaml\n%s\nC 2026-10-24T10:00:00Z\nzcp-image-end\n", len(body), body)
	read, err := parsePoolMigrateImageRead(out)
	if err != nil {
		t.Fatal(err)
	}
	if read.config != body || read.configChangedAt != "2026-10-24T10:00:00Z" {
		t.Fatalf("read = %+v", read)
	}
}
