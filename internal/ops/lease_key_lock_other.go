//go:build !unix

package ops

import "context"

func lockLeaseKey(context.Context, string) (func(), error) {
	return func() {}, nil
}

func lockKey(context.Context, string, string, func()) (func(), error) {
	return func() {}, nil
}
