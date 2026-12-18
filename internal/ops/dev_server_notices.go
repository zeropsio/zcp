package ops

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
)

// DevServerNoticeAge is how old an event may be and still be said: an older
// one is history the agent did not live through.
const DevServerNoticeAge = 24 * time.Hour

// DevServerNotice is one event of a dev copy's servers the agent did not
// cause and would not see otherwise, as one line: what happened, when, and
// where to look. Key identifies the event, so it is said once.
type DevServerNotice struct {
	Key  string
	Line string
	At   time.Time
}

// DevServerNotices are the events read's supervisor records for host's
// servers: a server that ended unexpectedly (its exit code or signal), the
// service's out-of-memory restart of its servers, and a preview page whose
// framing keeps Mate's preview pane, which frames from origins, from showing
// that page, named by its path (a supervisor older than the path says "a
// page"). Events older than DevServerNoticeAge before now are left out.
func DevServerNotices(host string, read DevServerRead, origins []string, now time.Time) []DevServerNotice {
	names := make([]string, 0, len(read.states))
	for name := range read.states {
		names = append(names, name)
	}
	slices.Sort(names)
	var out, oom []DevServerNotice
	var oomNames []string
	recent := func(at time.Time) bool { return !at.IsZero() && now.Sub(at) <= DevServerNoticeAge }
	for _, name := range names {
		st := read.states[name]
		logs := fmt.Sprintf("zerops_dev_server action=\"logs\" hostname=\"%s\" name=\"%s\"", host, name)
		if e := st.Exit; e != nil && recent(e.At) && st.Desired != devsup.DesiredStopped {
			out = append(out, DevServerNotice{
				Key:  strings.Join([]string{host, name, "exit", e.At.UTC().Format(time.RFC3339Nano)}, "|"),
				Line: fmt.Sprintf("Dev server %s on %s ended unexpectedly at %s (%s)%s; %s shows why.", name, host, e.At.UTC().Format("15:04:05 UTC"), exitWords(*e), afterExitWords(st), logs),
				At:   e.At,
			})
		}
		if st.OutOfMemory && st.StartedAt != nil && recent(*st.StartedAt) {
			oomNames = append(oomNames, name)
			oom = append(oom, DevServerNotice{At: *st.StartedAt, Line: logs})
		}
		if fr := st.PreviewFraming; fr != nil && recent(fr.At) {
			if sent := FramingRefusal(*fr, origins); sent != "" {
				page := "a page"
				if fr.Path != "" {
					page = fmt.Sprintf("the page %q", fr.Path)
				}
				out = append(out, DevServerNotice{
					Key:  strings.Join([]string{host, name, "framing", fr.Path, sent}, "|"),
					Line: fmt.Sprintf("The preview of dev server %s on %s sends %s on %s, so Mate's preview pane cannot show that page (\"refused to connect\"); read zerops_knowledge uri=\"zerops://playbooks/preview-pane\".", name, host, sent, page),
					At:   fr.At,
				})
			}
		}
	}
	if len(oom) > 0 {
		at := slices.MinFunc(oom, func(a, b DevServerNotice) int { return a.At.Compare(b.At) }).At
		out = append(out, DevServerNotice{
			Key:  strings.Join([]string{host, "out-of-memory", at.UTC().Format(time.RFC3339Nano)}, "|"),
			Line: fmt.Sprintf("%s ran out of memory: the platform killed its dev servers and they started again at %s (%s); %s shows what ran before.", host, at.UTC().Format("15:04:05 UTC"), strings.Join(oomNames, ", "), oom[0].Line),
			At:   at,
		})
	}
	return out
}

func exitWords(e devsup.Exit) string {
	if e.OutOfMemory {
		return "killed for memory: " + e.Signal + " by the out-of-memory killer"
	}
	switch e.Signal {
	case "":
		return fmt.Sprintf("exit code %d", e.Code)
	case devsup.ExitPortBusy:
		return "its port was busy"
	case devsup.ExitStartFailed:
		return "its start failed"
	}
	if strings.HasPrefix(e.Signal, "SIG") {
		return e.Signal
	}
	return "signal " + e.Signal
}

func afterExitWords(st devsup.ServerState) string {
	switch {
	case st.Status == devsup.StatusCrashed && st.RetryPending:
		return ", the supervisor starts it once more"
	case st.Status == devsup.StatusCrashed:
		return ", it stays down"
	case st.Status == devsup.StatusRunning || st.Status == devsup.StatusStarting:
		return ", the supervisor started it again"
	}
	return ""
}

// FramingRefusal is the header, as the page sends it, that keeps a frame on
// one of origins from showing the page; "" when every origin may frame it.
// A frame-ancestors directive decides alone when one is sent (browsers then
// ignore X-Frame-Options); otherwise X-Frame-Options DENY or SAMEORIGIN
// refuses, the preview's origin being no Mate origin.
func FramingRefusal(fr devsup.Framing, origins []string) string {
	if len(fr.FrameAncestors) > 0 {
		for _, sources := range fr.FrameAncestors {
			for _, origin := range origins {
				if !frameSourcesAllow(sources, origin) {
					return "`Content-Security-Policy: " + strings.TrimSpace("frame-ancestors "+sources) + "`"
				}
			}
		}
		return ""
	}
	first, _, _ := strings.Cut(fr.XFrameOptions, ",")
	switch strings.ToUpper(strings.TrimSpace(first)) {
	case "DENY", "SAMEORIGIN":
		return "`X-Frame-Options: " + fr.XFrameOptions + "`"
	}
	return ""
}

// frameSourcesAllow is whether a frame-ancestors source list matches origin
// (scheme://host[:port]): *, a scheme source, or a host source with an
// optional scheme, a leading *. wildcard and a port. 'self' never matches,
// the preview's origin being no Mate origin; 'none' matches nothing.
func frameSourcesAllow(sources, origin string) bool {
	scheme, rest, ok := strings.Cut(strings.ToLower(origin), "://")
	if !ok {
		return false
	}
	host, port, hasPort := strings.Cut(rest, ":")
	if !hasPort {
		port = map[string]string{httpsScheme: "443", httpScheme: "80"}[scheme]
	}
	for src := range strings.FieldsSeq(strings.ToLower(sources)) {
		if src == "*" || src == scheme+":" {
			return true
		}
		if strings.HasPrefix(src, "'") {
			continue
		}
		srcScheme, srcRest, hasScheme := strings.Cut(src, "://")
		if !hasScheme {
			srcScheme, srcRest = httpsScheme, src
		}
		if srcScheme != scheme && (srcScheme != httpScheme || scheme != httpsScheme) {
			continue
		}
		srcRest, _, _ = strings.Cut(srcRest, "/")
		srcHost, srcPort, hasSrcPort := strings.Cut(srcRest, ":")
		if hasSrcPort && srcPort != "*" && srcPort != port {
			continue
		}
		if !hasSrcPort && hasPort {
			continue
		}
		if srcHost == host || (strings.HasPrefix(srcHost, "*.") && strings.HasSuffix(host, srcHost[1:])) {
			return true
		}
	}
	return false
}
