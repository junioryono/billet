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
// name of the recorded origin it reads unchanged blocks from.
type Volume struct {
	Name   string `json:"name"`
	ID     uint32 `json:"id"`
	Origin string `json:"origin"`
	// LostWrites marks a volume that was on the pool while it was out of space, so
	// its guest's writes may have failed where the guest never saw them. It stays
	// until the volume is forgotten, whatever the pool does next (ADR-033).
	LostWrites bool `json:"lost_writes,omitempty"`
	// Discarded marks a volume no guest uses any more, moved out of use by its
	// discard and kept until the purge removes it from the pool, as a store's trash
	// keeps a clone: a discard runs no storage work on the node's command path (#223,
	// #707), and a volume whose pool cannot be used waits for it.
	Discarded bool `json:"discarded,omitempty"`
}

// Origin is one external origin the node made: its name, never a device (a device
// number goes to the next map once its own goes), and the generation it holds.
type Origin struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
}

// maxThinID is the largest thin id dm-thin accepts: a device id is 24 bits.
const maxThinID = 1<<24 - 1

// registryFileState is the file as read, its members required.
type registryFileState struct {
	NextID  *uint32   `json:"next_id"`
	Volumes *[]Volume `json:"volumes"`
	Origins *[]Origin `json:"origins"`
}

// registryState is the file's contents.
type registryState struct {
	// NextID is the next thin id to hand out. Ids are never reused, so a volume a
	// crash left half-made can never be mistaken for a later one.
	NextID  uint32   `json:"next_id"`
	Volumes []Volume `json:"volumes"`
	// Origins are the origins volumes may read, one per generation; every volume
	// names one of them.
	Origins []Origin `json:"origins"`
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

	// EVERY MEMBER REQUIRED: `{}` or `null` over a registry with volumes in it would
	// otherwise read as an empty one, reclaim nothing and hand ids out again.
	var file registryFileState
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("thinpool: the volume registry %s is not readable: %w",
			filepath.Join(dir, registryFile), err)
	}

	if file.NextID == nil || file.Volumes == nil || file.Origins == nil || *file.NextID == 0 ||
		*file.NextID > maxThinID+1 {
		return nil, fmt.Errorf("thinpool: the volume registry %s names no usable next thin id, volume list or "+
			"origin list", filepath.Join(dir, registryFile))
	}

	r.state = registryState{NextID: *file.NextID, Volumes: *file.Volumes, Origins: *file.Origins}
	if err := r.state.check(); err != nil {
		return nil, fmt.Errorf("thinpool: the volume registry %s: %w", filepath.Join(dir, registryFile), err)
	}

	return r, nil
}

// check refuses a state billet would not have written: an id at or past the next,
// a name or generation recorded twice, or a volume over an origin not recorded.
func (s registryState) check() error {
	origins := map[string]bool{}
	generations := map[string]bool{}

	for _, o := range s.Origins {
		if o.Name == "" || o.Generation == "" || origins[o.Name] || generations[o.Generation] {
			return fmt.Errorf("origin %q of %q is unnamed or recorded twice", o.Name, o.Generation)
		}

		origins[o.Name] = true
		generations[o.Generation] = true
	}

	names := map[string]bool{}
	ids := map[uint32]bool{}

	for _, v := range s.Volumes {
		switch {
		case v.ID == 0 || v.ID >= s.NextID:
			return fmt.Errorf("thin id %d is no id the registry handed out (next %d)", v.ID, s.NextID)
		case names[v.Name] || ids[v.ID]:
			return fmt.Errorf("volume %s or thin id %d is recorded twice", v.Name, v.ID)
		case !origins[v.Origin]:
			return fmt.Errorf("volume %s reads %s, which is no recorded origin", v.Name, v.Origin)
		}

		names[v.Name] = true
		ids[v.ID] = true
	}

	return nil
}

// RecordOrigin records an origin of generation, after it is made. Recording one
// already recorded is done; a generation recorded under another name, or a name
// under another generation, is refused.
func (r *Registry) RecordOrigin(name, generation string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, o := range r.state.Origins {
		switch {
		case o.Name == name && o.Generation == generation:
			return nil
		case o.Name == name || o.Generation == generation:
			return fmt.Errorf("thinpool: origin %s of %s is already recorded as %s of %s", name, generation,
				o.Name, o.Generation)
		}
	}

	next := r.state
	next.Origins = append(append([]Origin(nil), r.state.Origins...), Origin{Name: name, Generation: generation})

	if err := r.write(next); err != nil {
		return err
	}

	r.state = next

	return nil
}

// OriginFor returns the recorded origin of generation.
func (r *Registry) OriginFor(generation string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, o := range r.state.Origins {
		if o.Generation == generation {
			return o.Name, true
		}
	}

	return "", false
}

// ForgetOrigin removes an origin's record, after it is released. One a volume still
// reads is refused; one not recorded is done.
func (r *Registry) ForgetOrigin(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, v := range r.state.Volumes {
		if v.Origin == name {
			return fmt.Errorf("thinpool: origin %s is still read by volume %s", name, v.Name)
		}
	}

	next := r.state
	next.Origins = nil
	found := false

	for _, o := range r.state.Origins {
		if o.Name == name {
			found = true

			continue
		}

		next.Origins = append(next.Origins, o)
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

// MarkLostWrites marks every recorded volume as having been on the pool while it was
// out of space, durably, and answers how many were not marked before.
func (r *Registry) MarkLostWrites() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := r.state
	next.Volumes = append([]Volume(nil), r.state.Volumes...)
	marked := 0

	for i := range next.Volumes {
		if !next.Volumes[i].LostWrites {
			next.Volumes[i].LostWrites = true
			marked++
		}
	}

	// MARKS ALREADY READ ARE FLUSHED AGAIN: a process that died between the
	// registry's rename and its directory's flush left marks a power loss could take.
	if marked == 0 {
		if len(next.Volumes) > 0 {
			if err := (durablefile.Installer{}).SyncDirectory(r.dir); err != nil {
				return 0, fmt.Errorf("thinpool: flush the volume registry's directory: %w", err)
			}
		}

		return 0, nil
	}

	if err := r.write(next); err != nil {
		return 0, err
	}

	r.state = next

	return marked, nil
}

// MarkDiscarded marks name's volume discarded, durably. A volume not recorded, or
// already marked, is done.
func (r *Registry) MarkDiscarded(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := r.state
	next.Volumes = append([]Volume(nil), r.state.Volumes...)

	for i := range next.Volumes {
		if next.Volumes[i].Name != name {
			continue
		}

		if next.Volumes[i].Discarded {
			return nil
		}

		next.Volumes[i].Discarded = true

		if err := r.write(next); err != nil {
			return err
		}

		r.state = next

		return nil
	}

	return nil
}

// Sync flushes the registry's directory, so an absence a reader saw is durable before
// anything is done on it: a process that died between the registry's rename and its
// directory's flush left a removal a power loss could still undo.
func (r *Registry) Sync() error {
	if err := (durablefile.Installer{}).SyncDirectory(r.dir); err != nil {
		return fmt.Errorf("thinpool: flush the volume registry's directory: %w", err)
	}

	return nil
}

// Origins lists every recorded origin, by name.
func (r *Registry) Origins() []Origin {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := append([]Origin(nil), r.state.Origins...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	return out
}

// Reserve records a new volume named name over the recorded origin origin and returns
// its thin id, before the volume is made. A name already recorded returns its id
// unchanged, so a launch retried after a crash makes the same volume rather than a
// second one.
func (r *Registry) Reserve(name, origin string) (Volume, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	recorded := false
	for _, o := range r.state.Origins {
		recorded = recorded || o.Name == origin
	}

	if !recorded {
		return Volume{}, fmt.Errorf("thinpool: %s would read %s, which is no recorded origin", name, origin)
	}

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

	next := registryState{NextID: r.state.NextID, Origins: r.state.Origins}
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

	if state.Origins == nil {
		state.Origins = []Origin{}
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
