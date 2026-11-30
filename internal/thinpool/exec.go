package thinpool

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// PoolName is the device-mapper name of a node's root pool. One node runs on a host,
// and a device-mapper name is the host's.
const PoolName = "billet-roots"

// Exec is the Runner a node and its commands use: the command's output, or an error
// that wraps its exit status and quotes its stderr, which is how this package tells
// an absent device (noSuchDevice) and a blank drive (exitStatus) from a failure.
func Exec(ctx context.Context, bin string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// DriveName is the kernel's name for the block device a path names, through any
// symlink, which a caller compares with what an operator confirmed before anything
// erases it.
func DriveName(device string) (string, error) { return kernelName(device) }
