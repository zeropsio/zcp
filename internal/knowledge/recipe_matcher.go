package knowledge

import (
	"slices"
	"sort"
	"strings"
	"unicode"
)

// RecipeCandidate is one ranked recipe suggestion for a given intent.
// Emitted by FindRecipeCandidates and consumed by the bootstrap matcher
// atom, which presents the candidates to the LLM for final selection.
type RecipeCandidate struct {
	Slug        string   `json:"slug"`
	Title       string   `json:"title"`
	Confidence  float64  `json:"confidence"`
	Description string   `json:"description,omitempty"`
	Languages   []string `json:"languages,omitempty"`
	Frameworks  []string `json:"frameworks,omitempty"`
	Repo        string   `json:"repo,omitempty"`
	ImportYAML  string   `json:"-"`
	// GUISlug is the recipe's slug as the Zerops GUI's `/recipes/:slug`
	// route expects it (the original Strapi slug) — see Document.GUISlug.
	// Persisted, never re-derived.
	GUISlug string `json:"guiSlug,omitempty"`
}

// FindRecipeCandidates ranks recipe documents against the user's intent and
// returns up to `max` candidates sorted by confidence (descending, ties
// broken alphabetically by slug). Recipes without an ImportYAML are skipped
// — they cannot drive the recipe-bootstrap happy path regardless of score.
//
// Scoring, in order of precedence:
//
//	exact slug token            1.00
//	framework slug in intent    0.95
//	language slug in intent     0.85
//
// An intent containing multiple hits takes the highest score. Empty intent
// or zero `max` returns nil.
func (s *Store) FindRecipeCandidates(intent string, maxResults int) []RecipeCandidate {
	intent = strings.TrimSpace(intent)
	if intent == "" || maxResults <= 0 || s == nil {
		return nil
	}

	tokens := tokenizeIntent(intent)
	if len(tokens) == 0 {
		return nil
	}

	var candidates []RecipeCandidate
	const recipePrefix = "zerops://recipes/"
	for uri, doc := range s.all() {
		slug, ok := strings.CutPrefix(uri, recipePrefix)
		if !ok || doc.ImportYAML == "" {
			continue
		}
		score := scoreRecipe(slug, doc.Frameworks, doc.Languages, tokens)
		if score == 0 {
			continue
		}
		candidates = append(candidates, RecipeCandidate{
			Slug:        slug,
			Title:       doc.Title,
			Confidence:  score,
			Description: doc.Description,
			Languages:   doc.Languages,
			Frameworks:  doc.Frameworks,
			Repo:        doc.Repo,
			ImportYAML:  doc.ImportYAML,
			GUISlug:     doc.GUISlug,
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Confidence != candidates[j].Confidence {
			return candidates[i].Confidence > candidates[j].Confidence
		}
		return candidates[i].Slug < candidates[j].Slug
	})

	if len(candidates) > maxResults {
		candidates = candidates[:maxResults]
	}
	return candidates
}

// tokenizeIntent splits intent into lowercase word tokens plus the original
// lowercase phrase for exact-slug fallback matches ("laravel-minimal" must
// hit as a single token, even though it looks like a two-word phrase).
func tokenizeIntent(intent string) []string {
	lower := strings.ToLower(intent)
	replacer := strings.NewReplacer(
		",", " ",
		".", " ",
		"!", " ",
		"?", " ",
		":", " ",
		";", " ",
		"'", " ",
		"\"", " ",
		"(", " ",
		")", " ",
	)
	normalized := replacer.Replace(lower)
	fields := strings.Fields(normalized)
	// Also emit a dot-collapsed pass: strip '.' WITHOUT inserting a space so a
	// dotted framework name survives as a single token — "next.js"->"nextjs",
	// "node.js"->"nodejs", ".net"->"net". The space-split pass above turns
	// "next.js" into ["next","js"], which defeated the very synonyms keyed on
	// the collapsed form ("nextjs"->"next-js"): a "Next.js" intent scored every
	// nextjs recipe at 0 and silently degraded to classic (recipe-nextjs-ssr,
	// Wave-7). Union (never replaces existing tokens), so this only ADDS hits.
	dotless := strings.NewReplacer(
		",", " ", "!", " ", "?", " ", ":", " ", ";", " ",
		"'", " ", "\"", " ", "(", " ", ")", " ", ".", "",
	).Replace(lower)
	fields = append(fields, strings.Fields(dotless)...)
	// Separator-class pass: split on every non-alphanumeric rune EXCEPT '-', so
	// a disjunction separator the enumerated replacers above miss can't weld two
	// distinct names into one dead token. "PHP/Laravel" -> ["php","laravel"],
	// "Vue+Vite" -> ["vue","vite"]. The replacer above left "php/laravel" whole,
	// matching neither the `laravel` framework (0.95) nor the `php` language
	// (0.85), so the recipe scored 0 and silently degraded to classic — the
	// identical failure class as the Next.js `.` collapse above, one separator
	// later. Enumerating `/` would just defer it to the next separator
	// (`+`, `&`, `|`); the separator CLASS is the root. '-' is excluded because
	// it is the corpus JOINER, not a disjunction: slugs ("laravel-minimal") and
	// framework tags ("next-js") must survive whole, else an exact-slug intent
	// leaks its bare framework token and falsely surfaces sibling recipes.
	// Union (append, never replace), so the dotted/hyphenated whole-token forms
	// the synonyms + slugs key on survive.
	fields = append(fields, strings.FieldsFunc(lower, func(r rune) bool {
		return r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})...)
	// The full normalized phrase is also a token so hyphenated slugs match.
	fields = append(fields, lower)
	return fields
}

// scoreRecipe returns the highest matching band for a recipe given the
// tokenized intent. Returns 0 when nothing matches so the caller can skip.
func scoreRecipe(slug string, frameworks, languages, tokens []string) float64 {
	slugLower := strings.ToLower(slug)
	best := 0.0
	if slices.Contains(tokens, slugLower) {
		return 1.0
	}
	// Users frequently name recipes by their branded form
	// ("zerops-laravel-minimal" / "zerops-nodejs-hello-world"); the corpus
	// stores them without the `zerops-` prefix. Recognize the prefixed form
	// as the same identity so the route-menu surfaces the recipe instead of
	// falling through to classic.
	if slices.Contains(tokens, "zerops-"+slugLower) {
		return 1.0
	}
	for _, fw := range frameworks {
		if slices.Contains(tokens, strings.ToLower(fw)) {
			if 0.95 > best {
				best = 0.95
			}
		}
	}
	for _, lang := range languages {
		if slices.Contains(tokens, strings.ToLower(lang)) {
			if 0.85 > best {
				best = 0.85
			}
		}
	}
	// Common synonyms: users say "node" and "nodejs" where the corpus tags
	// are "node-js". Keep this list tiny — anything broader belongs in the
	// LLM layer, not a keyword matcher.
	synonyms := map[string]string{
		"node":   "node-js",
		"nodejs": "node-js",
		"nestjs": "nest-js",
		"nextjs": "next-js",
		"net":    "dotnet",
		"go":     "golang",
	}
	for _, t := range tokens {
		canonical, ok := synonyms[t]
		if !ok {
			continue
		}
		for _, fw := range frameworks {
			if strings.EqualFold(fw, canonical) && 0.95 > best {
				best = 0.95
			}
		}
		for _, lang := range languages {
			if strings.EqualFold(lang, canonical) && 0.85 > best {
				best = 0.85
			}
		}
	}
	return best
}
