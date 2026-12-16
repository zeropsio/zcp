package links

import (
	"fmt"
	"slices"
	"strings"
)

// Change is what an edit did to one slot: added (Was nil), removed (Now nil) or changed.
type Change struct {
	Slot Slot
	Was  *Line
	Now  *Line
}

// Stated is the person's choice the change touched, if the slot held one before.
func (c Change) Stated() *Stated {
	if c.Was == nil {
		return nil
	}
	return c.Was.Stated
}

func (c Change) String() string {
	var what string
	switch {
	case c.Was == nil:
		what = "added " + describe(c.Now)
	case c.Now == nil:
		what = "removed"
	default:
		var parts []string
		for _, f := range fields {
			if was, now := f.get(*c.Was), f.get(*c.Now); was != now {
				parts = append(parts, fmt.Sprintf("%s %s → %s", f.name, orNone(was), orNone(now)))
			}
		}
		what = strings.Join(parts, ", ")
	}
	if s := c.Stated(); s != nil {
		what += fmt.Sprintf(" (STATED %s %q)", s.On, s.Say)
	}
	return c.Slot.String() + ": " + what
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" || s == "0 " {
		return "none"
	}
	return s
}

// Diff lists what changed from old to now, slot by slot. A slot that held several lines names
// each line it no longer holds, so a person's choice on any of them is seen.
func Diff(old, now []Line) []Change {
	o, n := group(old), group(now)
	all := map[Slot][]Line{}
	for _, g := range []map[Slot][]Line{o, n} {
		for s := range g {
			all[s] = nil
		}
	}
	var out []Change
	for _, s := range sortedSlots(all) {
		was, is := o[s], n[s]
		if len(was) <= 1 && len(is) <= 1 {
			if !same(first(was), first(is)) {
				out = append(out, Change{Slot: s, Was: first(was), Now: first(is)})
			}
			continue
		}
		for i := range was {
			if !slices.ContainsFunc(is, func(l Line) bool { return same(&l, &was[i]) }) {
				out = append(out, Change{Slot: s, Was: &was[i], Now: first(is)})
			}
		}
		for i := range is {
			if !slices.ContainsFunc(was, func(l Line) bool { return same(&l, &is[i]) }) && len(was) == 0 {
				out = append(out, Change{Slot: s, Now: &is[i]})
			}
		}
	}
	return out
}
