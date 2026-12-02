//go:build !linux

package egress

import (
	"errors"
	"os"
)

// errNoNamespace says this platform has no network namespace to own: nothing here
// enforces a policy (checkHost refuses the host first), and nothing can tell.
var errNoNamespace = errors.New("egress: a network namespace's tables are owned only on Linux")

func netnsKey() (uint64, uint64, error) { return 0, 0, errNoNamespace }

func lockedByAnyone(*os.File) (int, bool, error) { return 0, false, errNoNamespace }
