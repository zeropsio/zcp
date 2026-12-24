package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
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

// answeredMessage is the last message calls were cut for. One message cuts
// the calls that ran when it came: one begun after it has its agent's word on
// it already, also when the file still names it.
type answeredMessage struct {
	mu sync.Mutex
	id string
}

func (a *answeredMessage) last() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.id
}

func (a *answeredMessage) set(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.id = id
}

// unreadMessage is the id of the message that waits, empty when none does.
func (h *HandedCalls) unreadMessage() (string, error) {
	raw, err := os.ReadFile(h.Unread)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the unread message: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// personWrote holds until a message other than answered waits for the agent.
// It answers false when the call ended first, or ctx did. A file that cannot be
// watched or read cuts nothing: the call holds to its end.
func (h *HandedCalls) personWrote(ctx context.Context, answered string, ended <-chan struct{}) bool {
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	wakes, err := hq.WatchReplacedFile(watchCtx, h.Unread)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: no message of the person's cuts this call: %v\n", err)
	}
	for {
		id, err := h.unreadMessage()
		if err != nil {
			fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
		}
		if id != "" && id != answered {
			select {
			case <-ended:
				return false
			default:
				h.answered.set(id)
				return true
			}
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

// holdWait gives a wait its end. Where the Mate's server names unread messages
// (its file stands), the next one ends the wait, for errPersonWrote. Elsewhere
// nothing says that the person wrote, so the wait ends after processWaitAnswer.
func (h *HandedCalls) holdWait(ctx context.Context) (context.Context, func()) {
	if h.Unread == "" || !fileStands(h.Unread) {
		return context.WithTimeout(ctx, processWaitAnswer)
	}
	wait, end := context.WithCancelCause(ctx)
	answered := h.answered.last()
	go func() {
		if h.personWrote(wait, answered, nil) {
			end(errPersonWrote)
		}
	}()
	return wait, func() { end(nil) }
}

func fileStands(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
