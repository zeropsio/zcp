package knowledge

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// docsRef names a docs page that an answer contains, whole or only the listed H2 sections.
type docsRef struct {
	page     string
	sections []string
}

// The docs pages that answers are composed of.
var (
	configurationRef = docsRef{page: "agents/configuration"}
	mistakesRef      = docsRef{page: "agents/overview", sections: []string{"Mistakes that agents make often"}}
	connectRef       = serviceCardRef("How to connect")
)

// runtimeGuideRefs are the guides of the bases that have no hello-world recipe, by runtime slug.
var runtimeGuideRefs = map[string]docsRef{
	"alpine":      {page: "agents/choose-runtime-base"},
	"ubuntu":      {page: "agents/choose-runtime-base"},
	"docker":      {page: "docker/overview"},
	runtimeNginx:  {page: "nginx/how-to/customize-web-server"},
	runtimeStatic: {page: "static/overview", sections: []string{"Quick Start", "How requests are served", "Document root"}},
}

// serviceCardRef is the section of the managed services page with the given heading.
func serviceCardRef(heading string) docsRef {
	return docsRef{page: "agents/managed-services", sections: []string{heading}}
}

// docsInAnswers lists every docs page and section that an answer contains.
func docsInAnswers() []docsRef {
	refs := []docsRef{configurationRef, mistakesRef, connectRef}
	for _, heading := range serviceNormalizer {
		refs = append(refs, serviceCardRef(heading))
	}
	refs = slices.AppendSeq(refs, maps.Values(runtimeGuideRefs))
	for _, page := range decisionFileMap {
		refs = append(refs, docsRef{page: page})
	}
	return refs
}

func docsText(docs map[string]*Document, ref docsRef) (string, error) {
	uri := DocsURI(ref.page)
	doc, ok := docs[uri]
	if !ok {
		return "", fmt.Errorf("document not found: %s", uri)
	}
	if len(ref.sections) == 0 {
		return doc.Content, nil
	}
	bodies := doc.H2Sections()
	parts := make([]string, 0, len(ref.sections))
	for _, heading := range ref.sections {
		body, ok := bodies[heading]
		if !ok {
			return "", fmt.Errorf("%s has no section %q", uri, heading)
		}
		parts = append(parts, "### "+heading+"\n\n"+body)
	}
	return strings.Join(parts, "\n\n"), nil
}
