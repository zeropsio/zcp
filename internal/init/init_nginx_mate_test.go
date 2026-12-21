// Tests for: the nginx locations that publish mate (Zerops Mate) and its
// readiness route, on the same 8080 origin code-server already owns — and
// their absence when ZCP_MATE_ENABLED is unset.
//
// NOT parallel — RunNginx reads VSCODE_PASSWORD/ZCP_MATE_ENABLED and writes
// through package-level paths.
package init_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
)

// renderNginx runs RunNginx into a temp file and returns the rendered config.
// An empty password renders the no-auth shape; mateEnabled sets ZCP_MATE_ENABLED
// so the caller controls whether the mate-shaped locations render at all.
func renderNginx(t *testing.T, password string, mateEnabled bool) string {
	t.Helper()
	tmpDir := t.TempDir()
	outputPath := filepath.Join(tmpDir, "nginx.conf")
	zcpinit.SetNginxOutputPath(outputPath)
	zcpinit.SetNginxDirs([]string{filepath.Join(tmpDir, "log")})
	zcpinit.SetNginxOwner(os.Geteuid(), os.Getegid())
	t.Cleanup(func() {
		zcpinit.ResetNginxOutputPath()
		zcpinit.ResetNginxDirs()
		zcpinit.ResetNginxOwner()
	})
	t.Setenv("VSCODE_PASSWORD", password)
	if mateEnabled {
		t.Setenv("ZCP_MATE_ENABLED", "1")
	}

	if err := zcpinit.RunNginxWithRotationPath(filepath.Join(tmpDir, "logrotate-nginx")); err != nil {
		t.Fatalf("RunNginx(): %v", err)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read nginx.conf: %v", err)
	}
	return string(data)
}

// locationBlock returns the body of the location whose header line starts with
// header, so a test can assert about ONE block rather than the whole file.
func locationBlock(t *testing.T, conf, header string) string {
	t.Helper()
	idx := strings.Index(conf, header)
	if idx < 0 {
		t.Fatalf("nginx.conf has no %q block:\n%s", header, conf)
	}
	rest := conf[idx:]
	depth := 0
	for i, r := range rest {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return rest[:i+1]
			}
		}
	}
	t.Fatalf("unbalanced braces after %q", header)
	return ""
}

// TestRunNginx_MateOutsideCookieGate is the whole point of D2's "one door": the
// mate server owns its own authentication (a Zerops identity, not a shared
// container password), and a browser client has to reach it BEFORE it holds
// any code-server cookie. So the location renders identically with and without
// VSCODE_PASSWORD, and never consults the cookie map.
func TestRunNginx_MateOutsideCookieGate(t *testing.T) {
	for _, password := range []string{"alnum123token", ""} {
		conf := renderNginx(t, password, true)
		block := locationBlock(t, conf, "location "+mate.BasePath+"/ {")
		if strings.Contains(block, "zcp_cookie_ok") {
			t.Errorf("the mate location must not sit behind the code-server cookie gate:\n%s", block)
		}
	}
}

// TestRunNginx_MateProxyStripsThePrefix locks the upstream form S0.5 verified end
// to end (mint → token → ws-ticket → 101 through nginx and the Zerops L7). The
// TRAILING SLASH is load-bearing: it strips the prefix, so the mate server's own
// routes stay at the loopback root. Without it mate's SPA catch-all answers any
// mis-prefixed API call with 200 index.html — a base-path bug that looks like
// "the app loads but nothing works" instead of a 404.
func TestRunNginx_MateProxyStripsThePrefix(t *testing.T) {
	conf := renderNginx(t, "alnum123token", true)
	block := locationBlock(t, conf, "location "+mate.BasePath+"/ {")

	tests := []struct {
		name     string
		contains string
	}{
		{"proxies through the upstream with the trailing slash", "proxy_pass http://mate_backend/;"},
		{"HTTP/1.1 for the websocket upgrade", "proxy_http_version 1.1;"},
		{"clears the connection header for reuse", `proxy_set_header Connection "";`},
		{"keeps a long-lived socket open", "proxy_read_timeout 86400s;"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(block, tt.contains) {
				t.Errorf("the mate location must contain %q:\n%s", tt.contains, block)
			}
		})
	}
}

func TestRunNginx_MateKeepaliveAndWebsocket(t *testing.T) {
	for _, password := range []string{"alnum123token", ""} {
		conf := renderNginx(t, password, true)
		upstream := locationBlock(t, conf, "upstream mate_backend {")
		for _, want := range []string{"server 127.0.0.1:3773;", "keepalive 16;"} {
			if !strings.Contains(upstream, want) {
				t.Errorf("mate upstream must contain %q", want)
			}
		}
		ws := locationBlock(t, conf, "location = "+mate.BasePath+"/ws {")
		for _, want := range []string{
			"proxy_pass http://mate_backend/ws;",
			"proxy_http_version 1.1;",
			"proxy_set_header Upgrade $http_upgrade;",
			"proxy_set_header Connection $connection_upgrade;",
			"proxy_read_timeout 86400s;",
		} {
			if !strings.Contains(ws, want) {
				t.Errorf("mate websocket must contain %q", want)
			}
		}
	}
}

// TestRunNginx_ClosesCodeServerProxyDoorToMate: code-server's own /proxy/<port>/
// and /absproxy/<port>/ reach any loopback port for anyone holding the
// container cookie — a second, differently-authenticated door into the same
// server. Owner decision: one door. The regex location is evaluated before the
// prefix `location /` that hands requests to code-server, so this closes it.
func TestRunNginx_ClosesCodeServerProxyDoorToMate(t *testing.T) {
	for _, password := range []string{"alnum123token", ""} {
		conf := renderNginx(t, password, true)
		block := locationBlock(t, conf, "location ~ ^/(abs)?proxy/3773(/|$) {")
		if !strings.Contains(block, "return 404;") {
			t.Errorf("the second door must be closed, not merely rerouted:\n%s", block)
		}
	}
}

// TestRunNginx_HealthzServesTheInitMarker locks the readiness contract: the
// marker `zcp init` wrote is served verbatim, outside the auth gate, so a
// client can tell "still initializing" from "broken" before it holds any
// credential — and can watch initAt move across a restart. No proxy and no
// process is involved, which is why it answers even when everything else in
// the container is down.
func TestRunNginx_HealthzServesTheInitMarker(t *testing.T) {
	for _, password := range []string{"alnum123token", ""} {
		conf := renderNginx(t, password, true)
		block := locationBlock(t, conf, "location = "+mate.BasePath+"/healthz {")

		if strings.Contains(block, "zcp_cookie_ok") {
			t.Errorf("%s/healthz must stay outside the auth gate:\n%s", mate.BasePath, block)
		}
		if !strings.Contains(block, "alias "+mate.InitMarkerPath+";") {
			t.Errorf("%s/healthz must serve the init marker at %s:\n%s", mate.BasePath, mate.InitMarkerPath, block)
		}
		if !strings.Contains(block, "application/json") {
			t.Errorf("%s/healthz must answer as JSON:\n%s", mate.BasePath, block)
		}
	}
}

// TestRunNginx_HealthzHasCORSForCrossOriginProbe: the hosted mate web client (a
// different origin) probes GET {BasePath}/healthz with a header-less
// fetch(..., {redirect:"manual"}) before it holds any credential, so the
// browser needs an Access-Control-Allow-Origin on every readiness response —
// both the marker-present branch and the uninitialized fallback — or a
// healthy container reads as "TypeError: Failed to fetch" instead of ready.
// The body is a non-secret two-field JSON, so "*" is fine. Nothing else may
// gain the header: the mate location answers its own CORS, and the
// cookie-gated code-server location is consumed same-origin only.
func TestRunNginx_HealthzHasCORSForCrossOriginProbe(t *testing.T) {
	const corsHeader = `add_header Access-Control-Allow-Origin "*" always;`

	for _, password := range []string{"alnum123token", ""} {
		conf := renderNginx(t, password, true)

		for _, header := range []string{"location = " + mate.BasePath + "/healthz {", "location @zcp_healthz_uninitialized {"} {
			block := locationBlock(t, conf, header)
			if !strings.Contains(block, corsHeader) {
				t.Errorf("%s must allow a cross-origin read:\n%s", header, block)
			}
		}

		if got := strings.Count(conf, "Access-Control-Allow-Origin"); got != 2 {
			t.Errorf("Access-Control-Allow-Origin must appear exactly on the two readiness branches, got %d occurrences:\n%s", got, conf)
		}

		codeServer := locationBlock(t, conf, "location / {")
		if strings.Contains(codeServer, "Access-Control-Allow-Origin") {
			t.Errorf("the cookie-gated code-server location must stay CORS-less:\n%s", codeServer)
		}
	}
}

// TestRunNginx_HealthzFallbackIsValidJSON: before the first `zcp init`
// finishes there is no marker to serve. The fallback must still be a parseable
// answer with initComplete false — a bare 404 would leave a polling client
// unable to tell "not yet" from "no such route".
func TestRunNginx_HealthzFallbackIsValidJSON(t *testing.T) {
	conf := renderNginx(t, "alnum123token", true)
	block := locationBlock(t, conf, "location @zcp_healthz_uninitialized {")

	start := strings.Index(block, "'")
	end := strings.LastIndex(block, "'")
	if start < 0 || end <= start {
		t.Fatalf("the fallback must return a literal body:\n%s", block)
	}
	body := block[start+1 : end]

	var marker struct {
		InitComplete bool    `json:"initComplete"`
		InitAt       *string `json:"initAt"`
	}
	if err := json.Unmarshal([]byte(body), &marker); err != nil {
		t.Fatalf("the fallback body must parse as JSON: %v (body %q)", err, body)
	}
	if marker.InitComplete {
		t.Error("a container with no marker has not completed init")
	}
	if marker.InitAt != nil {
		t.Errorf("a container with no marker has no init time, got %q", *marker.InitAt)
	}
}

// TestRunNginx_MateDisabled_RendersNoMateSurface locks the converse of every test
// above: with ZCP_MATE_ENABLED unset, none of the mate-shaped locations render at
// all — no {{.MateBasePath}}/ proxy, no closed door on the loopback port, no
// {{.MateBasePath}}/healthz readiness route and no @zcp_healthz_uninitialized
// fallback. Port 3773 is then reachable only through code-server's own
// /proxy/<port>/ door, and no route in this config answers any form of
// "healthz" — the container's root /healthz stays unclaimed. Everything else
// (the cookie gate, the code-server proxy, the CSP header, the websocket
// upgrade headers, location /) must still render exactly as it does with the
// flag on.
func TestRunNginx_MateDisabled_RendersNoMateSurface(t *testing.T) {
	tests := []struct {
		name     string
		password string
	}{
		{"flag off, password set", "alnum123token"},
		{"flag off, no password", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := renderNginx(t, tt.password, false)

			for _, absent := range []string{mate.BasePath, "3773", mate.InitMarkerPath, "mate_backend", "keepalive"} {
				if strings.Contains(conf, absent) {
					t.Errorf("with ZCP_MATE_ENABLED unset, config must not contain %q:\n%s", absent, conf)
				}
			}
			if strings.Contains(strings.ToLower(conf), "healthz") {
				t.Errorf("with ZCP_MATE_ENABLED unset, config must not answer any form of /healthz:\n%s", conf)
			}

			present := []string{
				"proxy_pass http://127.0.0.1:8081",
				"frame-ancestors",
				"proxy_set_header Upgrade $http_upgrade;",
				"proxy_set_header Connection $connection_upgrade;",
				"location / {",
			}
			if tt.password != "" {
				present = append(present, "zcp_cookie_ok", "/zcp-auth/"+tt.password)
			}
			for _, want := range present {
				if !strings.Contains(conf, want) {
					t.Errorf("with ZCP_MATE_ENABLED unset, config must still contain %q:\n%s", want, conf)
				}
			}
		})
	}
}

// Not parallel: renderNginx changes package paths and environment.
func TestRunNginx_LogsUseSystemJournal(t *testing.T) {
	for _, tt := range []struct {
		name     string
		password string
		mate     bool
	}{
		{"mate with auth", "alnum123token", true},
		{"mate without auth", "", true},
		{"editor with auth", "alnum123token", false},
		{"editor without auth", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf := renderNginx(t, tt.password, tt.mate)
			for _, want := range []string{
				"error_log syslog:server=unix:/dev/log,facility=local1,tag=nginx,severity=error;",
				"access_log syslog:server=unix:/dev/log,facility=local1,tag=nginx,severity=info;",
			} {
				if !strings.Contains(conf, want) {
					t.Errorf("journal logging must contain %q", want)
				}
			}
			if strings.Contains(conf, "/var/log/nginx") {
				t.Error("nginx must not depend on rotated file logs")
			}
		})
	}
}

// TestRunNginx_MateWsBudgetsPerSource: /mate/ws admits a socket before it
// authenticates, and a ticket in its first frame takes one of the Mate's 64 HQ
// redeem slots, so anonymous sockets from one source could hold them all. The
// upgrade location carries a rate and an open-socket budget, keyed on the
// visitor the Zerops L7 names in X-Real-IP: $remote_addr is the balancer, one
// address for every visitor, and a budget on it would throttle everyone together.
// witness: internal/content/templates/nginx.conf.tmpl | limit_req zone=mate_ws_upgrades burst=40 nodelay; → (removed)
func TestNginx_NGWSBUDGET_PerSourceOnTheUpgradeOnly(t *testing.T) {
	conf := renderNginx(t, "", true)
	ws := locationBlock(t, conf, "location = /mate/ws {")
	for _, want := range []string{
		"limit_req zone=mate_ws_upgrades burst=40 nodelay;",
		"limit_conn mate_ws_sockets 40;",
		"limit_req_status 429;",
		"limit_conn_status 429;",
	} {
		if !strings.Contains(ws, want) {
			t.Errorf("/mate/ws block lacks %q:\n%s", want, ws)
		}
	}
	for _, want := range []string{
		"limit_req_zone $mate_ws_source zone=mate_ws_upgrades:1m rate=2r/s;",
		"limit_conn_zone $mate_ws_source zone=mate_ws_sockets:1m;",
		"map $http_x_real_ip $mate_ws_source {",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx.conf lacks %q", want)
		}
	}
	if strings.Contains(conf, "limit_req_zone $binary_remote_addr") || strings.Contains(conf, "limit_conn_zone $binary_remote_addr") {
		t.Error("a budget keyed on the balancer's address throttles every visitor together")
	}
	// Only the upgrade carries the budget: the page, its assets and readiness stay free.
	if strings.Contains(locationBlock(t, conf, "location /mate/ {"), "limit_") {
		t.Error("the /mate/ location must not carry the ws budget")
	}
}
