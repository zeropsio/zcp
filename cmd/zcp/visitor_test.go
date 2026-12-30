package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
)

const (
	visitorNamed   = "You're in Ellis's server. Its owner sees when somebody comes in, and which way.\n"
	visitorUnnamed = "You're in a Mate's server. Its owner sees when somebody comes in, and which way.\n"
)

// VL-TRUE: the line names the Mate's owner of now, leaves the name out when it
// is not known, and is absent where no owner would see the visit.
// witness: cmd/zcp/visitor.go | if !d.mate || !d.watched(ctx) { → if !d.mate {
// witness: cmd/zcp/visitor.go | if !d.mate || !d.watched(ctx) { → if !d.watched(ctx) {
// witness: cmd/zcp/visitor.go | read <- answer{none: err == nil} → read <- answer{}
// witness: cmd/zcp/visitor.go | 			name = "" → 			name = id
// witness: cmd/zcp/visitor.go | return !unicode.IsPrint(r) → return unicode.IsUpper(r) && r == 0
// witness: cmd/zcp/visitor.go | 	case <-ctx.Done(): → 	case <-context.Background().Done():
func TestRunVisitorCmd_VLTrue_NamesTheOwnerOnlyAsKnown(t *testing.T) {
	t.Parallel()
	down := errors.New("no answer")
	for name, tc := range map[string]struct {
		noMate, unwatched, hangs bool
		owner, name              string
		ownerErr, nameErr        error
		want                     string
	}{
		"the owner's name":           {owner: "u1", name: " Ellis ", want: visitorNamed},
		"HQ does not answer":         {ownerErr: down, want: visitorUnnamed},
		"Zerops does not answer":     {owner: "u1", name: "half", nameErr: down, want: visitorUnnamed},
		"no such member":             {owner: "u1", want: visitorUnnamed},
		"a name drives the terminal": {owner: "u1", name: "Ellis\x1b[2J", want: visitorUnnamed},
		"an answer that never comes": {owner: "u1", hangs: true, want: visitorUnnamed},
		"a Mate without an owner":    {},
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
					owner: func() (string, error) {
						if tc.hangs {
							<-ended
						}
						return tc.owner, tc.ownerErr
					},
					name: func(context.Context, string) (string, error) { return tc.name, tc.nameErr },
				})
				close(ended)
				if code != 0 || stdout.String() != tc.want {
					t.Errorf("exit %d, %q; want 0, %q", code, stdout.String(), tc.want)
				}
			})
		})
	}
}
