package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// ChecksPath is where a repository declares the checks its Accept build runs
// (docs/spec-mate.md §2.8e Declared checks), relative to the repository root.
const ChecksPath = ".zcp/checks.json"

// Bounds of a checks declaration.
const (
	MaxChecks             = 8
	maxCheckName          = 40
	minCheckTimeout       = 30
	maxCheckTimeout       = 1800
	defaultCheckTimeout   = 600
	checkCwdDefault       = "."
	checksDeclarationNone = ""
)

// Check is one declared check: a shell line run in a checkout of the build's
// source, in a container of the part's dev pool of its own.
type Check struct {
	// Name labels the check's row on the card: 1-40 characters, unique.
	Name string `json:"name"`
	// Part is the dev pool the check belongs to, named as dev-servers.json
	// names a service.
	Part string `json:"part"`
	// Command is one shell line, safe to run twice.
	Command string `json:"command"`
	// Cwd is relative to the repository root; "." by default.
	Cwd string `json:"cwd,omitempty"`
	// TimeoutSeconds is 30-1800; 600 by default.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// ChecksDeclarationError is a checks declaration zcp cannot run: the build's
// first check step fails with Reason, never a silent skip.
type ChecksDeclarationError struct{ Reason string }

func (e *ChecksDeclarationError) Error() string { return ChecksPath + ": " + e.Reason }

// ParseChecks reads a repository's checks declaration: none for an absent
// file (body ""), each check with its defaults filled, or a
// ChecksDeclarationError naming the first rule the file breaks.
func ParseChecks(body string) ([]Check, error) {
	if body == checksDeclarationNone {
		return nil, nil
	}
	var file struct {
		Checks *[]rawCheck `json:"checks"`
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, &ChecksDeclarationError{Reason: "is not a checks declaration: " + err.Error()}
	}
	if dec.More() {
		return nil, &ChecksDeclarationError{Reason: "holds more than one JSON value"}
	}
	if file.Checks == nil {
		return nil, &ChecksDeclarationError{Reason: `names no "checks" list`}
	}
	if len(*file.Checks) > MaxChecks {
		return nil, &ChecksDeclarationError{Reason: fmt.Sprintf("declares %d checks, at most %d", len(*file.Checks), MaxChecks)}
	}
	checks := make([]Check, len(*file.Checks))
	seen := map[string]bool{}
	for i, raw := range *file.Checks {
		c := &checks[i]
		*c = raw.Check()
		c.TimeoutSeconds = defaultCheckTimeout
		if raw.TimeoutSeconds != nil {
			c.TimeoutSeconds = *raw.TimeoutSeconds
		}
		if err := c.settle(); err != nil {
			return nil, &ChecksDeclarationError{Reason: fmt.Sprintf("check %d %s", i+1, err)}
		}
		if seen[c.Name] {
			return nil, &ChecksDeclarationError{Reason: fmt.Sprintf("check %d repeats the name %q", i+1, c.Name)}
		}
		seen[c.Name] = true
	}
	return checks, nil
}

// rawCheck is a check as the file states it: a timeout it leaves out takes
// the default, one it states is held to the bounds.
type rawCheck struct {
	Name           string `json:"name"`
	Part           string `json:"part"`
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	TimeoutSeconds *int   `json:"timeoutSeconds"`
}

// Check is rawCheck's fields but the timeout.
func (r rawCheck) Check() Check {
	return Check{Name: r.Name, Part: r.Part, Command: r.Command, Cwd: r.Cwd}
}

// settle checks c's fields against the declaration's rules and fills its
// defaults.
func (c *Check) settle() error {
	switch n := utf8.RuneCountInString(c.Name); {
	case strings.TrimSpace(c.Name) != c.Name || n == 0:
		return errors.New("has no name, or one with spaces around it")
	case n > maxCheckName:
		return fmt.Errorf("has a name of %d characters, at most %d", n, maxCheckName)
	case strings.ContainsAny(c.Name, "\r\n"):
		return errors.New("has a name of more than one line")
	}
	switch {
	case strings.TrimSpace(c.Part) == "":
		return fmt.Errorf("(%q) names no part", c.Name)
	case strings.TrimSpace(c.Command) == "":
		return fmt.Errorf("(%q) has no command", c.Name)
	case strings.ContainsAny(c.Command, "\r\n"):
		return fmt.Errorf("(%q) has a command of more than one line", c.Name)
	}
	if c.Cwd == "" {
		c.Cwd = checkCwdDefault
	}
	cleaned := path.Clean(c.Cwd)
	if path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.ContainsAny(c.Cwd, "\r\n\x00") {
		return fmt.Errorf("(%q) has cwd %q outside the repository", c.Name, c.Cwd)
	}
	c.Cwd = cleaned
	if c.TimeoutSeconds < minCheckTimeout || c.TimeoutSeconds > maxCheckTimeout {
		return fmt.Errorf("(%q) has timeoutSeconds %d, not %d-%d", c.Name, c.TimeoutSeconds, minCheckTimeout, maxCheckTimeout)
	}
	return nil
}
