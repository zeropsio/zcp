//go:build !unix

package disk

import "errors"

const limitsFileSize = false

func limitFileSize(uint64) error { return errors.ErrUnsupported }
