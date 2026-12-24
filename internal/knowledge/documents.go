package knowledge

import (
	"embed"
	"io/fs"
	"strings"
	"sync"
)

//go:embed themes/*.md themes/*/*.md all:recipes all:docs all:playbooks
var contentFS embed.FS

// EmbeddedPlaybooks exposes the files served as playbooks.
func EmbeddedPlaybooks() (fs.FS, error) {
	return fs.Sub(contentFS, "playbooks")
}

// knowledgeDirs lists the top-level directories in the embedded knowledge filesystem.
var knowledgeDirs = []string{"themes", "recipes", "docs", "playbooks"}

// The values of a document's `search:` frontmatter key.
const (
	searchMate  = "mate"
	searchNever = "never"
)

// Document represents a parsed knowledge document.
type Document struct {
	Path        string // themes/core.md, recipes/laravel.md
	URI         string // zerops://themes/core, zerops://recipes/laravel
	Title       string // Zerops Core Reference
	Content     string // Full markdown content (what gets injected into agent context)
	Description string // Frontmatter description or first paragraph

	// SearchScope is who finds the document by a search: "" everybody,
	// searchMate a Mate's agent only, searchNever nobody. A fetch by URI
	// reads it everywhere.
	SearchScope string

	// Recipe-only metadata (empty for non-recipe docs). Parsed from
	// frontmatter list fields written by `zcp sync pull recipes`:
	//   languages: [php]
	//   frameworks: [laravel]
	//   categories: [hello-world-examples]
	//   repo: "https://github.com/..."
	// Plus the companion <slug>.import.yml file when present.
	Languages  []string
	Frameworks []string
	Categories []string
	Repo       string
	ImportYAML string

	// GUISlug is the recipe's slug as the Zerops GUI's recipe detail route
	// (`/recipes/:slug`) expects it — the ORIGINAL Strapi slug, which can
	// differ from this doc's own corpus/file slug via `.sync.yaml`'s
	// slug_remap (e.g. corpus "nodejs-hello-world" <- Strapi
	// "node-js-hello-world"). Read from `guiSlug:` frontmatter, written
	// unconditionally by `zcp sync pull recipes`; defaults to the doc's own
	// slug when absent (covers docs never synced through that pipeline,
	// e.g. the force-tracked mailpit recipe). Never re-derive this via a
	// second remap table — Strapi owns the slug, zcp persists it
	// (docs/spec-knowledge-architecture.md §2).
	GUISlug string

	sectionsOnce sync.Once
	sections     map[string]string // cached H2 sections (lazily populated, thread-safe)
}

// H2Sections returns the parsed H2 sections, caching the result.
// Safe for concurrent use.
func (d *Document) H2Sections() map[string]string {
	d.sectionsOnce.Do(func() {
		d.sections = parseH2Sections(d.Content)
	})
	return d.sections
}

// loadFromEmbedded walks the embedded filesystem and parses all markdown
// documents. Companion recipe files (recipes/<slug>.import.yml) are attached
// to the corresponding recipe Document via ImportYAML in a second pass —
// the filesystem enumeration order is not deterministic, so we load docs
// first, then resolve companions.
func loadFromEmbedded() map[string]*Document {
	docs := make(map[string]*Document)
	importYAMLs := make(map[string]string) // URI → YAML bytes

	for _, dir := range knowledgeDirs {
		_ = fs.WalkDir(contentFS, dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil //nolint:nilerr // intentional: continue walking on individual file errors
			}
			data, err := contentFS.ReadFile(path)
			if err != nil {
				return nil //nolint:nilerr // intentional: continue walking on individual file errors
			}
			if stripped, ok := strings.CutSuffix(path, ".import.yml"); ok {
				importYAMLs["zerops://"+stripped] = string(data)
				return nil
			}
			if strings.HasSuffix(path, ".md") {
				doc := parseDocument(path, string(data))
				docs[doc.URI] = doc
			}
			return nil
		})
	}

	for uri, yaml := range importYAMLs {
		if doc, ok := docs[uri]; ok {
			doc.ImportYAML = yaml
		}
	}

	return docs
}

func parseDocument(path, content string) *Document {
	uri := pathToURI(path)

	// Parse optional YAML frontmatter (--- block at start of file).
	var frontmatter map[string]string
	frontmatter, body := extractFrontmatter(content)

	title := extractTitle(body)

	// Description: frontmatter description > first paragraph
	desc := frontmatter["description"]
	if desc == "" {
		desc = extractFirstParagraph(body)
	}

	guiSlug := frontmatter["guiSlug"]
	if guiSlug == "" {
		guiSlug = docSlug(uri)
	}

	return &Document{
		Path:        path,
		URI:         uri,
		Title:       title,
		Content:     body,
		Description: desc,
		SearchScope: frontmatter["search"],
		Languages:   parseInlineList(frontmatter["languages"]),
		Frameworks:  parseInlineList(frontmatter["frameworks"]),
		Categories:  parseInlineList(frontmatter["categories"]),
		Repo:        frontmatter["repo"],
		GUISlug:     guiSlug,
	}
}

// docSlug returns the last path segment of a doc URI — the fallback GUISlug
// for a doc with no `guiSlug:` frontmatter (e.g. "zerops://recipes/mailpit"
// -> "mailpit").
func docSlug(uri string) string {
	if idx := strings.LastIndex(uri, "/"); idx >= 0 {
		return uri[idx+1:]
	}
	return uri
}

// parseInlineList splits a `[a, b, c]` YAML inline list into a string slice.
// Returns nil for empty input. Bare comma-separated values (no brackets) are
// also accepted so legacy frontmatter without brackets still works.
func parseInlineList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	raw = strings.TrimPrefix(raw, "[")
	raw = strings.TrimSuffix(raw, "]")
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// extractFrontmatter parses YAML-style frontmatter from the start of content.
// Returns key-value pairs and the remaining body. If no frontmatter, returns empty map and original content.
func extractFrontmatter(content string) (map[string]string, string) {
	lines := strings.Split(content, "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return nil, content
	}

	fm := make(map[string]string)
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "---" {
			endIdx = i
			break
		}
		if key, val, ok := strings.Cut(trimmed, ":"); ok {
			k := strings.TrimSpace(key)
			v := strings.TrimSpace(val)
			// Strip surrounding quotes
			if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
				v = v[1 : len(v)-1]
			}
			fm[k] = v
		}
	}

	if endIdx < 0 {
		return nil, content
	}

	// Skip blank lines after frontmatter
	bodyStart := endIdx + 1
	for bodyStart < len(lines) && strings.TrimSpace(lines[bodyStart]) == "" {
		bodyStart++
	}

	return fm, strings.Join(lines[bodyStart:], "\n")
}

func pathToURI(fsPath string) string {
	// Strip .md suffix, keep directory prefix as URI path
	rel := strings.TrimSuffix(fsPath, ".md")
	return "zerops://" + rel
}

func extractTitle(content string) string {
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "# "); ok {
			return rest
		}
	}
	return ""
}

func extractFirstParagraph(content string) string {
	lines := strings.Split(content, "\n")
	var para []string
	pastTitle := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			pastTitle = true
			continue
		}
		if !pastTitle {
			continue
		}
		if trimmed == "" && len(para) > 0 {
			break
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "##") {
			para = append(para, trimmed)
		}
	}
	result := strings.Join(para, " ")
	if len(result) > 200 {
		return result[:200] + "..."
	}
	return result
}
