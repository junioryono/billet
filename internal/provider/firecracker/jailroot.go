package firecracker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/provider"
)

// JailsUnder counts deployment owner's microVM jails under a chroot base, in every
// directory a jailer built there: what a node whose configured base moved asks of the
// base it ran under before (#1085), since a provider finds, lists and destroys only
// under its configured base and would answer a VMM left under the other absent.
//
// A base that does not exist holds none. A jail whose owner cannot be read is an error,
// never another deployment's, and so is a directory that cannot be listed.
func JailsUnder(base, owner string) (int, error) {
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}

		return 0, fmt.Errorf("firecracker: list the chroot base %s: %w", base, err)
	}

	var n int

	for _, entry := range entries {
		// THE JAILER'S OWN RULE, as execDirs reads it: only a directory whose name holds
		// "firecracker" is one it built.
		if !entry.IsDir() || !strings.Contains(entry.Name(), "firecracker") {
			continue
		}

		dir := entry.Name()

		jails, err := os.ReadDir(filepath.Join(base, dir))
		if err != nil {
			return 0, fmt.Errorf("firecracker: list the microVMs under %s: %w", filepath.Join(base, dir), err)
		}

		for _, j := range jails {
			if _, ours := provider.LeaseOf(j.Name()); !ours {
				continue
			}

			got, err := ownerOf(jail{base: base, execName: dir, id: j.Name()})
			if err != nil {
				return 0, fmt.Errorf("firecracker: read which deployment owns %s: %w",
					filepath.Join(base, dir, j.Name()), err)
			}

			if got == owner {
				n++
			}
		}
	}

	return n, nil
}
