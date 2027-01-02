package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/links"
)

// HC-NAMEAPP — an open asks for a name for each setup of the copy that people
// open over HTTP and that its page file names none.
// witness: internal/tools/hq_change_name.go | && pages.Name == "" → && true
// witness: internal/tools/hq_change_name.go | if lacksName(pages) && len(ops.SetupHTTPPorts(body, setup, "")) > 0 { → if lacksName(pages) {
// witness: internal/tools/hq_change_name.go | (pages.State == links.StateDescribed || pages.State == links.StateUndescribed) && → true &&
func TestOpenChange_HCNameApp_AnAppPeopleOpenWithNoNameIsAskedFor(t *testing.T) {
	t.Parallel()
	body := `zerops:
  - setup: web
    run:
      base: nodejs@22
      ports:
        - port: 3000
          httpSupport: true
  - setup: admin
    run:
      base: nodejs@22
      ports:
        - port: 9000
          httpSupport: true
  - setup: shop
    run:
      base: nodejs@22
      ports:
        - port: 3000
          httpSupport: true
  - setup: twice
    run:
      base: nodejs@22
      ports:
        - port: 3000
          httpSupport: true
  - setup: api
    run:
      base: nodejs@22
      ports:
        - port: 3000
          httpSupport: true
  - setup: worker
    run:
      base: nodejs@22
  - setup: smtp
    run:
      base: nodejs@22
      ports:
        - port: 1025
`
	served := map[string]links.ServicePages{
		"web":    {State: links.StateUndescribed},
		"admin":  {State: links.StateDescribed, Pages: []links.Page{{Key: "admin", Purpose: "admin", Path: "/app"}}},
		"shop":   {State: links.StateDescribed, Name: "Shop"},
		"twice":  {State: links.StateConflict},
		"api":    {State: links.StateUnknown},
		"worker": {State: links.StateUndescribed},
		"smtp":   {State: links.StateUndescribed},
		"gone":   {State: links.StateUndescribed},
	}
	if got, want := appsToName(served, body), []string{"admin", "web"}; !slices.Equal(got, want) {
		t.Errorf("apps to name = %v, want %v", got, want)
	}
	if got := appsToName(served, ""); len(got) != 0 {
		t.Errorf("apps to name with the zerops.yaml not read = %v, want none", got)
	}
}
