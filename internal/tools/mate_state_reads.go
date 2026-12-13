package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
)

// ShareMateState is the Mate's service's one watch of the state file its
// server replaces (docs/mate-contract.md). It asks HQ for the Mate's state
// once at its start. A file that carries `deliveries` is followed by their
// values (shareMateState): each new one patches the last read, and only a
// build is read from HQ, alone; a wake, a change's end and a repository the
// read does not list are read whole again. On a file that carries none it asks HQ again
// at each replacement that names a delivery the file of its last read HQ
// answered did not (hq.MateStateNamed.Moved). Each read, patched or answered,
// is handed to every reader: the dev git observer (KeepMateDevGit), the
// Preview build observer (KeepMatePreviewBuild) and the preview pass
// (KeepMatePreviews). Any other replacement reads nothing. Each reader has room for one read; a newer read replaces one not
// yet taken. The readers close when the watch ends. A container that is no
// Mate returns at once, as its observers do.
func ShareMateState(ctx context.Context, env func() func(string) string, log func(string), readers ...chan hq.MateRead) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	state := hqIdentity(rt).State
	changed := watchMateState(ctx, state.Watch, func(err error) {
		log(fmt.Sprintf("the Mate's state is read only at the service's start and on its observers' own wakes: %v", err))
	})
	shareMateState(ctx, changed, state.Named, func(names hq.MateStateNamed, acted map[string]bool) hq.MateRead {
		return hqIdentity(runtime.DetectFrom(env())).ReadMateAfter(names, acted, hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds, hq.MatePartInventoryBranches)
	}, func(ctx context.Context, id string) (hq.PreviewBuild, bool, error) {
		return hqIdentity(runtime.DetectFrom(env())).ReadMateBuild(ctx, id)
	}, log, readers)
}

// mateBuildRead is HQ's answer for one Preview build of the Mate's: found
// false when it is no build of the Mate's.
type mateBuildRead func(ctx context.Context, id string) (build hq.PreviewBuild, found bool, err error)

// deliveriesCarried is how many deliveries the server's `deliveries` keeps:
// a full list whose oldest was not applied may have dropped one never seen.
const deliveriesCarried = 64

// patchDeliveries is read with every delivery of deliveries not in applied
// applied, in their order, a build read from HQ alone; moved is whether one
// was. ok is false when a build could not be read, a delivery names a
// repository the read does not list, or the list may have dropped one never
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

// newDeliveries says the deliveries not in applied, by type and id, each
// naming a change with that change's state and previews in patched.
func newDeliveries(patched hq.MateRead, deliveries []hq.MateDelivery, applied map[string]bool) string {
	var said []string
	for _, d := range deliveries {
		if was := applied[d.Delivery]; was {
			continue
		}
		line := d.Type + " " + d.Delivery
		if d.Type != hq.DeliveryBuild && d.Type != hq.DeliveryMerged {
			line += fmt.Sprintf(" #%d", d.Number)
			if c, err := patched.Change(d.Number); err == nil && c != nil {
				line += fmt.Sprintf(" (%s, previews %q)", c.State, c.Previews)
			}
		}
		said = append(said, line)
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

// shareMateState reads at its start and on each wake from changed whose file
// named moves (ShareMateState), until ctx ends or changed closes; then it
// closes the readers. Once a read was answered, a file that carries
// `deliveries` patches that read with each delivery it did not carry at the
// read nor at an earlier patch, once, and reads whole again only when
// patchDeliveries cannot: every wake delivery asks one. A whole read carries
// each wake the deliveries of the file's names that called for it carry, read
// before HQ was asked, that no read carried before: a wake travels with one
// read alone, and the start's carries none, its wakes delivered to the
// process before (hq.MateRead.Wakes). acted, the wakes a read carried, only
// grows: a file zcp could not read, or whose `deliveries` it could not,
// takes none from it, and a wake it names again is not acted on again.
func shareMateState(ctx context.Context, changed <-chan struct{}, named func() hq.MateStateNamed, read func(hq.MateStateNamed, map[string]bool) hq.MateRead, build mateBuildRead, log func(string), readers []chan hq.MateRead) {
	defer func() {
		for _, reader := range readers {
			close(reader)
		}
	}()
	var heard *hq.MateStateNamed
	var last hq.MateRead
	var applied, acted map[string]bool
	handAll := func(read hq.MateRead) {
		for _, reader := range readers {
			handOver(reader, read)
		}
	}
	ask := func(names hq.MateStateNamed, why string) {
		log("the Mate's state: read whole from HQ: " + why)
		carried := names.WakesAfter(acted)
		answer := read(names, acted)
		for _, wake := range carried {
			acted[wake.Delivery] = true
		}
		if answer.Err() == nil {
			heard, last = &names, answer
			deliveries, _ := names.Deliveries()
			applied = deliveryIDs(deliveries)
		}
		handAll(answer)
	}
	start := named()
	acted = map[string]bool{}
	for _, wake := range start.WakesAfter(nil) {
		acted[wake.Delivery] = true
	}
	ask(start, "the service's start")
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-changed:
			if !open {
				return
			}
			names := named()
			if names.Unread() && heard != nil {
				// Atomically replaced, the file reads unread only while it is
				// absent: a whole read asked with it would carry no wake.
				log("the Mate's state: the state file could not be read: nothing read, its next replacement is")
				continue
			}
			if deliveries, values := names.Deliveries(); values && heard != nil {
				patched, moved, ok := patchDeliveries(ctx, last, deliveries, applied, build)
				switch {
				case !ok:
					ask(names, "a change ended, a wake, a build HQ did not answer, a delivery names a repository the read does not list, or a full list may have dropped a delivery")
				case moved:
					log(fmt.Sprintf("the Mate's state: %s patched the last read, nothing read whole", newDeliveries(patched, deliveries, applied)))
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
}

// handOver puts read in reader, replacing a read not yet taken, whose wakes
// read carries on (hq.MateRead.TakingWakesOf): a wake travels with one read
// alone, so a replaced read must not drop it before the pass acted on it.
// The one sender of a reader with room for one never blocks.
func handOver(reader chan hq.MateRead, read hq.MateRead) {
	select {
	case reader <- read:
		return
	default:
	}
	select {
	case untaken := <-reader:
		read = read.TakingWakesOf(untaken)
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
