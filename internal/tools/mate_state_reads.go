package tools

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
)

// ShareMateState is the Mate's service's one watch of the state file its
// server replaces (docs/spec-mate.md §2.8). It asks HQ for the Mate's state
// once at its start, and once at each replacement of the file that names a
// delivery the file of its last read HQ answered did not or opens the link
// (hq.MateStateNamed.Moved), and hands that one read to every reader: the dev
// git observer (KeepMateDevGit), the Preview build observer
// (KeepMatePreviewBuild) and the preview pass (KeepMatePreviews). Any other
// replacement reads nothing. Each reader has room for one read; a newer read replaces one not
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
	shareMateState(ctx, changed, state.Named, func() hq.MateRead {
		return hqIdentity(runtime.DetectFrom(env())).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds, hq.MatePartInventoryBranches)
	}, readers)
}

// shareMateState reads at its start and on each wake from changed whose file
// named moves (ShareMateState), until ctx ends or changed closes; then it
// closes the readers.
func shareMateState(ctx context.Context, changed <-chan struct{}, named func() hq.MateStateNamed, read func() hq.MateRead, readers []chan hq.MateRead) {
	defer func() {
		for _, reader := range readers {
			close(reader)
		}
	}()
	var heard *hq.MateStateNamed
	ask := func(names hq.MateStateNamed) {
		answer := read()
		if answer.Err() == nil {
			heard = &names
		}
		for _, reader := range readers {
			handOver(reader, answer)
		}
	}
	previous := named()
	ask(previous)
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-changed:
			if !open {
				return
			}
			names := named()
			if names.Moved(heard, &previous) {
				ask(names)
			}
			previous = names
		}
	}
}

// handOver puts read in reader, replacing a read not yet taken. The one
// sender of a reader with room for one never blocks.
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
