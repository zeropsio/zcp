package knowledge

import (
	"slices"
	"strings"
	"testing"
)

// witness: internal/knowledge/engine.go | DocsURIPrefix); isDocsPage { → DocsURIPrefix); !isDocsPage {
func TestSearch_KSAddress_AWordOfAPagesAddressRanksItFirst(t *testing.T) {
	t.Parallel()
	docs := map[string]*Document{}
	for uri, title := range map[string]string{
		"zerops://docs/references/networking/firewall": "Outbound ports",
		"zerops://docs/quickstart":                     "Quickstart",
	} {
		docs[uri] = &Document{URI: uri, Title: title, Content: "The firewall blocks port 25."}
	}
	store, err := NewStore(docs)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if hits := store.Search("firewall", 1); len(hits) != 1 || hits[0].URI != "zerops://docs/references/networking/firewall" {
		t.Errorf("found %+v, want the page whose address names the firewall", hits)
	}
}

// witness: internal/knowledge/engine.go | if doc.SearchScope == searchNever || doc.SearchScope == searchMate && !inMate { → if doc.SearchScope == searchNever {
func TestSearch_KSScope_OnlyWhoCanUseAPageFindsIt(t *testing.T) {
	t.Parallel()
	page := func(uri, scope string) *Document {
		return &Document{URI: uri, Title: "Deploy App", Content: "# Deploy App\n\nDeploy an app service.", SearchScope: scope}
	}
	docs := map[string]*Document{}
	for uri, scope := range map[string]string{
		"zerops://docs/deploy-app":      "",
		"zerops://playbooks/hq-git":     searchMate,
		"zerops://playbooks/onboarding": searchNever,
	} {
		docs[uri] = page(uri, scope)
	}
	store, err := NewStore(docs)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	for _, tt := range []struct {
		name   string
		search func(string, int) []SearchResult
		want   []string
	}{
		{"outside a Mate", store.Search, []string{"zerops://docs/deploy-app"}},
		{"in a Mate", store.SearchInMate, []string{"zerops://docs/deploy-app", "zerops://playbooks/hq-git"}},
	} {
		hits := tt.search("deploy app", 10)
		got := make([]string, 0, len(hits))
		for _, hit := range hits {
			got = append(got, hit.URI)
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: found %v, want %v", tt.name, got, tt.want)
		}
	}
	for uri := range docs {
		if _, err := store.Get(uri); err != nil {
			t.Errorf("Get(%s): %v", uri, err)
		}
	}
}

// witness: internal/knowledge/themes/refinement-references/kb_shapes.md | search: never → search: always
func TestEmbeddedStore_KSState_EveryPlaybookAndAuthoringPageStatesItsSearch(t *testing.T) {
	t.Parallel()
	store, err := GetEmbeddedStore()
	if err != nil {
		t.Fatalf("GetEmbeddedStore: %v", err)
	}
	checked := 0
	for uri, doc := range store.all() {
		authoring := strings.HasPrefix(uri, "zerops://themes/refinement-references/")
		switch {
		case authoring && doc.SearchScope != searchNever:
			t.Errorf("%s: search = %q, want %q", uri, doc.SearchScope, searchNever)
		case strings.HasPrefix(uri, "zerops://playbooks/") && doc.SearchScope != searchMate && doc.SearchScope != searchNever:
			t.Errorf("%s: search = %q, want %q or %q", uri, doc.SearchScope, searchMate, searchNever)
		case !slices.Contains([]string{"", searchMate, searchNever}, doc.SearchScope):
			t.Errorf("%s: search = %q is no scope", uri, doc.SearchScope)
		}
		if authoring {
			checked++
		}
	}
	if checked == 0 {
		t.Error("no authoring page in the store")
	}
}
