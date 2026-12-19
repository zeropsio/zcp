// Package links reads and writes a repository's page file, .zcp/links.jsonl: the pages a
// person opens on each service the repository sets up, the one a service opens on and the
// service's human name (docs/spec-mate.md §2.8g). It is pure: callers pass bytes in and
// write bytes out.
package links

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Path is the page file's place in a repository.
const Path = ".zcp/links.jsonl"

// Kind is what a line says about its service.
type Kind int

// The kinds in their file order.
const (
	KindName Kind = iota
	KindPage
	KindUsual
)

func (k Kind) String() string {
	switch k {
	case KindName:
		return "name"
	case KindPage:
		return "page"
	case KindUsual:
		return "usual"
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// Purposes a page may have; presentation only, never a rank.
var purposes = []string{"app", "admin", "tool", "api"}

// Stated marks a choice a person made: the day and a shareable instruction.
type Stated struct {
	On  string `json:"on"`
	Say string `json:"say"`
}

// Line is one fact of the file.
type Line struct {
	Service string
	Kind    Kind
	// Key names the page of a page line; empty for name and usual lines.
	Key     string
	Name    string
	Label   string
	Purpose string
	Path    string
	Port    int
	Server  string
	// Usual is the page key the service opens on; empty means it opens nowhere.
	Usual  string
	Stated *Stated
}

// Slot is what a line is about; one slot holds at most one line.
type Slot struct {
	Service string
	Kind    Kind
	Key     string
}

// Slot returns the line's slot.
func (l Line) Slot() Slot { return Slot{Service: l.Service, Kind: l.Kind, Key: l.Key} }

func (s Slot) String() string {
	if s.Kind == KindPage {
		return s.Service + " page " + s.Key
	}
	return s.Service + " " + s.Kind.String()
}

func (s Slot) less(o Slot) int {
	if c := strings.Compare(s.Service, o.Service); c != 0 {
		return c
	}
	if s.Kind != o.Kind {
		return int(s.Kind) - int(o.Kind)
	}
	return strings.Compare(s.Key, o.Key)
}

// Problem is a line Parse could not take, or a fact of the file no line states alone.
// Line is 1-based; 0 for a problem of the file.
type Problem struct {
	Line int
	Text string
}

func (p Problem) String() string {
	if p.Line == 0 {
		return p.Text
	}
	return fmt.Sprintf("line %d: %s", p.Line, p.Text)
}

// File is a parsed page file: the lines it could read, duplicates included, and its problems.
type File struct {
	Lines    []Line
	Problems []Problem
}

// Unreadable reports whether a line of the file could not be read; such a file is never
// rewritten, so nothing a person wrote is lost.
func (f File) Unreadable() bool {
	return slices.ContainsFunc(f.Problems, func(p Problem) bool { return p.Line > 0 })
}

// Parse reads the file line by line: a line it cannot read is a problem and its siblings stay.
func Parse(data []byte) File {
	var f File
	for i, raw := range strings.Split(string(data), "\n") {
		text := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(text) == "" {
			continue
		}
		if conflictMarker(text) != markerNone {
			f.Problems = append(f.Problems, Problem{Line: i + 1, Text: "unresolved merge conflict: zcp links merge resolves it"})
			continue
		}
		l, err := decodeLine([]byte(text))
		if err == nil {
			err = Validate(l)
		}
		if err != nil {
			f.Problems = append(f.Problems, Problem{Line: i + 1, Text: err.Error()})
			continue
		}
		f.Lines = append(f.Lines, l)
	}
	f.Problems = append(f.Problems, fileProblems(f.Lines)...)
	return f
}

// Check names the problems of lines taken together: slots stated twice and usual choices naming
// no page. Every merge result goes through it, whichever side merged.
func Check(lines []Line) []Problem { return fileProblems(lines) }

// fileProblems names slots stated twice and usual choices naming no page.
func fileProblems(lines []Line) []Problem {
	var out []Problem
	groups := group(lines)
	for _, s := range sortedSlots(groups) {
		ls := groups[s]
		if len(ls) > 1 {
			out = append(out, Problem{Text: fmt.Sprintf("%s: %d lines; keep one with zcp links set or drop", s, len(ls))})
		}
		if s.Kind == KindUsual && len(ls) == 1 && ls[0].Usual != "" {
			if _, ok := groups[Slot{Service: s.Service, Kind: KindPage, Key: ls[0].Usual}]; !ok {
				out = append(out, Problem{Text: fmt.Sprintf("%s: names no page %s", s, ls[0].Usual)})
			}
		}
	}
	return out
}

func group(lines []Line) map[Slot][]Line {
	out := map[Slot][]Line{}
	for _, l := range lines {
		out[l.Slot()] = append(out[l.Slot()], l)
	}
	return out
}

func sortedSlots(groups map[Slot][]Line) []Slot {
	out := make([]Slot, 0, len(groups))
	for s := range groups {
		out = append(out, s)
	}
	slices.SortFunc(out, Slot.less)
	return out
}

var fieldsOf = map[Kind][]string{
	KindName:  {"service", "name", "stated"},
	KindPage:  {"service", "page", "label", "purpose", "path", "port", "server", "stated"},
	KindUsual: {"service", "usual", "stated"},
}

func decodeLine(text []byte) (Line, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil {
		return Line{}, errors.New("not a JSON object")
	}
	var l Line
	kinds := 0
	for _, k := range []Kind{KindName, KindPage, KindUsual} {
		if _, ok := fields[k.String()]; ok {
			l.Kind = k
			kinds++
		}
	}
	if kinds != 1 {
		return Line{}, errors.New("a line has exactly one of name, page or usual")
	}
	for name := range fields {
		if !slices.Contains(fieldsOf[l.Kind], name) {
			return Line{}, fmt.Errorf("unknown field %q on a %s line", name, l.Kind)
		}
	}
	str := func(name string, into *string) error {
		raw, ok := fields[name]
		if !ok {
			return nil
		}
		if string(raw) == jsonNull || json.Unmarshal(raw, into) != nil {
			return fmt.Errorf("%s is not a string", name)
		}
		return nil
	}
	for _, f := range []struct {
		name string
		into *string
	}{{"service", &l.Service}, {"name", &l.Name}, {"page", &l.Key}, {"label", &l.Label}, {"purpose", &l.Purpose}, {"path", &l.Path}, {"server", &l.Server}} {
		if err := str(f.name, f.into); err != nil {
			return Line{}, err
		}
	}
	if raw, ok := fields["port"]; ok {
		if err := json.Unmarshal(raw, &l.Port); err != nil || string(raw) == jsonNull || l.Port == 0 {
			return Line{}, errors.New("port is a whole number from 1 to 65535")
		}
	}
	if raw, ok := fields["usual"]; ok && string(raw) != jsonNull {
		if err := json.Unmarshal(raw, &l.Usual); err != nil {
			return Line{}, errors.New("usual is a page key or null")
		}
		if l.Usual == "" {
			return Line{}, errors.New("usual is a page key or null")
		}
	}
	if raw, ok := fields["stated"]; ok {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var s Stated
		if err := dec.Decode(&s); err != nil {
			return Line{}, errors.New("stated is {on, say}")
		}
		l.Stated = &s
	}
	if l.Kind == KindPage && l.Path == "" {
		if _, ok := fields["path"]; !ok {
			l.Path = "/"
		}
	}
	return l, nil
}

// jsonNull is the one JSON value a usual line may hold for a field.
const jsonNull = "null"

var (
	serviceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	keyRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
)

// Validate checks one line against the file's rules; the file's own problems (a slot stated
// twice, a usual choice naming no page) are Parse's.
func Validate(l Line) error {
	if !serviceRe.MatchString(l.Service) {
		return fmt.Errorf("service %q is no zeropsSetup name", l.Service)
	}
	if l.Stated != nil {
		if _, err := time.Parse(time.DateOnly, l.Stated.On); err != nil {
			return fmt.Errorf("stated.on %q is no YYYY-MM-DD date", l.Stated.On)
		}
		if err := validText("stated.say", l.Stated.Say); err != nil {
			return err
		}
	}
	switch l.Kind {
	case KindName:
		return validText("name", l.Name)
	case KindUsual:
		if l.Usual != "" && !keyRe.MatchString(l.Usual) {
			return fmt.Errorf("usual %q is no page key", l.Usual)
		}
		return nil
	case KindPage:
		return validPage(l)
	}
	return fmt.Errorf("unknown kind %d", int(l.Kind))
}

func validPage(l Line) error {
	if !keyRe.MatchString(l.Key) {
		return fmt.Errorf("page key %q: lower-case letters, digits and -, starting with a letter", l.Key)
	}
	if l.Label != "" {
		if err := validText("label", l.Label); err != nil {
			return err
		}
	}
	if !slices.Contains(purposes, l.Purpose) {
		return fmt.Errorf("purpose %q is none of %s", l.Purpose, strings.Join(purposes, ", "))
	}
	if err := validPath(l.Path); err != nil {
		return err
	}
	if l.Port < 0 || l.Port > 65535 {
		return fmt.Errorf("port %d is out of range", l.Port)
	}
	if l.Server != "" {
		if l.Port == 0 {
			return errors.New("server names the dev server of a port; give the port too")
		}
		if !keyRe.MatchString(l.Server) {
			return fmt.Errorf("server %q is no dev server name", l.Server)
		}
	}
	return nil
}

// maxText is the longest name, label or instruction HQ's reader of the file takes, in characters.
const maxText = 255

// validText holds a short text a person reads: one line, no URL.
func validText(field, s string) error {
	if strings.TrimSpace(s) == "" || strings.TrimSpace(s) != s {
		return fmt.Errorf("%s is empty or starts or ends with a space", field)
	}
	if utf8.RuneCountInString(s) > maxText {
		return fmt.Errorf("%s is longer than %d characters", field, maxText)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return fmt.Errorf("%s holds a control character", field)
	}
	if strings.Contains(s, "://") {
		return fmt.Errorf("%s holds an address; a page file names no URL", field)
	}
	return nil
}

// Query and fragment parameter names that carry a credential or token, compared in lower case with
// "-" read as "_"; the same list as HQ's reader of the file.
var secretNames = []string{"token", "access_token", "id_token", "refresh_token", "api_key", "apikey", "secret",
	"client_secret", "password", "passwd", "pwd", "auth", "jwt", "session", "sessionid", "signature", "sig",
	"x_amz_signature"}

// validPath holds a page's path to one origin: rooted, relative to the origin, no way out of it
// and no credential in it. Query and fragment stay as written.
func validPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return fmt.Errorf("path %q must start with a single /", p)
	}
	if strings.ContainsAny(p, "\\") || strings.ContainsFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("path %q holds a backslash, space or control character", p)
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return fmt.Errorf("path %q is not a path on the service's own address", p)
	}
	if strings.HasPrefix(u.Path, "//") {
		return fmt.Errorf("path %q must start with a single /", p)
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." || strings.Contains(seg, "\\") {
			return fmt.Errorf("path %q leaves its folder", p)
		}
	}
	// A fragment carries parameters before a "?" too (an OAuth return reads #access_token=…).
	pairs := strings.Split(u.RawQuery, "&")
	pairs = append(pairs, strings.FieldsFunc(u.Fragment, func(r rune) bool { return r == '?' || r == '&' })...)
	for i, pair := range pairs {
		name, _, isParam := strings.Cut(pair, "=")
		if i >= len(strings.Split(u.RawQuery, "&")) && !isParam {
			continue // a fragment piece with no "=" is an anchor, not a parameter
		}
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		if slices.Contains(secretNames, strings.ReplaceAll(strings.ToLower(name), "-", "_")) {
			return fmt.Errorf("the path carries a credential in its %s parameter; record the page without it", name)
		}
	}
	return nil
}

// Canonical writes lines as the file holds them: sorted by service, kind and key, fields in a
// fixed order, one JSON object per line. Canonical of a parsed canonical file is that file.
func Canonical(lines []Line) []byte {
	encoded := make([]struct {
		slot Slot
		text string
	}, len(lines))
	for i, l := range lines {
		encoded[i].slot, encoded[i].text = l.Slot(), encode(l)
	}
	slices.SortStableFunc(encoded, func(a, b struct {
		slot Slot
		text string
	}) int {
		if c := a.slot.less(b.slot); c != 0 {
			return c
		}
		return strings.Compare(a.text, b.text)
	})
	var out bytes.Buffer
	for _, e := range encoded {
		out.WriteString(e.text)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func encode(l Line) string {
	var b strings.Builder
	b.WriteString(`{"service":`)
	b.WriteString(jsonString(l.Service))
	switch l.Kind {
	case KindName:
		b.WriteString(`,"name":` + jsonString(l.Name))
	case KindPage:
		b.WriteString(`,"page":` + jsonString(l.Key))
		if l.Label != "" {
			b.WriteString(`,"label":` + jsonString(l.Label))
		}
		b.WriteString(`,"purpose":` + jsonString(l.Purpose) + `,"path":` + jsonString(l.Path))
		if l.Port != 0 {
			fmt.Fprintf(&b, `,"port":%d`, l.Port)
		}
		if l.Server != "" {
			b.WriteString(`,"server":` + jsonString(l.Server))
		}
	case KindUsual:
		if l.Usual == "" {
			b.WriteString(`,"usual":null`)
		} else {
			b.WriteString(`,"usual":` + jsonString(l.Usual))
		}
	}
	if l.Stated != nil {
		b.WriteString(`,"stated":{"on":` + jsonString(l.Stated.On) + `,"say":` + jsonString(l.Stated.Say) + "}")
	}
	b.WriteString("}")
	return b.String()
}

func jsonString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return strconv.Quote(s) // a Go string always encodes; Quote keeps the line JSON regardless
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Set puts l into its slot, replacing every line the slot held.
func Set(lines []Line, l Line) []Line {
	return append(Drop(lines, l.Slot()), l)
}

// Drop removes every line of the slot.
func Drop(lines []Line, s Slot) []Line {
	return slices.DeleteFunc(slices.Clone(lines), func(l Line) bool { return l.Slot() == s })
}
