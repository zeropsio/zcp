package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// The setup change (docs/spec-mate.md §2.8b B-10): a main holding code that
// lacks the pooled parts' setups gets them as a change of the Mate's own,
// one commit on main's head adding exactly what CheckPoolSetups says main
// lacks. The parts are born from that change's head (B-1), so it is built,
// accepted and merged in Mate like any other change; nothing a person wrote
// is rewritten.

// SetupTitle is the setup change's title and its commit's message head.
const SetupTitle = "Set up development in Mate"

// setupComment heads the setups the change appends to a zerops.yaml.
const setupComment = "# Development in Mate: each branch runs in one container of the dev pool."

// SetupBranch is the setup change's branch: one per repository, so the
// plan that opens the change and every later stand-up ask HQ for the
// Mate's open change on it, never a list that trails HQ.
const SetupBranch = "mate-setup"

// SetupParents are the setup commit's parents: main's head, and the setup
// branch's head when the branch already holds another commit (one left from
// an earlier setup change), so the push moves the branch forward and the
// change's difference from main is the setup alone.
func SetupParents(main, branchHead string) []string {
	if branchHead == "" || branchHead == main {
		return []string{main}
	}
	return []string{main, branchHead}
}

// BirthHead is the commit pooled parts are born from (B-1): main's head
// when main holds their setups (mainLacks empty), else the head of the
// Mate's open setup change when that holds them; ok false when neither
// does, and the parts are not built.
func BirthHead(main string, mainLacks []string, setup string, setupLacks []string) (string, bool) {
	switch {
	case len(mainLacks) == 0:
		return main, true
	case setup != "" && len(setupLacks) == 0:
		return setup, true
	}
	return "", false
}

// SetupRefusedError is a main whose setup files zcp does not write: a file
// that does not parse, or a setup or previewPortBase a person wrote that
// lacks what a pool needs. Lacks names each, as CheckPoolSetups does; only a
// person changes what a person wrote.
type SetupRefusedError struct{ Lacks []string }

func (e *SetupRefusedError) Error() string { return strings.Join(e.Lacks, " ") }

// SetupFiles is what a main holding code is written so it holds parts'
// setups, each changed file by its path: its zerops.yaml (zeropsName holding
// zeropsYaml, both "" when main holds none) with each part's absent pool
// setup and stage setup appended as the seed composes them, and its
// dev-server declaration (declaration, "" for none) with previewPortBase set
// where unset and a static part's preview server where its pool has none. A
// file it leaves unchanged is not in the answer. A base Zerops does not list
// is a *SeedBaseError, what a person wrote that lacks a piece a
// *SetupRefusedError.
func SetupFiles(parts []PoolPart, catalog *schema.Schemas, zeropsName, zeropsYaml, declaration string) (map[string]string, error) {
	highest := 0
	for _, p := range parts {
		highest = max(highest, p.maxContainers())
	}
	var lacks []string
	declared := strings.TrimSpace(declaration) != ""
	var decl devsup.Declaration
	base := SeedPreviewPortBase
	if declared {
		parsed, err := devsup.ParseDeclaration([]byte(declaration))
		switch {
		case err != nil:
			return nil, &SetupRefusedError{Lacks: []string{fmt.Sprintf("%s does not parse: %v.", devsup.DeclarationPath, err)}}
		case !poolPreviewBaseUnset(parsed.PreviewPortBase) && poolPreviewBaseTooHigh(parsed.PreviewPortBase, highest):
			lacks = append(lacks, fmt.Sprintf("previewPortBase %d in %s puts the last preview port at %d, past %d, the highest port a container declares: lower it.", parsed.PreviewPortBase, devsup.DeclarationPath, parsed.PreviewPortBase+highest, poolMigrateHighestPort))
		case !poolPreviewBaseUnset(parsed.PreviewPortBase):
			base = parsed.PreviewPortBase
		}
		decl = parsed
	}

	var doc *ZeropsYmlDoc
	if strings.TrimSpace(zeropsYaml) != "" {
		parsed, err := ParseZeropsYmlContent([]byte(zeropsYaml), zeropsName)
		if err != nil {
			return nil, &SetupRefusedError{Lacks: []string{fmt.Sprintf("%s does not parse: %v.", zeropsName, err)}}
		}
		doc = parsed
	}
	var add []seedSetup
	var servers []devsup.Server
	used := map[int]bool{}
	for _, s := range decl.Servers {
		used[s.Port] = true
	}
	for _, p := range parts {
		var pool, stage *ZeropsYmlEntry
		if doc != nil {
			pool, stage = doc.FindEntry(p.Pool), doc.FindEntry(p.Part)
		}
		if pool != nil {
			lacks = append(lacks, presentPoolSetupLacks(pool, p, base)...)
		}
		if pool == nil || stage == nil {
			bases, err := partBases(p, catalog)
			if err != nil {
				return nil, fmt.Errorf("compose the setup change: %w", err)
			}
			if pool == nil {
				add = append(add, poolSetupOf(p, bases, base))
			}
			if stage == nil {
				add = append(add, stageSetupOf(p, bases))
			}
		}
		if topology.RuntimeClassFor(p.DevType) == topology.RuntimeStatic &&
			!slices.ContainsFunc(decl.Servers, func(s devsup.Server) bool { return s.Service == p.Pool }) {
			port := base - 1
			for used[port] {
				port--
			}
			used[port] = true
			servers = append(servers, staticPreviewServer(p, port))
		}
	}
	if len(lacks) > 0 {
		return nil, &SetupRefusedError{Lacks: lacks}
	}
	// A server that names no service runs in every part's containers: once
	// the repository gains a part, each such entry is given to the parts the
	// repository already has, so it never starts, or holds its name and port,
	// in the new part's.
	owners := existingPools(doc, parts)
	unscoped := len(owners) > 0 && slices.ContainsFunc(decl.Servers, func(s devsup.Server) bool { return s.Service == "" })
	if !unscoped {
		owners = nil
	}

	files := map[string]string{}
	finalYaml, finalDecl := zeropsYaml, declaration
	if len(add) > 0 {
		name := zeropsName
		if doc == nil {
			name = zeropsYmlPrimary
		}
		body, err := appendSetups(zeropsYaml, add)
		if err != nil {
			return nil, fmt.Errorf("compose the setup change's %s: %w", name, err)
		}
		files[name], finalYaml = body, body
	}
	if !declared || poolPreviewBaseUnset(decl.PreviewPortBase) || len(servers) > 0 || unscoped {
		body, err := setupDeclaration(declaration, base, servers, owners)
		if err != nil {
			return nil, fmt.Errorf("compose the setup change's %s: %w", devsup.DeclarationPath, err)
		}
		files[devsup.DeclarationPath], finalDecl = body, body
	}
	if still := CheckPoolSetups(finalYaml, finalDecl, parts); len(still) > 0 {
		return nil, fmt.Errorf("compose the setup change: it still lacks %s", strings.Join(still, " "))
	}
	return files, nil
}

// presentPoolSetupLacks is what a pool setup a person wrote lacks: the
// supervisor's start, its install line, the preview ports above base.
func presentPoolSetupLacks(pool *ZeropsYmlEntry, p PoolPart, base int) []string {
	var lacks []string
	if msg := poolSetupStartMessage(pool, p.Pool); msg != "" {
		lacks = append(lacks, msg)
	}
	if poolMigrateDevsupLine(yamlStrings(pool.Run.PrepareCommands)) == "" {
		lacks = append(lacks, poolSetupInstallMessage(p.Pool, ""))
	}
	if msg := poolMigratePreviewPortsMessage(pool, p.Pool, base, p.maxContainers()); msg != "" {
		lacks = append(lacks, msg)
	}
	return lacks
}

// appendSetups is body, a zerops.yaml ("" for none), with setups added to
// its `zerops` list. Where the list is the file's last key in block style,
// the setups are appended as text at its items' indent, so every byte a
// person wrote stays; otherwise the document is encoded again with them.
func appendSetups(body string, setups []seedSetup) (string, error) {
	if strings.TrimSpace(body) == "" {
		return encodeSetups(seedDoc{Zerops: setups})
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(body), &root); err != nil {
		return "", err
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("its top level is not a mapping")
	}
	top := root.Content[0]
	at := -1
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "zerops" {
			at = i + 1
		}
	}
	if at > 0 {
		if text, ok := appendSetupsText(body, top, at, setups); ok {
			return text, nil
		}
	}
	var added yaml.Node
	if err := added.Encode(setups); err != nil {
		return "", err
	}
	switch {
	case at < 0:
		top.Content = append(top.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "zerops"}, &added)
	case top.Content[at].Kind == yaml.SequenceNode:
		top.Content[at].Content = append(top.Content[at].Content, added.Content...)
		top.Content[at].Style &^= yaml.FlowStyle
	default:
		top.Content[at] = &added
	}
	return encodeSetups(&root)
}

// appendSetupsText appends setups as text to body's `zerops` list, the value
// at index at of top: only for a block list with items that is the file's
// last key, whose first item's dash names the indent. ok false otherwise.
func appendSetupsText(body string, top *yaml.Node, at int, setups []seedSetup) (string, bool) {
	list := top.Content[at]
	if list.Kind != yaml.SequenceNode || list.Style&yaml.FlowStyle != 0 || len(list.Content) == 0 || at != len(top.Content)-1 {
		return "", false
	}
	lines := strings.Split(body, "\n")
	first := list.Content[0]
	if first.Line < 1 || first.Line > len(lines) || first.Column < 2 || first.Column-1 > len(lines[first.Line-1]) {
		return "", false
	}
	line := lines[first.Line-1][:first.Column-1]
	dash := strings.LastIndex(line, "-")
	if dash < 0 || strings.Trim(line[:dash], " ") != "" {
		return "", false
	}
	items, err := encodeSetups(setups)
	if err != nil {
		return "", false
	}
	indent := strings.Repeat(" ", dash)
	var out strings.Builder
	out.WriteString(strings.TrimRight(body, "\n"))
	out.WriteString("\n\n" + indent + setupComment + "\n")
	for item := range strings.SplitSeq(strings.TrimRight(items, "\n"), "\n") {
		out.WriteString(indent + item + "\n")
	}
	return out.String(), true
}

// existingPools are the pool setups doc holds for parts other than parts:
// a setup whose run.start is the supervisor's.
func existingPools(doc *ZeropsYmlDoc, parts []PoolPart) []string {
	if doc == nil {
		return nil
	}
	var pools []string
	for i := range doc.Zerops {
		e := &doc.Zerops[i]
		if poolSetupStartMessage(e, e.Setup) != "" || slices.ContainsFunc(parts, func(p PoolPart) bool { return p.Pool == e.Setup }) {
			continue
		}
		pools = append(pools, e.Setup)
	}
	return pools
}

// setupDeclaration is the dev-server declaration held in declaration ("" for none)
// with previewPortBase base where it sets none, each server naming no service
// given to owners (one entry per owner), and servers added; every other key
// it holds is kept.
func setupDeclaration(declaration string, base int, servers []devsup.Server, owners []string) (string, error) {
	if strings.TrimSpace(declaration) == "" {
		if servers == nil {
			servers = []devsup.Server{}
		}
		out, err := json.MarshalIndent(devsup.Declaration{Version: 1, PreviewPortBase: base, Servers: servers}, "", "  ")
		if err != nil {
			return "", err
		}
		return string(out) + "\n", nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(declaration), &raw); err != nil {
		return "", err
	}
	var held devsup.Declaration
	if err := json.Unmarshal([]byte(declaration), &held); err != nil {
		return "", err
	}
	if poolPreviewBaseUnset(held.PreviewPortBase) {
		raw["previewPortBase"] = json.RawMessage(strconv.Itoa(base))
	}
	if len(servers) > 0 || len(owners) > 0 {
		var list []json.RawMessage
		if prior, ok := raw["servers"]; ok {
			if err := json.Unmarshal(prior, &list); err != nil {
				return "", err
			}
		}
		list, err := scopeServers(list, owners)
		if err != nil {
			return "", err
		}
		for _, s := range servers {
			one, err := json.Marshal(s)
			if err != nil {
				return "", err
			}
			list = append(list, one)
		}
		all, err := json.Marshal(list)
		if err != nil {
			return "", err
		}
		raw["servers"] = all
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// scopeServers is list with each entry naming no service given to owners:
// the entry itself for one owner, a copy per owner for several, every key a
// person wrote kept.
func scopeServers(list []json.RawMessage, owners []string) ([]json.RawMessage, error) {
	if len(owners) == 0 {
		return list, nil
	}
	out := make([]json.RawMessage, 0, len(list))
	for _, entry := range list {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return nil, err
		}
		if service, ok := fields["service"]; ok && string(service) != "\"\"" {
			out = append(out, entry)
			continue
		}
		for _, owner := range owners {
			name, err := json.Marshal(owner)
			if err != nil {
				return nil, err
			}
			fields["service"] = name
			one, err := json.Marshal(fields)
			if err != nil {
				return nil, err
			}
			out = append(out, one)
		}
	}
	return out, nil
}
