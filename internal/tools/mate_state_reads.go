package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
)

// ShareMateState is the Mate's service's one watch of the state file its
// server replaces (docs/mate-contract.md). It asks HQ for the Mate's state
// once at its start. A file that carries `deliveries` is followed by their
// values (shareMateState): each new one patches the last read, and only a
// build is read from HQ, alone; a wake, a preview's close, a change's end, a repository the
// read does not list and the first delivery since the link opened are read whole again. On a file that carries none it asks HQ again
// at each replacement that names a delivery the file of its last read HQ
// answered did not (hq.MateStateNamed.Moved). Each read, patched or answered,
// is handed to every reader: the dev git observer (KeepMateDevGit), the
// Preview build observer (KeepMatePreviewBuild) and the preview pass
// (KeepMatePreviews). Any other replacement reads nothing. Each reader has room for one read; a newer read replaces one not
// yet taken. The readers close when the watch ends. A link that opens again
// rings opened. A container that is no Mate returns at once, as its observers
// do.
func ShareMateState(ctx context.Context, env func() func(string) string, log func(string), opened chan<- struct{}, readers ...chan hq.MateRead) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	state := hqIdentity(rt).State
	changed := watchMateState(ctx, state.Watch, func(err error) {
		log(fmt.Sprintf("the Mate's state is read only at the service's start and on its observers' own wakes: %v", err))
	})
	shareMateState(ctx, changed, state.Named, func(names hq.MateStateNamed) hq.MateRead {
		return hqIdentity(runtime.DetectFrom(env())).ReadMateAfter(names, hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds, hq.MatePartInventoryBranches)
	}, func(ctx context.Context, id string) (hq.PreviewBuild, bool, error) {
		return hqIdentity(runtime.DetectFrom(env())).ReadMateBuild(ctx, id)
	}, log, opened, readers)
}

// mateBuildRead is HQ's answer for one Preview build of the Mate's: found
// false when it is no build of the Mate's.
type mateBuildRead func(ctx context.Context, id string) (build hq.PreviewBuild, found bool, err error)

// deliveriesCarried is how many deliveries the server's `deliveries` keeps:
// a full list whose oldest was not applied may have dropped one never seen.
const deliveriesCarried = 64

// patchDeliveries is read with every delivery of deliveries not in applied
// applied, in their order, a build read from HQ alone; moved is whether one
// was. ok is false when a build could not be read, a delivery is one only a
// whole read answers (hq.MateRead.Delivered), or the list may have dropped one never
// applied: only a whole read answers then.
func patchDeliveries(ctx context.Context, read hq.MateRead, deliveries []hq.MateDelivery, applied map[string]bool, build mateBuildRead) (patched hq.MateRead, moved, ok bool) {
	if len(deliveries) >= deliveriesCarried && !applied[deliveries[0].Delivery] {
		return read, false, false
	}
	for _, d := range deliveries {
		if applied[d.Delivery] {
			continue
		}
		var answered *hq.PreviewBuild
		if d.Type == hq.DeliveryBuild {
			b, found, err := build(ctx, d.ID)
			if err != nil {
				return read, false, false
			}
			if found {
				answered = &b
			}
		}
		next, listed := read.Delivered(d, answered)
		if !listed {
			return read, false, false
		}
		read, moved = next, true
	}
	return read, moved, true
}

// newDeliveries says the deliveries not in applied, by type and id.
func newDeliveries(deliveries []hq.MateDelivery, applied map[string]bool) string {
	var said []string
	for _, d := range deliveries {
		if was := applied[d.Delivery]; was {
			continue
		}
		said = append(said, d.Type+" "+d.Delivery)
	}
	return strings.Join(said, ", ")
}

// deliveryIDs are the ids of deliveries.
func deliveryIDs(deliveries []hq.MateDelivery) map[string]bool {
	ids := make(map[string]bool, len(deliveries))
	for _, d := range deliveries {
		ids[d.Delivery] = true
	}
	return ids
}

// A truncated success gives no state. A complete answer with the wrong shape needs a correction at HQ.
func retryMateRead(err error) bool {
	var malformed *hq.MalformedAnswerError
	return unanswered(err) || errors.As(err, &malformed)
}

// shareMateState reads at its start and on each wake from changed whose file
// named moves (ShareMateState), until ctx ends or changed closes; then it
// closes the readers. Once a read was answered, a file that carries
// `deliveries` patches that read with each delivery it did not carry at the
// read nor at an earlier patch, once, and reads whole again when
// patchDeliveries cannot (every wake delivery asks one) and at the first
// delivery after the link opened. A Mate can move to another application while
// it is not linked, and no delivery names its application. Every read, the
// start's included, carries the file's wakes (hq.MateRead.Wakes); the preview
// pass alone decides which it works. A replacement that opens the link rings
// opened, which has room for one ring. A whole read HQ did not answer is asked
// again until HQ answers, since no file tells that HQ answers
// again; the readers hear its first failure and its answer.
func shareMateState(ctx context.Context, changed <-chan struct{}, named func() hq.MateStateNamed, read func(hq.MateStateNamed) hq.MateRead, build mateBuildRead, log func(string), opened chan<- struct{}, readers []chan hq.MateRead) {
	defer func() {
		for _, reader := range readers {
			close(reader)
		}
	}()
	// While a read of HQ runs, wakes fold into one, and a link that closed and
	// opened again would read as never closed: each wake is read as it comes.
	var unlinked atomic.Bool
	changed = eachWake(ctx, changed, func() {
		if names := named(); !names.Unread() && !names.Linked() {
			unlinked.Store(true)
		}
	})
	var heard *hq.MateStateNamed
	var last hq.MateRead
	var applied map[string]bool
	reopened := false // since the last whole read HQ answered
	handAll := func(read hq.MateRead) {
		for _, reader := range readers {
			handOver(reader, read)
		}
	}
	var again <-chan time.Time
	tries := 0 // of a whole read HQ does not answer
	ask := func(names hq.MateStateNamed, why string) {
		if tries == 0 {
			log("the Mate's state: read whole from HQ: " + why)
		}
		answer := read(names)
		if answer.Err() == nil {
			heard, last = &names, answer
			deliveries, _ := names.Deliveries()
			applied = deliveryIDs(deliveries)
			if reopened {
				// One HQ kept can be written while it answered: it reads whole too.
				since, _ := named().Deliveries()
				reopened = newDeliveries(since, applied) != ""
			}
		} else if retryMateRead(answer.Err()) {
			delay := hqRetryDelay(tries)
			if tries <= 8 {
				log(fmt.Sprintf("the Mate's state: HQ did not answer, asked again in %s: %v", delay, answer.Err()))
			}
			again = time.After(delay)
			if tries > 0 {
				return
			}
		}
		if tries > 0 {
			if err := answer.Err(); err != nil {
				log(fmt.Sprintf("the Mate's state: HQ answered after %d retries: %v", tries, err))
			} else {
				log(fmt.Sprintf("the Mate's state: HQ answered after %d retries", tries))
			}
		}
		handAll(answer)
	}
	names := named()
	linked := names.Linked()
	ask(names, "the service's start")
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-changed:
			if !open {
				return
			}
			tries = 0
		case <-again:
			tries++
		}
		names := named()
		if names.Unread() && heard != nil {
			// Atomically replaced, the file reads unread only while it is
			// absent: a whole read asked with it would carry no wake.
			log("the Mate's state: the state file could not be read: nothing read, its next replacement is")
			continue
		}
		again = nil
		// Read after the file: a close seen since comes with a wake of its own.
		if closed := unlinked.Swap(false); names.Linked() && (closed || !linked) {
			reopened = true
			select {
			case opened <- struct{}{}:
			default:
			}
		}
		linked = names.Linked()
		if deliveries, values := names.Deliveries(); values && heard != nil {
			if reopened && newDeliveries(deliveries, applied) != "" {
				ask(names, "the first delivery since the link opened: the Mate may have moved to another application")
				continue
			}
			patched, moved, ok := patchDeliveries(ctx, last, deliveries, applied, build)
			switch {
			case !ok:
				ask(names, "a change ended, a preview closed, a wake, a delivery zcp does not know, a build HQ did not answer, a delivery names a repository the read does not list, or a full list may have dropped a delivery")
			case moved:
				log(fmt.Sprintf("the Mate's state: %s patched the last read, nothing read whole", newDeliveries(deliveries, applied)))
				last, applied = patched, deliveryIDs(deliveries)
				handAll(patched)
			default:
				applied = deliveryIDs(deliveries)
			}
			continue
		}
		if names.Moved(heard) {
			ask(names, "a file naming delivery ids alone")
		}
	}
}

// eachWake runs seen at each wake from changed and passes it on, wakes not
// yet taken folding into one. It closes when changed does or ctx ends.
func eachWake(ctx context.Context, changed <-chan struct{}, seen func()) <-chan struct{} {
	wake := make(chan struct{}, 1)
	go func() {
		defer close(wake)
		for {
			select {
			case <-ctx.Done():
				return
			case _, open := <-changed:
				if !open {
					return
				}
			}
			seen()
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}()
	return wake
}

// handOver puts read in reader, replacing a read not yet taken: the newer
// read carries the file's wakes as they stand. The one sender of a reader
// with room for one never blocks.
func handOver(reader chan hq.MateRead, read hq.MateRead) {
	select {
	case reader <- read:
		return
	default:
	}
	select {
	case <-reader:
	default:
	}
	reader <- read
}

// watchMateState restarts an ended watch once and wakes the consumer after
// registration, so it also reads any replacement that happened in the gap.
// A failed registration is said and the consumer keeps its other wakes.
func watchMateState(ctx context.Context, watch func(context.Context) (<-chan struct{}, error), log func(error)) <-chan struct{} {
	changed, err := watch(ctx)
	if err != nil {
		log(err)
		return nil
	}
	wake := make(chan struct{}, 1)
	go func() {
		defer close(wake)
		for {
			select {
			case <-ctx.Done():
				return
			case _, open := <-changed:
				if !open {
					if ctx.Err() != nil {
						return
					}
					changed, err = watch(ctx)
					if err != nil {
						log(err)
						return
					}
				}
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake
}
