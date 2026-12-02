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

// jailNameFile is a Firecracker node's record, in node.state_dir, of the node name its
// microVMs run as. A file of its own beside jailRootFile, so a billet that reads only
// that one is not refused by a field it does not know.
const jailNameFile = "firecracker-node-name.json"

// jailNameSchema is the record's one schema.
const jailNameSchema = 1

// jailNameRecord is what jailNameFile holds.
type jailNameRecord struct {
	Schema int    `json:"schema"`
	Node   string `json:"node"`
}

// holdJailName refuses a Firecracker node whose name changed while its chroot base still
// holds a microVM of its deployment, or cannot be read, and records the name (#1081).
// The ledger charges each of those microVMs, a job's or a workspace's, to the name it
// ran under, and as another name this node would list them as its own orphans: the
// same host registered anew, as a loopback node whose default name follows a hostname
// that changed does. The control plane refuses such a node's list and its sweep and
// recovery then hold; this is the host's own evidence, which needs no plane that knows
// it. Firecracker only, where workspaces run; a Docker or Tart node relies on the plane.
// Called under the node's state-directory lock, before the provider is built, with the
// chroot base holdJailRoot has just held.
func holdJailName(stateDir, base, deployment, name string) error {
	if name == "" {
		return errors.New("billet: this node has no name, so whose its microVMs are cannot be recorded")
	}

	base = filepath.Clean(base)
	path := filepath.Join(stateDir, jailNameFile)

	raw, err := regularfile.ReadFile(path, 4096, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		// NO RECORD: this node ran under no other name, or an earlier billet's did, which
		// recorded none; the name it has now is the only one it can be held to.
	case err != nil:
		return fmt.Errorf("billet: read which node name this host's microVMs run as (%s): %w", path, err)
	default:
		var rec jailNameRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Schema != jailNameSchema || rec.Node == "" {
			return fmt.Errorf("billet: %s is not a record of the node name this host's microVMs run as, so "+
				"whether any still run as another name cannot be told; remove it only once none does", path)
		}

		if rec.Node == name {
			return nil
		}

		n, err := firecracker.JailsUnder(base, deployment)
		if err != nil {
			return fmt.Errorf("billet: this node ran as %q and now starts as %q, and whether any of this "+
				"deployment's microVMs still run under %s cannot be told: %w", rec.Node, name, base, err)
		}

		if n > 0 {
			return fmt.Errorf("billet: this node ran as %q and now starts as %q while %d of this deployment's "+
				"microVMs are still under %s, which the ledger charges to %q and this node would hold as "+
				"another's; set node.name back to %q", rec.Node, name, n, base, rec.Node, rec.Node)
		}
	}

	body, err := json.Marshal(jailNameRecord{Schema: jailNameSchema, Node: name})
	if err != nil {
		return fmt.Errorf("billet: encode the node name this host's microVMs run as: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(stateDir, jailNameFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("billet: record the node name this host's microVMs run as in %s: %w", stateDir, err)
	}

	return nil
}
