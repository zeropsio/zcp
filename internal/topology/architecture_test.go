package topology_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const internalPath = "github.com/zeropsio/zcp/internal/"

// testSupport are the packages any package's test files may import; each imports no internal package.
var testSupport = []string{"testexec", "testgit", "testhttp", "testrace"}

// internalImports is what one package may import from internal/, each name relative to it.
type internalImports struct {
	imports string // its product files
	tests   string // its test files besides, testSupport apart
}

// allowedImports is the one list of which package may import which (docs/spec-architecture.md says
// why). It holds exactly the edges the code has, so a new edge is a line a reviewer reads here, and
// one nobody uses any more cannot come back unseen.
var allowedImports = map[string]internalImports{
	// No internal import but httpc: the platform API, the shared vocabulary, and the packages every layer may use.
	"platform":         {imports: "httpc platform/watch", tests: "platform/apitest"},
	"platform/watch":   {imports: "httpc"},
	"platform/apitest": {imports: "platform"},
	"topology":         {},
	"deployend":        {imports: "platform topology"},
	"httpc":            {},
	"runtime":          {},
	"release":          {},
	"loader":           {},
	"links":            {},
	"preprocess":       {},
	"recipe":           {},
	"telemetry/wire":   {},
	"devsup":           {},
	"held":             {},
	"testexec":         {},
	"testgit":          {},
	"testhttp":         {},
	"testrace":         {},
	// Services over those: a schema, HQ, the Mate install, sign-in, the update.
	"schema":     {imports: "httpc topology"},
	"catalog":    {imports: "schema"},
	"knowledge":  {imports: "schema topology"},
	"sync":       {imports: "httpc knowledge schema"},
	"content":    {imports: "knowledge platform runtime state state/*", tests: "eval schema"},
	"capture":    {imports: "content"},
	"telemetry":  {imports: "httpc telemetry/wire"},
	"ingest":     {imports: "telemetry/wire"},
	"skillpacks": {imports: "topology"},
	"update":     {imports: "httpc release"},
	"crossing":   {imports: "loader release"},
	"hq":         {imports: "held httpc platform runtime topology", tests: "hq/hqtest"},
	"hq/hqtest":  {imports: "hq"},
	"mate":       {imports: "hq httpc links loader platform release runtime schema state state/* topology update"},
	"auth":       {imports: "hq mate platform runtime state state/*", tests: "ops"},
	// zcp's state folder: "state/*" is every store of it, for its line and for who imports one. No store
	// imports another.
	"state":               {imports: "state/internal/disk"},
	"state/internal/disk": {},
	"state/*":             {imports: "hq links platform state state/internal/disk topology"},
	// Layer 3: workflow decides, ops acts; neither imports the other, tools or authoring.
	"workflow":          {imports: "capture content deployend hq httpc knowledge platform runtime schema state state/* topology"},
	"ops":               {imports: "auth content deployend devsup held hq httpc links mate ops/bundle ops/git ops/inventory ops/wiring platform platform/watch preprocess runtime schema state state/* topology update", tests: "hq/hqtest ops/devservertest ops/origintest"},
	"ops/bundle":        {imports: "devsup held ops/wiring platform recipe schema topology", tests: "preprocess"},
	"ops/git":           {imports: "platform topology"},
	"ops/inventory":     {imports: "platform"},
	"ops/wiring":        {imports: "topology"},
	"ops/devservertest": {imports: "devsup platform"},
	"ops/origintest":    {},
	"envclass":          {imports: "ops/inventory platform topology"},
	// Layer 4: the MCP handlers, the server, init, and zcp work, which runs the side work.
	"tools":         {imports: "auth content deployend devsup envclass held hq httpc knowledge links mate ops ops/bundle ops/git ops/inventory ops/wiring platform platform/watch preprocess recipe runtime schema state state/* topology update workflow", tests: "hq/hqtest ops/devservertest ops/origintest server"},
	"server":        {imports: "auth authoring/port authoring/recipe capture content httpc knowledge ops platform runtime schema state state/* telemetry telemetry/wire tools workflow", tests: "hq hq/hqtest ops/devservertest topology"},
	"init":          {imports: "content hq init/adapters loader mate ops platform runtime state state/* update workflow", tests: "topology"},
	"init/adapters": {imports: "content dataconsole/extension runtime"},
	"service":       {imports: "hq mate matestart platform runtime state state/* tools update workflow"},
	"matestart":     {imports: "hq mate ops platform runtime state state/* topology"},
	// Subsystems composed at few places; who may import them is their own test's (docs/spec-architecture.md).
	"authoring/analyze":                        {imports: "authoring/recipe"},
	"authoring/port":                           {imports: "authoring/publish authoring/recipe platform schema state state/* sync topology"},
	"authoring/publish":                        {imports: "authoring/recipe platform sync topology"},
	"authoring/recipe":                         {imports: "knowledge schema topology"},
	"captureinspector":                         {imports: "captureinspector/internal/web"},
	"captureinspector/internal/projection":     {imports: "capture"},
	"captureinspector/internal/web":            {imports: "capture captureinspector/internal/projection"},
	"dataconsole":                              {},
	"dataconsole/console":                      {imports: "dataconsole/console/provider dataconsole/console/safety"},
	"dataconsole/console/provider":             {},
	"dataconsole/console/provider/conformance": {imports: "dataconsole/console/provider", tests: "dataconsole/console/provider/document dataconsole/console/provider/factory dataconsole/console/provider/object dataconsole/console/seed"},
	"dataconsole/console/provider/document":    {imports: "dataconsole/console/provider"},
	"dataconsole/console/provider/factory":     {imports: "dataconsole/console/provider dataconsole/console/provider/document dataconsole/console/provider/kv dataconsole/console/provider/object dataconsole/console/provider/stream dataconsole/console/provider/tabular"},
	"dataconsole/console/provider/kv":          {imports: "dataconsole/console/provider"},
	"dataconsole/console/provider/object":      {imports: "dataconsole/console/provider"},
	"dataconsole/console/provider/stream":      {imports: "dataconsole/console/provider"},
	"dataconsole/console/provider/tabular":     {imports: "dataconsole/console/provider"},
	"dataconsole/console/safety":               {imports: "dataconsole/console/provider"},
	"dataconsole/console/seed":                 {imports: "dataconsole/console/provider"},
	"dataconsole/console/server":               {imports: "dataconsole/console dataconsole/console/provider", tests: "dataconsole/console/safety dataconsole/console/webui"},
	"dataconsole/console/webui":                {},
	"dataconsole/extension":                    {imports: "dataconsole/console/webui"},
	"dataconsole/zcpadapter":                   {imports: "auth dataconsole/console dataconsole/console/provider ops platform topology"},
	"eval":                                     {imports: "capture content httpc init knowledge ops platform runtime schema state state/* topology workflow", tests: "auth server"},
	"eval/farm":                                {imports: "capture eval httpc ops platform", tests: "schema"},
	"eval/farm/console":                        {imports: "eval eval/farm eval/farm/observer"},
	"eval/farm/observer":                       {imports: "eval eval/farm"},
}

// landing are the edges that may still be unused while the state folder's records move to their stores.
func landing(pkg, name string) bool {
	return strings.HasPrefix(name, "state") || pkg == "state/*"
}

// importName is a package's name in allowedImports.
func importName(pkg string) string {
	if strings.HasPrefix(pkg, "state/") && pkg != "state/internal/disk" {
		return "state/*"
	}
	return pkg
}

// witness: internal/state/leases/record.go | "github.com/zeropsio/zcp/internal/topology" → "github.com/zeropsio/zcp/internal/state/pools"
// witness: internal/ops/discover.go | "github.com/zeropsio/zcp/internal/topology" → "github.com/zeropsio/zcp/internal/workflow"
func TestArchitecture_ARImports_EachPackageImportsExactlyItsList(t *testing.T) {
	t.Parallel()
	product, tests := map[string][]string{}, map[string][]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(file, ".go") {
			return nil
		}
		parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		dir := path.Dir(strings.TrimPrefix(filepath.ToSlash(file), "../"))
		pkg := importName(dir)
		found := product
		if strings.HasSuffix(file, "_test.go") {
			found = tests
		}
		found[pkg] = append(found[pkg], "") // a package without an internal import needs its line too
		for _, imp := range parsed.Imports {
			name, internal := strings.CutPrefix(strings.Trim(imp.Path.Value, `"`), internalPath)
			if internal && name != dir && !slices.Contains(found[pkg], importName(name)) {
				found[pkg] = append(found[pkg], importName(name))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read internal/: %v", err)
	}
	for _, found := range []map[string][]string{product, tests} {
		for pkg := range found {
			if _, listed := allowedImports[pkg]; !listed {
				t.Errorf("internal/%s has no line in allowedImports", pkg)
			}
		}
	}
	for pkg, allowed := range allowedImports {
		imports, testImports := strings.Fields(allowed.imports), strings.Fields(allowed.tests)
		for _, name := range product[pkg] {
			if name != "" && !slices.Contains(imports, name) {
				t.Errorf("internal/%s imports %s, which allowedImports does not list for it", pkg, name)
			}
		}
		for _, name := range tests[pkg] {
			if name != "" && !slices.Contains(slices.Concat(imports, testImports, testSupport), name) {
				t.Errorf("internal/%s's tests import %s, which allowedImports does not list for them", pkg, name)
			}
		}
		for _, name := range imports {
			if !slices.Contains(product[pkg], name) && !landing(pkg, name) {
				t.Errorf("allowedImports lets internal/%s import %s, which it does not: delete the entry", pkg, name)
			}
		}
		for _, name := range testImports {
			if !slices.Contains(tests[pkg], name) {
				t.Errorf("allowedImports lets internal/%s's tests import %s, which they do not: delete the entry", pkg, name)
			}
		}
	}
}
