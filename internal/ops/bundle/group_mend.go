package bundle

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/wiring"
)

// TierMend is one vault value of a tier that names a service the tier does not
// run, Names, and what the tier takes instead: nothing (left), the project's
// written empty for a person to set, or a list's other addresses (Rest). Public
// reports a link to what only this Mate runs, written empty and no secret,
// which nobody is asked for.
type TierMend struct {
	Host, Key, Names string
	Rest, Public     bool
	// from writes what the tier takes, in a vault of the same owner.
	from string
}

// TierMends are the values body, a tier on main, holds although the same rule
// left them out of this Mate's composition of it (vaultWriter.without, given as
// without). A service body lists by itself is one it runs.
func TierMends(body string, without func(value string, runs []string) (rest, names string, public bool)) ([]TierMend, error) {
	if without == nil {
		return nil, nil
	}
	vaults := tierVaults(body)
	vaults[""] = tierProjectVault(body)
	runs := TierHostnames(body)
	var mends []TierMend
	for _, host := range slices.Sorted(maps.Keys(vaults)) {
		for _, key := range slices.Sorted(maps.Keys(vaults[host])) {
			held, sensitive := vaults[host][key], false
			if entry, isMap := held.(map[string]any); isMap {
				held = entry["value"]
				sensitive, _ = entry["sensitive"].(bool)
			}
			value, _ := held.(string)
			rest, names, public := without(value, runs)
			if rest == value {
				continue
			}
			mend := TierMend{Host: host, Key: key, Names: names, Public: public, Rest: rest != ""}
			if mend.Rest || host == "" || public {
				written, err := yaml.Marshal(map[string]vaultValue{key: {value: rest, sensitive: !public && (sensitive || rest == "")}})
				if err != nil {
					return nil, err
				}
				holder := "project:\n  vault:\n    "
				if host != "" {
					holder = "services:\n  - hostname: " + host + "\n    vault:\n      "
				}
				mend.from = holder + string(written)
			}
			mends = append(mends, mend)
		}
	}
	return mends, nil
}

// In is body with the mend made.
func (m TierMend) In(body string) (string, error) {
	return setTierVaultValue(body, m.from, m.Host, m.Key)
}

// Undone is body with the value main holds where the mend was made.
func (m TierMend) Undone(body, main string) (string, error) {
	return setTierVaultValue(body, main, m.Host, m.Key)
}

// RunsAgain reports whether body lacks only addresses of main's value that name
// a service of runs: the value may be Undone. JSON with more than addresses in
// it is none, for its other parts name no service.
func (m TierMend) RunsAgain(body, main string, runs []string) bool {
	addresses := func(tier string) []string {
		vault := tierVaults(tier)[m.Host]
		if m.Host == "" {
			vault = tierProjectVault(tier)
		}
		return strings.FieldsFunc(vaultText(vault[m.Key]), func(r rune) bool { return strings.ContainsRune(" \t,;", r) })
	}
	left, taken := addresses(body), addresses(main)
	for _, address := range left {
		if !slices.Contains(taken, address) {
			return false
		}
	}
	taken = slices.DeleteFunc(taken, func(address string) bool { return slices.Contains(left, address) })
	names := wiring.Names{Parts: runs}
	return len(taken) > 0 && !slices.ContainsFunc(taken, func(address string) bool {
		return len(names.TierTargets(address)) == 0
	})
}

// Made reports whether body holds what the mend leaves.
func (m TierMend) Made(body string) bool {
	return TierVaultValue(body, m.Host, m.Key) == TierVaultValue(m.from, m.Host, m.Key) &&
		TierHoldsValue(body, m.Host, m.Key) == TierHoldsValue(m.from, m.Host, m.Key)
}

// withoutRunning is without for a value of a tier that runs the services runs
// beside those of the composition. A service only other Mates run is theirs to
// correct.
func (t *tierAddresses) withoutRunning(value string, runs []string) (rest, names string, public bool) {
	tier := *t
	tier.absent = maps.Clone(t.absent)
	for _, host := range slices.Concat(runs, t.elsewhere) {
		delete(tier.absent, host)
	}
	return vaultWriter{tier: &tier}.without(value)
}

// setTierVaultValue is body with key in host's vault, the project's for "", as
// from writes it: in its place, added after the others, or gone where from has
// none. An edit that would read back as anything else is refused.
func setTierVaultValue(body, from, host, key string) (string, error) {
	switch {
	case !TierHoldsValue(from, host, key):
		return RemoveTierVaultValues(body, host, []string{key})
	case !TierHoldsValue(body, host, key):
		return AddTierServiceVault(body, from, host, []string{key})
	}
	edited, err := inLineEnding(body, func(text string) (string, error) {
		lines, source := strings.Split(text, "\n"), strings.Split(strings.ReplaceAll(from, "\r\n", "\n"), "\n")
		at, to := vaultKeyRange(lines, host, key)
		sAt, sTo := vaultKeyRange(source, host, key)
		if at < 0 || sAt < 0 {
			return text, fmt.Errorf("%s writes %s as no lines the edit reads", cmp.Or(host, "the project"), key)
		}
		written := reindent(source[sAt:sTo], indentOf(lines[at])-indentOf(source[sAt]))
		return strings.Join(slices.Concat(lines[:at], written, lines[to:]), "\n"), nil
	})
	if err != nil {
		return body, err
	}
	before, parsed := tierParts(body)
	after, read := tierParts(edited)
	if vault, held := vaultHolder(before[host], host)["vault"].(map[string]any); held {
		given := tierVaults(from)[host]
		if host == "" {
			given = tierProjectVault(from)
		}
		vault[key] = given[key]
	}
	if !parsed || !read || !reflect.DeepEqual(before, after) {
		return body, fmt.Errorf("the edit would change more of %s than its value %s", cmp.Or(host, "the project"), key)
	}
	return edited, nil
}

// vaultKeyRange is the [from, to) lines of key in host's vault, the project's
// for ""; -1 when it is not written so.
func vaultKeyRange(lines []string, host, key string) (int, int) {
	start, end := vaultHolderRange(lines, host)
	if start < 0 {
		return -1, -1
	}
	from, to := vaultBlockRange(lines, start, end)
	if from < 0 {
		return -1, -1
	}
	indent := 0
	for i := from + 1; i < to; i++ {
		if strings.TrimSpace(lines[i]) == "" || isComment(lines[i]) {
			continue
		}
		if indent == 0 {
			indent = indentOf(lines[i])
		}
		if indentOf(lines[i]) != indent || !strings.HasPrefix(strings.TrimSpace(lines[i]), key+":") {
			continue
		}
		last := i + 1
		for last < to && strings.TrimSpace(lines[last]) != "" && !isComment(lines[last]) && indentOf(lines[last]) > indent {
			last++
		}
		return i, last
	}
	return -1, -1
}

// mergeTierVaults is body, whose part main changed since was, with each vault
// value the branch changed to now and main left alone or changed alike; ok is
// false where they differ in more, or both changed one value otherwise.
func mergeTierVaults(body, drafted, part string, was, now, kept map[string]any) (merged string, ok bool) {
	if part == "" && !sameBesideProject(was, now) {
		return body, false
	}
	vault := func(entry map[string]any) (values, beside map[string]any) {
		holder := vaultHolder(entry, part)
		values, _ = holder["vault"].(map[string]any)
		beside = maps.Clone(holder)
		delete(beside, "vault")
		return values, beside
	}
	stood, restWas := vault(was)
	drafts, restNow := vault(now)
	onMain, _ := vault(kept)
	if !reflect.DeepEqual(restWas, restNow) {
		return body, false
	}
	same := func(a, b map[string]any, key string) bool {
		x, inA := a[key]
		y, inB := b[key]
		return inA == inB && reflect.DeepEqual(x, y)
	}
	keys := maps.Clone(stood)
	if keys == nil {
		keys = map[string]any{}
	}
	maps.Copy(keys, drafts)
	merged = body
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if same(stood, drafts, key) || same(onMain, drafts, key) {
			continue
		}
		if !same(onMain, stood, key) {
			return body, false
		}
		edited, err := setTierVaultValue(merged, drafted, part, key)
		if err != nil {
			return body, false
		}
		merged = edited
	}
	return merged, true
}
