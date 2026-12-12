package ops

import "testing"

// witness: internal/ops/stage_definition.go | if main.DeployIgnore != head.DeployIgnore { → if false {
// witness: internal/ops/stage_definition.go | for _, entry := range resolveExtends(raw.Zerops) { → for _, entry := range raw.Zerops {
// witness: internal/ops/stage_definition.go | if pool != "" && server.Service == pool && server.Port > 0 { → if false {
func TestStageDefinition_PWDefinition_ComparesWhatThePreparationReads(t *testing.T) {
	t.Parallel()
	const (
		placeholder = "zerops:\n  - setup: app\n    build:\n      deployFiles: .zcp/stage-placeholder/~\n    run:\n      start: zsc noop --silent\n  - setup: apppool\n    run:\n      start: zsc noop\n"
		realSetup   = "zerops:\n  - setup: app\n    build:\n      buildCommands: [npm run build]\n      deployFiles: dist/~\n    run:\n      start: npx serve -s .\n      ports:\n        - port: 3000\n          httpSupport: true\n  - setup: apppool\n    run:\n      start: zsc noop\n"
		reordered   = "zerops:\n  - setup: apppool\n    run:\n      start: zsc noop\n  - run:\n      start: zsc noop --silent\n    setup: app\n    build:\n      deployFiles: .zcp/stage-placeholder/~\n"
		otherSetup  = "zerops:\n  - setup: app\n    build:\n      deployFiles: .zcp/stage-placeholder/~\n    run:\n      start: zsc noop --silent\n  - setup: apppool\n    run:\n      start: zsc noop\n      envVariables:\n        A: b\n"
		base        = "zerops:\n  - setup: base\n    run:\n      start: node a.js\n  - setup: app\n    extends: base\n"
		baseMoved   = "zerops:\n  - setup: base\n    run:\n      start: node b.js\n  - setup: app\n    extends: base\n"
		servers     = `{"version":1,"servers":[{"name":"web","port":3000,"command":"npm run dev","service":"apppool"}]}`
		serversCmd  = `{"version":1,"servers":[{"name":"web","port":3000,"command":"npm run dev -- --host","service":"apppool"}]}`
		serversPort = `{"version":1,"servers":[{"name":"web","port":5173,"command":"npm run dev","service":"apppool"}]}`
		wired       = `{"version":1,"siblingEnv":{"API":"apipool"},"servers":[{"name":"web","port":3000,"command":"npm run dev","service":"apppool"}]}`
	)
	for _, tc := range []struct {
		name       string
		main, head StageDefinition
		want       bool
	}{
		{"code only", StageDefinition{ZeropsYaml: placeholder}, StageDefinition{ZeropsYaml: placeholder}, false},
		{"first real setup", StageDefinition{ZeropsYaml: placeholder}, StageDefinition{ZeropsYaml: realSetup}, true},
		{"key order and comments", StageDefinition{ZeropsYaml: placeholder}, StageDefinition{ZeropsYaml: "# note\n" + reordered}, false},
		{"another setup only", StageDefinition{ZeropsYaml: placeholder}, StageDefinition{ZeropsYaml: otherSetup}, false},
		{"an extended setup moved", StageDefinition{ZeropsYaml: base}, StageDefinition{ZeropsYaml: baseMoved}, true},
		{"setup removed", StageDefinition{ZeropsYaml: placeholder}, StageDefinition{}, true},
		{"deployignore added", StageDefinition{ZeropsYaml: realSetup}, StageDefinition{ZeropsYaml: realSetup, DeployIgnore: "src\n"}, true},
		{"dev-server command", StageDefinition{ZeropsYaml: realSetup, DevServers: servers}, StageDefinition{ZeropsYaml: realSetup, DevServers: serversCmd}, false},
		{"dev-server port", StageDefinition{ZeropsYaml: realSetup, DevServers: servers}, StageDefinition{ZeropsYaml: realSetup, DevServers: serversPort}, true},
		{"first listener", StageDefinition{ZeropsYaml: realSetup}, StageDefinition{ZeropsYaml: realSetup, DevServers: servers}, true},
		{"sibling wiring", StageDefinition{ZeropsYaml: realSetup, DevServers: servers}, StageDefinition{ZeropsYaml: realSetup, DevServers: wired}, true},
		{"unparsable yaml edited", StageDefinition{ZeropsYaml: "zerops: ["}, StageDefinition{ZeropsYaml: "zerops: [["}, true},
	} {
		if got := StageDefinitionChanged(tc.main, tc.head, "app", "apppool"); got != tc.want {
			t.Errorf("%s: changed = %v, want %v", tc.name, got, tc.want)
		}
	}
}
