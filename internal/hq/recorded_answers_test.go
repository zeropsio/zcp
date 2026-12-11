package hq

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unread are the fields HQ sends in its recorded answers that zcp reads with
// no type: a path from the answer's top, "[]" for each element of an array.
var unread = map[string][]string{
	"open":                {"change.may", "change.asks", "change.next", "change.open", "change.authorUserId", "change.versions", "change.ready", "change.comments"},
	"branch.":             {"change.may", "change.asks", "change.next", "change.open", "change.authorUserId", "change.versions", "change.ready", "change.comments", "change.repos[].mergeRoute", "change.mergeRoute", "change.repo", "change.head", "change.mergedSha", "change.landedHead", "change.mergeability", "change.behind", "change.revision.text", "change.revision.head"},
	"edit.":               {"may", "asks", "next", "open", "authorUserId", "versions", "ready", "comments"},
	"state.change.":       {"previewBuild.repo", "previewBuild.head", "previewBuild.main", "acceptedHead", "may", "asks", "next", "ready", "authorUserId", "repo", "head", "mergedSha", "landedHead", "mergeability", "behind", "revision.text", "revision.head"},
	"state.previewBuild.": {"repo", "head", "main"},
	"standings":           {"change.with", "change.repo"},
}

// reader is the type zcp reads HQ's recorded answer name of file with: the
// route's body at status, or the value HQ sends inside an answer.
func reader(file, name string, status int) any {
	switch {
	case file == "standings":
		return &ChangeStanding{}
	case file == "recipe":
		return &RecipeTier{}
	case file != "changes":
		return nil
	case status != 200 && status != 201:
		return &refusalBody{}
	case name == "open":
		return &OpenedChange{}
	case strings.HasPrefix(name, "branch."):
		return &struct {
			Change *Change `json:"change"`
		}{}
	case strings.HasPrefix(name, "edit."):
		return &Change{}
	case strings.HasPrefix(name, "state.change."):
		return &MateChange{}
	case strings.HasPrefix(name, "state.previewBuild."):
		return &PreviewBuild{}
	case strings.HasPrefix(name, "take."), strings.HasPrefix(name, "finish."):
		return &PreviewBuildReceipt{}
	}
	return nil
}

// witness: internal/hq/changes.go | TakeID  string            `json:"takeId,omitempty"` → TakeID  string            `json:"take,omitempty"`
func TestRecordedAnswers_RADecode_IntoZcpsTypes(t *testing.T) {
	t.Parallel()
	paths, err := filepath.Glob("hqtest/recordings/*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no recordings synced: %v", err)
	}
	for _, path := range paths {
		file := strings.TrimSuffix(filepath.Base(path), ".json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var recording struct {
			Provenance struct {
				Producer string `json:"producer"`
			} `json:"$provenance"`
			Answers map[string]json.RawMessage `json:"answers"`
		}
		if err := json.Unmarshal(data, &recording); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if recording.Provenance.Producer != "mate-hq" || len(recording.Answers) == 0 {
			t.Fatalf("%s: producer %q with %d answers, want mate-hq's", file, recording.Provenance.Producer, len(recording.Answers))
		}
		for name, raw := range recording.Answers {
			t.Run(file+"/"+name, func(t *testing.T) {
				t.Parallel()
				body, status := raw, 200
				var route struct {
					Route  string          `json:"route"`
					Status int             `json:"status"`
					Body   json.RawMessage `json:"body"`
				}
				var fields map[string]json.RawMessage
				if json.Unmarshal(raw, &fields) == nil && fields["route"] != nil {
					if err := json.Unmarshal(raw, &route); err != nil {
						t.Fatal(err)
					}
					body, status = route.Body, route.Status
				}
				into := reader(file, name, status)
				if into == nil {
					t.Fatalf("zcp reads HQ's answer %s of %s with no type", name, file)
				}
				if err := decodeStrict(body, into, unreadOf(file, name)); err != nil {
					t.Errorf("HQ's answer %s of %s does not decode into %T: %v", name, file, into, err)
				}
			})
		}
	}
}

func unreadOf(file, name string) []string {
	if paths, ok := unread[file]; ok {
		return paths
	}
	for prefix, paths := range unread {
		if strings.HasSuffix(prefix, ".") && strings.HasPrefix(name, prefix) || prefix == name {
			return paths
		}
	}
	return nil
}

// decodeStrict decodes body into into, refusing a field into does not name
// once the paths of fields declared unread are removed.
func decodeStrict(body json.RawMessage, into any, unread []string) error {
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		return err
	}
	for _, path := range unread {
		drop(tree, strings.Split(path, "."))
	}
	pruned, err := json.Marshal(tree)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(pruned))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

func drop(tree any, path []string) {
	object, ok := tree.(map[string]any)
	if !ok || len(path) == 0 {
		return
	}
	key, each := strings.CutSuffix(path[0], "[]")
	if len(path) == 1 && !each {
		delete(object, key)
		return
	}
	if !each {
		drop(object[key], path[1:])
		return
	}
	items, _ := object[key].([]any)
	for _, item := range items {
		drop(item, path[1:])
	}
}
