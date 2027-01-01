package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// The one pool template's repository half (docs/spec-mate.md §2.8b B-10):
// what a pooled part needs on the repository's main — a pool setup named
// after its pool, a stage setup named after the part, and the dev-server
// declaration's previewPortBase and static-part servers. SeedFiles writes it on HQ's empty first
// commit, onto a change SeedOnto admits; CheckPoolSetups says what a main holding code lacks of it,
// through pool-migrate's own predicates, so a setup pool-migrate's image step
// accepts is accepted here. The pool's import half is bundle.PoolStanza: the
// AI Agent tier in bundle writes it and bundle cannot import ops, while this
// half reads through ParseZeropsYmlContent and the zcp-devsup facts ops owns,
// so the template spans the two packages by the import direction.

// SeedPreviewPortBase is the previewPortBase the seed declares: the value
// zcp's pool guidance names.
const SeedPreviewPortBase = 4000

// seedIdleStart is a stage setup's run.start in the seed: the idle start
// zcp teaches for a runtime with no application yet.
const seedIdleStart = "zsc noop --silent"

// PoolPart is one pooled part as the template reads it: the part (its stage
// setup's name), its pool and stage hostnames, the dev and resolved stage types, and
// the pool's maxContainers (devsup.PoolContainerCeiling for 0).
type PoolPart struct {
	Part          string
	Pool          string
	Stage         string
	DevType       string
	StageType     string
	MaxContainers int
}

// maxContainers is the pool's maxContainers the preview ports follow.
func (p PoolPart) maxContainers() int {
	if p.MaxContainers > 0 {
		return p.MaxContainers
	}
	return devsup.PoolContainerCeiling
}

// seedDoc is the seed's zerops.yaml.
type seedDoc struct {
	Zerops []seedSetup `yaml:"zerops"`
}

type seedSetup struct {
	Setup string    `yaml:"setup"`
	Build seedBuild `yaml:"build"`
	Run   seedRun   `yaml:"run"`
}

type seedBuild struct {
	Base          string    `yaml:"base"`
	BuildCommands []string  `yaml:"buildCommands,omitempty"`
	DeployFiles   string    `yaml:"deployFiles,omitempty"`
	Cache         keptBuild `yaml:"cache,omitempty"`
}

// keptBuild is a build.cache of true, written with its reason beside it: whoever
// replaces the seeded build reads there why the line stays.
type keptBuild bool

func (k keptBuild) MarshalYAML() (any, error) {
	return &yaml.Node{
		Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(bool(k)),
		LineComment: "# Keep: without it Zerops deletes the build container after each build, which can cut off the whole project for seconds.",
	}, nil
}

type seedRun struct {
	Base            string     `yaml:"base"`
	Ports           []seedPort `yaml:"ports,omitempty"`
	PrepareCommands []string   `yaml:"prepareCommands,omitempty"`
	Start           string     `yaml:"start,omitempty"`
}

type seedPort struct {
	Port        int  `yaml:"port"`
	HTTPSupport bool `yaml:"httpSupport"`
}

// SeedBaseError names a base the catalog cannot supply for a part's seed.
type SeedBaseError struct {
	Part  string
	Type  string
	Field string
	Base  string
}

func (e *SeedBaseError) Error() string {
	return fmt.Sprintf("part %q of type %q: %s base %q is not listed by Zerops", e.Part, e.Type, e.Field, e.Base)
}

type seedPartBases struct {
	build, poolRun string
}

// seedBases uses the dev type for the build and pool run bases and checks
// the stage run base the plan resolved.
func seedBases(typ, stageType string, catalog *schema.Schemas) (seedPartBases, error) {
	bases := seedPartBases{build: typ, poolRun: typ}
	switch topology.RuntimeClassFor(typ) {
	case topology.RuntimeStatic:
		base, ok := catalog.NewestBuildBase("nodejs")
		if !ok {
			return seedPartBases{}, &SeedBaseError{Type: typ, Field: "build.base"}
		}
		if os := topology.OSPrefix(typ); os != "" {
			base = os + "/" + base
		}
		bases.build = base
		bases.poolRun = base
	case topology.RuntimeImplicitWeb:
		_, version, found := strings.Cut(typ, "@")
		version, _, _ = strings.Cut(version, "+")
		phpBase := ""
		if found && version != "" {
			phpBase = "php@" + version
			if os := topology.OSPrefix(typ); os != "" {
				phpBase = os + "/" + phpBase
			}
		}
		bases.build = phpBase
	case topology.RuntimeDynamic, topology.RuntimeManaged, topology.RuntimePool, topology.RuntimeSandbox, topology.RuntimeUnknown:
		// Other classes use the type as supplied.
	}
	if !catalog.HasBuildBase(bases.build) {
		return seedPartBases{}, &SeedBaseError{Type: typ, Field: "build.base", Base: bases.build}
	}
	if !catalog.HasRunBase(bases.poolRun) {
		return seedPartBases{}, &SeedBaseError{Type: typ, Field: "run.base", Base: bases.poolRun}
	}
	if !catalog.HasRunBase(stageType) {
		return seedPartBases{}, &SeedBaseError{Type: stageType, Field: "run.base", Base: stageType}
	}
	return bases, nil
}

// SeedFiles composes the pool and stage setups and the dev-server declaration.
func SeedFiles(parts []PoolPart, catalog *schema.Schemas) (map[string]string, error) {
	doc := seedDoc{Zerops: make([]seedSetup, 0, 2*len(parts))}
	servers := []devsup.Server{}
	for _, p := range parts {
		bases, err := partBases(p, catalog)
		if err != nil {
			return nil, fmt.Errorf("compose seed: %w", err)
		}
		doc.Zerops = append(doc.Zerops, poolSetupOf(p, bases, SeedPreviewPortBase))
		if topology.RuntimeClassFor(p.DevType) == topology.RuntimeStatic {
			// Each declaration's ports must be distinct, even across pools.
			servers = append(servers, staticPreviewServer(p, SeedPreviewPortBase-1-len(servers)))
		}
		doc.Zerops = append(doc.Zerops, stageSetupOf(p, bases))
	}
	body, err := encodeSetups(doc)
	if err != nil {
		return nil, fmt.Errorf("encode the seed's %s: %w", zeropsYmlPrimary, err)
	}
	stages := map[string]bool{}
	for _, p := range parts {
		stages[p.Part] = true
	}
	body = commentSetups(body, ContainersComment, stages)
	decl, err := json.MarshalIndent(devsup.Declaration{Version: 1, PreviewPortBase: SeedPreviewPortBase, Servers: servers}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode the seed's %s: %w", devsup.DeclarationPath, err)
	}
	return map[string]string{
		zeropsYmlPrimary:       body,
		devsup.DeclarationPath: string(decl) + "\n",
	}, nil
}

// partBases is the part's build and pool run bases, a base the catalog does
// not list refused naming the part.
func partBases(p PoolPart, catalog *schema.Schemas) (seedPartBases, error) {
	bases, err := seedBases(p.DevType, p.StageType, catalog)
	if err != nil {
		var baseErr *SeedBaseError
		if errors.As(err, &baseErr) {
			baseErr.Part = p.Part
		}
		return seedPartBases{}, err
	}
	return bases, nil
}

// poolSetupOf is the part's pool setup: the part's toolchain under the
// supervisor, one preview port per container above previewPortBase.
func poolSetupOf(p PoolPart, bases seedPartBases, previewPortBase int) seedSetup {
	ports := make([]seedPort, 0, p.maxContainers())
	for port := previewPortBase + 1; port <= previewPortBase+p.maxContainers(); port++ {
		ports = append(ports, seedPort{Port: port, HTTPSupport: true})
	}
	return seedSetup{
		Setup: p.Pool,
		Build: seedBuild{Base: bases.build},
		Run: seedRun{
			Base:  bases.poolRun,
			Ports: ports,
			Start: DevsupStart,
		},
	}
}

// stagePlaceholderDir is where the template's stage setup builds its one
// page, inside the build's own copy of the checkout.
const stagePlaceholderDir = ".zcp/stage-placeholder"

// stageSetupOf is the part's stage setup: one page saying the part is not
// built yet, deployed on the resolved stage type, idle where that type takes
// a start command. zcp does not know the part's build, and a static or PHP
// stage serves every file it is given, so the checkout is never deployed:
// the repository's source would be served on the stage's public address.
// Production builds this setup too, so it keeps its build container.
func stageSetupOf(p PoolPart, bases seedPartBases) seedSetup {
	page := fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>Not built yet</title>`+
		`<p>This stage shows a placeholder. Its setup %q does not build the part yet: write its build there and deploy again.</p>`, p.Part)
	stage := seedSetup{
		Setup: p.Part,
		Build: seedBuild{
			Base: bases.build,
			BuildCommands: []string{"mkdir -p " + stagePlaceholderDir + " && printf '%s\\n' " + shellQuote(page) +
				" > " + stagePlaceholderDir + "/index.html"},
			DeployFiles: stagePlaceholderDir + "/~",
			Cache:       true,
		},
		Run: seedRun{Base: p.StageType},
	}
	if topology.RuntimeClassFor(p.StageType) == topology.RuntimeDynamic {
		stage.Run.Start = seedIdleStart
	}
	return stage
}

// StageSetupBuildsPart reports whether setup in main's zerops file builds the
// part: false while it is still the template's placeholder (stageSetupOf), a
// person's own setup being never one. false too for a file without the setup.
func StageSetupBuildsPart(zeropsYaml, setup string) (bool, error) {
	doc, err := ParseZeropsYmlContent([]byte(zeropsYaml), "")
	if err != nil {
		return false, err
	}
	if doc == nil {
		return false, nil
	}
	entry := doc.FindEntry(setup)
	return entry != nil && !entry.deploysPlaceholder(), nil
}

// PlaceholderSetups names the setups of zeropsYaml that still build the
// template's page (stageSetupOf); none for a file that does not parse.
func PlaceholderSetups(zeropsYaml string) []string {
	doc, err := ParseZeropsYmlContent([]byte(zeropsYaml), "")
	if err != nil || doc == nil {
		return nil
	}
	var names []string
	for _, name := range doc.SetupNames() {
		if entry := doc.FindEntry(name); entry != nil && entry.deploysPlaceholder() {
			names = append(names, name)
		}
	}
	return names
}

func (e *ZeropsYmlEntry) deploysPlaceholder() bool {
	return slices.ContainsFunc(e.Build.deployFilesList(), func(f string) bool {
		return strings.HasPrefix(strings.TrimPrefix(f, "./"), stagePlaceholderDir)
	})
}

// staticPreviewCommand starts a static part's preview server, up to its version.
const staticPreviewCommand = "npx --yes node-http-server@"

// staticPreviewServer is a static part's preview server on port: it serves
// the checkout, scoped to the part's pool.
func staticPreviewServer(p PoolPart, port int) devsup.Server {
	return devsup.Server{
		Name: p.Pool, Service: p.Pool, Port: port, Preview: true,
		Command: staticPreviewCommand + "9.0.2 --port " + strconv.Itoa(port),
	}
}

// IsStaticPreviewServer says server is the one zcp declares for a static part
// (staticPreviewServer), of any version.
func IsStaticPreviewServer(server devsup.Server) bool {
	return strings.HasPrefix(server.Command, staticPreviewCommand)
}

// encodeSetups is doc as a zerops.yaml, two spaces an indent.
func encodeSetups(doc any) (string, error) {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// ContainersComment is what the seed writes above the setup production builds:
// what several containers ask of the code, and last the note (SetupContainers).
const ContainersComment = `# Keep the last line: it sets how many containers run, two or more from the first Preview on. Every deploy replaces
# them, so what must last or be shared lives in the database, Valkey or Object Storage, never in the app's memory or on
# its disk. Where two cannot run at once, write there instead: one, because <what people would notice>.
# containers: several`

// commentSetups writes comment above each of names' items in body, a
// zerops.yaml encodeSetups wrote.
func commentSetups(body, comment string, names map[string]bool) string {
	var out strings.Builder
	for line := range strings.SplitAfterSeq(body, "\n") {
		if m := setupItemLine.FindStringSubmatch(strings.TrimRight(line, "\n")); m != nil && names[m[2]] {
			for c := range strings.SplitSeq(comment, "\n") {
				out.WriteString(m[1] + c + "\n")
			}
		}
		out.WriteString(line)
	}
	return out.String()
}

// SeedTitle is the seed change's title and its commit's message head.
const SeedTitle = "Set up the pooled parts"

// SeedMain is what a repository's main is to the seed.
type SeedMain int

const (
	// SeedMainEmpty is HQ's own empty first commit: the one main HQ's Core
	// lands a first change onto, so the seed goes there.
	SeedMainEmpty SeedMain = iota
	// SeedMainWritten holds a file: it is written nothing, its setups are
	// checked.
	SeedMainWritten
	// SeedMainUnborn is a repository with no main (a person made it empty):
	// HQ never lands a first change there, so only a person writes it.
	SeedMainUnborn
)

// SeedMainOf is main as HQ answers it — found false when the repository has
// no main, paths the files its head holds — to the seed.
func SeedMainOf(found bool, paths []string) SeedMain {
	switch {
	case !found:
		return SeedMainUnborn
	case len(paths) > 0:
		return SeedMainWritten
	}
	return SeedMainEmpty
}

// SeedChange is the change HQ answered the seed's open with and its head.
type SeedChange struct {
	Created   bool     // HQ opened it for this ask, not handed back an open one
	Title     string   // its title
	Worked    bool     // somebody wrote on it, or its branch holds a commit zcp did not write
	HeadFound bool     // its branch has a head
	HeadTree  string   // the head's tree
	HeadPaths []string // the files the head holds
}

// SeedWrite is what the seed writes onto the change HQ answered.
type SeedWrite int

const (
	// SeedWriteRoot is a commit of the seed with no parent: the change's
	// branch has no head.
	SeedWriteRoot SeedWrite = iota
	// SeedWriteOnHead is a commit of the seed on the head, which holds the
	// seed's files with other content (a seed of an older template).
	SeedWriteOnHead
	// SeedWriteNothing: the head is the seed already, from a run that stopped.
	SeedWriteNothing
	// SeedWriteRefused: the change is not the seed's, somebody worked on it, or
	// its head holds other files; nothing is written onto it.
	SeedWriteRefused
)

// SeedOnto is what the seed, tree seedTree holding files, writes onto the
// change c: only onto a change opened for the seed — one HQ opened for this
// ask or an open one titled SeedTitle — and over a head only when that head
// holds exactly the seed's files as zcp wrote them. Any other change HQ hands back (the Mate's
// default change of code, a recipe change) is refused untouched.
func SeedOnto(c SeedChange, seedTree string, files map[string]string) SeedWrite {
	switch {
	case !c.Created && c.Title != SeedTitle:
		return SeedWriteRefused
	case !c.HeadFound:
		return SeedWriteRoot
	case c.HeadTree == seedTree:
		return SeedWriteNothing
	case c.Worked:
		return SeedWriteRefused
	case len(c.HeadPaths) != len(files):
		return SeedWriteRefused
	}
	for _, path := range c.HeadPaths {
		if _, ok := files[path]; !ok {
			return SeedWriteRefused
		}
	}
	return SeedWriteOnHead
}

// SeedOrphaned is whether the seed change HQ did not land is left without a
// use: main was written (mainWritten) and not by the seed's landing
// (seedOnMain false: the seed's commit is not in main's history). Closed then,
// never left open; a seed that landed with its answer lost is not closed.
func SeedOrphaned(mainWritten, seedOnMain bool) bool {
	return mainWritten && !seedOnMain
}

// SeedLeftOpen is whether a change of the Mate in the repository, by its
// title and state as HQ lists it, is a seed change an earlier run left open:
// a plan sent again onto a main another wrote reads it against main
// (SeedOrphaned), never leaving it open for good.
func SeedLeftOpen(title, state string) bool {
	return state == hq.ChangeOpen && title == SeedTitle
}

// SeedCloseDone is whether HQ's answer err to closing an orphaned seed change
// leaves the seed settled: closed now, or no longer open (409
// change_not_open), merged beneath a change that landed on top of it or
// closed meanwhile, which fails no plan.
func SeedCloseDone(err error) bool {
	var refused *hq.RefusedError
	return err == nil || errors.As(err, &refused) && refused.Reason == "change_not_open"
}

// SetupGaps is what main lacks for its parts, one line per gap that names the
// setup or the key: Pool for their dev pools, Stage for their stages. A gap of
// the whole zerops.yaml is in both.
type SetupGaps struct{ Pool, Stage []string }

// All is every gap once, the pools' first.
func (g SetupGaps) All() []string {
	all := slices.Clone(g.Pool)
	for _, gap := range g.Stage {
		if !slices.Contains(all, gap) {
			all = append(all, gap)
		}
	}
	return all
}

// CheckPoolSetups is what a main whose zerops.yaml content is zeropsYaml and
// whose dev-server declaration content is declaration ("" for a file it does
// not hold) lacks for parts. A pool needs its setup, the setup's `zcp-devsup
// run`, a preview port (poolSetupPortsMessage) and the declaration's
// previewPortBase. A stage needs its own setup alone.
func CheckPoolSetups(zeropsYaml, declaration string, parts []PoolPart) SetupGaps {
	var gaps SetupGaps
	var doc *ZeropsYmlDoc
	whole := ""
	switch parsed, err := ParseZeropsYmlContent([]byte(zeropsYaml), zeropsYmlPrimary); {
	case strings.TrimSpace(zeropsYaml) == "":
		whole = fmt.Sprintf("main holds no %s: add the setups %s to it.", zeropsYmlPrimary, strings.Join(poolPartSetups(parts), ", "))
	case err != nil:
		whole = fmt.Sprintf("%s does not parse: %v.", zeropsYmlPrimary, err)
	default:
		doc = parsed
	}
	if whole != "" {
		gaps.Pool, gaps.Stage = append(gaps.Pool, whole), append(gaps.Stage, whole)
	}

	base, baseOK := 0, false
	const how = "a lease answers its preview on previewPortBase + its container's stable number (ZEROPS_StableNumber), 1 … maxContainers"
	if strings.TrimSpace(declaration) == "" {
		gaps.Pool = append(gaps.Pool, fmt.Sprintf("main holds no %s, so no previewPortBase is set: declare `\"previewPortBase\": <port>` there (%s).", devsup.DeclarationPath, how))
	} else {
		decl, err := devsup.ParseDeclaration([]byte(declaration))
		highest := 0
		for _, p := range parts {
			highest = max(highest, p.maxContainers())
		}
		switch {
		case err != nil:
			gaps.Pool = append(gaps.Pool, fmt.Sprintf("%s does not parse: %v.", devsup.DeclarationPath, err))
		case poolPreviewBaseUnset(decl.PreviewPortBase):
			gaps.Pool = append(gaps.Pool, fmt.Sprintf("%s sets no previewPortBase: add `\"previewPortBase\": <port>` (%s).", devsup.DeclarationPath, how))
		case poolPreviewBaseTooHigh(decl.PreviewPortBase, highest):
			gaps.Pool = append(gaps.Pool, fmt.Sprintf("previewPortBase %d in %s puts the last preview port at %d, past %d, the highest port a container declares: lower it.", decl.PreviewPortBase, devsup.DeclarationPath, decl.PreviewPortBase+highest, poolMigrateHighestPort))
		default:
			base, baseOK = decl.PreviewPortBase, true
		}
	}
	if doc == nil {
		return gaps
	}

	for _, p := range parts {
		pool := doc.FindEntry(p.Pool)
		if pool == nil {
			gaps.Pool = append(gaps.Pool, fmt.Sprintf("%s has no pool setup %q: a deploy to the pool %s builds the setup named after it.", zeropsYmlPrimary, p.Pool, p.Pool))
		} else {
			if msg := poolSetupStartMessage(pool, p.Pool); msg != "" {
				gaps.Pool = append(gaps.Pool, msg)
			}
			if baseOK {
				if msg := poolSetupPortsMessage(pool, p.Pool, base, p.maxContainers()); msg != "" {
					gaps.Pool = append(gaps.Pool, msg)
				}
			}
		}
		if doc.FindEntry(p.Part) == nil {
			gaps.Stage = append(gaps.Stage, fmt.Sprintf("%s has no stage setup %q: the stage %s builds the part by the setup named after it.", zeropsYmlPrimary, p.Part, p.Stage))
		}
	}
	return gaps
}

// poolPartSetups are the setups parts need, each pool's then its part's.
func poolPartSetups(parts []PoolPart) []string {
	out := make([]string, 0, 2*len(parts))
	for _, p := range parts {
		out = append(out, strconv.Quote(p.Pool), strconv.Quote(p.Part))
	}
	return out
}
