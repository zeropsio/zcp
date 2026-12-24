package ops

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/platform"
)

// A Go app's first build compiles the standard library: 38 to 150 s on a
// pool container's one core, of which 13 to 17 are the app and its modules.
// The container stands free for about a minute and a half before a new app's
// first acquire, so zcp compiles there meanwhile (docs/spec-workflows.md §8
// DP-48), and the start names that release to the agent that writes go.mod:
// a go.mod asking for another toolchain compiles that one's library anew.

const (
	goReleaseURL     = "https://go.dev/VERSION?m=text"
	goReleaseTimeout = 3 * time.Second
	// warmGoCloneWait is how many seconds the compile waits for the clone of
	// the pool's repository, whose go.mod says what to compile.
	warmGoCloneWait = 20
	// warmGoCommon is what a web app imports of the standard library: compiled
	// first, since an acquire can come at any moment.
	warmGoCommon = "net/http html/template database/sql encoding/json log/slog embed crypto/rand net/http/httptest testing"
)

var (
	goType        = regexp.MustCompile(`(^|/)go(lang)?@`)
	goReleaseLine = regexp.MustCompile(`^go1\.\d+(\.\d+)?$`)
)

// IsGoType is whether a part of this type builds Go.
func IsGoType(serviceType string) bool { return goType.MatchString(serviceType) }

// GoRelease is Go's current release ("go1.27.5"), "" when go.dev does not say:
// then the agent chooses as it would without it.
func GoRelease(ctx context.Context) string {
	return readGoRelease(ctx, httpc.Within(goReleaseTimeout))
}

func readGoRelease(ctx context.Context, client HTTPDoer) string {
	ctx, cancel := context.WithTimeout(ctx, goReleaseTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, goReleaseURL, nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	first, _, _ := strings.Cut(string(body), "\n")
	if first = strings.TrimSpace(first); goReleaseLine.MatchString(first) {
		return first
	}
	return ""
}

// compileGo starts the compile in each of ids still free. A pool's own type
// says nothing of its technology, so the container's `go` command decides.
func (w *LeaseWarm) compileGo(ctx context.Context, d LeaseDeps, rp *resolvedPool, ids []string, cloned bool) {
	for _, id := range ids {
		c, err := d.containerByID(ctx, rp, id)
		if err != nil || !isWarm(c) || platform.ValidateContainerHostname(c.Hostname) != nil {
			continue
		}
		if _, err := w.runLaunch(ctx, d.SSH, c.Hostname, leaseWarmGoCommand(LeaseWorkDir, cloned), false); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] warm container %s: Go is not compiled ahead: %s\n", c.Hostname, sshFailureText(err))
		}
	}
}

// leaseWarmGoCommand starts the compile, detached in a session of its own and
// at the lowest priority, its output in $HOME/.zcp/warm/go.log. It holds go.lock
// while it runs and leaves at once when a checkout already took the container
// (the taken mark). A repository with a go.mod gets its own toolchain, modules
// and packages; any other the standard library of the release go.dev names, the
// one GoRelease tells the agent, or of the container's own Go when it names none.
func leaseWarmGoCommand(workDir string, cloned bool) string {
	wait := ":"
	if cloned {
		wait = "i=0; while [ $i -lt " + strconv.Itoa(warmGoCloneWait) + " ] && ! grep -qx done " + shellQuote(workDir+"/.git/"+leaseWarmStateFile) + " 2>/dev/null; do sleep 1; i=$((i+1)); done"
	}
	compile := strings.Join([]string{
		`cd "$HOME/.zcp/warm" || exit 1`,
		"exec " + leaseCheckoutLockFD + ">go.lock",
		"flock -n " + leaseCheckoutLockFD + " || exit 0",
		`echo "$$" > go.pid`,
		"[ -e taken ] && exit 0",
		wait,
		"if [ -f " + shellQuote(workDir+"/go.mod") + " ]; then",
		"cd " + shellQuote(workDir) + " && nice -n 19 go build -buildvcs=false -o /dev/null ./... && nice -n 19 go vet ./...",
		"exit",
		"fi",
		`r=$(curl -fsS -m 5 ` + shellQuote(goReleaseURL) + ` 2>/dev/null | head -n 1 | grep -xE 'go1[.][0-9]+([.][0-9]+)?') && export GOTOOLCHAIN="$r"`,
		"nice -n 19 go build " + warmGoCommon + " && nice -n 19 go vet " + warmGoCommon + " && nice -n 19 go build std",
	}, "\n")
	return strings.Join([]string{
		"for c in go flock setsid nice; do command -v $c >/dev/null 2>&1 || exit 0; done",
		`d="$HOME/.zcp/warm"`,
		`mkdir -p "$d" || exit 1`,
		"setsid sh -c " + shellQuote(compile) + ` </dev/null >"$d/go.log" 2>&1 &`,
	}, "\n")
}

// leaseWarmGoStop is the checkout's step that takes the core back: it marks the
// container taken, so a compile not begun never does, and ends a running one's
// whole process group. What it compiled stays in the build cache.
const leaseWarmGoStop = `{ if mkdir -p "$HOME/.zcp/warm" 2>/dev/null && : > "$HOME/.zcp/warm/taken" && [ -f "$HOME/.zcp/warm/go.lock" ] && ` +
	`command -v flock >/dev/null 2>&1 && ! flock -n "$HOME/.zcp/warm/go.lock" true; then ` +
	`p=$(cat "$HOME/.zcp/warm/go.pid" 2>/dev/null); [ -z "$p" ] || kill -s TERM -- "-$p" 2>/dev/null; fi; :; }`
