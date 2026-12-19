package hq

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"sync"
)

// gitStallLine is what curl says, through git, when a transfer moved under 1
// byte/s for GitStallSeconds: git's own end of a stalled stream.
var gitStallLine = []byte("Operation too slow. Less than 1 bytes/sec transferred")

// GitStalledWords is the one line zcp adds when git ended on a stalled
// transfer: a stream that moves runs as long as it moves, one that moves no
// byte for GitStallSeconds is cut (GS-IDLE).
func GitStalledWords() string {
	return fmt.Sprintf("git stalled: no data for %d s", GitStallSeconds)
}

// StallWatch passes every byte to the writer it wraps and reports whether
// git's stall line went by, also split across writes.
type StallWatch struct {
	dst io.Writer

	mu      sync.Mutex
	tail    []byte
	stalled bool
}

// NewStallWatch watches what is written to dst.
func NewStallWatch(dst io.Writer) *StallWatch { return &StallWatch{dst: dst} }

func (w *StallWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.stalled {
		seen := append(slices.Clone(w.tail), p...)
		if bytes.Contains(seen, gitStallLine) {
			w.stalled = true
			w.tail = nil
		} else {
			w.tail = bytes.Clone(seen[max(0, len(seen)-len(gitStallLine)+1):])
		}
	}
	w.mu.Unlock()
	return w.dst.Write(p)
}

// Stalled reports whether git said its transfer stalled.
func (w *StallWatch) Stalled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stalled
}
