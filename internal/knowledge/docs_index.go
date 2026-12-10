package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// DocsBaseURL is the site that publishes the docs bundle, and the address that the bundle names its pages by.
const DocsBaseURL = "https://docs.zerops.io"

// Files that the docs site publishes, and the file that keeps the hash of the bundle that the embedded snapshot was split from.
const (
	DocsBundleFile       = "llms-full.txt"
	DocsBundleHashFile   = "llms-full.txt.sha256"
	DocsSnapshotHashFile = ".bundle-sha256"
)

// DocsURIPrefix starts the URI of every docs page in the corpus.
const DocsURIPrefix = "zerops://docs/"

// DocsEntry is one page of the docs bundle.
type DocsEntry struct {
	Path  string // features/env-variables
	Title string // Features > Env Variables
	Body  string
}

// docsBundleSeparator is the line that `llms-full.txt` writes before every page.
var docsBundleSeparator = strings.Repeat("-", 40)

var docsPathRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(/[a-z0-9][a-z0-9_-]*)*$`)

// ValidDocsPath accepts only paths that are safe to use as a file path under the corpus directory.
func ValidDocsPath(p string) bool {
	return docsPathRe.MatchString(p)
}

// DocsURI returns the corpus URI of a docs page.
func DocsURI(p string) string {
	return DocsURIPrefix + p
}

// DocsBundleHash returns the hex SHA-256 that `llms-full.txt.sha256` publishes for a bundle.
func DocsBundleHash(bundle []byte) string {
	sum := sha256.Sum256(bundle)
	return hex.EncodeToString(sum[:])
}

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseDocsBundleHash reads the hash from a file in the `sha256sum` format.
func ParseDocsBundleHash(text string) (string, error) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !sha256HexRe.MatchString(fields[0]) {
		if strings.HasPrefix(strings.TrimSpace(text), "<") {
			return "", fmt.Errorf("%s/%s answered an HTML page, not a hash: the docs site does not publish the file", DocsBaseURL, DocsBundleHashFile)
		}
		return "", fmt.Errorf("%s holds no SHA-256 hash", DocsBundleHashFile)
	}
	return fields[0], nil
}

// ParseDocsBundle splits `llms-full.txt` into its pages.
// A page starts with the separator line, its `# <title>` heading and a `Source: https://docs.zerops.io/<path>.md` line.
func ParseDocsBundle(text string) ([]DocsEntry, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	sourcePrefix := "Source: " + DocsBaseURL + "/"

	type header struct {
		at, bodyAt  int
		path, title string
	}
	var headers []header
	for i := 0; i+4 < len(lines); i++ {
		if lines[i] != docsBundleSeparator || lines[i+1] != "" || lines[i+3] != "" {
			continue
		}
		title, isTitle := strings.CutPrefix(lines[i+2], "# ")
		rest, isSource := strings.CutPrefix(lines[i+4], sourcePrefix)
		p, isMarkdown := strings.CutSuffix(rest, ".md")
		if !isTitle || !isSource || !isMarkdown {
			continue
		}
		if !ValidDocsPath(p) {
			return nil, fmt.Errorf("llms-full.txt has a page with an invalid path %q", p)
		}
		headers = append(headers, header{at: i, bodyAt: i + 5, path: p, title: strings.TrimSpace(title)})
	}

	pages := make([]DocsEntry, 0, len(headers))
	seen := map[string]bool{}
	for n, h := range headers {
		end := len(lines)
		if n+1 < len(headers) {
			end = headers[n+1].at
		}
		body := strings.TrimSpace(strings.Join(lines[h.bodyAt:end], "\n"))
		body = strings.TrimSpace(strings.TrimSuffix(body, docsBundleSeparator))
		if seen[h.path] {
			return nil, fmt.Errorf("llms-full.txt has page %q twice", h.path)
		}
		seen[h.path] = true
		pages = append(pages, DocsEntry{Path: h.path, Title: h.title, Body: body})
	}
	return pages, nil
}

// RenderDocsPage returns the markdown that the corpus keeps for a docs page.
func RenderDocsPage(e DocsEntry) string {
	return "# " + e.Title + "\n\n" + e.Body + "\n"
}
