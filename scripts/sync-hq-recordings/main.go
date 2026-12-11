// Command sync-hq-recordings copies the recordings HQ's own T1 writes of its
// answers to a Mate (zeropsio/mate-hq recordings/mate-api/*.json, its testing
// guide's "Answers for zcp") into internal/hq/hqtest/recordings at the
// mate-hq commit .mate-hq-ref pins. It is the one writer of those copies:
//
//	go run ./scripts/sync-hq-recordings <mate-hq checkout> [<commit>]
//
// Given a commit (one on mate-hq's main), it pins that commit first. Each copy
// must name mate-hq as its producer; a copy the pinned commit no longer holds
// is removed. Run it from this repository's root.
package main

import (
	"bytes"
	"context"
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
	recorded = "recordings/mate-api/"
	producer = "mate-hq"
)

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
	listed, err := git(checkout, "ls-tree", "--name-only", pin, recorded)
	if err != nil {
		return "", nil, fmt.Errorf("list %s at %s: %w", recorded, pin, err)
	}
	var names []string
	for path := range strings.FieldsSeq(string(listed)) {
		if strings.HasSuffix(path, ".json") {
			names = append(names, strings.TrimPrefix(path, recorded))
		}
	}
	if len(names) == 0 {
		return "", nil, fmt.Errorf("mate-hq %s holds no %s*.json", pin, recorded)
	}
	held := map[string][]byte{}
	for _, name := range names {
		data, err := git(checkout, "show", pin+":"+recorded+name)
		if err != nil {
			return "", nil, fmt.Errorf("read %s at %s: %w", name, pin, err)
		}
		var head struct {
			Provenance struct {
				Producer string `json:"producer"`
			} `json:"$provenance"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			return "", nil, fmt.Errorf("read %s's provenance: %w", name, err)
		}
		if head.Provenance.Producer != producer {
			return "", nil, fmt.Errorf("%s names producer %q, not %s", name, head.Provenance.Producer, producer)
		}
		held[name] = data
	}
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
	if err := os.WriteFile(pinFile, []byte(pin+"\n"), 0o600); err != nil {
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
		commit = strings.TrimSpace(string(data))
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
