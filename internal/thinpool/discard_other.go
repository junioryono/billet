//go:build !linux || !(amd64 || arm64)

package thinpool

import (
	"context"
	"errors"
)

// discardBlocks discards nothing where billet's pools do not run.
func discardBlocks(context.Context, string, string, int64, int64) error {
	return errors.New("thinpool: discarding a device-mapper volume's blocks needs Linux on amd64 or arm64")
}
