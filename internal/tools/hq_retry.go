package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// hqAnswerWait includes the last attempt.
const hqAnswerWait = 2 * time.Minute

// hqConnectBound bounds each try's connect to HQ, TLS included
// (hq.Client.Bounded).
const hqConnectBound = 5 * time.Second

// hqNotConnected reports whether a try surely never reached HQ: its connection
// was refused, or not made within the bound.
func hqNotConnected(err error) bool {
	var noAnswer *hq.NoAnswerError
	if errors.As(err, &noAnswer) {
		return !noAnswer.Connected
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// hqNotReached reports whether HQ did not take a message: no connection
// (hqNotConnected), or HQ's own 503, which names why.
func hqNotReached(err error) bool {
	var unavailable *hq.UnavailableError
	return hqNotConnected(err) || errors.As(err, &unavailable) && unavailable.Err == nil && unavailable.Code != ""
}

// hqNotServingWords is the last answer of an API call HQ could not serve, in
// words that never read as a refusal: a 5xx is "HQ answered 502 (not
// serving)" — the client calls a 5xx other than 503 a RefusedError — a bound
// that ended the try names itself, and no answer at all says what stopped it.
func hqNotServingWords(err error) string {
	var (
		refused     *hq.RefusedError
		noAnswer    *hq.NoAnswerError
		unavailable *hq.UnavailableError
	)
	switch {
	case errors.As(err, &noAnswer):
		return noAnswer.Words()
	case errors.As(err, &refused) && refused.Status >= http.StatusInternalServerError:
		return notServing(refused.Status)
	case errors.As(err, &unavailable) && unavailable.Err == nil:
		return notServing(http.StatusServiceUnavailable)
	case errors.As(err, &unavailable):
		return "no answer (" + unavailable.Err.Error() + ")"
	}
	return err.Error()
}

// hqAnswered reports whether a call ending in err needs no other try: HQ took
// it or refused it, or it failed before HQ was asked.
func hqAnswered(err error) bool {
	var (
		syntax *json.SyntaxError
		shape  *json.UnmarshalTypeError
	)
	return !platform.ClassOf(err).WaitedOn() && !errors.As(err, &syntax) && !errors.As(err, &shape) && !errors.Is(err, hq.ErrAnswerTooLarge)
}

// untilHQAnswers makes call again until HQ answers it: at once, after 5 s,
// then every 10 s until wait is over. again hears each error another try
// follows; a call that writes must be one HQ answers alike when repeated.
func untilHQAnswers(ctx context.Context, wait time.Duration, again func(error), call func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for pause := time.Duration(0); ; pause = min(pause+5*time.Second, 10*time.Second) {
		err := call(ctx)
		if hqAnswered(err) || ctx.Err() != nil {
			return err
		}
		again(err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
			if ctx.Err() != nil {
				return err
			}
		}
	}
}

// writeToHQ makes one write until HQ answers it, for hqAnswerWait, each try
// within hqCallTimeout. lost reports a try without an answer that may have
// reached HQ, so what it asked may be done: HQ answers 503 after a commit too.
func writeToHQ(ctx context.Context, write func(context.Context) error) (lost bool, err error) {
	note := func(err error) { lost = lost || !hqNotConnected(err) }
	err = untilHQAnswers(ctx, hqAnswerWait, note, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, hqCallTimeout)
		defer cancel()
		return write(ctx)
	})
	if !hqAnswered(err) {
		note(err)
	}
	return lost, err
}

// A refusal of a retry cannot rule out a commit before the connection broke.
func refusedHQRetry(err error, outcome string) *platform.PlatformError {
	return causedError(err, platform.ErrAPIError,
		fmt.Sprintf("Whether %s is unknown. HQ refused the retry (%v).", outcome, err),
		`Check zerops_workflow action="status" before trying again. If access was refused, tell the person.`)
}

func notServing(status int) string { return fmt.Sprintf("HQ answered %d (not serving)", status) }
