package ops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// gitOver answers what git holds from git, and everything else as before.
type gitOver struct {
	SSHDeployer
	git *leaseSSH
}

func (s gitOver) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if strings.Contains(command, "status --porcelain") || strings.Contains(command, "rev-list --count") {
		return s.git.ExecSSH(ctx, host, command)
	}
	return s.SSHDeployer.ExecSSH(ctx, host, command)
}

// The pool or Zerops changes its mind right after the copy was read again. The
// store stands over its bound with another branch's only upload.
//
// witness: internal/ops/lease_keep.go | return c.folder != "" && c.gone → return c.folder != ""
func TestLeaseRelease_LPKeepOwn_NothingHeardAfterTheSaveRemovesOne(t *testing.T) {
	zeropsSilent := func(gf *groupFixture) {
		gf.deps.Client.(*platform.Mock).WithError("ListServicesDirect", errors.New("no answer")).WithError("ListServices", errors.New("no answer"))
	}
	refuse := func(gf *groupFixture, host string) {
		answers := map[string]string{"hqpool-3": "!! upload\n"}
		answers[host] += "?? notes.txt\n"
		gf.answerGuard(answers, nil)
	}
	gone := func(pool *poolOrch) {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		pool.containers = nil
	}
	const siblingGone = "a refused return hears that a sibling is gone"
	for _, tt := range []struct {
		name, route string
		parked      bool
		then        func(gf *groupFixture)
	}{
		{siblingGone, "one copy", false, func(gf *groupFixture) {
			refuse(gf, "hqpool-3")
			gone(gf.web)
		}},
		{"a refused branch hears that the copy is gone", "whole branch", false, func(gf *groupFixture) {
			refuse(gf, "webpool-7")
			gone(gf.hq)
		}},
		{"Zerops does not say where the pool is", "one copy", false, zeropsSilent},
		{"Zerops does not say where the pool is", "whole branch", false, zeropsSilent},
		{"the copy is gone before it is parked again", "one copy", true, func(gf *groupFixture) {
			refuse(gf, "hqpool-3")
			gone(gf.hq)
		}},
		{"the copy is gone before it is parked again", "whole branch", true, func(gf *groupFixture) {
			refuse(gf, "hqpool-3")
			gone(gf.hq)
		}},
		{"the copy is gone before it is parked again", "deleted service", true, func(gf *groupFixture) { gone(gf.hq) }},
	} {
		t.Run(tt.route+" "+tt.name, func(t *testing.T) {
			var gf *groupFixture
			if tt.name == siblingGone {
				rf := newRewireFixture(t)
				rf.acquire(t, groupHQPool, groupWebPool)
				gf = rf.groupFixture
			} else {
				gf, _ = releaseExample(t, false)
			}
			ssh, _ := keptRelease(t, gf)
			if tt.parked {
				if _, err := LeasePark(t.Context(), gf.deps, "hqpool-3"); err != nil {
					t.Fatal(err)
				}
			}
			old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), keptMateLimit+1)
			if tt.route == "deleted service" {
				ssh.listed = func(read int32) {
					if read == 2 {
						tt.then(gf)
					}
				}
			} else {
				ssh.after = func(int32) { tt.then(gf) }
			}
			words := keptAttempt(t, gf, tt.route, platform.NewPlatformError(platform.ErrAPIRateLimited, "no", ""))
			left := keptFolders(t, gf.deps)
			own := slices.DeleteFunc(slices.Clone(left), func(folder string) bool { return folder == old })
			if !slices.Contains(left, old) || len(own) != 1 || !strings.Contains(words, own[0]) {
				t.Fatalf("left %v and said %s", left, words)
			}
		})
	}
}
