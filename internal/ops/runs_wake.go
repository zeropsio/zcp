package ops

import (
	"sync"
	"time"
)

// runsWake tells what OnRunsMainMoved named just past the earliest bound a
// merged change's wait asked for (WakeRunsReadersAt): a main that failed or
// never came moves no runs value, so the bound itself is the wake that frees
// what the wait kept.
var runsWake struct {
	mu    sync.Mutex
	at    time.Time
	timer *time.Timer
}

// runsWakeSlack is how long past a bound its wake comes, so the judgement it
// starts finds the bound passed.
var runsWakeSlack = time.Second

// WakeRunsReadersAt asks for one tell of what OnRunsMainMoved named just past
// until, unless one sooner is asked already.
func WakeRunsReadersAt(until time.Time) {
	runsWake.mu.Lock()
	defer runsWake.mu.Unlock()
	if !runsWake.at.IsZero() && !until.Before(runsWake.at) {
		return
	}
	if runsWake.timer != nil {
		runsWake.timer.Stop()
	}
	runsWake.at = until
	runsWake.timer = time.AfterFunc(time.Until(until)+runsWakeSlack, func() {
		runsWake.mu.Lock()
		runsWake.at, runsWake.timer = time.Time{}, nil
		runsWake.mu.Unlock()
		if fn := runsMainMoved.Load(); fn != nil {
			(*fn)()
		}
	})
}
