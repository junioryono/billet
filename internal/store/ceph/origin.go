package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// OriginPrefix begins the name of every origin clone (ADR-033): a node's read-only
// clone of one generation, the external origin of the thin volumes its root disks
// are made of. Beginning with "billet-" puts a released origin in the trash
// purge's scope and a mapped one among the root disks the kernel-mapping sweep
// keeps; it is no name the orphan report gives a cache volume, so that report keeps
// it.
const OriginPrefix = "billet-origin-"

// originName is an origin's whole name: OriginPrefix, sixteen hex characters naming
// the deployment and node (OriginPrefixFor), and twenty-four random ones.
//
// MADE ONCE. CreateOrigin draws the name and is the only thing that clones one, so
// no name is made again: the trash purge finishes an interrupted move by moving the
// name again (resumeTrashMove), which is safe only for a name nothing can make
// meanwhile.
var originName = regexp.MustCompile(`^billet-origin-[0-9a-f]{16}-[0-9a-f]{24}$`)

// originPrefixShape is what OriginPrefixFor answers.
var originPrefixShape = regexp.MustCompile(`^billet-origin-[0-9a-f]{16}-$`)

// originGenerationKey is the image metadata an origin carries naming the
// generation it was cloned from, written image@snapshot.
//
// THE CLONE'S PARENT DOES NOT SAY IT ONCE THE GENERATION IS REAPED: `snap rm` of a
// snapshot a clone still reads moves it to the trash namespace under a new name,
// and the clone's parent then names that one (measured on Ceph 20.2.0,
// 2026-11-30: snapshot `g1` became `ae829724-…`, namespace `trash (user g1)`). Only
// CreateOrigin writes it, right after the clone; an origin without it is never
// booted from, and the node reclaims it.
const originGenerationKey = "billet.origin.generation"

// OriginPrefixFor is the prefix of every origin one node of one deployment makes.
//
// THE DEPLOYMENT AND THE NODE, because a cache pool can be shared by several
// deployments, whose node names may coincide, and a node reclaims what its prefix
// lists.
func OriginPrefixFor(deployment, node string) string {
	sum := sha256.Sum256([]byte(deployment + "\x00" + node))

	return OriginPrefix + hex.EncodeToString(sum[:8]) + "-"
}

// CreateOrigin clones generation (image@snapshot, in the image pool) into the cache
// pool as a new origin under prefix (OriginPrefixFor), records the generation on
// it, and answers its name. A clone it may have made is removed if it fails.
func (c *Client) CreateOrigin(ctx context.Context, prefix, generation string) (string, error) {
	if !snapshotSpec.MatchString(generation) {
		return "", fmt.Errorf("ceph: %s is not a generation, written image@snapshot", bounded(generation))
	}

	if !originPrefixShape.MatchString(prefix) {
		return "", fmt.Errorf("ceph: %s is not an origin prefix", bounded(prefix))
	}

	suffix := make([]byte, 12)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("ceph: draw an origin name: %w", err)
	}

	name := prefix + hex.EncodeToString(suffix)
	spec := c.cfg.CachePool + "/" + name
	src := c.cfg.ImagePool + "/" + generation

	if _, err := c.rbdCmd(ctx, false, "clone", src, spec); err != nil {
		if isNoSuchFile(err) {
			return "", fmt.Errorf("%w: %s could not be cloned as client.%s: %w", ErrNoSuchImage, src, c.cfg.User, err)
		}

		// A CLONE CUT SHORT CAN HAVE BEEN MADE.
		return "", c.removeNewOrigin(ctx, name, fmt.Errorf("ceph: clone %s to the origin %s as client.%s: %w",
			src, spec, c.cfg.User, err))
	}

	if err := c.metaSet(ctx, spec, originGenerationKey, generation); err != nil {
		return "", c.removeNewOrigin(ctx, name, err)
	}

	return name, nil
}

// removeNewOrigin removes an origin CreateOrigin made, which nothing has mapped,
// and answers cause with whatever the removal could not do.
func (c *Client) removeNewOrigin(ctx context.Context, name string, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
	defer cancel()

	if err := c.removeClone(cleanupCtx, name); err != nil {
		return errors.Join(cause, fmt.Errorf("ceph: and the origin %s it may have made could not be removed, so "+
			"it holds pool space until the node reclaims it: %w", name, err))
	}

	return cause
}

// OriginDevice is an origin mapped read-only on this host and proved generation's,
// held open so the kernel will not unmap it, and its number cannot go to another
// image, until Close: the caller closes it once a thin volume holds the device.
type OriginDevice struct {
	// Path is the device, /dev/rbd<n>.
	Path string
	// Size is the origin's size in bytes.
	Size int64
	hold io.Closer
}

// Close lets the device go.
func (d *OriginDevice) Close() error {
	if d == nil || d.hold == nil {
		return nil
	}

	err := d.hold.Close()
	d.hold = nil

	return err
}

// MapOrigin maps an origin CreateOrigin made read-only on this host if this host
// does not already, proves it generation's, and answers it held open. It never
// clones: a name is made once.
//
// ONE CALL AT A TIME PER NAME, this or ReleaseOrigin, which the caller provides.
// Mapping is not idempotent (a second read-only map of an image gives it a second
// device, measured on Ceph 20.2.0, 2026-11-30), so this reads the kernel's table
// first and two callers reading it together would each map; and an unmap racing
// another unmap of the same origin can free its number for another image
// (unmapOrigin).
//
// THE DEVICE IS PROVED THIS GENERATION'S ORIGIN BY THE IMAGE'S ID. The name is
// resolved to an id, its record read, and the name resolved again to the same id;
// then the device is opened, which keeps the kernel from unmapping it and so its
// number from going to another image, and only then is the kernel's own record of
// the device read: that id, read-only, the head, in the cache pool's default
// namespace. A name alone proves nothing: a mapped image renamed keeps its old name
// in the kernel's table and sysfs (measured, Ceph 20.2.0 and kernel 7.0,
// 2026-11-30). A mapping this call made is undone if the proof fails.
func (c *Client) MapOrigin(ctx context.Context, generation, name string) (*OriginDevice, error) {
	if !snapshotSpec.MatchString(generation) {
		return nil, fmt.Errorf("ceph: %s is not a generation, written image@snapshot", bounded(generation))
	}

	if err := checkOriginName(name); err != nil {
		return nil, err
	}

	id, size, err := c.provenOrigin(ctx, generation, name)
	if err != nil {
		return nil, err
	}

	row, mapped, err := c.originRow(ctx, name)
	if err != nil {
		return nil, err
	}

	if !mapped {
		device, err := c.mapOrigin(ctx, name)
		if err != nil {
			return nil, err
		}

		if row, mapped, err = c.originRow(ctx, name); err == nil && (!mapped || row.Device != device) {
			err = fmt.Errorf("ceph: %s mapped the origin %s at %s and the kernel's table does not say so", c.bin,
				name, bounded(device))
		}

		if err != nil {
			return nil, c.undoOriginMap(ctx, name, nil, err)
		}

		held, err := c.holdOrigin(row, id, size)
		if err != nil {
			return nil, c.undoOriginMap(ctx, name, held, err)
		}

		return held, nil
	}

	held, err := c.holdOrigin(row, id, size)
	if err != nil {
		return nil, errors.Join(err, held.Close())
	}

	return held, nil
}

// holdOrigin opens a row's device and then proves, from the kernel's record of it,
// that it maps image id's head read-only in the cache pool. On a failed proof it
// answers the hold too, for the caller to close.
func (c *Client) holdOrigin(row mappedDevice, id string, size int64) (*OriginDevice, error) {
	if strings.Trim(row.ID, "0123456789") != "" || row.Device != "/dev/rbd"+row.ID {
		return nil, fmt.Errorf("ceph: the kernel's table maps the origin at %s as device %s, which billet cannot "+
			"read the record of", bounded(row.Device), bounded(row.ID))
	}

	open := c.openDevice
	if open == nil {
		open = func(path string) (io.Closer, error) { return os.Open(path) }
	}

	hold, err := open(row.Device)
	if err != nil {
		return nil, fmt.Errorf("ceph: hold the origin's device %s open: %w", row.Device, err)
	}

	held := &OriginDevice{Path: row.Device, Size: size, hold: hold}

	root := c.sysfs
	if root == "" {
		root = "/sys"
	}

	device := filepath.Join(root, "bus", "rbd", "devices", row.ID)
	for _, want := range []struct{ path, value string }{
		{filepath.Join(device, "image_id"), id},
		{filepath.Join(device, "pool"), c.cfg.CachePool},
		{filepath.Join(device, "pool_ns"), ""},
		{filepath.Join(device, "current_snap"), "-"},
		{filepath.Join(root, "class", "block", "rbd"+row.ID, "ro"), "1"},
	} {
		matches, err := sysfsHolds(want.path, want.value)
		if err != nil {
			return held, fmt.Errorf("ceph: read the kernel's record of %s: %w", row.Device, err)
		}

		if !matches {
			return held, fmt.Errorf("ceph: the kernel says %s's %s is not %q, so it is not this origin mapped "+
				"read-only", row.Device, filepath.Base(want.path), want.value)
		}
	}

	return held, nil
}

// sysfsHolds reports whether a kernel attribute reads exactly value and the newline
// the kernel ends it with. What it reads is compared and goes nowhere else.
func sysfsHolds(path, value string) (bool, error) {
	got, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}

	return bytes.Equal(got, []byte(value+"\n")), nil
}

// undoOriginMap lets a mapping this call made go, after closing its hold, and
// answers cause with whatever it could not undo. It runs on a context of its own,
// because the usual cause is the caller's.
func (c *Client) undoOriginMap(ctx context.Context, name string, held *OriginDevice, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
	defer cancel()

	if err := held.Close(); err != nil {
		cause = errors.Join(cause, err)
	}

	if err := c.unmapOrigin(cleanupCtx, name); err != nil {
		return errors.Join(cause, fmt.Errorf("ceph: and the mapping this made of %s is still here: %w", name, err))
	}

	return cause
}

// ReleaseOrigin unmaps every mapping of an origin on this host and moves it to the
// trash. Idempotent, as DiscardRoot is.
//
// THE KERNEL REFUSES IT WHILE A THIN VOLUME READS THE ORIGIN: unmapping a device
// dm-thin holds as an external origin answers EBUSY (measured on kernel 7.0 with
// Ceph 20.2.0, 2026-11-30), so a release that races a volume fails rather than
// taking the origin from under a running guest. That holds only if every mapping is
// asked, so a table that cannot say whose a row is refuses the release. One call at
// a time per name, with MapOrigin, as MapOrigin says.
func (c *Client) ReleaseOrigin(ctx context.Context, name string) error {
	if err := checkOriginName(name); err != nil {
		return err
	}

	if err := c.unmapOrigin(ctx, name); err != nil {
		return err
	}

	return c.removeClone(ctx, name)
}

// Origins lists the cache pool's origin clones under prefix (OriginPrefixFor). A
// listing that fails is an error, never an empty answer.
func (c *Client) Origins(ctx context.Context, prefix string) ([]string, error) {
	if !originPrefixShape.MatchString(prefix) {
		return nil, fmt.Errorf("ceph: %s is not an origin prefix", bounded(prefix))
	}

	names, err := c.cacheImages(ctx)
	if err != nil {
		return nil, err
	}

	var found []string

	for _, name := range names {
		if strings.HasPrefix(name, prefix) && originName.MatchString(name) {
			found = append(found, name)
		}
	}

	return found, nil
}

// originRows is every row of the kernel's table naming the origin, each saying
// whose it is and where. A table that cannot be read, or holds a row that does not
// say whose it is, is an error: it could be this origin's.
func (c *Client) originRows(ctx context.Context, name string) ([]mappedDevice, error) {
	rows, incomplete, err := c.cacheMappings(ctx, name)
	if err != nil {
		return nil, err
	}

	if incomplete {
		return nil, fmt.Errorf("ceph: %s listed a mapped device without its pool and image, so whether "+
			"%s is mapped here cannot be told", c.bin, name)
	}

	for _, row := range rows {
		if row.Snap == "" || row.Device == "" || row.ID == "" {
			return nil, fmt.Errorf("ceph: %s listed %s without its snapshot, device and id", c.bin, name)
		}
	}

	return rows, nil
}

// originRow is this host's one mapping of the origin's head, and whether it maps
// it at all. A snapshot of it mapped, or its head mapped more than once, is an
// error.
func (c *Client) originRow(ctx context.Context, name string) (mappedDevice, bool, error) {
	rows, err := c.originRows(ctx, name)
	if err != nil {
		return mappedDevice{}, false, err
	}

	switch {
	case len(rows) == 0:
		return mappedDevice{}, false, nil
	case len(rows) == 1 && rows[0].Snap == "-":
		return rows[0], true, nil
	}

	devices := make([]string, 0, len(rows))
	for _, row := range rows {
		devices = append(devices, row.Device+"@"+row.Snap)
	}

	return mappedDevice{}, false, fmt.Errorf("ceph: origin %s is mapped here as %s; billet maps an origin's head "+
		"once, and which mapping its volumes read cannot be told", name, strings.Join(devices, ", "))
}

// unmapOrigin unmaps every mapping of the origin this host has.
//
// BY THE IMAGE, NOT BY THE DEVICE: a number read from the table goes to the next
// map once its own mapping goes, and an unmap by number would then release another
// image. `rbd device unmap pool/name` releases one mapping, so it runs once per row.
//
// THE NAME IS RESOLVED TO A NUMBER INSIDE rbd TOO, and written to the kernel a
// moment later (Ceph 20.2.0, krbd.cc, read rather than reproduced), so a second
// unmap of the same origin between the two could free the number for another
// image. None runs: the caller serialises every call naming an origin, and nothing
// else in billet unmaps one (the kernel-mapping sweep keeps every mapped billet-*
// head).
func (c *Client) unmapOrigin(ctx context.Context, name string) error {
	rows, err := c.originRows(ctx, name)
	if err != nil {
		return err
	}

	spec := c.cfg.CachePool + "/" + name
	for _, row := range rows {
		target := spec
		if row.Snap != "-" {
			target = spec + "@" + row.Snap
		}

		if err := c.unmapDevice(ctx, target, name); err != nil {
			return err
		}
	}

	return nil
}

// originInfo is the part of `rbd info --format json` an origin is judged on.
type originInfo struct {
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

// provenOrigin proves the image name resolves to records generation, and answers
// its id and size. The record is read between two reads of the image's id, so an
// image renamed or replaced meanwhile is refused; an image without a record is
// refused too, since only CreateOrigin writes one.
func (c *Client) provenOrigin(ctx context.Context, generation, name string) (string, int64, error) {
	spec := c.cfg.CachePool + "/" + name

	before, err := c.originInfo(ctx, spec)
	if err != nil {
		return "", 0, err
	}

	recorded, ok, err := c.metaGet(ctx, spec, originGenerationKey)
	switch {
	case err != nil:
		return "", 0, err
	case !ok:
		return "", 0, fmt.Errorf("ceph: origin %s records no generation, so a crash kept CreateOrigin from "+
			"finishing it and nothing may boot from it", name)
	case recorded != generation:
		return "", 0, fmt.Errorf("ceph: origin %s was cloned from %s, not %s", name, bounded(recorded),
			bounded(generation))
	}

	after, err := c.originInfo(ctx, spec)
	if err != nil {
		return "", 0, err
	}

	if after.ID != before.ID {
		return "", 0, fmt.Errorf("ceph: %s named image %s and then %s while its generation was read", spec,
			before.ID, after.ID)
	}

	return before.ID, before.Size, nil
}

// originInfo reads an origin's id and size.
func (c *Client) originInfo(ctx context.Context, spec string) (originInfo, error) {
	out, err := c.rbdCmd(ctx, true, "info", spec)
	if err != nil {
		return originInfo{}, fmt.Errorf("ceph: inspect %s: %w", spec, err)
	}

	var info originInfo
	if err := json.Unmarshal(out, &info); err != nil || info.ID == "" || info.Size <= 0 {
		return originInfo{}, fmt.Errorf("ceph: %s did not describe %s as json with an id and a positive size; "+
			"is it the rbd command?", c.bin, spec)
	}

	return info, nil
}

// mapOrigin maps an origin read-only and answers the device. A map that fails can
// still have mapped (one cut short by its bound is finished by the kernel), so
// whatever this host maps of it is unmapped before the failure is returned.
func (c *Client) mapOrigin(ctx context.Context, name string) (string, error) {
	spec := c.cfg.CachePool + "/" + name

	out, err := c.rbdMap(ctx, spec, "--read-only")
	if err == nil {
		device := strings.TrimSpace(string(out))
		if strings.HasPrefix(device, "/dev/rbd") {
			return device, nil
		}

		err = fmt.Errorf("ceph: %s answered %s when asked to map %s, which is not a device path; is it "+
			"the rbd command?", c.bin, bounded(device), spec)
	} else {
		err = fmt.Errorf("ceph: map the origin %s read-only as client.%s: %w", spec, c.cfg.User, err)
	}

	return "", c.undoOriginMap(ctx, name, nil, err)
}

// checkOriginName refuses a name that is not an origin's.
func checkOriginName(name string) error {
	if !originName.MatchString(name) {
		return fmt.Errorf("ceph: %s is not an origin's name (%s, sixteen and twenty-four hex characters)",
			bounded(name), OriginPrefix)
	}

	return nil
}
