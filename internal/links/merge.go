package links

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type marker int

const (
	markerNone marker = iota
	markerOurs
	markerBase
	markerTheirs
	markerEnd
)

func conflictMarker(line string) marker {
	for _, m := range []struct {
		prefix string
		kind   marker
	}{{"<<<<<<<", markerOurs}, {"|||||||", markerBase}, {"=======", markerTheirs}, {">>>>>>>", markerEnd}} {
		if line == m.prefix || strings.HasPrefix(line, m.prefix+" ") {
			return m.kind
		}
	}
	return markerNone
}

// ErrNoBase is a conflicted file whose hunks do not carry the merge base, as Git writes them
// unless asked for the diff3 style.
var ErrNoBase = errors.New("the conflict carries no base")

// SplitConflict takes a file Git left with diff3 conflict markers apart into the three files
// it merged. found is false for a file with no conflict.
func SplitConflict(data []byte) (base, ours, theirs []byte, found bool, err error) {
	var b, o, t strings.Builder
	state := markerNone
	sawBase := false
	for _, raw := range strings.SplitAfter(string(data), "\n") {
		m := conflictMarker(strings.TrimRight(raw, "\r\n"))
		switch {
		case m == markerOurs && state == markerNone:
			found, sawBase, state = true, false, markerOurs
		case m == markerBase && state == markerOurs:
			sawBase, state = true, markerBase
		case m == markerTheirs && (state == markerOurs || state == markerBase):
			if !sawBase {
				return nil, nil, nil, true, ErrNoBase
			}
			state = markerTheirs
		case m == markerEnd && state == markerTheirs:
			state = markerNone
		case m != markerNone:
			return nil, nil, nil, true, errors.New("conflict markers out of order")
		default:
			switch state {
			case markerNone:
				b.WriteString(raw)
				o.WriteString(raw)
				t.WriteString(raw)
			case markerOurs:
				o.WriteString(raw)
			case markerBase:
				b.WriteString(raw)
			case markerTheirs:
				t.WriteString(raw)
			case markerEnd:
			}
		}
	}
	if state != markerNone {
		return nil, nil, nil, true, errors.New("a conflict hunk is not closed")
	}
	return []byte(b.String()), []byte(o.String()), []byte(t.String()), found, nil
}

// Question is a slot where the two sides chose differently and a person decides; the merge
// kept Kept.
type Question struct {
	Slot   Slot
	Ours   *Line
	Theirs *Line
	Kept   *Line
	Why    string
}

func (q Question) String() string {
	return fmt.Sprintf("%s: %s; ours %s, theirs %s; kept %s", q.Slot, q.Why, describe(q.Ours), describe(q.Theirs), side(q))
}

func side(q Question) string {
	switch {
	case q.Kept == nil:
		return "none"
	case same(q.Kept, q.Ours):
		return "ours"
	case same(q.Kept, q.Theirs):
		return "theirs"
	default:
		return describe(q.Kept)
	}
}

func describe(l *Line) string {
	if l == nil {
		return "removed it"
	}
	var s string
	switch l.Kind {
	case KindName:
		s = fmt.Sprintf("%q", l.Name)
	case KindUsual:
		s = "opens nowhere"
		if l.Usual != "" {
			s = "opens " + l.Usual
		}
	case KindPage:
		s = l.Path
		if l.Port != 0 {
			s = fmt.Sprintf("%s on %d", s, l.Port)
		}
		if l.Label != "" {
			s = fmt.Sprintf("%q %s", l.Label, s)
		}
	}
	if l.Stated != nil {
		s += fmt.Sprintf(" (stated %s %q)", l.Stated.On, l.Stated.Say)
	}
	return s
}

// Merge3 merges two edits of a page file by slot over their base: edits of different slots and
// of different fields of one page unite, an agent's finding yields to a person's newly stated
// choice, and two newly stated choices that differ are questions; while a question waits, ours
// stays. A usual choice whose page the merge removed is a question too.
func Merge3(base, ours, theirs []Line) ([]Line, []Question) {
	b, o, t := group(base), group(ours), group(theirs)
	all := map[Slot][]Line{}
	for _, g := range []map[Slot][]Line{b, o, t} {
		for s := range g {
			all[s] = nil
		}
	}
	var merged []Line
	var questions []Question
	for _, s := range sortedSlots(all) {
		if len(b[s]) > 1 || len(o[s]) > 1 || len(t[s]) > 1 {
			merged = append(merged, o[s]...)
			questions = append(questions, Question{Slot: s, Ours: first(o[s]), Theirs: first(t[s]), Kept: first(o[s]), Why: "a side holds several lines"})
			continue
		}
		l, q := mergeSlot(first(b[s]), first(o[s]), first(t[s]))
		if l != nil {
			merged = append(merged, *l)
		}
		if q != nil {
			q.Slot = s
			questions = append(questions, *q)
		}
	}
	// A usual choice keeps the page it opens: a side that removed that page is asked, and the page
	// stays (as the side that still holds it has it) so the file keeps the choice.
	pages := group(merged)
	for _, l := range slices.Clone(merged) {
		if l.Kind != KindUsual || l.Usual == "" {
			continue
		}
		page := Slot{Service: l.Service, Kind: KindPage, Key: l.Usual}
		if _, ok := pages[page]; ok {
			continue
		}
		kept := first(o[page])
		if kept == nil {
			kept = first(t[page])
		}
		if kept == nil {
			kept = first(b[page])
		}
		if kept == nil {
			continue
		}
		merged = append(merged, *kept)
		pages[page] = []Line{*kept}
		questions = append(questions, Question{Slot: page, Ours: first(o[page]), Theirs: first(t[page]), Kept: kept,
			Why: "one side removed the page that the usual choice (" + describe(&l) + ") opens"})
	}
	return merged, questions
}

func first(ls []Line) *Line {
	if len(ls) == 0 {
		return nil
	}
	return &ls[0]
}

func mergeSlot(b, o, t *Line) (*Line, *Question) {
	switch {
	case same(o, t), same(t, b):
		return o, nil
	case same(o, b):
		return t, nil
	case o == nil || t == nil:
		kept := o
		if kept == nil {
			kept = t
		}
		if newlyStated(b, kept) {
			return kept, &Question{Ours: o, Theirs: t, Kept: kept, Why: "one side removed what a person stated on the other"}
		}
		return nil, nil
	}
	// A newly stated line stays exactly as the person stated it: which fields their statement
	// covers is unknown, so the other side's change to that line is asked, never applied or
	// dropped silently; two differing statements are a question too.
	oStated, tStated := newlyStated(b, o), newlyStated(b, t)
	switch {
	case oStated && tStated:
		return o, &Question{Ours: o, Theirs: t, Kept: o, Why: "people stated two different choices"}
	case oStated:
		return o, &Question{Ours: o, Theirs: t, Kept: o, Why: "the other side changed what a person stated"}
	case tStated:
		return t, &Question{Ours: o, Theirs: t, Kept: t, Why: "our side changed what a person stated"}
	}
	return mergeFields(b, o, t), nil
}

func same(a, b *Line) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return encode(*a) == encode(*b)
}

// newlyStated reports whether x is a person's choice its base was not: it carries a statement
// and its stated values differ from the base's (same words on new values are a new choice).
func newlyStated(b, x *Line) bool {
	return x.Stated != nil && !same(b, x)
}

// field is one part of a line a merge or a difference compares on its own.
type field struct {
	name string
	get  func(Line) string
	set  func(dst *Line, src Line)
}

var fields = []field{
	{"name", func(l Line) string { return l.Name }, func(d *Line, s Line) { d.Name = s.Name }},
	{"label", func(l Line) string { return l.Label }, func(d *Line, s Line) { d.Label = s.Label }},
	{"purpose", func(l Line) string { return l.Purpose }, func(d *Line, s Line) { d.Purpose = s.Purpose }},
	{"path", func(l Line) string { return l.Path }, func(d *Line, s Line) { d.Path = s.Path }},
	{"port", func(l Line) string { return fmt.Sprintf("%d %s", l.Port, l.Server) }, func(d *Line, s Line) { d.Port, d.Server = s.Port, s.Server }},
	{"usual", func(l Line) string { return l.Usual }, func(d *Line, s Line) { d.Usual = s.Usual }},
	{"stated", func(l Line) string {
		if l.Stated == nil {
			return ""
		}
		return l.Stated.On + " " + l.Stated.Say
	}, func(d *Line, s Line) { d.Stated = s.Stated }},
}

// mergeFields unites edits of different fields of one slot; a field two agents changed two
// ways keeps ours, and the other fields keep their edits.
func mergeFields(b, o, t *Line) *Line {
	var base Line
	if b != nil {
		base = *b
	}
	out := *o
	for _, f := range fields {
		bv, ov, tv := f.get(base), f.get(*o), f.get(*t)
		switch {
		case ov == tv, tv == bv:
		case ov == bv:
			f.set(&out, *t)
		}
	}
	return &out
}
