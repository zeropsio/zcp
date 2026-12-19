package testhttp

import (
	"regexp"
	"strings"
)

// sharedWay is a test's way to the process's shared transport: the default
// client or transport, the package-level request helpers, a platform client
// built on its own default HTTP client.
var sharedWay = regexp.MustCompile(`\bhttp\.(DefaultClient|DefaultTransport)\b|\bhttp\.(Get|Post|Head|PostForm)\(|\b(NewZeropsClient|NewKeyedZeropsClient|NewProjectClient|NewKeyedProjectClient)\(`)

// clientLiteral is an http.Client written on one line.
var clientLiteral = regexp.MustCompile(`http\.Client\{[^}]*\}`)

// Shared marks a line that reads or swaps the shared transport on purpose,
// the subject of its case, with the reason after it.
const Shared = "testhttp:shared"

// refused says whether a test's line reaches a server on the process's
// shared transport rather than on its own (Client, Own).
func refused(line string) bool {
	code := strings.TrimSpace(line)
	if strings.HasPrefix(code, "//") || strings.Contains(line, Shared) {
		return false
	}
	if sharedWay.MatchString(code) {
		return true
	}
	for _, literal := range clientLiteral.FindAllString(code, -1) {
		if !strings.Contains(literal, "Transport:") {
			return true
		}
	}
	return false
}
