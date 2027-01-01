// Command sync-hq-recordings copies the recordings HQ writes of its answers to
// a Mate (zeropsio/mate-hq:docs/architecture/testing.md, "Answers for zcp")
// and its list of refusals into internal/hq/hqtest/recordings at the mate-hq
// commit .mate-hq-ref pins. It is the one writer of those copies:
//
//	go run ./scripts/sync-hq-recordings <mate-hq checkout> [<commit>]
//
// Given a commit (one on mate-hq's main), it pins that commit first. It
// copies only the recordings zcp reads (read); HQ's folders also hold answers
// only the Mate server reads. Each recording must name mate-hq as its
// producer. A copy keeps HQ's answers byte for byte under a provenance naming
// only the producer and HQ's testing guide, since zcp is public. Of the list
// of refusals it keeps the codes and reasons: what else HQ records there names
// its own packages.
// Under the commit the pin lists each copy's sha256 as shasum writes
// it, which internal/hq's RA-DECODE holds the copies to. A copy the pinned
// commit no longer holds is removed. Run it from this repository's root.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	pinFile  = ".mate-hq-ref"
	copies   = "internal/hq/hqtest/recordings"
	refusals = "recordings/answers/refusals.json"
	producer = "mate-hq"
	guide    = "zeropsio/mate-hq:docs/architecture/testing.md"
)

// read are the recordings zcp reads: its change routes, what becomes of
// the setup's services, the stage tier read, the change standings and the codes and reasons HQ refuses with.
var read = []string{"recordings/mate-api/changes.json", "recordings/mate-api/recipe-services.json", "recordings/mate-api/recipe.json", "recordings/mate-api/standings.json", refusals}

func main() {
	if len(os.Args) < 2 || len(os.Args) > 3 {
		fmt.Fprintln(os.Stderr, "usage: go run ./scripts/sync-hq-recordings <mate-hq checkout> [<commit>]")
		os.Exit(2)
	}
	commit := ""
	if len(os.Args) == 3 {
		commit = os.Args[2]
	}
	pin, names, err := sync(os.Args[1], commit)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sync-hq-recordings:", err)
		os.Exit(1)
	}
	fmt.Printf("%s pins mate-hq %s: %s\n", pinFile, pin, strings.Join(names, ", "))
}

// sync writes the copies of checkout's recordings at the pin, moved to commit
// when one is given, and answers the pin and the copies' names.
func sync(checkout, commit string) (string, []string, error) {
	pin, err := pinned(checkout, commit)
	if err != nil {
		return "", nil, err
	}
	listed, err := git(checkout, append([]string{"ls-tree", "--name-only", pin}, read...)...)
	if err != nil {
		return "", nil, fmt.Errorf("list the recordings at %s: %w", pin, err)
	}
	var names []string
	held := map[string][]byte{}
	for path := range strings.FieldsSeq(string(listed)) {
		data, err := git(checkout, "show", pin+":"+path)
		if err != nil {
			return "", nil, fmt.Errorf("read %s at %s: %w", path, pin, err)
		}
		copied, err := publicCopy(path, data)
		if err != nil {
			return "", nil, err
		}
		name := filepath.Base(path)
		names, held[name] = append(names, name), copied
	}
	if len(names) == 0 {
		return "", nil, fmt.Errorf("mate-hq %s holds none of %s", pin, strings.Join(read, ", "))
	}
	slices.Sort(names)
	if err := os.MkdirAll(copies, 0o755); err != nil {
		return "", nil, fmt.Errorf("make %s: %w", copies, err)
	}
	old, err := filepath.Glob(filepath.Join(copies, "*.json"))
	if err != nil {
		return "", nil, fmt.Errorf("list %s: %w", copies, err)
	}
	for _, path := range old {
		if !slices.Contains(names, filepath.Base(path)) {
			if err := os.Remove(path); err != nil {
				return "", nil, fmt.Errorf("remove %s: %w", path, err)
			}
		}
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(copies, name), held[name], 0o600); err != nil {
			return "", nil, fmt.Errorf("write %s: %w", name, err)
		}
	}
	var pinned strings.Builder
	pinned.WriteString(pin + "\n")
	for _, name := range names {
		fmt.Fprintf(&pinned, "%x  %s\n", sha256.Sum256(held[name]), filepath.Join(copies, name))
	}
	if err := os.WriteFile(pinFile, []byte(pinned.String()), 0o600); err != nil {
		return "", nil, fmt.Errorf("write %s: %w", pinFile, err)
	}
	return pin, names, nil
}

// pinned is the full commit the copies come from: commit resolved in
// checkout, or the one .mate-hq-ref names.
func pinned(checkout, commit string) (string, error) {
	if commit == "" {
		data, err := os.ReadFile(pinFile)
		if err != nil {
			return "", fmt.Errorf("read the pin (run from the repository root, or name a commit): %w", err)
		}
		commit, _, _ = strings.Cut(string(data), "\n")
	}
	sha, err := git(checkout, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve mate-hq commit %s: %w", commit, err)
	}
	return strings.TrimSpace(string(sha)), nil
}

func git(checkout string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", checkout}, args...)...) //nolint:gosec // G204: git over the checkout and commit the person runs it with
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(err, errors.New(strings.TrimSpace(stderr.String())))
	}
	return out, nil
}

// publicCopy is the recording at path as zcp keeps it: HQ's answers as HQ
// wrote them, or the refusals alone of its list of them, under a provenance
// naming the producer and its testing guide.
func publicCopy(path string, data []byte) ([]byte, error) {
	name, field := filepath.Base(path), "answers"
	if path == refusals {
		field = "value"
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(top) != 2 || top["$provenance"] == nil || top[field] == nil {
		return nil, fmt.Errorf("%s holds more than $provenance and %s", name, field)
	}
	kept := top[field]
	if path == refusals {
		var list struct {
			Refusals json.RawMessage `json:"refusals"`
		}
		if err := json.Unmarshal(kept, &list); err != nil {
			return nil, fmt.Errorf("read %s's refusals: %w", name, err)
		}
		if list.Refusals == nil {
			return nil, fmt.Errorf("%s holds no refusals", name)
		}
		field, kept = "refusals", list.Refusals
	}
	var provenance struct {
		Producer string `json:"producer"`
	}
	if err := json.Unmarshal(top["$provenance"], &provenance); err != nil {
		return nil, fmt.Errorf("read %s's provenance: %w", name, err)
	}
	if provenance.Producer != producer {
		return nil, fmt.Errorf("%s names producer %q, not %s", name, provenance.Producer, producer)
	}
	var copied bytes.Buffer
	fmt.Fprintf(&copied, "{\n  \"$provenance\": {\n    \"producer\": %q,\n    \"guide\": %q\n  },\n  %q: ", producer, guide, field)
	copied.Write(kept)
	copied.WriteString("\n}\n")
	if !json.Valid(copied.Bytes()) {
		return nil, fmt.Errorf("the copy of %s is no JSON", name)
	}
	return copied.Bytes(), nil
}
