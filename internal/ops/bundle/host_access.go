package bundle

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var publicAccessLine = regexp.MustCompile(`^(\s*enableSubdomainAccess:\s*)(true|false)(\s*(?:#.*)?)$`)

// TierPublicAccess is what a tier says of host's public address: "true",
// "false", or "" for an entry that says nothing and a host the tier has not.
func TierPublicAccess(body, host string) string {
	if open, said := tierServiceValue(body, host)["enableSubdomainAccess"].(bool); said {
		return strconv.FormatBool(open)
	}
	return ""
}

// publicAccessOf is the line of host's enableSubdomainAccess and its value, ""
// for one written otherwise than true or false; line -1 when there is none.
func publicAccessOf(lines []string, start, end int) (line int, value string) {
	for i := start + 1; i < end; i++ {
		if indentOf(lines[i]) != indentOf(lines[start])+2 || !strings.HasPrefix(strings.TrimSpace(lines[i]), "enableSubdomainAccess:") {
			continue
		}
		if m := publicAccessLine.FindStringSubmatch(lines[i]); m != nil {
			return i, m[2]
		}
		return i, ""
	}
	return -1, ""
}

// SplicePublicAccess returns mainBody with host's enableSubdomainAccess set to
// value, or without the line for "", every other line kept. A value or an entry
// written in a shape the edit does not read is refused, and a host main does
// not list leaves mainBody as it is.
func SplicePublicAccess(mainBody, host, value string) (string, error) {
	lines := tierLines(mainBody)
	start, end := hostEntryRange(lines, host)
	if start < 0 {
		return mainBody, unreadEntry(mainBody, host)
	}
	line, now := publicAccessOf(lines, start, end)
	edit := tierEdit{host: host, field: "enableSubdomainAccess"}
	if value != "" {
		edit.value, _ = strconv.ParseBool(value)
	}
	switch {
	case line >= 0 && now == "":
		return mainBody, fmt.Errorf("%s's enableSubdomainAccess is not written as true or false (line %d) — edit it by hand", host, line+1)
	case value == "":
		if line >= 0 {
			lines = slices.Delete(lines, line, line+1)
		}
	case line >= 0:
		lines[line] = publicAccessLine.ReplaceAllString(lines[line], "${1}"+value+"${3}")
	default:
		at := end
		if block, _ := scalingBlockRange(lines, start, end); block >= 0 {
			at = block
		}
		lines = slices.Insert(lines, at, strings.Repeat(" ", indentOf(lines[start])+2)+"enableSubdomainAccess: "+value)
	}
	return edit.apply(mainBody, lines)
}
