package bundle

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// handEditedStage is a Stage tier on main that people have edited: a renamed
// runtime, a comment of their own, a variable they added. Only the targeted
// service may change in it.
const handEditedStage = `# The Stage tier, edited by the group.

project:
  name: mono stage
  vault:
    APP_URL: https://app-${zeropsSubdomainHost}-3000.prg1.zerops.app
    FEATURE_FLAG: "on" # added by Eva

services:
  - hostname: db
    type: postgresql@17
    priority: 10

  # the storefront; renamed from app by hand
  - hostname: shop
    type: nodejs@22
    priority: 1
    zeropsSetup: web
    buildFromGit: https://hq.example.com/git/app-1/appdev
    minContainers: 1

  - hostname: mailpit
    type: alpine@3.21
    priority: 5
`

// composedWorker is the composer's tier holding the worker part.
const composedWorker = `services:
  - hostname: db
    type: postgresql@17
    priority: 10

  - hostname: worker
    type: nodejs@22
    priority: 1
    zeropsSetup: worker
    buildFromGit: https://hq.example.com/git/app-1/appdev
    minContainers: 1
    vault:
      QUEUE: jobs
`

// Adding or removing a part proposes exactly "add/remove service X" to
// existing tiers and leaves every other line, hand edits included,
// unchanged.
func TestTierService_AddOrRemove_OnlyThatService(t *testing.T) {
	t.Parallel()
	withWorker := strings.Replace(handEditedStage, `    minContainers: 1

  - hostname: mailpit`, `    minContainers: 1

  - hostname: worker
    type: nodejs@22
    priority: 1
    zeropsSetup: worker
    buildFromGit: https://hq.example.com/git/app-1/appdev
    minContainers: 1
    vault:
      QUEUE: jobs

  - hostname: mailpit`, 1)
	withoutShop := strings.Replace(handEditedStage, `  # the storefront; renamed from app by hand
  - hostname: shop
    type: nodejs@22
    priority: 1
    zeropsSetup: web
    buildFromGit: https://hq.example.com/git/app-1/appdev
    minContainers: 1

`, "", 1)

	got, err := AddTierService(handEditedStage, composedWorker, "worker", "shop")
	if err != nil {
		t.Fatalf("AddTierService: %v", err)
	}
	if got != withWorker {
		t.Errorf("adding worker after shop:\n--- got\n%s\n--- want\n%s", got, withWorker)
	}
	if again, _ := AddTierService(got, composedWorker, "worker", "shop"); again != got {
		t.Errorf("adding worker a second time changed the tier:\n%s", again)
	}

	got, err = RemoveTierService(handEditedStage, "shop")
	if err != nil {
		t.Fatalf("RemoveTierService: %v", err)
	}
	if got != withoutShop {
		t.Errorf("removing shop:\n--- got\n%s\n--- want\n%s", got, withoutShop)
	}
	if back, err := RemoveTierService(withWorker, "worker"); err != nil || back != handEditedStage {
		t.Errorf("removing the added worker = %v\n%s\nwant main as it was", err, back)
	}
}

// A service added with no sibling of its repository to follow goes last in
// the tier's services, or first in a tier whose services all went; a tier the
// splice cannot read is refused, never written.
func TestTierService_NoAnchorOrUnreadable(t *testing.T) {
	t.Parallel()
	got, err := AddTierService(handEditedStage, composedWorker, "worker", "")
	if err != nil {
		t.Fatalf("AddTierService: %v", err)
	}
	if !strings.HasSuffix(got, "    priority: 5\n\n  - hostname: worker\n    type: nodejs@22\n    priority: 1\n    zeropsSetup: worker\n    buildFromGit: https://hq.example.com/git/app-1/appdev\n    minContainers: 1\n    vault:\n      QUEUE: jobs\n") {
		t.Errorf("worker is not appended last:\n%s", got)
	}
	worker := "  - hostname: worker\n    type: nodejs@22\n    priority: 1\n    zeropsSetup: worker\n    buildFromGit: https://hq.example.com/git/app-1/appdev\n    minContainers: 1\n    vault:\n      QUEUE: jobs\n"
	alone := "project:\n  name: x\nservices:\n" + worker
	emptied, err := RemoveTierService(alone, "worker")
	if err != nil {
		t.Fatalf("RemoveTierService: %v", err)
	}
	for _, empty := range []string{emptied, "project:\n  name: x\nservices: []\n"} {
		if back, err := AddTierService(empty, composedWorker, "worker", "shop"); err != nil || strings.TrimRight(back, "\n") != strings.TrimRight(alone, "\n") {
			t.Errorf("a tier whose services are empty takes worker = %v\n%s\nwant\n%s", err, back, alone)
		}
		if back, err := AddTierServiceInRank(empty, composedWorker, "worker"); err != nil || strings.TrimRight(back, "\n") != strings.TrimRight(alone, "\n") {
			t.Errorf("a tier whose services are empty takes worker in its rank = %v\n%s\nwant\n%s", err, back, alone)
		}
	}
	flow := "project:\n  name: x\nservices: [{hostname: shop, type: nodejs@22}]\n"
	if _, err := AddTierService(flow, composedWorker, "worker", ""); err == nil {
		t.Error("a flow-style services list was written to")
	}
	if _, err := RemoveTierService(flow, "shop"); err == nil {
		t.Error("a service the splice cannot find was reported removed")
	}
}

// A tier the composer wrote — preprocessor secrets, comments and all — is
// read back by the hostname, setup and canonical repository of every
// runtime it builds from a repository with a setup; a managed service never.
func TestHeldRuntimes_ReadsTheComposersOwnTiers(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("testdata", "group_recipe", "medusa-small-production.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, held := range HeldRuntimes(string(body), topology.CanonicalRepoURL) {
		got[held.Hostname] = held.SetupName + " " + held.RepoURL
	}
	want := map[string]string{
		"medusa":    "medusaprod https://hq.example.com/git/app-1/medusadev",
		"nextstore": "nextstoreprod https://hq.example.com/git/app-1/nextstoredev",
	}
	for host, w := range want {
		if got[host] != w {
			t.Errorf("held %s = %q, want %q (all: %v)", host, got[host], w, got)
		}
	}
	if _, managed := got["db"]; managed {
		t.Errorf("a managed service was read as held: %v", got)
	}
}

// composedCache is the composer's tier holding a cache the Mate added.
const composedCache = `services:
  - hostname: cache
    type: valkey@7.2
    mode: NON_HA
    priority: 10

  - hostname: db
    type: postgresql@17
    priority: 10
`

// A managed service the Mate's project gained goes into a tier on main where
// the platform creates it: among the services of its priority, before the
// first that ranks below it, every other line — a person's edits included —
// as main has it.
func TestTierService_AddInRank_ManagedFirst(t *testing.T) {
	t.Parallel()
	cacheEntry := "  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n    priority: 10\n"
	runtimesOnly := "project:\n  name: mono stage\n\nservices:\n  # the storefront\n  - hostname: shop\n    type: nodejs@22\n    priority: 1\n"
	managedOnly := "services:\n  - hostname: db\n    type: postgresql@17\n    priority: 10\n"
	tests := []struct {
		name, main, want string
	}{
		{
			name: "a cache added beside a database goes after it, before the runtimes",
			main: handEditedStage,
			want: strings.Replace(handEditedStage, "    priority: 10\n\n  # the storefront", "    priority: 10\n\n"+cacheEntry+"\n  # the storefront", 1),
		},
		{
			name: "a cache added to a tier of runtimes alone goes first, above a person's comment",
			main: runtimesOnly,
			want: strings.Replace(runtimesOnly, "services:\n", "services:\n"+cacheEntry+"\n", 1),
		},
		{
			name: "a cache added to a tier whose every service ranks with it goes last",
			main: managedOnly,
			want: managedOnly + "\n" + cacheEntry,
		},
		{
			name: "a priority written as a float ranks as its number",
			main: strings.Replace(managedOnly, "priority: 10", "priority: 11.0", 1),
			want: strings.Replace(managedOnly, "priority: 10", "priority: 11.0", 1) + "\n" + cacheEntry,
		},
		{
			name: "a tier that already lists the service is left as it is",
			main: managedOnly + "\n" + cacheEntry,
			want: managedOnly + "\n" + cacheEntry,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := AddTierServiceInRank(tt.main, composedCache, "cache")
			if err != nil {
				t.Fatalf("AddTierServiceInRank: %v", err)
			}
			if got != tt.want {
				t.Errorf("--- got\n%s\n--- want\n%s", got, tt.want)
			}
			if tt.main == tt.want {
				return
			}
			if back, err := RemoveTierService(got, "cache"); err != nil || back != tt.main {
				t.Errorf("taking the cache out again = %v\n%s\nwant main as it was", err, back)
			}
		})
	}

	flow := "project:\n  name: x\nservices: [{hostname: shop, type: nodejs@22}]\n"
	if _, err := AddTierServiceInRank(flow, composedCache, "cache"); err == nil {
		t.Error("a flow-style services list was written to")
	}
	if _, err := AddTierServiceInRank(managedOnly, composedCache, "search"); err == nil {
		t.Error("a service the composed tier does not name was added")
	}
}

// Whether a tier lists a service is what the tier reads as YAML, never how
// its hostname line is written: a tier that lists the service in any shape
// is left as it is, an edit that would read back as anything but main plus
// the one service is refused, and a tier keeps its own line endings.
func TestTierService_AddInRank_ReadsTheTierAsYAML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, main, host string
		want             string // "" with wantErr false: main as it is
		wantErr          bool
	}{
		{
			name: "a tier listing the service with a comment on its hostname line is left as it is",
			main: "services:\n  - hostname: cache  # primary\n    type: valkey@7.2\n    priority: 10\n\n  - hostname: app\n    type: nodejs@22\n    priority: 1\n",
			host: "cache",
		},
		{
			name: "a tier listing the service with its type first is left as it is",
			main: "services:\n  - type: valkey@7.2\n    hostname: cache\n    priority: 10\n\n  - hostname: app\n    type: nodejs@22\n    priority: 1\n",
			host: "cache",
		},
		{
			name: "a tier whose services sit at its key's column takes the service there",
			main: "services:\n- hostname: app\n  type: nodejs@22\n  priority: 1\nproject:\n  name: x\n",
			host: "cache",
			want: "services:\n- hostname: cache\n  type: valkey@7.2\n  mode: NON_HA\n  priority: 10\n\n- hostname: app\n  type: nodejs@22\n  priority: 1\nproject:\n  name: x\n",
		},
		{
			name: "a CRLF tier keeps its own line endings",
			main: "services:\r\n  - hostname: db\r\n    type: postgresql@17\r\n    priority: 10\r\n\r\n  - hostname: app\r\n    type: nodejs@22\r\n    priority: 1\r\n",
			host: "cache",
			want: "services:\r\n  - hostname: db\r\n    type: postgresql@17\r\n    priority: 10\r\n\r\n  - hostname: cache\r\n    type: valkey@7.2\r\n    mode: NON_HA\r\n    priority: 10\r\n\r\n  - hostname: app\r\n    type: nodejs@22\r\n    priority: 1\r\n",
		},
		{
			name: "a tier whose only entry starts with its type takes the service there",
			main: "services:\n- type: nodejs@22\n  hostname: app\n  priority: 1\n",
			host: "cache",
			want: "services:\n- hostname: cache\n  type: valkey@7.2\n  mode: NON_HA\n  priority: 10\n\n- type: nodejs@22\n  hostname: app\n  priority: 1\n",
		},
		{
			name:    "a tier whose entry is not one field a line is refused",
			main:    "services:\n- {hostname: app, type: nodejs@22, priority: 1}\n",
			host:    "cache",
			wantErr: true,
		},
		{
			name: "a list inside an entry is no service",
			main: "services:\n  - type: nodejs@22\n    hostname: app\n    priority: 1\n    extra:\n      - hostname: inner\n        priority: 0\n",
			host: "cache",
			want: "services:\n  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n    priority: 10\n\n  - type: nodejs@22\n    hostname: app\n    priority: 1\n    extra:\n      - hostname: inner\n        priority: 0\n",
		},
		{
			name: "an entry that starts with its type keeps its place before the service",
			main: "services:\n  - type: postgresql@17\n    hostname: db\n    priority: 10\n\n  - hostname: app\n    type: nodejs@22\n    priority: 1\n",
			host: "cache",
			want: "services:\n  - type: postgresql@17\n    hostname: db\n    priority: 10\n\n  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n    priority: 10\n\n  - hostname: app\n    type: nodejs@22\n    priority: 1\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := AddTierServiceInRank(tt.main, composedCache, tt.host)
			if (err != nil) != tt.wantErr {
				t.Fatalf("AddTierServiceInRank error = %v, want error %v:\n%s", err, tt.wantErr, got)
			}
			want := tt.want
			if want == "" {
				want = tt.main
			}
			if got != want {
				t.Errorf("--- got\n%q\n--- want\n%q", got, want)
			}
			if !tt.wantErr && !TierListsService(got, tt.host) {
				t.Errorf("the tier does not list %s as YAML:\n%s", tt.host, got)
			}
		})
	}
}

// What a branch changed of a tier survives main's own changes beside it.
// witness: internal/ops/bundle/group_parts.go | vaultOnly = vaultOnly && (part != "" || sameBesideProject(was, now)) → vaultOnly = vaultOnly && part != ""
// witness: internal/ops/bundle/group_parts.go | 	case !reflect.DeepEqual(kept, was): → 	case false:
// witness: internal/ops/bundle/group_mend.go | || same(onMain, drafts, key) { → {
// witness: internal/ops/bundle/group_mend.go | 		if !same(onMain, stood, key) { → 		if false {
// witness: internal/ops/bundle/group_parts.go | } else if !reflect.DeepEqual(kept, now[part]) { → } else if kept == nil {
// witness: internal/ops/bundle/group_parts.go | addedVaultKeys(stood, kept); vaultOnly || → addedVaultKeys(stood, kept); true || vaultOnly ||
// witness: internal/ops/bundle/group_parts.go | addedVaultKeys(stood, kept); vaultOnly || → addedVaultKeys(stood, kept); vaultOnly && false ||
func TestKeepTierEdits_GSKeepEdits_OnlyWhatBothChangedIsLost(t *testing.T) {
	t.Parallel()
	const cache, cacheInHA = "\n  - hostname: cache\n    type: valkey@7.2\n", "\n  - hostname: cache\n    type: valkey@7.2\n    mode: HA\n"
	const api = "\n  - hostname: api\n    type: nodejs@22\n    vault:\n      A: a\n"
	const before = "project:\n  name: shop\nservices:\n  # the database\n  - hostname: db\n    type: postgresql@18\n\n  - hostname: api\n    type: nodejs@22\n    vault:\n      A: a\n"
	swap := func(body string, pairs ...string) string { return strings.NewReplacer(pairs...).Replace(body) }
	ha := []string{"postgresql@18\n", "postgresql@18\n    mode: HA\n"}
	for _, tc := range []struct {
		name, main, drafted, want string
		lost                      []string
		parted                    string // before, unless a case parts elsewhere
	}{
		{name: "a tier's only service replaced", parted: swap(before, api, ""), main: swap(before, api, "", "shop", "store"), drafted: "project:\n  name: shop\nservices:\n  - hostname: cache\n    type: valkey@7.2\n",
			want: "project:\n  name: store\nservices:\n  - hostname: cache\n    type: valkey@7.2\n"},
		{name: "a service main left alone", main: swap(before, "A: a", "A: b"), drafted: swap(before, ha...), want: swap(before, append(ha, "A: a", "A: b")...)},
		{name: "a line ending of main's own", main: swap(before, "\n", "\r\n"), drafted: swap(before, ha...), want: swap(swap(before, ha...), "\n", "\r\n")},
		{name: "the project's settings", main: swap(before, ha...), drafted: swap(before, "name: shop", "name: store"), want: swap(before, append(ha, "name: shop", "name: store")...)},
		{name: "a value each gave one service", main: swap(before, "A: a\n", "A: a\n      B: b\n"), drafted: swap(before, "A: a\n", "A: a\n      C: c\n"), want: swap(before, "A: a\n", "A: a\n      B: b\n      C: c\n")},
		{name: "a value each gave the project", main: swap(before, "name: shop\n", "name: shop\n  vault:\n    B: b\n"), drafted: swap(before, "name: shop\n", "name: shop\n  vault:\n    C: c\n"), want: swap(before, "name: shop\n", "name: shop\n  vault:\n    B: b\n    C: c\n")},
		{name: "a project value beside another setting", main: swap(before, "name: shop\n", "name: shop\n  vault:\n    B: b\n"), drafted: swap(before, "name: shop\n", "name: store\n  vault:\n    C: c\n"), want: swap(before, "name: shop\n", "name: shop\n  vault:\n    B: b\n"), lost: []string{TierSettings}},
		{name: "a value the branch gave the project, beside main's own comment", main: swap(before, "name: shop\n", "name: shop\n  # ours\n"), drafted: swap(before, "name: shop\n", "name: shop\n  vault:\n    C: c\n"), want: swap(before, "name: shop\n", "name: shop\n  vault:\n    C: c\n  # ours\n")},
		{name: "one value set two ways", main: swap(before, "A: a\n", "A: a\n      B: b\n"), drafted: swap(before, "A: a\n", "A: a\n      B: c\n"), want: swap(before, "A: a\n", "A: a\n      B: b\n"), lost: []string{"api"}},
		{name: "a value both corrected alike, beside one the branch added", main: swap(before, "A: a", "A: b"), drafted: swap(before, "A: a\n", "A: b\n      C: c\n"), want: swap(before, "A: a\n", "A: b\n      C: c\n")},
		{name: "a value both corrected alike, beside one main added", main: swap(before, "A: a\n", "A: b\n      C: c\n"), drafted: swap(before, "A: a", "A: b"), want: swap(before, "A: a\n", "A: b\n      C: c\n")},
		{name: "a value the branch corrected, beside one main added", main: swap(before, "A: a\n", "A: a\n      C: c\n"), drafted: swap(before, "A: a", "A: b"), want: swap(before, "A: a\n", "A: b\n      C: c\n")},
		{name: "a value corrected two ways", main: swap(before, "A: a", "A: c"), drafted: swap(before, "A: a", "A: b"), want: swap(before, "A: a", "A: c"), lost: []string{"api"}},
		{name: "one service changed two ways", main: swap(before, "postgresql@18", "postgresql@17"), drafted: swap(before, ha...), want: swap(before, "postgresql@18", "postgresql@17"), lost: []string{"db"}},
		{name: "a service both added alike", main: before + cache, drafted: before + cache, want: before + cache},
		{name: "a service both added differently", main: before + cache, drafted: before + cacheInHA, want: before + cache, lost: []string{"cache"}},
		{name: "a removed service main left alone", main: before + cache, drafted: swap(before, api, ""), want: swap(before, api, "") + cache},
		{name: "a removed service main changed", main: swap(before, "A: a", "A: b"), drafted: swap(before, api, ""), want: swap(before, "A: a", "A: b"), lost: []string{"api"}},
		{name: "a removed service main linked", main: swap(before, "A: a\n", "A: a\n      B: b\n"), drafted: swap(before, api, ""), want: swap(before, api, "")},
		{name: "a changed service main removed", main: swap(before, api, ""), drafted: swap(before, "nodejs@22", "nodejs@24"), want: swap(before, api, ""), lost: []string{"api"}},
		{name: "a service the branch added", main: swap(before, ha...), drafted: before + cache, want: swap(before, ha...) + cache},
		{name: "a file that does not parse", main: before + cache, drafted: before + "\t:", want: before + cache, lost: []string{TierWhole}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, disputes := KeepTierEdits(tc.main, cmp.Or(tc.parted, before), tc.drafted, nil)
			var lost []string //nolint:prealloc // nil when none is, as tc.lost
			for _, d := range disputes {
				lost = append(lost, d.Part)
			}
			if got != tc.want || !slices.Equal(lost, tc.lost) {
				t.Errorf("KeepTierEdits = %q, lost %q; want %q, lost %q", got, lost, tc.want, tc.lost)
			}
		})
	}
}

// witness: internal/ops/bundle/group_parts.go | 				body, d.Settled = edited, true → 				d.Settled = edited != ""
// witness: internal/ops/bundle/group_parts.go | 		body = drafted → 		body = mainBody
// witness: internal/ops/bundle/group_parts.go | 		case secret: → 		case secret && false:
func TestKeepTierEdits_GSChosen_TheChosenSideIsWritten(t *testing.T) {
	t.Parallel()
	const before = "project:\n  name: shop\nservices:\n  - hostname: db\n    type: postgresql@18\n\n  - hostname: api\n    type: nodejs@22\n    vault:\n      A: a\n"
	swap := func(body string, pairs ...string) string { return strings.NewReplacer(pairs...).Replace(body) }
	const api = "\n  - hostname: api\n    type: nodejs@22\n    vault:\n      A: a\n"
	const cache, cacheInHA = "\n  - hostname: cache\n    type: valkey@7.2\n", "\n  - hostname: cache\n    type: valkey@7.2\n    mode: HA\n"
	const flow = "services: [{hostname: db, type: postgresql@17}]\n"
	for _, tc := range []struct {
		name, part, main, drafted, branch string
		dispute                           TierDispute
	}{
		{name: "a service both added", part: "cache", main: before + cache, drafted: before + cacheInHA, branch: before + cacheInHA,
			dispute: TierDispute{Main: "no mode", Branch: "mode HA"}},
		{name: "a service both changed", part: "db", main: swap(before, "postgresql@18", "postgresql@17") + cache, drafted: swap(before, "postgresql@18", "postgresql@16"), branch: swap(before, "postgresql@18", "postgresql@16") + cache,
			dispute: TierDispute{Main: "type postgresql@17", Branch: "type postgresql@16"}},
		{name: "a value set two ways", part: "api", main: swap(before, "A: a", "A: b"), drafted: swap(before, "A: a", "A: c"), branch: swap(before, "A: a", "A: c"),
			dispute: TierDispute{Main: "its own vault.A", Branch: "its own vault.A"}},
		{name: "a service the branch removed", part: "api", main: swap(before, "nodejs@22", "nodejs@24"), drafted: swap(before, api, ""), branch: swap(before, api, ""),
			dispute: TierDispute{Main: "changed it: type nodejs@24", Branch: "removed it"}},
		{name: "a service main removed", part: "api", main: swap(before, api, ""), drafted: swap(before, "nodejs@22", "nodejs@24"), branch: swap(before, "nodejs@22", "nodejs@24"),
			dispute: TierDispute{Main: "removed it", Branch: "changed it: type nodejs@24"}},
		{name: "the project's settings", part: TierSettings, main: swap(before, "shop", "store"), drafted: swap(before, "shop", "stand"), branch: swap(before, "shop", "stand"),
			dispute: TierDispute{Main: "project.name store", Branch: "project.name stand"}},
		{name: "a file whole", part: TierWhole, main: before + cache, drafted: before + "\t:", branch: before + "\t:",
			dispute: TierDispute{Main: "a file of its own", Branch: "a file that does not parse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.dispute.Part, tc.dispute.Settled = tc.part, true
			for side, want := range map[string]string{KeepMain: tc.main, KeepBranch: tc.branch} {
				if got, disputes := KeepTierEdits(tc.main, before, tc.drafted, map[string]string{tc.part: side}); got != want || !slices.Equal(disputes, []TierDispute{tc.dispute}) {
					t.Errorf("%s chosen: %q, %+v; want %q, %+v", side, got, disputes, want, tc.dispute)
				}
			}
		})
	}
	unwritten, disputes := KeepTierEdits(flow, before, swap(before, "postgresql@18", "postgresql@16"), map[string]string{"db": KeepBranch})
	if unwritten != flow || len(disputes) == 0 || disputes[len(disputes)-1].Settled || !disputes[len(disputes)-1].Unwritten {
		t.Errorf("a file laid out its own way: %q, %+v; want main's, the choice unwritten", unwritten, disputes)
	}
}

// witness: internal/ops/bundle/group_parts.go | if !kept && !shared { → if !kept && (!shared || shared) {
// witness: internal/ops/bundle/group_parts.go | slices.Sorted(maps.Keys(composedVaults[host])) { → slices.Sorted(maps.Keys(composedVaults["web"])) {
func TestTierOwnValues_DVOwn_WhatAServiceOfMainLacks(t *testing.T) {
	t.Parallel()
	const main = "project:\n  name: shop\n  vault:\n    REGION: eu\nservices:\n  - hostname: webdev\n    type: swarm@1\n\n  - hostname: web\n    type: nodejs@22\n    vault:\n      A: main\n"
	const composed = "project:\n  name: shop\nservices:\n  - hostname: webdev\n    type: swarm@1\n    vault:\n      API_URL: http://api\n\n  - hostname: web\n    type: nodejs@22\n    vault:\n      A: mine\n      B: b\n      REGION: us\n\n  - hostname: new\n    type: nodejs@22\n    vault:\n      C: c\n"
	if got := TierOwnValues(main, composed); len(got) != 2 || !slices.Equal(got["webdev"], []string{"API_URL"}) || !slices.Equal(got["web"], []string{"B"}) {
		t.Errorf("TierOwnValues = %v", got)
	}
}

// A value taken out leaves the file as it was before it went in.
// witness: internal/ops/bundle/group_parts.go | drops = slices.ContainsFunc(keys, func(key string) bool { return strings.HasPrefix(text, key+":") }) → drops = slices.ContainsFunc(keys, func(key string) bool { return strings.HasPrefix(text, key) })
// witness: internal/ops/bundle/group_parts.go | 	if left == 0 { → 	if false {
func TestRemoveTierVaultValues_DVRemove_TakesOutWhatWasAdded(t *testing.T) {
	t.Parallel()
	const bare = "#zeropsPreprocessor=on\nproject:\n  name: shop\n\n# The services.\nservices:\n  - hostname: web\n    type: nodejs@22\n    vault:\n      TOKEN_OLD: a\n\n  - hostname: api\n    type: nodejs@22\n"
	composed := strings.NewReplacer("  name: shop\n", "  name: shop\n  vault:\n    SECRET:\n      value: <@generateRandomString(<32>)>\n      sensitive: true\n    REGION: eu\n",
		"      TOKEN_OLD: a\n", "      TOKEN_OLD: a\n      TOKEN: b\n", "api\n    type: nodejs@22\n", "api\n    type: nodejs@22\n    vault:\n      LINK: http://web\n").Replace(bare)
	for _, body := range []string{bare, strings.ReplaceAll(bare, "\n", "\r\n")} {
		edited := body
		values := map[string][]string{"": {"REGION", "SECRET"}, "web": {"TOKEN"}, "api": {"LINK"}}
		for host, keys := range values {
			var err error
			if edited, err = AddTierServiceVault(edited, composed, host, keys); err != nil {
				t.Fatal(err)
			}
		}
		for host, keys := range values {
			before := edited
			var err error
			if edited, err = RemoveTierVaultValues(edited, host, append(keys, "NOT_THERE")); err != nil || edited == before {
				t.Fatalf("%s: %v, body\n%s", host, err, edited)
			}
		}
		if edited != body {
			t.Errorf("after adding and removing:\n%s\nwant\n%s", edited, body)
		}
	}
	if same, err := RemoveTierVaultValues(bare, "gone", []string{"A"}); err != nil || same != bare {
		t.Errorf("a service the tier lacks: %v", err)
	}
	if same, err := RemoveTierVaultValues("project: {name: shop, vault: {A: a}}\nservices: []\n", "", []string{"A"}); err == nil || !strings.Contains(same, "A: a") {
		t.Errorf("a vault laid out its own way was edited: %q, %v", same, err)
	}
}
