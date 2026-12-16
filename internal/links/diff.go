package links

import (
	"fmt"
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

// Diff lists what changed from old to now, slot by slot; a slot holding several lines compares
// its first.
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
		was, is := first(o[s]), first(n[s])
		if !same(was, is) {
			out = append(out, Change{Slot: s, Was: was, Now: is})
		}
	}
	return out
}
