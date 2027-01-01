package bundle

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A variable of the Mate's project may name a service a group environment
// does not run: the Mate's dev tooling (a mail catcher), what serves only the
// Mate, or, on the released tier, a utility built from another repository.
// Carried as written, the app starts with an address of nothing and says so
// only when it first uses it: mail that is never sent. So the tier leaves the
// value for a person to set and says which service it names (unsetValue.names)
// — by a reference, an address on the project network or a public one, or the
// hostname alone, which stands for the service here since the project runs one
// of that name (SMTP_HOST: mailpit). A list of addresses keeps the others; any
// other text is left to the person whole, since a piece of a JSON text or of a
// connection string is a value nobody wrote.
//
// A value that is nothing but the public address of what only this Mate runs is
// the exception that asks for nothing: a link to a page of the Mate's own (the
// mail catcher's inbox), which no other environment has. It is written empty and
// no secret, and said: HQ asks a person for a key the released code reads and
// no file holds.
//
// A service a step of the Mate's brings back (recipe.Tier.LeftOut) is no such
// one: its value is right again with it.

// leavesOut records host as a service the tier does not run for good, mateOnly
// one no group environment runs.
func (t *tierAddresses) leavesOut(host string, mateOnly bool) {
	if t.absent == nil {
		t.absent = map[string]bool{}
	}
	t.absent[host] = mateOnly
}

func (t *tierAddresses) otherDevLink(host, _ string) bool {
	return t.absent[host] && !t.carried[host] && slices.Contains(t.elsewhere, host)
}

// absentIn is the first service value names that the tier leaves out, "" for
// none; public reports that value is a link to what only this Mate runs: its
// public address, a path after it at most.
func (t *tierAddresses) absentIn(value string) (host string, public bool) {
	out := func(host string) bool {
		_, absent := t.absent[host]
		return absent && !t.carried[host] && (!t.mending || !slices.Contains(t.elsewhere, host))
	}
	value = strings.TrimSpace(value)
	if len(t.absent) == 0 {
		return "", false
	}
	inside := t.services.LocalTargets(value)
	if at := slices.IndexFunc(inside, out); at >= 0 {
		return inside[at], false
	}
	// An address written for any project reads as one of the Mate's own.
	label := cmp.Or(t.mate.label, "label")
	value = strings.ReplaceAll(value, subdomainHostReference, label)
	matches := func(host, project string) bool {
		return t.otherDevLink(host, project) || project == label && out(host)
	}
	if found := serviceAddresses(value, matches); len(found) > 0 {
		a := found[0]
		path := value[a.end:]
		return a.host, t.absent[a.host] && a.start == 0 && (path == "" || path[0] == '/' && !strings.ContainsAny(path, " ,;"))
	}
	return "", false
}

// TierGainsAddress reports whether body, a tier file, holds a value main's does
// not that names the service host as absentIn reads it. The service's own
// variables are none.
func TierGainsAddress(main, body, host string) bool {
	tier := &tierAddresses{services: newServiceReader([]string{host})}
	tier.leavesOut(host, true)
	vaults, held := tierVaults(body), tierVaults(main)
	vaults[""], held[""] = tierProjectVault(body), tierProjectVault(main)
	delete(vaults, host)
	for owner, vault := range vaults {
		for key, value := range vault {
			text := vaultText(value)
			if names, _ := tier.absentIn(text); names != "" && text != vaultText(held[owner][key]) {
				return true
			}
		}
	}
	return false
}

// listedAddress is one address of a list: a host or a reference to one, with a
// scheme, a port and a path or not.
var listedAddress = regexp.MustCompile(`^\s*(?:([A-Za-z][A-Za-z0-9+.-]*)://)?(?:[\w.*-]|\$\{\w+\})+(?::(?:\d+|\$\{\w+\}))?(?:/[\w./-]*)?\s*$`)

// listedAddresses are the addresses of value, a list of whole ones; any other
// text is one piece. A host with no scheme after one of a scheme but the web's
// goes on a connection string (`kafka://a:9092,b:9092`).
func listedAddresses(value string) []string {
	items, connection := strings.Split(value, ","), false
	for _, item := range items {
		found := listedAddress.FindStringSubmatch(item)
		if found == nil || connection && found[1] == "" {
			return []string{value}
		}
		scheme := strings.ToLower(found[1])
		connection = connection || scheme != "" && scheme != "http" && scheme != "https"
	}
	return items
}

// without is value less the addresses of a list that name a service the tier
// leaves out; names is that service when nothing of the value is left, and
// public reports that every address of it is a link absentIn calls public.
func (w vaultWriter) without(value string) (rest, names string, public bool) {
	names, _ = w.tier.absentIn(value)
	if names == "" {
		return value, "", false
	}
	items, links := listedAddresses(value), 0
	kept := slices.DeleteFunc(slices.Clone(items), func(item string) bool {
		host, link := w.tier.absentIn(item)
		if link {
			links++
		}
		return host != ""
	})
	public = links == len(items)
	if len(kept) == 0 || len(kept) == len(items) {
		return "", names, public
	}
	return strings.TrimSpace(strings.Join(kept, ",")), "", false
}

// leftPublic records that the tier leaves key empty, whose value is the public
// address of host (recipe.Tier.Links) — once, on the write that renders the tier.
func (w vaultWriter) leftPublic(key, host string) {
	if !w.tier.collecting {
		w.tier.linked = append(w.tier.linked, unsetValue{owner: w.owner, host: w.own, key: key, names: host})
	}
}

// linkWarnings says each variable the tier left empty for being a link to a page
// of the Mate's own (leftPublic).
func (t *tierAddresses) linkWarnings() []string {
	said := make([]string, 0, len(t.linked))
	for _, u := range t.linked {
		said = append(said, fmt.Sprintf("%s leaves %s empty in %s: its value is the public address of %q in the Mate's own project, a service this environment does not run. If the app needs an address there, set it on that environment",
			t.title, u.key, cmp.Or(u.owner, "the project"), u.names))
	}
	return said
}

// setBeside is the keys among envs a tier carries that were set together with
// key, by the words before their last underscore (SMTP_PORT beside SMTP_HOST):
// set for the service key names, so they may be wrong for what replaces it.
func setBeside(envs []ProjectEnvVar, key string, w valueWriter) string {
	at := strings.LastIndex(key, "_")
	if at < 1 {
		return ""
	}
	var beside []string
	for _, env := range envs {
		if env.Key == key || !strings.HasPrefix(env.Key, key[:at+1]) || env.Value == "" {
			continue
		}
		if secret, _ := w.secret(env); secret {
			continue
		}
		if _, names, _ := w.without(env.Value); names == "" {
			beside = append(beside, env.Key)
		}
	}
	return joinAnd(beside)
}
