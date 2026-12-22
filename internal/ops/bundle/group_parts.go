package bundle

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/topology"
)

// HeldRuntimes reads what a tier file holds of the app's parts: each runtime
// built from a repository with a named setup, under the hostname the tier
// gives it, its repository as place answers for the address a recipe names
// it by (publicRepoURL) — the address HQ serves an application repository at
// now (hq.Client.TierRepoURL), which a tier written while HQ had another
// host names too. A file that does not parse holds nothing it can be read
// back by.
func HeldRuntimes(body string, place func(repoURL string) string) []HeldRuntime {
	var doc struct {
		Services []struct {
			Hostname     string `yaml:"hostname"`
			BuildFromGit string `yaml:"buildFromGit"`
			ZeropsSetup  string `yaml:"zeropsSetup"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil
	}
	var held []HeldRuntime
	for _, svc := range doc.Services {
		host, repo, setup := strings.TrimSpace(svc.Hostname), strings.TrimSpace(svc.BuildFromGit), strings.TrimSpace(svc.ZeropsSetup)
		if host == "" || repo == "" || setup == "" {
			continue
		}
		repo, private := publicRepoURL(repo)
		if private {
			continue
		}
		held = append(held, HeldRuntime{Hostname: host, RepoURL: place(repo), SetupName: setup})
	}
	return held
}

// A change to an app's set of parts reaches a tier on main as one targeted
// edit (spec-mate §2.8a.5): a part's service added to it or removed from it,
// every other line as main has it, so a person's edits stay and the diff a
// person reviews is that service alone. Like SpliceHostScaling these read
// the tier as text, by the composer's layout: `- hostname:` items under
// services, separated by a blank line.

// AddTierService returns mainBody with composedBody's entry for host — its
// comment lines included — added to its services: after the entry named
// after when main names it, last otherwise. A main that already lists host
// is returned as it is; one whose services are no list of `- hostname:`
// items, or whose edit would read back as anything but main with that one
// service added, is refused, never written.
func AddTierService(mainBody, composedBody, host, after string) (string, error) {
	return addVerified(mainBody, host, func(body string) (string, error) {
		return addTierService(body, composedBody, host, after)
	})
}

// addTierService is AddTierService on a body with LF line endings.
func addTierService(mainBody, composedBody, host, after string) (string, error) {
	lines := strings.Split(mainBody, "\n")
	if start, _ := hostEntryRange(lines, host); start >= 0 {
		return mainBody, nil
	}
	composed := strings.Split(composedBody, "\n")
	from, to := hostEntryRange(composed, host)
	if from < 0 {
		return mainBody, fmt.Errorf("the composed tier names no %s", host)
	}
	entryIndent := indentOf(composed[from])
	entry := composed[leadingComments(composed, from):to]

	dash, at := -1, -1
	if after != "" {
		if start, end := hostEntryRange(lines, after); start >= 0 {
			dash, at = indentOf(lines[start]), end
		}
	}
	if at < 0 {
		for _, line := range lines {
			m := hostnameLine.FindStringSubmatch(line)
			if m == nil || dash >= 0 && len(m[1]) != dash {
				continue
			}
			dash = len(m[1])
			_, at = hostEntryRange(lines, strings.Trim(m[2], `"'`))
		}
	}
	if at < 0 {
		return mainBody, fmt.Errorf("its services are no list of `- hostname:` items the edit reads — add %s by hand", host)
	}
	out := make([]string, 0, len(lines)+len(entry)+1)
	out = append(out, lines[:at]...)
	out = append(out, "")
	out = append(out, reindent(entry, dash-entryIndent)...)
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n"), nil
}

// AddTierServiceInRank returns mainBody with composedBody's entry for host
// added where the platform creates it: before the first of main's services
// whose priority ranks below the entry's — a managed service among the
// managed ones, ahead of every runtime — last when none does. A service
// without a priority ranks as the platform's default, 0. It is returned and
// refused as AddTierService's is.
func AddTierServiceInRank(mainBody, composedBody, host string) (string, error) {
	return addVerified(mainBody, host, func(body string) (string, error) {
		return addTierServiceInRank(body, composedBody, host)
	})
}

// addTierServiceInRank is AddTierServiceInRank on a body with LF line
// endings.
func addTierServiceInRank(mainBody, composedBody, host string) (string, error) {
	lines := strings.Split(mainBody, "\n")
	if start, _ := hostEntryRange(lines, host); start >= 0 {
		return mainBody, nil
	}
	composed := strings.Split(composedBody, "\n")
	from, to := hostEntryRange(composed, host)
	if from < 0 {
		return mainBody, fmt.Errorf("the composed tier names no %s", host)
	}
	rank := entryPriority(composed[from:to])
	dash, before := -1, -1
	for i, line := range lines {
		m := hostnameLine.FindStringSubmatch(line)
		if m == nil || dash >= 0 && len(m[1]) != dash {
			continue
		}
		dash = len(m[1])
		start, end := hostEntryRange(lines, strings.Trim(m[2], `"'`))
		if start == i && entryPriority(lines[start:end]) < rank {
			before = leadingComments(lines, start)
			break
		}
	}
	if dash < 0 {
		return mainBody, fmt.Errorf("its services are no list of `- hostname:` items the edit reads — add %s by hand", host)
	}
	if before < 0 {
		return addTierService(mainBody, composedBody, host, "")
	}
	entry := reindent(composed[leadingComments(composed, from):to], dash-indentOf(composed[from]))
	out := make([]string, 0, len(lines)+len(entry)+1)
	out = append(out, lines[:before]...)
	out = append(out, entry...)
	out = append(out, "")
	out = append(out, lines[before:]...)
	return strings.Join(out, "\n"), nil
}

// entryPriority is the priority a `- hostname:` item's lines write, 0 when
// they write none or do not parse.
func entryPriority(entry []string) int {
	if len(entry) == 0 {
		return 0
	}
	var items []struct {
		Priority int `yaml:"priority"`
	}
	if err := yaml.Unmarshal([]byte(strings.Join(reindent(entry, -indentOf(entry[0])), "\n")), &items); err != nil || len(items) == 0 {
		return 0
	}
	return items[0].Priority
}

// RemoveTierService returns mainBody without host's entry, its comment lines
// and the blank line that set it apart. A host main does not name as a
// `- hostname:` item is refused, never reported removed.
func RemoveTierService(mainBody, host string) (string, error) {
	return inLineEnding(mainBody, func(body string) (string, error) { return removeTierService(body, host) })
}

func removeTierService(mainBody, host string) (string, error) {
	lines := strings.Split(mainBody, "\n")
	start, end := hostEntryRange(lines, host)
	if start < 0 {
		return mainBody, fmt.Errorf("the tier names no %s as a `- hostname:` item the edit reads — remove it by hand", host)
	}
	start = leadingComments(lines, start)
	switch {
	case start > 0 && strings.TrimSpace(lines[start-1]) == "":
		start--
	case end < len(lines) && strings.TrimSpace(lines[end]) == "":
		end++
	}
	return strings.Join(append(lines[:start:start], lines[end:]...), "\n"), nil
}

// leadingComments is the first of the comment lines right above an item at
// its own column — the composer's comment on an entry — or start itself.
func leadingComments(lines []string, start int) int {
	for start > 0 && isComment(lines[start-1]) && indentOf(lines[start-1]) == indentOf(lines[start]) {
		start--
	}
	return start
}

// TierListsService reports whether a tier file, read as YAML, lists a
// service named host — however its entry is written.
func TierListsService(body, host string) bool {
	services, ok := tierServices(body)
	return ok && slices.ContainsFunc(services, func(svc map[string]any) bool { return svc["hostname"] == host })
}

// TierHostnames are a tier file's services by hostname, in its order; none
// for a file that does not parse.
func TierHostnames(body string) []string {
	services, _ := tierServices(body)
	hosts := make([]string, 0, len(services))
	for _, svc := range services {
		if host, ok := svc["hostname"].(string); ok {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// KeepTierEdits returns mainBody, main's tier, with what a branch's tier
// drafted changed since before, the version the two parted at: each service
// both list and the rest of the file, as drafted writes it wherever main left
// it alone, and the vault values drafted added to a service main changed
// too. A service drafted alone added, or removed as main left it, is the
// caller's. lost names what both changed or added differently, what drafted
// removed and main changed by more than added vault values, and what no edit
// here writes: by hostname, as "its project settings", or as the whole file
// where it does not parse; body then holds main's version of it.
func KeepTierEdits(mainBody, before, drafted string) (body string, lost []string) {
	was, okWas := tierParts(before)
	now, okNow := tierParts(drafted)
	if !okWas || !okNow {
		if drafted == before || drafted == mainBody {
			return mainBody, nil
		}
		return mainBody, []string{"the whole file, which does not parse"}
	}
	onMain, _ := tierParts(mainBody)
	body, drafted = mainBody, strings.ReplaceAll(drafted, "\r\n", "\n")
	for _, part := range slices.Sorted(maps.Keys(now)) {
		if _, stood := was[part]; !stood {
			if kept, listed := onMain[part]; listed && !reflect.DeepEqual(kept, now[part]) {
				lost = append(lost, part)
			}
			continue
		}
		if reflect.DeepEqual(was[part], now[part]) {
			continue
		}
		edited, ok := keepTierPart(body, drafted, part, was[part], now[part])
		if !ok {
			lost = append(lost, cmp.Or(part, "its project settings"))
			continue
		}
		body = edited
	}
	for _, part := range slices.Sorted(maps.Keys(was)) {
		_, drafts := now[part]
		kept, listed := onMain[part]
		if drafts || !listed || reflect.DeepEqual(kept, was[part]) {
			continue
		}
		// Values main gave it, zcp's own links among them, go with it.
		if _, vaultOnly := addedVaultKeys(was[part], kept); !vaultOnly {
			lost = append(lost, part+", which the branch removes and main changed")
		}
	}
	return body, lost
}

// keepTierPart is body with one part of drafted that the branch changed from
// was to now; ok is false when body's own version of it changed otherwise,
// or the edit would not read back as body with that part alone changed.
func keepTierPart(body, drafted, part string, was, now map[string]any) (edited string, ok bool) {
	held, parsed := tierParts(body)
	kept, listed := held[part]
	keys, vaultOnly := addedVaultKeys(was, now)
	switch {
	case !parsed:
		return body, false
	case !listed:
		return body, part != "" && vaultOnly // nothing is left to give the values to
	case reflect.DeepEqual(kept, now):
		return body, true
	case part != "" && vaultOnly:
		mainVault, _ := kept["vault"].(map[string]any)
		vault, _ := now["vault"].(map[string]any)
		var missing []string
		for _, key := range keys {
			value, set := mainVault[key]
			if set && !reflect.DeepEqual(value, vault[key]) {
				return body, false
			}
			if !set {
				missing = append(missing, key)
			}
		}
		edited, err := AddTierServiceVault(body, drafted, part, missing)
		return edited, err == nil
	case !reflect.DeepEqual(kept, was):
		return body, false
	}
	edited, err := inLineEnding(body, func(text string) (string, error) {
		lines, from := strings.Split(text, "\n"), strings.Split(drafted, "\n")
		start, end := tierPartRange(lines, part)
		fStart, fEnd := tierPartRange(from, part)
		if start < 0 || fStart < 0 {
			return text, fmt.Errorf("the tier writes %q as no lines the edit reads", part)
		}
		return strings.Join(slices.Concat(lines[:start], from[fStart:fEnd], lines[end:]), "\n"), nil
	})
	if err != nil {
		return body, false
	}
	held[part] = now
	after, parsed := tierParts(edited)
	return edited, parsed && reflect.DeepEqual(after, held)
}

// addedVaultKeys are the vault values now has beyond was; only is whether
// that is all the two differ in.
func addedVaultKeys(was, now map[string]any) (keys []string, only bool) {
	wasVault, _ := was["vault"].(map[string]any)
	nowVault, _ := now["vault"].(map[string]any)
	rest := maps.Clone(nowVault)
	for key := range nowVault {
		if _, had := wasVault[key]; !had {
			keys = append(keys, key)
			delete(rest, key)
		}
	}
	a, b := maps.Clone(was), maps.Clone(now)
	delete(a, "vault")
	delete(b, "vault")
	slices.Sort(keys)
	return keys, len(keys) > 0 && reflect.DeepEqual(a, b) && maps.EqualFunc(wasVault, rest, reflect.DeepEqual)
}

// tierPartRange is the [from, to) lines of a tier's part: a service's entry
// with the comments above it, or for "" everything above `services:`; -1 when
// it is not written so.
func tierPartRange(lines []string, part string) (int, int) {
	if part == "" {
		if at := slices.Index(lines, "services:"); at >= 0 {
			return 0, at
		}
		return -1, -1
	}
	start, end := hostEntryRange(lines, part)
	if start < 0 {
		return -1, -1
	}
	return leadingComments(lines, start), end
}

// tierParts is a tier file's services by hostname, and under "" everything
// beside them; ok is false when it does not parse.
func tierParts(body string) (map[string]map[string]any, bool) {
	rest := map[string]any{}
	services, ok := tierServices(body)
	if !ok || yaml.Unmarshal([]byte(body), &rest) != nil {
		return nil, false
	}
	delete(rest, "services")
	parts := map[string]map[string]any{"": rest}
	for _, svc := range services {
		if host, named := svc["hostname"].(string); named {
			parts[host] = svc
		}
	}
	return parts, true
}

// LastTierRuntime is the last service of a tier file, in its order, that is
// neither a managed service nor a Box — what a service a tier gains as a new
// part goes after, so the managed services keep their place; "" when the
// file lists none or does not parse.
func LastTierRuntime(body string) string {
	services, _ := tierServices(body)
	last := ""
	for _, svc := range services {
		host, _ := svc["hostname"].(string)
		typ, _ := svc["type"].(string)
		if host != "" && !topology.IsManagedService(typ) && !topology.IsSandboxType(typ) {
			last = host
		}
	}
	return last
}

// tierServices is a tier file's services as YAML reads them; ok is false
// when it does not parse.
func tierServices(body string) ([]map[string]any, bool) {
	var doc struct {
		Services []map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil, false
	}
	return doc.Services, true
}

// addVerified runs a text edit that adds host to mainBody in the file's own
// line ending, and keeps it only when it reads back as main with that one
// service added: every other service, in its order, and every other key as
// main has them. A main that already lists host is returned as it is.
func addVerified(mainBody, host string, edit func(string) (string, error)) (string, error) {
	if TierListsService(mainBody, host) {
		return mainBody, nil
	}
	edited, err := inLineEnding(mainBody, edit)
	if err != nil || edited == mainBody {
		return edited, err
	}
	if !addsOnly(mainBody, edited, host) {
		return mainBody, fmt.Errorf("the edit would change more of it than %s — add %s by hand", host, host)
	}
	return edited, nil
}

// addsOnly reports whether edited reads as mainBody with one service named
// host added to its services and nothing else changed.
func addsOnly(mainBody, edited, host string) bool {
	var before, after map[string]any
	if yaml.Unmarshal([]byte(mainBody), &before) != nil || yaml.Unmarshal([]byte(edited), &after) != nil {
		return false
	}
	was, _ := before["services"].([]any)
	now, _ := after["services"].([]any)
	if len(now) != len(was)+1 {
		return false
	}
	kept := make([]any, 0, len(was))
	added := 0
	for _, svc := range now {
		if entry, ok := svc.(map[string]any); ok && entry["hostname"] == host {
			added++
			continue
		}
		kept = append(kept, svc)
	}
	delete(before, "services")
	delete(after, "services")
	return added == 1 && reflect.DeepEqual(kept, was) && reflect.DeepEqual(before, after)
}

// inLineEnding runs edit on body with LF line endings and gives its result
// back in body's own: a CRLF file stays CRLF.
func inLineEnding(body string, edit func(string) (string, error)) (string, error) {
	if !strings.Contains(body, "\r\n") {
		return edit(body)
	}
	edited, err := edit(strings.ReplaceAll(body, "\r\n", "\n"))
	if err != nil {
		return body, err
	}
	return strings.ReplaceAll(edited, "\n", "\r\n"), nil
}

// TierCallerValues names, for each runtime mainBody holds beside the services
// of added, the vault values its composed entry in composedBody gives it that
// name one of added — by hostname, `${host_…}` reference or subdomain
// address — and main's entry lacks: the values a part's callers reach it by,
// which a tier gaining the part gains with it. A key main's entry already
// has, or main's project vault sets, stays as main has it.
func TierCallerValues(mainBody, composedBody string, added []string) map[string][]string {
	if len(added) == 0 {
		return nil
	}
	var callers []string
	for _, host := range TierHostnames(mainBody) {
		if !slices.Contains(added, host) {
			callers = append(callers, host)
		}
	}
	return tierReachValues(mainBody, composedBody, callers, func(string) []string { return added })
}

// TierLinkValues names, for each runtime mainBody holds built from a
// repository (HeldRuntimes), the vault values its composed entry in
// composedBody gives it that name another such runtime of mainBody — the
// links between the app's parts, each wired for the tier — and main's entry
// lacks. A dev pool, built from nothing, is neither a caller nor called, and
// neither is a managed service. A key main's entry already has, or main's
// project vault sets, stays as main has it.
func TierLinkValues(mainBody, composedBody string) map[string][]string {
	held := HeldRuntimes(mainBody, topology.CanonicalRepoURL)
	parts := make([]string, 0, len(held))
	for _, h := range held {
		parts = append(parts, h.Hostname)
	}
	return tierReachValues(mainBody, composedBody, parts, func(caller string) []string {
		return slices.DeleteFunc(slices.Clone(parts), func(part string) bool { return part == caller })
	})
}

// tierReachValues is, for each of callers, the keys of the vault values its
// entry in composedBody reaches one of its targets by and its entry in
// mainBody lacks, leaving out a key main's project vault sets.
func tierReachValues(mainBody, composedBody string, callers []string, targets func(caller string) []string) map[string][]string {
	mainVaults, composedVaults, project := tierVaults(mainBody), tierVaults(composedBody), tierProjectVault(mainBody)
	out := map[string][]string{}
	for _, host := range callers {
		reached := targets(host)
		for key, value := range composedVaults[host] {
			if _, kept := mainVaults[host][key]; kept {
				continue
			}
			if _, shared := project[key]; shared {
				continue // main's project vault sets it for every service
			}
			if slices.ContainsFunc(reached, func(part string) bool { return valueNamesHost(vaultText(value), part) }) {
				out[host] = append(out[host], key)
			}
		}
		slices.Sort(out[host])
	}
	maps.DeleteFunc(out, func(_ string, keys []string) bool { return len(keys) == 0 })
	return out
}

// tierVaults is each service's vault in a tier file, by hostname.
func tierVaults(body string) map[string]map[string]any {
	services, _ := tierServices(body)
	vaults := map[string]map[string]any{}
	for _, svc := range services {
		host, _ := svc["hostname"].(string)
		if vault, ok := svc["vault"].(map[string]any); ok && host != "" {
			vaults[host] = vault
		}
	}
	return vaults
}

// TierVaultValue is the entry a tier file's service host sets key to in its
// vault, "" when it sets none.
func TierVaultValue(body, host, key string) string {
	entry, isMap := tierVaults(body)[host][key].(map[string]any)
	if !isMap {
		return vaultText(tierVaults(body)[host][key])
	}
	// A `{value: …}` entry is written whole, its value first: its other
	// fields (sensitive, say) are the person's to add as well.
	fields := []string{"value: " + vaultText(entry)}
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if field != "value" {
			fields = append(fields, fmt.Sprintf("%s: %v", field, entry[field]))
		}
	}
	return "{" + strings.Join(fields, ", ") + "}"
}

// tierProjectVault is a tier file's project vault.
func tierProjectVault(body string) map[string]any {
	var doc struct {
		Project struct {
			Vault map[string]any `yaml:"vault"`
		} `yaml:"project"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil
	}
	return doc.Project.Vault
}

// vaultText is a vault entry's value: the string, or a `{value: …}` map's.
func vaultText(value any) string {
	if m, ok := value.(map[string]any); ok {
		value = m["value"]
	}
	text, _ := value.(string)
	return text
}

// valueNamesHost reports whether value reaches host where it stands as a
// host: the whole value, or a word of it, after a scheme's `://` or a
// credential's `@`, followed by a port, a path or the word's end; a
// `${host_…}` reference; its subdomain address. A path segment (`/api`) or a
// part of a longer hostname (`api.example.org`, `myapi`) is no host.
func valueNamesHost(value, host string) bool {
	if strings.Contains(value, "${"+canonicalRefHost(host)+"_") || strings.Contains(value, host+"-${zeropsSubdomainHost}") {
		return true
	}
	for from := 0; ; {
		i := strings.Index(value[from:], host)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(host)
		left := i == 0 || strings.HasSuffix(value[:i], "://") || value[i-1] == '@' || wordSeparator(value[i-1])
		right := end == len(value) || strings.IndexByte(":/?#", value[end]) >= 0 || wordSeparator(value[end])
		if left && right {
			return true
		}
		from = i + 1
	}
}

// wordSeparator is a byte that ends a word of a value: a space or a list's
// punctuation.
func wordSeparator(b byte) bool {
	return strings.IndexByte(" \t,;=\"'", b) >= 0
}

// AddTierServiceVault returns mainBody with composedBody's vault values keys
// added to host's entry — into its vault, or as a vault after its last line
// when it has none. One whose edit would read back as anything but main with
// those values added to host's vault is refused, never written.
func AddTierServiceVault(mainBody, composedBody, host string, keys []string) (string, error) {
	if len(keys) == 0 {
		return mainBody, nil
	}
	edited, err := inLineEnding(mainBody, func(body string) (string, error) {
		return addTierServiceVault(body, composedBody, host, keys)
	})
	if err != nil || edited == mainBody {
		return edited, err
	}
	if !addsVaultOnly(mainBody, edited, composedBody, host, keys) {
		return mainBody, fmt.Errorf("the edit would change more of %s than its values %s — add them by hand", host, strings.Join(keys, ", "))
	}
	return edited, nil
}

func addTierServiceVault(mainBody, composedBody, host string, keys []string) (string, error) {
	lines, composed := strings.Split(mainBody, "\n"), strings.Split(composedBody, "\n")
	start, end := hostEntryRange(lines, host)
	from, to := hostEntryRange(composed, host)
	if start < 0 || from < 0 {
		return mainBody, fmt.Errorf("the tier names no %s as a `- hostname:` item the edit reads", host)
	}
	field := indentOf(lines[start]) + 2
	at, keyIndent, header := end, field+2, []string{strings.Repeat(" ", field) + "vault:"}
	if vFrom, vTo := fieldBlockRange(lines, start, end, "vault:"); vFrom >= 0 {
		at, header = vTo, nil
		if vTo > vFrom+1 {
			keyIndent = indentOf(lines[vFrom+1])
		}
	}
	cFrom, cTo := fieldBlockRange(composed, from, to, "vault:")
	if cFrom < 0 {
		return mainBody, fmt.Errorf("the composed tier gives %s no vault", host)
	}
	add := header
	for _, key := range keys {
		kFrom := -1
		for i := cFrom + 1; i < cTo; i++ {
			if strings.HasPrefix(strings.TrimSpace(composed[i]), key+":") && indentOf(composed[i]) == indentOf(composed[cFrom+1]) {
				kFrom = i
				break
			}
		}
		if kFrom < 0 {
			return mainBody, fmt.Errorf("the composed tier gives %s no value %s", host, key)
		}
		kTo := kFrom + 1
		for kTo < cTo && indentOf(composed[kTo]) > indentOf(composed[kFrom]) {
			kTo++
		}
		add = append(add, reindent(composed[kFrom:kTo], keyIndent-indentOf(composed[kFrom]))...)
	}
	out := make([]string, 0, len(lines)+len(add))
	out = append(out, lines[:at]...)
	out = append(out, add...)
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n"), nil
}

// fieldBlockRange is the [from, to) lines of the field named name inside the
// entry [start, end): its line and the lines indented under it, trailing
// blank and comment lines left out; -1 when the entry has none.
func fieldBlockRange(lines []string, start, end int, name string) (int, int) {
	field := indentOf(lines[start]) + 2
	for i := start + 1; i < end; i++ {
		if indentOf(lines[i]) != field || strings.TrimSpace(lines[i]) != name {
			continue
		}
		to := i + 1
		for j := i + 1; j < end; j++ {
			if strings.TrimSpace(lines[j]) == "" || isComment(lines[j]) {
				continue
			}
			if indentOf(lines[j]) <= field {
				break
			}
			to = j + 1
		}
		return i, to
	}
	return -1, -1
}

// addsVaultOnly reports whether edited reads as mainBody with composedBody's
// values keys added to host's vault and nothing else changed.
func addsVaultOnly(mainBody, edited, composedBody, host string, keys []string) bool {
	var before, after map[string]any
	if yaml.Unmarshal([]byte(mainBody), &before) != nil || yaml.Unmarshal([]byte(edited), &after) != nil {
		return false
	}
	composed := tierVaults(composedBody)[host]
	was, _ := before["services"].([]any)
	for _, svc := range was {
		entry, ok := svc.(map[string]any)
		if !ok || entry["hostname"] != host {
			continue
		}
		vault, _ := entry["vault"].(map[string]any)
		vault = maps.Clone(vault)
		if vault == nil {
			vault = map[string]any{}
		}
		for _, key := range keys {
			vault[key] = composed[key]
		}
		entry["vault"] = vault
	}
	return reflect.DeepEqual(before, after)
}
