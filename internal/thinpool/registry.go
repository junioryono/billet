package thinpool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// registryFile is the registry's name under its directory, and discardedFile the
// record of its volumes' discards beside it.
const (
	registryFile     = "thin-volumes.json"
	discardedFile    = "thin-discarded.json"
	originStoresFile = "thin-origin-stores.json"
)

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
	//
	// KEPT IN A FILE OF ITS OWN, BY THIN ID (discardedFile), never in this one: a
	// node binary from before it, running beside this one in a handover or after a
	// rollback, rewrites this file whole from what it decoded and would drop a field
	// it does not know, leaving a volume no jail names and no purge removes.
	Discarded bool `json:"-"`
}

// recordLimit bounds what the registry reads of each of its files: a file larger is
// refused, never cut.
const recordLimit = 1 << 26

// discardedState is the record of discards: the thin ids discarded and not yet
// forgotten. An id whose volume is forgotten is dropped at the next write; ids are
// never reused, so one left by a crash marks nothing else.
type discardedState struct {
	IDs *[]uint32 `json:"ids"`
}

// Origin is one external origin the node made: its name, never a device (a device
// number goes to the next map once its own goes), and the generation it holds.
type Origin struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
	// Store is the store the origin was made in, by its id: a node configured since
	// with another releases it there only. Empty for one recorded before stores were.
	// KEPT IN A FILE OF ITS OWN (originStoresFile), as the discards are, so a node
	// binary from before it that rewrites this file whole drops none.
	Store string `json:"-"`
}

// originStoresState is the record of the stores origins were made in, by origin name.
type originStoresState struct {
	Stores *map[string]string `json:"stores"`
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

	mu        sync.Mutex
	state     registryState
	discarded map[uint32]bool
	// stores is the store each origin was made in, by name.
	stores map[string]string
}

// OpenRegistry reads the registry under dir, or starts an empty one if it has
// never been written. A file that cannot be read or parsed is an error: an empty
// registry over a pool with volumes in it would reclaim nothing and reuse ids.
func OpenRegistry(dir string) (*Registry, error) {
	r := &Registry{dir: dir, state: registryState{NextID: 1}, discarded: map[uint32]bool{}, stores: map[string]string{}}

	if err := r.readDiscarded(); err != nil {
		return nil, err
	}

	if err := r.readOriginStores(); err != nil {
		return nil, err
	}

	// BOUNDED, AND NO LINK FOLLOWED, as its records beside it are.
	data, err := regularfile.ReadFile(filepath.Join(dir, registryFile), recordLimit, regularfile.Options{NoFollow: true})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// MARKS WITH NO REGISTRY are of ids it handed out, and a registry started
		// again would hand them out again, marked.
		if len(r.discarded) > 0 {
			return nil, fmt.Errorf("thinpool: %s marks discarded volumes and there is no volume registry beside it",
				filepath.Join(dir, discardedFile))
		}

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

	// A MARK OF AN ID THE REGISTRY HAS NOT HANDED OUT is one from a registry restored
	// from before it, which would mark the next volume given that id.
	for id := range r.discarded {
		if id >= r.state.NextID {
			return nil, fmt.Errorf("thinpool: %s marks thin id %d, which the volume registry has not handed out "+
				"(next %d)", filepath.Join(dir, discardedFile), id, r.state.NextID)
		}
	}

	return r, nil
}

// readDiscarded reads the record of discards: none written is none, and one that
// cannot be read is an error, never none, since a volume it marks would otherwise be
// kept as a guest's.
func (r *Registry) readDiscarded() error {
	// BOUNDED, AND NO LINK FOLLOWED: a link to nothing is never an absent record, and
	// a FIFO never holds the volumes' lock.
	data, err := regularfile.ReadFile(filepath.Join(r.dir, discardedFile), recordLimit,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: read the record of discarded volumes: %w", err)
	}

	var file discardedState
	if err := json.Unmarshal(data, &file); err != nil || file.IDs == nil {
		return fmt.Errorf("thinpool: the record of discarded volumes %s is not readable", filepath.Join(r.dir,
			discardedFile))
	}

	for _, id := range *file.IDs {
		if id == 0 || id > maxThinID {
			return fmt.Errorf("thinpool: the record of discarded volumes names thin id %d, which is no id", id)
		}

		r.discarded[id] = true
	}

	return nil
}

// readOriginStores reads the record of the stores origins were made in: none written is
// none, and one that cannot be read is an error, never none.
func (r *Registry) readOriginStores() error {
	data, err := regularfile.ReadFile(filepath.Join(r.dir, originStoresFile), recordLimit,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: read the record of origins' stores: %w", err)
	}

	var file originStoresState
	if err := json.Unmarshal(data, &file); err != nil || file.Stores == nil {
		return fmt.Errorf("thinpool: the record of origins' stores %s is not readable", filepath.Join(r.dir,
			originStoresFile))
	}

	for name, store := range *file.Stores {
		if name == "" || store == "" {
			return fmt.Errorf("thinpool: the record of origins' stores names %q in %q", name, store)
		}

		r.stores[name] = store
	}

	return nil
}

// writeOriginStores installs the stores of the origins recorded, and of name, durably;
// a store of an origin no longer recorded is dropped. The caller holds r.mu.
func (r *Registry) writeOriginStores(name, store string) (map[string]string, error) {
	next := map[string]string{}

	for _, o := range r.state.Origins {
		if s := r.stores[o.Name]; s != "" {
			next[o.Name] = s
		}
	}

	next[name] = store

	data, err := json.MarshalIndent(originStoresState{Stores: &next}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("thinpool: encode the record of origins' stores: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(r.dir, originStoresFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return nil, fmt.Errorf("thinpool: write the record of origins' stores: %w", err)
	}

	return next, nil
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

// RecordOrigin records an origin of generation, after it is made, in no store named.
func (r *Registry) RecordOrigin(name, generation string) error {
	return r.RecordOriginIn(name, generation, "")
}

// RecordOriginIn records an origin of generation made in store, after it is made.
// Recording one already recorded is done; a generation recorded under another name,
// or a name under another generation, is refused.
func (r *Registry) RecordOriginIn(name, generation, store string) error {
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

	// THE STORE FIRST: a crash before the origin is recorded leaves a store of an
	// origin not recorded, dropped at the next write; the other order would leave an
	// origin recorded in no store, released wherever the node is configured.
	if store != "" {
		stores, err := r.writeOriginStores(name, store)
		if err != nil {
			return err
		}

		r.stores = stores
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

// MarkDiscarded marks name's volume discarded, durably. A volume not recorded is
// done; one already marked has its mark flushed again, since a process that died
// between the record's rename and its directory's flush left a mark a power loss
// could take after the jail it let go of was gone.
func (r *Registry) MarkDiscarded(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var (
		id    uint32
		found bool
	)

	for _, v := range r.state.Volumes {
		if v.Name == name {
			id, found = v.ID, true
		}
	}

	if !found {
		return nil
	}

	if r.discarded[id] {
		if err := (durablefile.Installer{}).SyncDirectory(r.dir); err != nil {
			return fmt.Errorf("thinpool: flush the record of discarded volumes: %w", err)
		}

		return nil
	}

	// ONLY THE IDS OF VOLUMES STILL RECORDED ARE KEPT, this one among them.
	next := map[uint32]bool{id: true}
	ids := []uint32{}

	for _, v := range r.state.Volumes {
		if v.ID == id || r.discarded[v.ID] {
			next[v.ID] = true
			ids = append(ids, v.ID)
		}
	}

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	data, err := json.MarshalIndent(discardedState{IDs: &ids}, "", "  ")
	if err != nil {
		return fmt.Errorf("thinpool: encode the record of discarded volumes: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(r.dir, discardedFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("thinpool: write the record of discarded volumes: %w", err)
	}

	r.discarded = next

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
	for i := range out {
		out[i].Store = r.stores[out[i].Name]
	}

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
			v.Discarded = r.discarded[v.ID]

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
	for i := range out {
		out[i].Discarded = r.discarded[out[i].ID]
	}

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
