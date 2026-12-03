//go:build !linux

package egress

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// errNoNamespace says this platform has no network namespace to own: nothing here
// enforces a policy (checkHost refuses the host first), and nothing can tell.
var errNoNamespace = errors.New("egress: a network namespace's tables are owned only on Linux")

func netnsKey() (uint64, uint64, error) { return 0, 0, errNoNamespace }

func lockedByAnyone(*os.File) (int, bool, error) { return 0, false, errNoNamespace }

func inInitialPIDNamespace() (bool, error) { return false, errNoNamespace }

// openatCloexec opens name in dir by dir's path: this platform enforces no policy, and
// only a test takes an exclusion here.
func openatCloexec(dir *os.File, name string, flags int, mode uint32) (int, error) {
	return syscall.Open(filepath.Join(dir.Name(), name), flags|syscall.O_CLOEXEC, mode)
}

// dirName is the path dir was opened by.
func dirName(dir *os.File) string { return dir.Name() }

// devOf is a stat's device number, whose width differs by platform.
func devOf(st *syscall.Stat_t) uint64 { return uint64(st.Dev) }
