package hq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// WireNumber is the HQ description this program was built with. HQ gives no right for it.
const WireNumber = 17

const wireHeader = "X-HQ-Wire"

func setWire(req *http.Request) {
	req.Header.Set(wireHeader, strconv.Itoa(WireNumber))
}

// RefusedError is HQ's own no: its HTTP status, the code it answered, and
// the reason beside it where HQ gives one (a permission's, or a change's own:
// change_not_open, repo_not_found, ...).
type RefusedError struct {
	Status int
	Code   string
	Reason string
	State  string
	// Item is the index of the Try item a 400 names (reason try_setup and kin).
	Item *int
	// BuildID is the open build a 409 build_open names.
	BuildID string
	// HeldBy is the open change a 409 change_held names as the holder.
	HeldBy int
	// HeldByAccepted is whether that holder is Accepted.
	HeldByAccepted bool
	// Said is the sentence HQ gives with the refusal where it gives one
	// (forbidden/project_not_reached: who lacks access and the way on).
	Said string
}

func (r *RefusedError) Error() string {
	if r.unserved() {
		return strings.TrimSpace(fmt.Sprintf("hq unavailable: %d %s", r.Status, r.Code))
	}
	if r.Reason != "" && r.Reason != r.Code {
		return fmt.Sprintf("hq refused: %d %s (%s)", r.Status, r.Code, r.Reason)
	}
	return fmt.Sprintf("hq refused: %d %s", r.Status, r.Code)
}

// Words is the refusal as a person reads it, for a caller with no words of its
// own: HQ's reason, or its code where it gave none. Error stays the log form.
func (r *RefusedError) Words() string {
	reason := r.Reason
	if reason == "" {
		reason = r.Code
	}
	if r.unserved() {
		status := strings.TrimSpace(fmt.Sprintf("%d %s", r.Status, strings.ReplaceAll(reason, "_", " ")))
		return "HQ could not answer this (" + status + ")."
	}
	if reason == "" {
		return "HQ refused this."
	}
	return "HQ refused this: " + strings.ReplaceAll(reason, "_", " ") + "."
}

// unserved reports HQ's own failure (a 5xx), which says nothing of what was
// asked. A 503 no_credential is HQ's no: it waits for a person's key.
func (r *RefusedError) unserved() bool {
	return r.Status >= http.StatusInternalServerError && r.Reason != ReasonNoCredential
}

// Class is the refusal's error class (platform.Classed): HQ's own 5xx or 429
// may change by waiting (unreachable), except a 503 no_credential, which waits
// for a person to key the environment; any other no will not (refused).
func (r *RefusedError) Class() platform.ErrorClass {
	if r.unserved() || r.Status == http.StatusTooManyRequests && r.Reason != ReasonNoCredential {
		return platform.ClassUnreachable
	}
	return platform.ClassRefused
}

// UnavailableError is HQ not serving now — never a refusal, always "try
// again": an HQ that does not answer, or one that answers 503 (one draining
// or failing, unavailable; Zerops not answering it, zerops_unavailable) past
// the wait the client gives it. Code and Reason are HQ's, "" when it did
// not answer.
type UnavailableError struct {
	Code   string
	Reason string
	Err    error
}

func (u *UnavailableError) Error() string {
	if u.Err != nil {
		return "hq unavailable: " + u.Err.Error()
	}
	if u.Reason != "" && u.Reason != u.Code {
		return fmt.Sprintf("hq unavailable: %s (%s)", u.Code, u.Reason)
	}
	return "hq unavailable: " + u.Code
}

func (u *UnavailableError) Unwrap() error { return u.Err }

// MalformedAnswerError is a 200 or 201 whose body zcp could not read, so what HQ did is unknown.
type MalformedAnswerError struct {
	Path string
	Err  error
}

func (e *MalformedAnswerError) Error() string {
	return fmt.Sprintf("hq %s: malformed answer: %v", e.Path, e.Err)
}

func (e *MalformedAnswerError) Unwrap() error { return e.Err }

// Class is HQ not serving now (platform.Classed): unreachable, always.
func (u *UnavailableError) Class() platform.ErrorClass { return platform.ClassUnreachable }

// NoAnswerError is a call HQ did not answer within a bounded client's bounds
// (Client.Bounded): no connection within the connect bound — TLS included —
// or, connected, no answer within the answer bound. An UnavailableError
// carries it.
type NoAnswerError struct {
	Path      string
	Connected bool
	Within    time.Duration
}

func (e *NoAnswerError) Error() string { return "hq " + e.Path + ": " + e.Words() }

// Class is a call HQ did not answer (platform.Classed): unreachable.
func (e *NoAnswerError) Class() platform.ErrorClass { return platform.ClassUnreachable }

// Words is what the call met, without the path: "no connection within 5s".
func (e *NoAnswerError) Words() string {
	if !e.Connected {
		return fmt.Sprintf("no connection within %s", e.Within)
	}
	return fmt.Sprintf("no answer within %s", e.Within)
}

// IsUnavailable reports whether err is HQ not serving now: a call it stopped
// may be tried again rather than read as HQ's refusal.
func IsUnavailable(err error) bool {
	var unavailable *UnavailableError
	var refused *RefusedError
	return errors.As(err, &unavailable) || errors.As(err, &refused) && refused.unserved()
}

// refusedAs reports whether err is HQ's refusal with code.
func refusedAs(err error, code string) bool {
	var refused *RefusedError
	return errors.As(err, &refused) && refused.Code == code
}

// hqClient speaks HQ's Mate API at one address.
type hqClient struct {
	http    Doer
	address string
	// pause waits out a 503's Retry-After; nil waits on a timer.
	pause func(ctx context.Context, d time.Duration) error
	// once: a 503 is answered at once, never waited out (Client.Once).
	once bool
	// connect and answer bound each try (Client.Bounded); 0 leaves it to
	// the caller's context and the Doer.
	connect, answer time.Duration
}

// A 503 is waited out for at most unavailableBudget in all, each wait its
// Retry-After (unavailableWait when it names none) cut to unavailableWaitMax:
// a deploy overlaps two HQs for about 20 s, and HQ asks for 5 s.
const (
	unavailableBudget  = 20 * time.Second
	unavailableWait    = 5 * time.Second
	unavailableWaitMax = 10 * time.Second
)

func (c hqClient) json(ctx context.Context, method, path, authorization string, in, out any) error {
	var body []byte
	contentType := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("hq %s: %w", path, err)
		}
		body, contentType = raw, "application/json"
	}
	return c.send(ctx, method, path, authorization, contentType, body, out)
}

// answerLimit bounds what zcp reads of an answer: a change's description is
// up to 20000 characters, each up to four bytes of JSON-escaped UTF-8.
const answerLimit = 1 << 20

// ErrAnswerTooLarge leaves the outcome of a write unknown.
var ErrAnswerTooLarge = errors.New("answer too large")

func (c hqClient) send(ctx context.Context, method, path, authorization, contentType string, body []byte, out any) error {
	waited := time.Duration(0)
	for {
		_, wait, err := c.sendOnce(ctx, method, path, authorization, contentType, body, out)
		if wait == 0 || c.once || waited+wait > unavailableBudget {
			return err
		}
		waited += wait
		if err := c.wait(ctx, wait); err != nil {
			return &UnavailableError{Err: err}
		}
	}
}

// bounded is ctx bounded for one try as the client is (Client.Bounded): the
// connect bound runs until net/http reports the connection made, TLS
// included — connected says whether it has — and the answer bound covers the
// whole try.
func (c hqClient) bounded(ctx context.Context) (try context.Context, connected *atomic.Bool, release context.CancelFunc) {
	connected = &atomic.Bool{}
	if c.connect == 0 && c.answer == 0 {
		return ctx, connected, func() {}
	}
	cancelAnswer := context.CancelFunc(func() {})
	if c.answer > 0 {
		ctx, cancelAnswer = context.WithTimeout(ctx, c.answer)
	}
	ctx, cancel := context.WithCancel(ctx)
	stopConnect := func() bool { return false }
	if c.connect > 0 {
		stopConnect = time.AfterFunc(c.connect, cancel).Stop
	}
	try = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		connected.Store(true)
		stopConnect()
	}})
	return try, connected, func() {
		stopConnect()
		cancel()
		cancelAnswer()
	}
}

// unanswered is what ended a try whose call failed with err: a bound of the
// client's (NoAnswerError) — no connection made, or no answer once it was —
// or err when the caller's own ctx ended it or no bound did.
func (c hqClient) unanswered(caller, try context.Context, connected *atomic.Bool, path string, err error) error {
	switch {
	case caller.Err() != nil || try.Err() == nil || c.connect == 0 && c.answer == 0:
		return err
	case !connected.Load():
		within := c.connect
		if within == 0 || c.answer > 0 && c.answer < within {
			within = c.answer
		}
		return &NoAnswerError{Path: path, Within: within}
	}
	return &NoAnswerError{Path: path, Connected: true, Within: c.answer}
}

// sendOnce keeps HQ's status even if reading the body fails. A zero wait ends the call.
func (c hqClient) sendOnce(caller context.Context, method, path, authorization, contentType string, body []byte, out any) (status int, wait time.Duration, err error) {
	ctx, connected, release := c.bounded(caller)
	defer release()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.address, "/")+path, reader)
	if err != nil {
		return 0, 0, fmt.Errorf("hq %s: %w", path, err)
	}
	setWire(req)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, 0, &UnavailableError{Err: c.unanswered(caller, ctx, connected, path, fmt.Errorf("hq %s: %w", path, err))}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	// A lost reason does not undo a refusal. RefusedError.Class still retries a 429.
	if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError && (err != nil || len(raw) > answerLimit) {
		return resp.StatusCode, 0, &RefusedError{Status: resp.StatusCode}
	}
	if err != nil {
		return resp.StatusCode, 0, &UnavailableError{Err: c.unanswered(caller, ctx, connected, path, fmt.Errorf("hq %s: %w", path, err))}
	}
	if len(raw) > answerLimit && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) {
		// The rest is read only to name the answer's size.
		rest, _ := io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, 0, fmt.Errorf("hq %s: %w: %d bytes, over zcp's limit of %d", path, ErrAnswerTooLarge, int64(len(raw))+rest, answerLimit)
	}
	// A 204 answers with nothing to decode.
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, 0, nil
	}
	// A route that makes a record answers 201 with it (POST /api/mate/messages).
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		var refusal refusalBody
		_ = json.Unmarshal(raw, &refusal)
		if resp.StatusCode == http.StatusServiceUnavailable {
			return resp.StatusCode, retryAfter(resp.Header.Get("Retry-After")), &UnavailableError{Code: refusal.Code, Reason: refusal.Reason}
		}
		return resp.StatusCode, 0, &RefusedError{Status: resp.StatusCode, Code: refusal.Code, Reason: refusal.Reason, HeldBy: refusal.HeldBy, HeldByAccepted: refusal.HeldByAccepted,
			State: refusal.State, Item: refusal.Item, BuildID: refusal.BuildID, Said: refusal.Words}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, 0, &MalformedAnswerError{Path: path, Err: err}
	}
	return resp.StatusCode, 0, nil
}

// retryAfter is how long a 503 asks to be left alone, in whole seconds,
// within [1 s, unavailableWaitMax]; unavailableWait when it says nothing
// readable.
func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds <= 0 {
		return unavailableWait
	}
	return min(time.Duration(seconds)*time.Second, unavailableWaitMax)
}

func (c hqClient) wait(ctx context.Context, d time.Duration) error {
	if c.pause != nil {
		return c.pause(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// refusalBody is the body of HQ's refusal (zeropsio/mate-hq:spec/conventions.md).
type refusalBody struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
	State  string `json:"state"`
	// Item is the index of the Try item HQ refuses (reason try_*).
	Item           *int   `json:"item"`
	BuildID        string `json:"buildId"`
	HeldBy         int    `json:"heldBy"`
	HeldByAccepted bool   `json:"heldByAccepted"`
	Words          string `json:"words"`
}
