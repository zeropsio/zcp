package main

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/hq"
)

const (
	visitorNamed   = "You're in Ellis's server. Its owner sees when somebody comes in, and which way.\n"
	visitorUnnamed = "You're in a Mate's server. Its owner sees when somebody comes in, and which way.\n"
)

// VL-TRUE: the line names the Mate as HQ names it now, leaves the name out when
// HQ does not serve, and is absent where no owner would see the visit.
// witness: cmd/zcp/visitor.go | if !d.mate || !d.watched(ctx) { → if !d.mate {
// witness: cmd/zcp/visitor.go | if !d.mate || !d.watched(ctx) { → if !d.watched(ctx) {
// witness: cmd/zcp/visitor.go | a.err != nil && !hq.IsUnavailable(a.err) || → a.err != nil && hq.IsUnavailable(nil) ||
// witness: cmd/zcp/visitor.go | || a.err == nil && a.owner == "" { → {
// witness: cmd/zcp/visitor.go | return !unicode.IsPrint(r) → return unicode.IsUpper(r) && r == 0
// witness: cmd/zcp/visitor.go | 	case <-ctx.Done(): → 	case <-context.Background().Done():
func TestRunVisitorCmd_VLTrue_NamesTheMateOnlyAsKnown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		noMate, unwatched, hangs bool
		owner, name              string
		err                      error
		want                     string
	}{
		"the Mate's name":            {owner: "u1", name: " Ellis ", want: visitorNamed},
		"HQ does not serve":          {err: &hq.UnavailableError{}, want: visitorUnnamed},
		"no name":                    {owner: "u1", want: visitorUnnamed},
		"a name drives the terminal": {owner: "u1", name: "Ellis\x1b[2J", want: visitorUnnamed},
		"an answer that never comes": {owner: "u1", hangs: true, want: visitorUnnamed},
		"a Mate without an owner":    {name: "Ellis"},
		"a Mate HQ refuses":          {err: &hq.RefusedError{Status: 403, Code: "forbidden"}},
		"an unclaimed pool item":     {err: hq.ErrNoIdentity},
		"no watcher":                 {unwatched: true, owner: "u1", name: "Ellis"},
		"no Mate":                    {noMate: true, owner: "u1", name: "Ellis"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ended := make(chan struct{})
				var stdout strings.Builder
				code := runVisitorCmd(nil, &stdout, visitorDeps{
					mate:    !tc.noMate,
					watched: func(context.Context) bool { return !tc.unwatched },
					read: func() (string, string, error) {
						if tc.hangs {
							<-ended
						}
						return tc.owner, tc.name, tc.err
					},
				})
				close(ended)
				if code != 0 || stdout.String() != tc.want {
					t.Errorf("exit %d, %q; want 0, %q", code, stdout.String(), tc.want)
				}
			})
		})
	}
}
