package thinpool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
)

// registryFile is the registry's name under its directory.
const registryFile = "thin-volumes.json"

// Volume is one thin volume the node made: its device name, its thin id, and the
// origin it reads unchanged blocks from.
type Volume struct {
	Name   string `json:"name"`
	ID     uint32 `json:"id"`
	Origin string `json:"origin"`
}

// maxThinID is the largest thin id dm-thin accepts: a device id is 24 bits.
const maxThinID = 1<<24 - 1

// registryFileState is the file as read, its members required.
type registryFileState struct {
	NextID  *uint32   `json:"next_id"`
	Volumes *[]Volume `json:"volumes"`
}

// registryState is the file's contents.
type registryState struct {
	// NextID is the next thin id to hand out. Ids are never reused, so a volume a
	// crash left half-made can never be mistaken for a later one.
	NextID  uint32   `json:"next_id"`
	Volumes []Volume `json:"volumes"`
}

// Registry is the node's durable record of its thin volumes, under node.state_dir.
//
// RECORDED BEFORE THE VOLUME IS MADE and forgotten only after it is removed, so a
// node that restarts finds every volume a guest might still use or that nobody
// does, and a crash between the two leaves a record of something that may not exist
// rather than a volume nothing names (ADR-033).
type Registry struct {
	dir string

	mu    sync.Mutex
	state registryState
}

// OpenRegistry reads the registry under dir, or starts an empty one if it has
// never been written. A file that cannot be read or parsed is an error: an empty
// registry over a pool with volumes in it would reclaim nothing and reuse ids.
func OpenRegistry(dir string) (*Registry, error) {
	r := &Registry{dir: dir, state: registryState{NextID: 1}}

	data, err := os.ReadFile(filepath.Join(dir, registryFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return r, nil
	case err != nil:
		return nil, fmt.Errorf("thinpool: read the volume registry: %w", err)
	}

	// BOTH MEMBERS REQUIRED: `{}` or `null` over a registry with volumes in it would
	// otherwise read as an empty one, reclaim nothing and hand ids out again.
	var file registryFileState
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("thinpool: the volume registry %s is not readable: %w",
			filepath.Join(dir, registryFile), err)
	}

	if file.NextID == nil || file.Volumes == nil || *file.NextID == 0 || *file.NextID > maxThinID+1 {
		return nil, fmt.Errorf("thinpool: the volume registry %s names no usable next thin id or volume list",
			filepath.Join(dir, registryFile))
	}

	r.state = registryState{NextID: *file.NextID, Volumes: *file.Volumes}

	for _, v := range r.state.Volumes {
		if v.ID >= r.state.NextID {
			return nil, fmt.Errorf("thinpool: the volume registry names thin id %d at or past its next id %d",
				v.ID, r.state.NextID)
		}
	}

	return r, nil
}

// Reserve records a new volume named name over origin and returns its thin id, before
// the volume is made. A name already recorded returns its id unchanged, so a launch
// retried after a crash makes the same volume rather than a second one.
func (r *Registry) Reserve(name, origin string) (Volume, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, v := range r.state.Volumes {
		if v.Name == name {
			if v.Origin != origin {
				return Volume{}, fmt.Errorf("thinpool: %s is recorded over %s, not %s", name, v.Origin, origin)
			}

			// THE DIRECTORY FLUSHED AGAIN before a retry may make the volume: a process
			// that died between the registry's rename and its directory's flush left a
			// record a power loss could still take.
			if err := (durablefile.Installer{}).SyncDirectory(r.dir); err != nil {
				return Volume{}, fmt.Errorf("thinpool: flush the volume registry's directory: %w", err)
			}

			return v, nil
		}
	}

	if r.state.NextID > maxThinID {
		return Volume{}, errors.New("thinpool: the pool has handed out every thin id dm-thin accepts")
	}

	next := r.state
	v := Volume{Name: name, ID: next.NextID, Origin: origin}
	next.Volumes = append(append([]Volume(nil), next.Volumes...), v)
	next.NextID++

	if err := r.write(next); err != nil {
		return Volume{}, err
	}

	r.state = next

	return v, nil
}

// Forget removes name's record, after its volume is removed. A name not recorded is
// done.
func (r *Registry) Forget(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := registryState{NextID: r.state.NextID}
	found := false

	for _, v := range r.state.Volumes {
		if v.Name == name {
			found = true

			continue
		}

		next.Volumes = append(next.Volumes, v)
	}

	if !found {
		return nil
	}

	if err := r.write(next); err != nil {
		return err
	}

	r.state = next

	return nil
}

// Lookup returns name's record.
func (r *Registry) Lookup(name string) (Volume, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, v := range r.state.Volumes {
		if v.Name == name {
			return v, true
		}
	}

	return Volume{}, false
}

// Volumes lists every recorded volume, by name.
func (r *Registry) Volumes() []Volume {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := append([]Volume(nil), r.state.Volumes...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	return out
}

// write installs state durably, through the one fsync ordering.
func (r *Registry) write(state registryState) error {
	if state.Volumes == nil {
		state.Volumes = []Volume{}
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("thinpool: encode the volume registry: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(r.dir, registryFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("thinpool: write the volume registry: %w", err)
	}

	return nil
}
