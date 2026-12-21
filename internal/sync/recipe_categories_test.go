package sync

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// witness: internal/sync/config.go | key + "%5B%24ne%5D=" + url.QueryEscape(c.ExcludeCategories[0]) + "&" → "filters%5BrecipeCategories%5D%5Bslug%5D%5B%24ne%5D=service-utility&"
func TestPullRecipes_SYNCEXCLUDE_ConfiguredCategoriesFilterEveryList(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		exclude []string
		want    map[string][]string
	}{
		{"default", DefaultConfig().ExcludeCategories, map[string][]string{
			"filters[recipeCategories][slug][$ne]": {"service-utility"},
		}},
		{"custom one", []string{"starter"}, map[string][]string{
			"filters[recipeCategories][slug][$ne]": {"starter"},
		}},
		{"custom two", []string{"service-utility", "starter"}, map[string][]string{
			"filters[recipeCategories][slug][$notIn][0]": {"service-utility"},
			"filters[recipeCategories][slug][$notIn][1]": {"starter"},
		}},
		{"none", nil, map[string][]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var queries []url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				queries = append(queries, r.URL.Query())
				_, _ = w.Write([]byte(`{"data":[]}`))
			}))
			t.Cleanup(srv.Close)
			cfg := DefaultConfig()
			cfg.APIURL = srv.URL + "/recipes"
			cfg.ExcludeCategories = tc.exclude

			_, _ = PullRecipes(cfg, t.TempDir(), "", true)
			if _, err := fetchAllSlugs(cfg); err != nil {
				t.Fatalf("fetchAllSlugs: %v", err)
			}
			if len(queries) != 2 {
				t.Fatalf("want 2 requests (pull, slug list), got %d", len(queries))
			}
			for i, q := range queries {
				got := map[string][]string{}
				for k, v := range q {
					if strings.HasPrefix(k, "filters[recipeCategories]") {
						got[k] = v
					}
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("request %d category filter = %v, want %v", i, got, tc.want)
				}
			}
		})
	}
}
