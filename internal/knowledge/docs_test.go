package knowledge

import (
	"strings"
	"testing"
)

// testBundle renders pages the way the docs llms script does.
func testBundle(pages ...DocsEntry) string {
	sep := strings.Repeat("-", 40)
	var b strings.Builder
	b.WriteString(sep + "\n\n")
	for _, p := range pages {
		b.WriteString("# " + p.Title + "\n\nSource: https://docs.zerops.io/" + p.Path + ".md\n\n" + p.Body + "\n\n")
		b.WriteString(sep + "\n\n")
	}
	return b.String()
}

// witness: internal/knowledge/docs_index.go | if !isTitle || !isSource || !isMarkdown { → if !isTitle || (!isSource && !isMarkdown && false) {
func TestParseDocsBundle_DBSplit_SeparatorInsideAPageKeepsItsText(t *testing.T) {
	t.Parallel()
	sep := strings.Repeat("-", 40)
	body := "Before the rule.\n\n" + sep + "\n\n# Not a page\n\nAfter the rule."
	bundle := testBundle(
		DocsEntry{Path: "features/env-variables", Title: "Features > Env Variables", Body: body},
		DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Questions."},
	)

	pages, err := ParseDocsBundle(bundle)
	if err != nil {
		t.Fatalf("ParseDocsBundle: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	if pages[0].Body != body {
		t.Errorf("first page body = %q, want %q", pages[0].Body, body)
	}
	if pages[1].Path != "help/faq" || pages[1].Body != "Questions." {
		t.Errorf("second page = %+v", pages[1])
	}
}

// witness: internal/knowledge/docs_index.go | if !ValidDocsPath(p) { → if false {
func TestParseDocsBundle_DBPath_PathOutsideTheDocsDirIsRefused(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"../etc/passwd", "features/../../x", "Features/Env", "a//b"} {
		bundle := testBundle(DocsEntry{Path: path, Title: "X", Body: "x"})
		if _, err := ParseDocsBundle(bundle); err == nil {
			t.Errorf("path %q: no error", path)
		}
	}
}
