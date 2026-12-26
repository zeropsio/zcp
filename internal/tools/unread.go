package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
)

// errPersonWrote is why a wait ended before the work: a message of the
// person's came for its agent.
var errPersonWrote = errors.New("the person wrote")

// answerFirst tells the agent what to do with the message a call was cut for.
// A helper's call is cut too, and the message goes to the main agent.
const answerFirst = "Answer the person's message first if it follows here, then in this same turn go on: "

// UnreadFile is the file the Mate's server names an unread message in, beside
// the thread's serving file (docs/mate-contract.md C-17); empty when no server
// started this zcp for a thread.
func UnreadFile() string {
	serving := os.Getenv(servingFileEnv)
	if serving == "" {
		return ""
	}
	return serving + ".unread"
}

// cutByMessage is what the newest message cut calls on: their processes, or the
// service a wait named. An agent gets a message only once all calls of its one
// answer ended, so a message cuts each of them, and none twice: also with a file
// left behind, a second wait on the same processes brings their end.
type cutByMessage struct {
	mu sync.Mutex
	id string
	on map[string]bool
}

// cuts reports whether message id cuts a call on what, and notes that it did.
func (c *cutByMessage) cuts(id string, what []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != id {
		c.id, c.on = id, map[string]bool{}
	}
	first := slices.ContainsFunc(what, func(w string) bool { return !c.on[w] })
	for _, w := range what {
		c.on[w] = true
	}
	return first
}

// unreadMessage is the id of the message that waits, empty when none does.
func (h *HandedCalls) unreadMessage() (string, error) {
	raw, err := os.ReadFile(h.Unread)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the unread message: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// watchUnread is the wakes of the file messages are named in, nil when it cannot
// be watched: then a message cuts only a call that begins after it.
func (h *HandedCalls) watchUnread(ctx context.Context) <-chan struct{} {
	wakes, err := hq.WatchReplacedFile(ctx, h.Unread)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: a message of the person's cannot end a call that runs: %v\n", err)
	}
	return wakes
}

// personWrote holds until a message that did not cut a call on what yet waits
// for the agent. It answers false when the call ended first, or ctx did.
func (h *HandedCalls) personWrote(ctx context.Context, wakes <-chan struct{}, what []string, ended <-chan struct{}) bool {
	for {
		id, err := h.unreadMessage()
		if err != nil {
			fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
		}
		select {
		case <-ended:
			return false
		default:
		}
		if ctx.Err() != nil {
			return false
		}
		if id != "" && h.cut.cuts(id, what) {
			return true
		}
		select {
		case <-ended:
			return false
		case <-ctx.Done():
			return false
		case _, open := <-wakes:
			if !open {
				wakes = nil
			}
		}
	}
}

// holdWait gives a wait on what its end. Where the Mate's server names unread
// messages (its file stands) and zcp can watch it, a message ends the wait, for
// errPersonWrote. Elsewhere nothing says that the person wrote, so the wait ends
// after processWaitAnswer.
func (h *HandedCalls) holdWait(ctx context.Context, what []string) (context.Context, func()) {
	wait, end := context.WithCancelCause(ctx)
	var wakes <-chan struct{}
	if h.Unread != "" && fileStands(h.Unread) {
		wakes = h.watchUnread(wait)
	}
	if wakes == nil {
		bounded, stop := context.WithTimeout(wait, processWaitAnswer)
		return bounded, func() { stop(); end(nil) }
	}
	go func() {
		if h.personWrote(wait, wakes, what, nil) {
			end(errPersonWrote)
		}
	}()
	return wait, func() { end(nil) }
}

func fileStands(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
