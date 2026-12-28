package state

import "errors"

// ErrSkipWrite is a change's answer that the record stays as it is.
var ErrSkipWrite = errors.New("service meta: no change, skip write")
