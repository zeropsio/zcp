package links

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// State is how much is known of a service's pages.
type State string

// The states of a service's pages; unknown (not read) is never drawn as undescribed.
const (
	StateDescribed   State = "described"
	StateUndescribed State = "undescribed"
	StateUnknown     State = "unknown"
	StateConflict    State = "conflict"
)

// Opens is a service's usual choice: the page it opens on, or none when Page is empty.
type Opens struct {
	Page string
}

// Page is one page of a service as its readers receive it.
type Page struct {
	Key     string  `json:"key"`
	Label   string  `json:"label,omitempty"`
	Purpose string  `json:"purpose"`
	Path    string  `json:"path"`
	Port    int     `json:"port,omitempty"`
	Stated  *Stated `json:"stated,omitempty"`
}

// ServicePages is the file's answer for one service. Usual nil: no choice, the pages are equal.
type ServicePages struct {
	State       State
	Name        string
	NameStated  *Stated
	Usual       *Opens
	UsualStated *Stated
	Pages       []Page
}

// MarshalJSON writes usual as absent (no choice), null (opens nowhere) or the page key.
func (p ServicePages) MarshalJSON() ([]byte, error) {
	out := map[string]any{"state": p.State}
	if p.State == StateDescribed || p.State == StateConflict {
		out["pages"] = p.Pages
		if p.Pages == nil {
			out["pages"] = []Page{}
		}
	}
	if p.Name != "" {
		out["name"] = p.Name
	}
	if p.NameStated != nil {
		out["nameStated"] = p.NameStated
	}
	if p.Usual != nil {
		out["usual"] = nil
		if p.Usual.Page != "" {
			out["usual"] = p.Usual.Page
		}
	}
	if p.UsualStated != nil {
		out["usualStated"] = p.UsualStated
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("service pages: %w", err)
	}
	return data, nil
}

// UnmarshalJSON reads what MarshalJSON writes: usual absent, null or a page key stay apart.
func (p *ServicePages) UnmarshalJSON(data []byte) error {
	var in struct {
		State       State           `json:"state"`
		Name        string          `json:"name"`
		NameStated  *Stated         `json:"nameStated"`
		Usual       json.RawMessage `json:"usual"`
		UsualStated *Stated         `json:"usualStated"`
		Pages       []Page          `json:"pages"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("service pages: %w", err)
	}
	out := ServicePages{State: in.State, Name: in.Name, NameStated: in.NameStated, UsualStated: in.UsualStated, Pages: in.Pages}
	if len(in.Usual) > 0 {
		var key *string
		if err := json.Unmarshal(in.Usual, &key); err != nil {
			return fmt.Errorf("service pages: usual: %w", err)
		}
		out.Usual = &Opens{}
		if key != nil {
			out.Usual.Page = *key
		}
	}
	*p = out
	return nil
}

// Project answers one service's pages from a parsed file. A slot stated twice is a conflict:
// neither line is chosen and the service has no usual choice, so its pages stand equal.
func Project(f File, service string) ServicePages {
	out := ServicePages{State: StateUndescribed}
	groups := group(f.Lines)
	for _, s := range sortedSlots(groups) {
		if s.Service != service {
			continue
		}
		if out.State == StateUndescribed {
			out.State = StateDescribed
		}
		ls := groups[s]
		if len(ls) > 1 {
			out.State = StateConflict
			continue
		}
		l := ls[0]
		switch l.Kind {
		case KindName:
			out.Name, out.NameStated = l.Name, l.Stated
		case KindUsual:
			out.Usual, out.UsualStated = &Opens{Page: l.Usual}, l.Stated
		case KindPage:
			out.Pages = append(out.Pages, Page{Key: l.Key, Label: l.Label, Purpose: l.Purpose, Path: l.Path, Port: l.Port, Stated: l.Stated})
		}
	}
	if out.State == StateConflict || (out.Usual != nil && out.Usual.Page != "" && !hasPage(out.Pages, out.Usual.Page)) {
		out.Usual, out.UsualStated = nil, nil
	}
	return out
}

func hasPage(pages []Page, key string) bool {
	for _, p := range pages {
		if p.Key == key {
			return true
		}
	}
	return false
}

// Services lists the services the file names, in file order.
func Services(f File) []string {
	var out []string
	for _, l := range f.Lines {
		if !slices.Contains(out, l.Service) {
			out = append(out, l.Service)
		}
	}
	slices.Sort(out)
	return out
}

// Summary is one line a person or an agent reads for a service.
// pagesLineMax is the most one service's pages line takes, in characters.
const pagesLineMax = 160

// pagesLineShown is how many pages a pages line names before "+N".
const pagesLineShown = 3

// Line is service's pages as one line of a tool's result: its Summary with
// the first three pages and how many more, at most 160 characters; "" for a
// service the file does not name, which says nothing the reader can use.
func (p ServicePages) Line(service string) string {
	if p.State == StateUndescribed {
		return ""
	}
	more := 0
	if len(p.Pages) > pagesLineShown {
		more, p.Pages = len(p.Pages)-pagesLineShown, p.Pages[:pagesLineShown]
	}
	line := "pages " + p.Summary(service)
	if more > 0 {
		line += fmt.Sprintf(" · +%d", more)
	}
	if runes := []rune(line); len(runes) > pagesLineMax {
		line = string(runes[:pagesLineMax-1]) + "…"
	}
	return line
}

func (p ServicePages) Summary(service string) string {
	head := service
	if p.Name != "" {
		head += fmt.Sprintf(" %q", p.Name)
		if p.NameStated != nil {
			head += " (stated " + p.NameStated.On + ")"
		}
	}
	if p.State != StateDescribed && p.State != StateConflict {
		return head + ": " + string(p.State)
	}
	var parts []string
	if p.State == StateConflict {
		parts = append(parts, "conflict: a choice is stated twice (zcp links check)")
	}
	if p.Usual != nil {
		u := "opens nowhere"
		if p.Usual.Page != "" {
			u = "usual " + p.Usual.Page
		}
		if p.UsualStated != nil {
			u += " (stated " + p.UsualStated.On + ")"
		}
		parts = append(parts, u)
	}
	for _, pg := range p.Pages {
		s := pg.Key
		if pg.Label != "" {
			s += " " + pg.Label
		}
		s += " " + pg.Path
		if pg.Port != 0 {
			s += fmt.Sprintf(" :%d", pg.Port)
		}
		if pg.Purpose != "app" {
			s += " " + pg.Purpose
		}
		if pg.Stated != nil {
			s += " (stated " + pg.Stated.On + ")"
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return head + ": described, no page"
	}
	return head + ": " + strings.Join(parts, " · ")
}
