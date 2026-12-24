package ops

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// Node sizes its heap from the RAM its container is granted at that moment,
// which Zerops raises with use up to the service's maximum: on an idle
// service that is some 256 MB, and a build the service has RAM for dies
// there. So a command zcp runs in a service, and a crewmate's check the Mate
// runs, get a heap that follows the maximum. zcp owns the measure: the Mate
// asks for it (`zcp node-heap`).

// nodeHeapShare is the heap's share of the service's RAM, in percent: the
// rest stays for what a Node process holds outside its heap.
const nodeHeapShare = 75

// NodeHeap is the heap limit a Node process gets in a service.
type NodeHeap struct {
	// MaxRAMGB is the RAM the service may grow to.
	MaxRAMGB float64 `json:"maxRamGb"`
	// LimitMB is the heap limit in MB, 0 when the maximum is unknown: Node's
	// own default then holds.
	LimitMB int64 `json:"heapMb"`
}

// ServiceNodeHeap is the heap for host, a service or a lease alias: a lease's
// RAM is its pool's to set, and the alias is no service.
func ServiceNodeHeap(ctx context.Context, client platform.Client, projectID, host string) (NodeHeap, error) {
	if platform.ValidateLeaseAlias(host) == nil {
		host, _, _ = strings.Cut(host, "-")
	}
	maxKB, err := serviceMaxRAMKB(ctx, client, projectID, host)
	return NodeHeap{MaxRAMGB: float64(maxKB) / gbKB, LimitMB: maxKB * nodeHeapShare / 100 / 1024}, err
}

// step is the script line that gives the heap to every Node the script
// starts. A heap size already in NODE_OPTIONS, the service's own variable,
// stands (V8 refuses to start on some pairs of --max-heap-size and
// --max-old-space-size), and so do its other options; one the command sets
// itself wins.
func (h NodeHeap) step() string {
	if h.LimitMB <= 0 {
		return ""
	}
	return `case "${NODE_OPTIONS-}" in *max[-_]old[-_]space[-_]size*|*max[-_]heap[-_]size*) ;; *) export NODE_OPTIONS="${NODE_OPTIONS:+$NODE_OPTIONS }` +
		h.flag() + `" ;; esac; `
}

func (h NodeHeap) flag() string {
	return "--max-old-space-size=" + strconv.FormatInt(h.LimitMB, 10)
}

// nodeOptions is the variable every Node reads its options from.
const nodeOptions = "NODE_OPTIONS"

// heapSize finds a heap size in NODE_OPTIONS, as step does.
var heapSize = regexp.MustCompile(`max[-_]old[-_]space[-_]size|max[-_]heap[-_]size`)

// options is own, a server's NODE_OPTIONS, with the heap under step's rule;
// "" leaves own as it is, also where zcp cannot read all of it.
func (h NodeHeap) options(own string) string {
	if h.LimitMB <= 0 || own == platform.MaskedEnvValue || heapSize.MatchString(own) || len(topology.FindEnvRefs(own)) > 0 {
		return ""
	}
	return strings.TrimSpace(own + " " + h.flag())
}
