package httpc

import (
	"regexp"
	"strings"
)

// Own marks a production line that builds an HTTP client or transport of its
// own on purpose, with its reason after it.
const Own = "httpc:own"

// sharedWay is what reaches the process's shared transport, or builds a
// client beside this package: the default client or transport, the
// package-level helpers on the default client, a bare new client.
var sharedWay = regexp.MustCompile(`\bhttp\.(DefaultClient|DefaultTransport)\b|\bhttp\.(Get|Post|Head|PostForm)\(|new\(http\.Client\)`)

// clientLiteral is a client built on the spot: on the default transport
// unless the line gives it a transport of its own.
var clientLiteral = regexp.MustCompile(`\bhttp\.Client\{`)

// refused reports whether a production line talks HTTP other than through
// this package's clients. A comment line and a line marked Own pass.
func refused(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "//") || strings.Contains(line, Own) {
		return false
	}
	if sharedWay.MatchString(line) {
		return true
	}
	return clientLiteral.MatchString(line) && !strings.Contains(line, "Transport:")
}
