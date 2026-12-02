package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"

	"github.com/junioryono/billet/internal/config"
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

// checkJailName refuses a Firecracker node whose name changed while its chroot base
// still holds a microVM of its deployment, or cannot be read (#1081). The ledger charges
// each of those microVMs, a job's or a workspace's, to the name it ran under, and as
// another name this node would list them as its own orphans: the same host registered
// anew, as a loopback node whose default name follows a hostname that changed does. The
// control plane refuses such a node's list and its sweep and recovery then hold; this
// is the host's own evidence, which needs no plane that knows it. Firecracker only,
// where workspaces run; a Docker or Tart node relies on the plane.
//
// IT WRITES NOTHING. A name is recorded only once the plane has accepted what this
// host lists under it (recordJailName, at the node's Ready): recorded at the start, a
// name the plane then refused would hold the host to itself, and setting the name back
// to the one its microVMs run as would be refused here in turn. Asked before
// holdJailRoot records a base, so a refusal here leaves both records as they were.
func checkJailName(stateDir, base, deployment, name string) error {
	if name == "" {
		return errors.New("billet: this node has no name, so whose its microVMs are cannot be told")
	}

	path := filepath.Join(stateDir, jailNameFile)

	raw, err := regularfile.ReadFile(path, 4096, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		// NO RECORD: this node has not been accepted under any name since it began
		// keeping one, and the plane is what holds it to its microVMs' name.
		return nil
	case err != nil:
		return fmt.Errorf("billet: read which node name this host's microVMs run as (%s): %w", path, err)
	}

	var rec jailNameRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Schema != jailNameSchema || rec.Node == "" {
		return fmt.Errorf("billet: %s is not a record of the node name this host's microVMs run as, so "+
			"whether any still run as another name cannot be told; remove it only once none does", path)
	}

	if rec.Node == name {
		return nil
	}

	base = filepath.Clean(base)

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

	return nil
}

// recordJailName records the name a Firecracker node runs as, once the plane has
// accepted what its host lists under that name (checkJailName).
func recordJailName(stateDir, name string) error {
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

// jailNameReady is the node's Ready: ready, and on a Firecracker node first the name it
// runs as recorded, since Ready is called once, after the first registration whose
// recovery the plane accepted. A record that cannot be written is said and costs
// nothing: the plane still holds the host to its microVMs' name, and the next start
// checks against the record as it was.
func jailNameReady(cfg *config.Config, ready func()) func() {
	return func() {
		if cfg.Node != nil && cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.Firecracker != nil {
			if err := recordJailName(cfg.Node.StateDir, cfg.Node.Name); err != nil {
				slog.Default().Warn("could not record the node name this host's microVMs run as; a later "+
					"start under another name is held by the control plane alone", "node", cfg.Node.Name,
					"error", err)
			}
		}

		if ready != nil {
			ready()
		}
	}
}
