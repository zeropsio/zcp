package tools

import (
	"errors"
	"fmt"
	"net/http"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

// hqConnectBound bounds each try's connect to HQ, TLS included
// (hq.Client.Bounded).
const hqConnectBound = 5 * time.Second

// hqNotReached reports whether a try HQ did not serve surely never reached
// it: no connection made — refused, or none within the bound — or HQ's own
// 503, a standby that names why and serves nothing.
func hqNotReached(err error) bool {
	var (
		noAnswer    *hq.NoAnswerError
		unavailable *hq.UnavailableError
	)
	switch {
	case errors.As(err, &noAnswer):
		return !noAnswer.Connected
	case errors.Is(err, syscall.ECONNREFUSED):
		return true
	case errors.As(err, &unavailable):
		return unavailable.Err == nil && unavailable.Code != ""
	}
	return false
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

func notServing(status int) string { return fmt.Sprintf("HQ answered %d (not serving)", status) }
