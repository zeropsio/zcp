package sync

import (
	"strings"
)

const frontmatterDelimiter = "---"

// ExtractKnowledgeBase extracts knowledge-base content from a recipe .md file.
// Skips frontmatter, skips H1, stops at integration-guide boundary, demotes H2→H3.
// Returns empty string if no knowledge-base content found.
func ExtractKnowledgeBase(recipeContent string) string {
	lines := strings.Split(recipeContent, "\n")

	var out []string
	inFrontmatter := false
	inCodeBlock := false

	for i, line := range lines {
		if i == 0 && line == frontmatterDelimiter {
			inFrontmatter = true
			continue
		}
		if inFrontmatter {
			if line == frontmatterDelimiter {
				inFrontmatter = false
			}
			continue
		}

		// Track code blocks — headings inside them are not boundaries
		if strings.HasPrefix(line, "```") {
			inCodeBlock = !inCodeBlock
		}

		// Stop at integration-guide boundary or the Take-ownership boundary
		// (only outside code blocks)
		if !inCodeBlock && (isIntegrationGuideHeading(line) || isTakeoverHeading(line)) {
			break
		}

		// Skip H1 lines
		if strings.HasPrefix(line, "# ") && !strings.HasPrefix(line, "## ") {
			continue
		}

		// Demote H2 → H3 (only real headings, not inside code blocks)
		if !inCodeBlock && strings.HasPrefix(line, "## ") {
			line = "#" + line
		}

		out = append(out, line)
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}

// InjectFragment replaces content between ZEROPS_EXTRACT markers in a README.
// If markers don't exist, appends them at the end.
func InjectFragment(readme, fragmentName, fragment string) string {
	startMarker := "<!-- #ZEROPS_EXTRACT_START:" + fragmentName + "# -->"
	endMarker := "<!-- #ZEROPS_EXTRACT_END:" + fragmentName + "# -->"

	if strings.Contains(readme, startMarker) {
		// Replace between markers, preserving leading/trailing blank lines
		lines := strings.Split(readme, "\n")
		var out []string
		skip := false
		var leadingBlanks []string // blank lines between start marker and old content
		capturing := false
		for _, line := range lines {
			if strings.Contains(line, "ZEROPS_EXTRACT_START:"+fragmentName) {
				out = append(out, line)
				skip = true
				capturing = true
				leadingBlanks = nil
				continue
			}
			if strings.Contains(line, "ZEROPS_EXTRACT_END:"+fragmentName) {
				// Emit: same leading blanks + new fragment
				out = append(out, leadingBlanks...)
				out = append(out, fragment)
				skip = false
				out = append(out, line)
				continue
			}
			if capturing && skip && line == "" {
				leadingBlanks = append(leadingBlanks, line)
				continue
			}
			capturing = false
			if !skip {
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n")
	}

	// Append markers at end
	return readme + "\n\n" + startMarker + "\n" + fragment + "\n" + endMarker
}

// ExtractZeropsYAML extracts the YAML code block from "## zerops.yaml" or
// "## zerops.yml" (legacy) section.
func ExtractZeropsYAML(recipeContent string) string {
	lines := strings.Split(recipeContent, "\n")

	found := false
	inYAML := false
	var out []string

	for _, line := range lines {
		if strings.HasPrefix(line, "## zerops.yml") ||
			strings.HasPrefix(line, "## zerops.yaml") {
			found = true
			continue
		}
		if !found {
			continue
		}
		if found && strings.HasPrefix(line, "## ") {
			break // next section
		}
		if strings.HasPrefix(line, "```yaml") {
			inYAML = true
			continue
		}
		if inYAML && strings.HasPrefix(line, "```") {
			break
		}
		if inYAML {
			out = append(out, line)
		}
	}

	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}

// ExtractIntegrationGuide extracts the integration-guide section from a recipe .md.
// This is everything from the first integration-guide heading (## zerops.yaml,
// ## 1. Adding zerops.yaml, etc.) to the end, demoted H2→H3.
// Returns empty string if no such section exists.
func ExtractIntegrationGuide(recipeContent string) string {
	lines := strings.Split(recipeContent, "\n")

	inFrontmatter := false
	inCodeBlock := false
	found := false
	var out []string

	for i, line := range lines {
		if i == 0 && line == frontmatterDelimiter {
			inFrontmatter = true
			continue
		}
		if inFrontmatter {
			if line == frontmatterDelimiter {
				inFrontmatter = false
			}
			continue
		}

		if strings.HasPrefix(line, "```") {
			inCodeBlock = !inCodeBlock
		}

		// Start capturing at the integration-guide boundary (outside code blocks)
		if !found {
			if !inCodeBlock && isIntegrationGuideHeading(line) {
				found = true
				out = append(out, "#"+line) // demote H2 → H3
			}
			continue
		}

		// Stop at the Take-ownership boundary (only outside code blocks) —
		// takeover content is Strapi-authored guidance for the app owner,
		// never republished into the app-repo README by sync push.
		if !inCodeBlock && isTakeoverHeading(line) {
			break
		}

		// Demote H2 → H3 (only real headings)
		if !inCodeBlock && strings.HasPrefix(line, "## ") {
			line = "#" + line
		}

		out = append(out, line)
	}

	if !found {
		return ""
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}

// isTakeoverHeading returns true if the line marks the start of the
// "## Take ownership" section — recipe-level guidance for the app owner
// (Strapi's takeover-guide extract). Both knowledge-base and
// integration-guide fragment extraction stop here so this content is never
// pushed back into an app-repo README.
func isTakeoverHeading(line string) bool {
	return strings.HasPrefix(line, "## Take ownership")
}

// isIntegrationGuideHeading returns true if the line marks the start of an
// integration-guide section. Matches:
//   - ## zerops.yaml / ## zerops.yml (legacy)
//   - ## 1. Adding `zerops.yaml` (numbered heading from API integration-guide)
//   - Any ## N. heading (numbered integration steps)
func isIntegrationGuideHeading(line string) bool {
	if strings.HasPrefix(line, "## zerops.yml") || strings.HasPrefix(line, "## zerops.yaml") {
		return true
	}
	// Numbered heading: "## 1. ..."
	if strings.HasPrefix(line, "## ") && len(line) > 4 && line[3] >= '0' && line[3] <= '9' && strings.Contains(line[:min(8, len(line))], ".") {
		return true
	}
	return false
}

// ExtractIntro extracts the frontmatter description as intro text.
func ExtractIntro(recipeContent string) string {
	return extractFrontmatterField(recipeContent, "description")
}

// ExtractRepo extracts the frontmatter repo URL.
// Written during pull from the API's gitRepo field — the authoritative source
// for where this recipe's app repo lives. Push reads this instead of guessing.
func ExtractRepo(recipeContent string) string {
	return extractFrontmatterField(recipeContent, "repo")
}

func extractFrontmatterField(content, field string) string {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || lines[0] != frontmatterDelimiter {
		return ""
	}
	prefix := field + ":"
	for _, line := range lines[1:] {
		if line == frontmatterDelimiter {
			break
		}
		if val, ok := strings.CutPrefix(line, prefix); ok {
			val = strings.TrimSpace(val)
			val = strings.Trim(val, `"'`)
			return val
		}
	}
	return ""
}
