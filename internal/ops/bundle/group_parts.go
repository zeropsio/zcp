package bundle

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"regexp"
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
		if private || topology.IsPublicGitHost(repo) {
			continue // a public repository's service is a utility, no part of the app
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
// after when main names it, last otherwise, the first of a main whose services
// are empty. A main that already lists host
// is returned as it is; one whose services are no list of `- hostname:`
// items, or whose edit would read back as anything but main with that one
// service added, is refused, never written.
func AddTierService(mainBody, composedBody, host, after string) (string, error) {
	return addVerified(mainBody, host, func(body string) (string, error) {
		return addTierService(body, composedBody, host, after)
	})
}

// emptyServicesLine is the services key of a tier that lists none: what is
// left once its last service was removed, or an empty list. Under a key whose
// entries the splice does not read, addVerified keeps the edit only if it
// reads back as those and the one added.
var emptyServicesLine = regexp.MustCompile(`^services:\s*(\[\s*\])?\s*(#.*)?$`)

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
			_, at = hostEntryRange(lines, m[2])
		}
	}
	out := make([]string, 0, len(lines)+len(entry)+1)
	if at >= 0 {
		out = append(append(out, lines[:at]...), "")
	} else if at = slices.IndexFunc(lines, emptyServicesLine.MatchString) + 1; at > 0 {
		dash = entryIndent
		out = append(append(out, lines[:at-1]...), "services:")
	} else {
		return mainBody, fmt.Errorf("its services are no list of `- hostname:` items the edit reads — add %s by hand", host)
	}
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
		start, end := hostEntryRange(lines, m[2])
		if start == i && entryPriority(lines[start:end]) < rank {
			before = leadingComments(lines, start)
			break
		}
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

// TierListsPool reports whether body lists host as a Swarm pool that builds
// nothing, as a part's dev pool stands in a tier.
func TierListsPool(body, host string) bool {
	services, ok := tierServices(body)
	return ok && slices.ContainsFunc(services, func(svc map[string]any) bool {
		kind, _ := svc["type"].(string)
		return svc["hostname"] == host && topology.IsPoolType(kind) && svc["buildFromGit"] == nil
	})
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

// TierSettings and TierWhole name, in a TierDispute and a choice, what of a
// tier is no service: everything beside its services, and the file itself.
const (
	TierSettings = "its project settings"
	TierWhole    = "the whole file"
)

// KeepMain and KeepBranch are the two answers to a TierDispute.
const (
	KeepMain   = "main"
	KeepBranch = "branch"
)

// TierDispute is one entry main and a branch each have their own way, which a
// person settles: Part by hostname, TierSettings or TierWhole, and what each
// side holds or did. Unwritten is a choice of the branch's no edit here
// writes alone: only a choice of TierWhole settles that file.
type TierDispute struct {
	Part, Main, Branch string
	Settled, Unwritten bool
}

// KeepTierEdits returns mainBody, main's tier, with what a branch's tier
// drafted changed since before, the version the two parted at: each service
// it added or changed and the rest of the file as drafted writes them where
// main left them alone, the vault values it added or changed in a service main
// changed too, where main left the value alone or changed it alike, and without a service it removed. What both changed or added
// differently, what one removed and the other changed by more than added
// vault values, and what no edit here writes is a dispute: chosen, by Part,
// settles it for a side, or TierWhole settles the file; one it does not
// settle leaves main's version of it in body.
func KeepTierEdits(mainBody, before, drafted string, chosen map[string]string) (body string, disputes []TierDispute) {
	was, okWas := tierParts(before)
	now, okNow := tierParts(drafted)
	onMain, okMain := tierParts(mainBody)
	switch {
	case drafted == before || drafted == mainBody:
		return mainBody, nil
	case !okWas || !okNow || !okMain:
		disputes = []TierDispute{{Part: TierWhole, Main: parseWords(okMain), Branch: parseWords(okNow)}}
		return settleWholeTier(mainBody, mainBody, drafted, disputes, chosen)
	}
	body = mainBody
	from := strings.ReplaceAll(drafted, "\r\n", "\n")
	dispute := func(part, main, branch string, take func() (string, error)) {
		d := TierDispute{Part: cmp.Or(part, TierSettings), Main: main, Branch: branch}
		switch chosen[d.Part] {
		case KeepMain:
			d.Settled = true
		case KeepBranch:
			if edited, err := take(); err != nil {
				d.Unwritten = true
			} else {
				body, d.Settled = edited, true
			}
		}
		disputes = append(disputes, d)
	}
	for _, part := range slices.Sorted(maps.Keys(was)) {
		stood, kept := was[part], onMain[part]
		held, drafts := now[part]
		_, listed := onMain[part]
		if !drafts || reflect.DeepEqual(stood, held) {
			continue
		}
		if edited, ok := keepTierPart(body, from, part, stood, held); ok {
			body = edited
			continue
		}
		mainSide, branchSide := differWords(kept, held), differWords(held, kept)
		if !listed {
			mainSide, branchSide = "removed it", "changed it: "+differWords(held, stood)
		}
		dispute(part, mainSide, branchSide, func() (string, error) { return takeTierPart(body, from, part, held) })
	}
	for _, part := range TierHostnames(from) {
		if _, stood := was[part]; stood {
			continue
		}
		take := func() (string, error) { return takeTierPart(body, from, part, now[part]) }
		kept, listed := onMain[part]
		if !listed {
			if edited, err := take(); err == nil {
				body = edited
				continue
			}
			dispute(part, "holds none", "added it", take)
		} else if !reflect.DeepEqual(kept, now[part]) {
			dispute(part, differWords(kept, now[part]), differWords(now[part], kept), take)
		}
	}
	// What the branch removed goes last: an entry is added beside another, so
	// one that replaces a tier's only service needs it still there.
	for _, part := range slices.Sorted(maps.Keys(was)) {
		stood, kept := was[part], onMain[part]
		_, drafts := now[part]
		if _, listed := onMain[part]; drafts || !listed {
			continue
		}
		remove := func() (string, error) { return RemoveTierService(body, part) }
		// Vault values main added go with the part: zcp's own links are
		// among them, and a tier's entry does not say who wrote a value, so
		// one a person added by hand is not told apart from them.
		if _, vaultOnly := addedVaultKeys(stood, kept); vaultOnly || reflect.DeepEqual(kept, stood) {
			if edited, err := remove(); err == nil {
				body = edited
				continue
			}
		}
		dispute(part, "changed it: "+differWords(kept, stood), "removed it", remove)
	}
	return settleWholeTier(body, mainBody, drafted, disputes, chosen)
}

// settleWholeTier is body with its disputes, or, where a disputed tier's
// file is chosen whole, that side's file with every dispute settled.
func settleWholeTier(body, mainBody, drafted string, disputes []TierDispute, chosen map[string]string) (string, []TierDispute) {
	if len(disputes) == 0 {
		return body, nil
	}
	switch chosen[TierWhole] {
	case KeepMain:
		body = mainBody
	case KeepBranch:
		body = drafted
	default:
		return body, disputes
	}
	for i := range disputes {
		disputes[i].Settled = true
	}
	return body, disputes
}

// parseWords is what a side of a file that is not merged entry by entry holds.
func parseWords(parses bool) string {
	if parses {
		return "a file of its own"
	}
	return "a file that does not parse"
}

// differWords is what mine holds otherwise than other, field by field, for a
// person to choose by. A value of the environment is named, never shown.
func differWords(mine, other map[string]any) string {
	return cmp.Or(strings.Join(differingFields(mine, other, "", false), ", "), "the same, in another layout")
}

func differingFields(mine, other map[string]any, at string, hidden bool) []string {
	names := maps.Clone(other)
	if names == nil {
		names = map[string]any{}
	}
	maps.Copy(names, mine)
	var out []string
	for _, key := range slices.Sorted(maps.Keys(names)) {
		value, has := mine[key]
		theirs, had := other[key]
		if has && had && reflect.DeepEqual(value, theirs) {
			continue
		}
		name, secret := at+key, hidden || slices.Contains([]string{"vault", "envSecrets", "dotEnvSecrets", "envVariables"}, key)
		inner, isMap := value.(map[string]any)
		outer, wasMap := theirs.(map[string]any)
		switch {
		case isMap && (wasMap || !had), !has && wasMap:
			out = append(out, differingFields(inner, outer, name+".", secret)...)
		case !has:
			out = append(out, "no "+name)
		case secret:
			out = append(out, "its own "+name)
		default:
			text := strings.Join(strings.Fields(fmt.Sprint(value)), " ")
			if runes := []rune(text); len(runes) > 80 {
				text = string(runes[:80]) + "…"
			}
			out = append(out, name+" "+text)
		}
	}
	return out
}

// keepTierPart is body with one part of drafted that the branch changed from
// was to now; ok is false when body's own version of it changed otherwise,
// or the edit would not read back as body with that part alone changed.
func keepTierPart(body, drafted, part string, was, now map[string]any) (edited string, ok bool) {
	held, parsed := tierParts(body)
	kept, listed := held[part]
	keys, vaultOnly := addedVaultKeys(vaultHolder(was, part), vaultHolder(now, part))
	vaultOnly = vaultOnly && (part != "" || sameBesideProject(was, now))
	switch {
	case !parsed:
		return body, false
	case !listed:
		// Nothing is left to give the values to; which of them a person
		// wrote, the entry does not say.
		return body, vaultOnly
	case reflect.DeepEqual(kept, now):
		return body, true
	case vaultOnly:
		mainVault, _ := vaultHolder(kept, part)["vault"].(map[string]any)
		vault, _ := vaultHolder(now, part)["vault"].(map[string]any)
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
		return mergeTierVaults(body, drafted, part, was, now, kept)
	}
	edited, err := takeTierPart(body, drafted, part, now)
	return edited, err == nil
}

// vaultHolder is what holds the vault of a tier's part: the service's own
// entry, or for "" the project's.
func vaultHolder(entry map[string]any, part string) map[string]any {
	if part != "" {
		return entry
	}
	project, _ := entry["project"].(map[string]any)
	return project
}

// sameBesideProject reports whether two readings of a tier's "" part agree in
// everything but the project.
func sameBesideProject(a, b map[string]any) bool {
	a, b = maps.Clone(a), maps.Clone(b)
	delete(a, "project")
	delete(b, "project")
	return reflect.DeepEqual(a, b)
}

// takeTierPart is body with part as drafted writes it, now, in place of its
// own version or added where body has none; refused where it would not read
// back as body with that part alone changed.
func takeTierPart(body, drafted, part string, now map[string]any) (string, error) {
	held, parsed := tierParts(body)
	if _, listed := held[part]; parsed && !listed {
		return AddTierServiceInRank(body, drafted, part)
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
		return body, err
	}
	held[part] = now
	if after, ok := tierParts(edited); !ok || !reflect.DeepEqual(after, held) {
		return body, fmt.Errorf("the edit would change more of the tier than %q", part)
	}
	return edited, nil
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
		if at := slices.IndexFunc(lines, func(line string) bool { return opensBlock(line, "services") }); at >= 0 {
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
	return added == 1 && (len(was) == 0 || reflect.DeepEqual(kept, was)) && reflect.DeepEqual(before, after)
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

// TierOwnValues names, for each service mainBody lists, a part's dev pool
// among them, the vault values its composed entry gives it and main's lacks,
// whatever they hold: a link to another part, a setting of its own. A key
// main's project vault sets stays as main has it.
func TierOwnValues(mainBody, composedBody string) map[string][]string {
	mainVaults, composedVaults, project := tierVaults(mainBody), tierVaults(composedBody), tierProjectVault(mainBody)
	out := map[string][]string{}
	for _, host := range TierHostnames(mainBody) {
		for _, key := range slices.Sorted(maps.Keys(composedVaults[host])) {
			_, kept := mainVaults[host][key]
			_, shared := project[key]
			if !kept && !shared {
				out[host] = append(out[host], key)
			}
		}
	}
	return out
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

// TierProjectValues names the project vault values composedBody writes that
// mainBody's project declares no way and reads answers true for: a Shared
// variable the app reads, set after the tier landed. One main's project
// declares, in any case, stays as main has it.
func TierProjectValues(mainBody, composedBody string, reads func(key string) bool) []string {
	var main struct {
		Project struct {
			Vault        map[string]any `yaml:"vault"`
			EnvVariables map[string]any `yaml:"envVariables"`
			EnvSecrets   map[string]any `yaml:"envSecrets"`
		} `yaml:"project"`
	}
	if err := yaml.Unmarshal([]byte(mainBody), &main); err != nil {
		return nil
	}
	held := map[string]bool{}
	for _, block := range []map[string]any{main.Project.Vault, main.Project.EnvVariables, main.Project.EnvSecrets} {
		for key := range block {
			held[strings.ToUpper(key)] = true
		}
	}
	var keys []string
	for key := range tierProjectVault(composedBody) {
		if !held[strings.ToUpper(key)] && reads(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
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

// TierHoldsValue reports whether a tier file's service host, its project for
// "", sets key in its vault, whatever to.
func TierHoldsValue(body, host, key string) bool {
	vault := tierVaults(body)[host]
	if host == "" {
		vault = tierProjectVault(body)
	}
	_, holds := vault[key]
	return holds
}

// TierGivesValue is whether a tier file's service host, its project for "",
// gives key a value in its vault, a generator among them; one left empty
// waits for a person.
func TierGivesValue(body, host, key string) bool {
	vault := tierVaults(body)[host]
	if host == "" {
		vault = tierProjectVault(body)
	}
	value := vault[key]
	if entry, ok := value.(map[string]any); ok {
		value = entry["value"]
	}
	return value != nil && value != ""
}

// TierVaultValue is the entry a tier file's service host, its project for "",
// sets key to in its vault, "" when it sets none.
func TierVaultValue(body, host, key string) string {
	vault := tierVaults(body)[host]
	if host == "" {
		vault = tierProjectVault(body)
	}
	entry, isMap := vault[key].(map[string]any)
	if !isMap {
		return vaultText(vault[key])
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
// added to host's entry, or for "" to the project's — into its vault, or as a
// vault after its last line when it has none, a generated value under the
// preprocessor line it needs. One whose edit would read back as anything but
// main with those values added to that vault is refused, never written.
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
		return mainBody, fmt.Errorf("the edit would change more of %s than its values %s — add them by hand", cmp.Or(host, "the project"), strings.Join(keys, ", "))
	}
	return edited, nil
}

func addTierServiceVault(mainBody, composedBody, host string, keys []string) (string, error) {
	lines, composed := strings.Split(mainBody, "\n"), strings.Split(composedBody, "\n")
	start, end := vaultHolderRange(lines, host)
	from, to := vaultHolderRange(composed, host)
	if start < 0 || from < 0 {
		return mainBody, fmt.Errorf("the tier names no %s the edit reads", cmp.Or(host, "project"))
	}
	field := indentOf(lines[start]) + 2
	at, keyIndent, header := end, field+2, []string{strings.Repeat(" ", field) + "vault:"}
	if vFrom, vTo := vaultBlockRange(lines, start, end); vFrom >= 0 {
		at, header = vTo, nil
		if vTo > vFrom+1 {
			keyIndent = indentOf(lines[vFrom+1])
		}
	}
	cFrom, cTo := vaultBlockRange(composed, from, to)
	if cFrom < 0 {
		return mainBody, fmt.Errorf("the composed tier gives %s no vault", cmp.Or(host, "the project"))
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
			return mainBody, fmt.Errorf("the composed tier gives %s no value %s", cmp.Or(host, "the project"), key)
		}
		kTo := kFrom + 1
		for kTo < cTo && indentOf(composed[kTo]) > indentOf(composed[kFrom]) {
			kTo++
		}
		add = append(add, reindent(composed[kFrom:kTo], keyIndent-indentOf(composed[kFrom]))...)
	}
	out := make([]string, 0, len(lines)+len(add)+1)
	if usesPreprocessorDirective(strings.Join(add, "\n")) && !strings.Contains(strings.ToLower(lines[0]), "preprocessor=on") {
		out = append(out, strings.TrimSuffix(preprocessorHeader, "\n"))
	}
	out = append(out, lines[:at]...)
	out = append(out, add...)
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n"), nil
}

// RemoveTierVaultValues returns body without the vault values keys of host's
// entry, or for "" of the project's; a vault left with none goes with them,
// and a key the vault does not hold is no edit. One whose edit would read back
// as anything but body without those values is refused, never written.
func RemoveTierVaultValues(body, host string, keys []string) (string, error) {
	vault := tierVaults(body)[host]
	if host == "" {
		vault = tierProjectVault(body)
	}
	keys = slices.DeleteFunc(slices.Clone(keys), func(key string) bool { _, holds := vault[key]; return !holds })
	if len(keys) == 0 {
		return body, nil
	}
	edited, err := inLineEnding(body, func(text string) (string, error) {
		return removeTierVaultValues(text, host, keys)
	})
	if err != nil {
		return body, err
	}
	before, parsed := tierParts(body)
	after, read := tierParts(edited)
	if holder := vaultHolder(before[host], host); holder != nil {
		for _, key := range keys {
			delete(vault, key)
		}
		holder["vault"] = vault
		if len(vault) == 0 {
			delete(holder, "vault")
		}
	}
	if !parsed || !read || !reflect.DeepEqual(before, after) {
		return body, fmt.Errorf("the edit would change more of %s than its values %s", cmp.Or(host, "the project"), strings.Join(keys, ", "))
	}
	return edited, nil
}

func removeTierVaultValues(body, host string, keys []string) (string, error) {
	lines := strings.Split(body, "\n")
	start, end := vaultHolderRange(lines, host)
	if start < 0 {
		return body, fmt.Errorf("the tier names no %s the edit reads", cmp.Or(host, "project"))
	}
	from, to := vaultBlockRange(lines, start, end)
	if from < 0 {
		return body, fmt.Errorf("%s writes no vault the edit reads", cmp.Or(host, "the project"))
	}
	keyIndent, left, drops := 0, 0, false
	kept := slices.Clone(lines[:from+1])
	for _, line := range lines[from+1 : to] {
		text := strings.TrimSpace(line)
		if text != "" && !isComment(line) && (keyIndent == 0 || indentOf(line) <= keyIndent) {
			keyIndent = indentOf(line)
			drops = slices.ContainsFunc(keys, func(key string) bool { return strings.HasPrefix(text, key+":") })
			if !drops {
				left++
			}
		}
		if !drops {
			kept = append(kept, line)
		}
	}
	if left == 0 {
		kept = slices.Delete(kept, from, from+1)
	}
	return strings.Join(append(kept, lines[to:]...), "\n"), nil
}

// vaultHolderRange is the [from, to) lines of host's entry in a tier file, or
// for "" of its project, blank and comment lines after it left out; -1 for none.
func vaultHolderRange(lines []string, host string) (int, int) {
	if host != "" {
		return hostEntryRange(lines, host)
	}
	start := slices.IndexFunc(lines, func(line string) bool { return opensBlock(line, "project") })
	if start < 0 {
		return -1, -1
	}
	end := start + 1
	for i := end; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" || isComment(lines[i]) {
			continue
		}
		if indentOf(lines[i]) == 0 {
			break
		}
		end = i + 1
	}
	return start, end
}

// vaultBlockRange is the [from, to) lines of the vault inside the entry
// [start, end): its line and the lines indented under it, trailing blank and
// comment lines left out; -1 when the entry has none.
func vaultBlockRange(lines []string, start, end int) (int, int) {
	field := indentOf(lines[start]) + 2
	for i := start + 1; i < end; i++ {
		if indentOf(lines[i]) != field || !opensBlock(strings.TrimSpace(lines[i]), "vault") {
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
// values keys added to host's vault, the project's for "", and nothing else changed.
func addsVaultOnly(mainBody, edited, composedBody, host string, keys []string) bool {
	var before, after map[string]any
	if yaml.Unmarshal([]byte(mainBody), &before) != nil || yaml.Unmarshal([]byte(edited), &after) != nil {
		return false
	}
	composed := tierVaults(composedBody)[host]
	holders, _ := before["services"].([]any)
	if host == "" {
		composed, holders = tierProjectVault(composedBody), []any{before["project"]}
	}
	for _, holder := range holders {
		entry, ok := holder.(map[string]any)
		if !ok || host != "" && entry["hostname"] != host {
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
