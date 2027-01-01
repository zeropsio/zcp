package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
)

// witness: internal/tools/origin.go | r.Name != req.Repo && r.Origin.Stopped() → r.Name == req.Repo && r.Origin.Stopped()
func TestOriginRequest_ORElsewhere_AnotherRepositorysStoppedConnectionIsNamed(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/shop"
	app := "a1"
	for main, named := range map[string]bool{hq.OriginMainStopped: true, "": false} {
		held := url
		if !named {
			held = "https://github.com/acme/other"
		}
		state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{
			{Name: "app", Origin: &hq.RepoOrigin{URL: held, Mode: hq.OriginOnGitHub, Main: main}}, {Name: "worker"},
		}})
		got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "worker"}, state, hq.Client{}, nil, t.TempDir())
		if err != nil || got.Requested == nil || strings.Contains(got.NextActions, "stopped connection of app") != named {
			t.Errorf("held at %s: %+v (%v)", held, got, err)
		}
	}
}
