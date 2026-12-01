package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/regularfile"
)

// jailRootFile is a Firecracker node's record, in node.state_dir, of the chroot base it
// runs its microVMs under.
const jailRootFile = "firecracker-chroot-base.json"

// jailRootSchema is the record's one schema.
const jailRootSchema = 1

// jailRootRecord is what jailRootFile holds.
type jailRootRecord struct {
	Schema     int    `json:"schema"`
	ChrootBase string `json:"chroot_base"`
}

// holdJailRoot refuses a Firecracker node whose configured chroot base moved while the
// base it ran under before still holds a microVM of its deployment, or cannot be read,
// and records the configured base (#1085). The provider finds, lists and destroys only
// under its configured base, so a VMM left under the other would be answered absent: a
// job's capacity resold, and a workspace's charge and checkout given up while its VMM
// runs on. Called under the node's state-directory lock, before the provider is built.
func holdJailRoot(stateDir, base, deployment string) error {
	base = filepath.Clean(base)
	path := filepath.Join(stateDir, jailRootFile)

	raw, err := regularfile.ReadFile(path, 4096, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		// NO RECORD: this node ran under no other base, or an earlier billet's did,
		// which recorded none; every base it could have used is the one it names now.
	case err != nil:
		return fmt.Errorf("billet: read which chroot base this node ran its microVMs under (%s): %w", path, err)
	default:
		var rec jailRootRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Schema != jailRootSchema || rec.ChrootBase == "" {
			return fmt.Errorf("billet: %s is not a record of the chroot base this node ran its microVMs under, "+
				"so whether any still run under another cannot be told; remove it only once none does", path)
		}

		previous := filepath.Clean(rec.ChrootBase)
		if previous == base {
			return nil
		}

		n, err := firecracker.JailsUnder(previous, deployment)
		if err != nil {
			return fmt.Errorf("billet: node.firecracker.chroot_base moved from %s to %s, and whether any of this "+
				"deployment's microVMs still run under %s cannot be told: %w", previous, base, previous, err)
		}

		if n > 0 {
			return fmt.Errorf("billet: node.firecracker.chroot_base moved from %s to %s while %d of this "+
				"deployment's microVMs are still under %s, which this node would answer gone while they run; "+
				"set it back and drain the node, or end them first", previous, base, n, previous)
		}
	}

	body, err := json.Marshal(jailRootRecord{Schema: jailRootSchema, ChrootBase: base})
	if err != nil {
		return fmt.Errorf("billet: encode the chroot base this node runs its microVMs under: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(stateDir, jailRootFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("billet: record the chroot base this node runs its microVMs under in %s: %w", stateDir, err)
	}

	return nil
}
