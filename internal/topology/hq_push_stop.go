package topology

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// HQPushStop is a push that HQ refuses each time it is sent, from any branch,
// until something changes: Why is a sentence without its full stop, Way what
// makes the push pass.
type HQPushStop struct{ Why, Way string }

// HQPushStopPattern finds each refusal that HQPushStopped reads.
var HQPushStopPattern = regexp.MustCompile(strings.Join([]string{
	hqStorageLimitPattern.String(), hqObjectLimitPattern.String(), hqPushMemoryPattern.String(), pushTooLargePattern.String(),
}, "|"))

var (
	hqStorageLimitPattern = regexp.MustCompile(`storage_limit used_bytes=(\d+) proposed_bytes=(\d+) limit_bytes=(\d+)`)
	hqObjectLimitPattern  = regexp.MustCompile(`object of ([0-9.]+ MiB) exceeds the ([0-9.]+ MiB) limit`)
	hqPushMemoryPattern   = regexp.MustCompile(`push needs ([0-9.]+ MiB) of git box memory`)
	pushTooLargePattern   = regexp.MustCompile(`HTTP 413\b|returned error: 413\b|Git push exceeds limit \(`)
)

const (
	pushLimitWay = "An Owner or Admin raises the limit in Mate: the project's Code, this repository, \"Change limit…\" under About. Tell the person that. " +
		"Pushing again or from another branch does not help before that. If the commits hold large files that do not belong in the repository, take those out of the commits instead."
	pushObjectWay = "Take that file out of every commit the push carries: deleting it in a later commit leaves it in. " +
		"Nobody can raise this limit in Mate, and another branch does not help. A file the app needs goes to object storage."
	pushSmallerWay = "Take large files that do not belong in the repository out of every commit the push carries: deleting one in a later commit leaves it in. " +
		"If all of it belongs there, push the older commits to the same branch first, a part at a time. Another branch does not help. If one commit alone is too large, tell the person."
)

// HQPushStopped reads from what git said why HQ refuses the push for good: the
// repository has no room for it, it carries a file over HQ's limit, it needs
// more memory than HQ has for one push, or it is too large for its address.
func HQPushStopped(said string) (stop HQPushStop, ok bool) {
	if full, ok := hqStorageLimit(said); ok {
		return HQPushStop{Why: fmt.Sprintf("The repository in HQ has no room for this push: it holds %s of %s GiB and would hold %s with it",
			gibDown(full.used), strings.TrimSuffix(gibDown(full.limit), ".0"), gibUp(full.proposed)), Way: pushLimitWay}, true
	}
	if match := hqObjectLimitPattern.FindStringSubmatch(said); match != nil {
		return HQPushStop{Why: fmt.Sprintf("The push carries a file of %s, and HQ takes none over %s", match[1], match[2]), Way: pushObjectWay}, true
	}
	if match := hqPushMemoryPattern.FindStringSubmatch(said); match != nil {
		return HQPushStop{Why: fmt.Sprintf("The push needs %s of memory in HQ, more than HQ has for one push", match[1]), Way: pushSmallerWay}, true
	}
	if pushTooLargePattern.MatchString(said) {
		return HQPushStop{Why: "The push is larger than its address takes at once (HTTP 413)", Way: pushSmallerWay}, true
	}
	return HQPushStop{}, false
}

// hqStorageFull is HQ's count, in bytes, for a push that does not fit under the
// repository's limit. proposed is what the repository would hold with the push.
type hqStorageFull struct{ used, proposed, limit int64 }

// hqStorageLimit is HQ's refusal of a push for the repository's limit, the
// first one that git said; false when the code or one of its figures is missing.
func hqStorageLimit(said string) (full hqStorageFull, ok bool) {
	match := hqStorageLimitPattern.FindStringSubmatch(said)
	if match == nil {
		return hqStorageFull{}, false
	}
	var figures [3]int64
	for i := range figures {
		figure, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil {
			return hqStorageFull{}, false
		}
		figures[i] = figure
	}
	return hqStorageFull{used: figures[0], proposed: figures[1], limit: figures[2]}, true
}

// gibDown and gibUp are bytes in GiB with one decimal. What a repository holds
// is rounded down and what it needs is rounded up, so a push that is over by a
// few bytes never reads as one that fits.
func gibDown(bytes int64) string { return gibTenths(bytes, math.Floor) }
func gibUp(bytes int64) string   { return gibTenths(bytes, math.Ceil) }

func gibTenths(bytes int64, round func(float64) float64) string {
	return fmt.Sprintf("%.1f", round(float64(bytes)*10/(1<<30))/10)
}
