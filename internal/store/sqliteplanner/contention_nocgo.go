//go:build !cgo

package sqliteplanner

import (
	"context"
	"errors"
)

func IsContention(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
