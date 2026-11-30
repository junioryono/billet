//go:build !linux

package thinpool

import "errors"

// deviceNumber is Linux's alone: device-mapper is a Linux subsystem.
var deviceNumber = func(string) (string, error) {
	return "", errors.New("thinpool: device-mapper pools exist only on Linux")
}
