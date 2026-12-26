package tools

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// HC-BUILDREADS — a hand-over whose stage has the address of the part its pool
// calls, but builds without it, is refused with the line that gives it.
// witness: internal/ops/preview_service.go | return strings.HasPrefix(base[strings.LastIndex(base, "/")+1:], "static") → return strings.HasPrefix(base[strings.LastIndex(base, "/")+1:], "statics")
// witness: internal/ops/preview_service.go | if plain.MatchString(fmt.Sprint(value)) { → if plain.MatchString(fmt.Sprint(value)[:0]) {
// witness: internal/ops/preview_service.go | if plain.MatchString(strings.Join(commands, "\n")) { → if plain.MatchString(strings.Join(commands[:0], "\n")) {
// witness: internal/ops/preview_service.go | if _, given := vars[name]; given { → if _, given := vars[name]; given && false {
// witness: internal/ops/preview_service.go | run["envReplace"]; replaced { → run["envReplace"]; replaced && false {
// witness: internal/tools/handover_preview.go | return err == nil && !named → return err == nil && (named || !named)
func TestHandover_HCBuildReads_AnAddressTheBuildMissesIsRefused(t *testing.T) {
	t.Parallel()
	const address = "https://apistage-3ca5-3000.prg1.zerops.app"
	for _, tt := range []struct {
		name, base, build string
		inScript, unread  bool
		refused           bool
	}{
		{name: "a command of a static page reads the plain name", base: "static@1.0", build: "      buildCommands:\n        - echo \"$API_URL\" > config.js\n", refused: true},
		{name: "the build's list refers to the plain name", base: "static@1.0", build: "      envVariables:\n        API_URL: ${API_URL}\n      buildCommands:\n        - sh config.sh\n", refused: true},
		{name: "nothing in a static page's build names it", base: "alpine/static@1.0", build: "      buildCommands:\n        - sh config.sh\n", refused: true},
		{name: "a server's build bakes the plain name in", base: "nodejs@22", build: "      buildCommands:\n        - VITE_API=${API_URL} npm run build\n", refused: true},
		{name: "a server reads it from its environment", base: "nodejs@22", build: "      buildCommands:\n        - npm ci\n"},
		{name: "the build's list has it", base: "static@1.0", build: "      envVariables:\n        API_URL: ${RUNTIME_API_URL}\n      buildCommands:\n        - sh config.sh\n"},
		{name: "the build's list gives it a value of its own", base: "static@1.0", build: "      envVariables:\n        API_URL: /api\n      buildCommands:\n        - echo \"$API_URL\" > config.js\n"},
		{name: "the site's files get it at its start", base: "static@1.0\n      envReplace:\n        delimiter: \"%%\"\n        target: ./config.js", build: "      buildCommands:\n        - sh config.sh\n"},
		{name: "a script reads the build's name of it", base: "static@1.0", build: "      buildCommands:\n        - sh config.sh\n", inScript: true},
		{name: "the code did not read", base: "static@1.0", build: "      buildCommands:\n        - sh config.sh\n", unread: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := "zerops:\n  - setup: webpool\n    run:\n      base: nodejs@22\n      envVariables:\n        API_URL: https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app\n" +
				"  - setup: web\n    build:\n      base: nodejs@22\n" + tt.build + "    run:\n      base: " + tt.base + "\n"
			held := handoverCopy{repo: "app", asked: ops.Affecting{Touched: []string{"app"}, Stated: []hq.PartRef{{Repo: "app", Part: "webstage"}}},
				before: func(context.Context, string) (string, error) { return "", nil },
				names: func(_ context.Context, word string) (bool, error) {
					if tt.unread {
						return false, errors.New("ssh: no answer")
					}
					return tt.inScript && word == "RUNTIME_API_URL" || strings.Contains(body, word), nil
				}}
			err := held.callerRefusal(t.Context(), "zerops.yaml", body, "webpool", topology.StageRef{Hostname: "webstage", SetupName: "web"},
				wiring.Names{Parts: []string{"apistage", "webstage"}, SubdomainHost: "3ca5.prg1.zerops.app"},
				func(context.Context, string) (stageGiven, error) {
					return stageGiven{own: map[string]string{"API_URL": address}}, nil
				})
			if !tt.refused {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				return
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, "webstage has the address of apistage in API_URL") ||
				!strings.Contains(pe.Suggestion, "In setup web add to build.envVariables the line API_URL: ${RUNTIME_API_URL}.") {
				t.Fatalf("got %v, want a refusal naming the part, the variable and the build's line", err)
			}
		})
	}
}
