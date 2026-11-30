package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// OriginPrefix begins the name of every origin clone (ADR-033): a node's read-only
// clone of one generation, the external origin of the thin volumes its root disks
// are made of. Beginning with "billet-" puts a released origin in the trash
// purge's scope and a mapped one among the root disks the kernel-mapping sweep
// keeps; it is no name the orphan report gives a cache volume, so that report keeps
// it.
const OriginPrefix = "billet-origin-"

// originGenerationKey is the image metadata an origin carries naming the
// generation it was cloned from, written image@snapshot.
//
// THE CLONE'S PARENT DOES NOT SAY IT ONCE THE GENERATION IS REAPED: `snap rm` of a
// snapshot a clone still reads moves it to the trash namespace under a new name,
// and the clone's parent then names that one (measured on Ceph 20.2.0,
// 2026-11-30: snapshot `g1` became `ae829724-…`, namespace `trash (user g1)`).
const originGenerationKey = "billet.origin.generation"

// EnsureOrigin makes the origin clone name of generation (image@snapshot, in the
// image pool) if the cache pool does not hold it, maps it read-only on this host if
// this host does not already, and answers the device and the image's size in bytes.
//
// ONE CALLER AT A TIME PER NAME, which the caller provides. Mapping is not
// idempotent (a second read-only map of an image gives it a second device,
// measured on Ceph 20.2.0, 2026-11-30), so this reads the kernel's table first and
// two callers reading it together would each map.
//
// AN EXISTING ORIGIN IS USED ONLY ON PROOF IT IS THIS GENERATION'S: its metadata
// names the generation, or, for a clone whose metadata a crash kept from being
// written, its parent still names the generation's own snapshot. Anything else is
// refused rather than booted from.
func (c *Client) EnsureOrigin(ctx context.Context, generation, name string) (string, int64, error) {
	if !snapshotSpec.MatchString(generation) {
		return "", 0, fmt.Errorf("ceph: %s is not a generation, written image@snapshot", bounded(generation))
	}

	if err := checkOriginName(name); err != nil {
		return "", 0, err
	}

	spec := c.cfg.CachePool + "/" + name

	device, err := c.originMapping(ctx, name)
	if err != nil {
		return "", 0, err
	}

	if device == "" {
		if err := c.provideOrigin(ctx, generation, name); err != nil {
			return "", 0, err
		}
	} else if err := c.checkOrigin(ctx, generation, name); err != nil {
		return "", 0, err
	}

	size, err := c.imageSize(ctx, spec)
	if err != nil {
		return "", 0, err
	}

	if device != "" {
		return device, size, nil
	}

	device, err = c.mapOrigin(ctx, name)
	if err != nil {
		return "", 0, err
	}

	return device, size, nil
}

// ReleaseOrigin unmaps every mapping of an origin on this host and moves it to the
// trash. Idempotent, as DiscardRoot is.
//
// THE KERNEL REFUSES IT WHILE A THIN VOLUME READS THE ORIGIN: unmapping a device
// dm-thin holds as an external origin answers EBUSY (measured on kernel 7.0 with
// Ceph 20.2.0, 2026-11-30), so a release that races a volume fails rather than
// taking the origin from under a running guest. unmapDevice retries busy briefly,
// for a VMM's exit, and then returns it.
func (c *Client) ReleaseOrigin(ctx context.Context, name string) error {
	if err := checkOriginName(name); err != nil {
		return err
	}

	devices, err := c.mappedDevices(ctx, name)
	if err != nil {
		return err
	}

	for _, device := range devices {
		if err := c.unmapDevice(ctx, device, name); err != nil {
			return err
		}
	}

	return c.removeClone(ctx, name)
}

// Origins lists the cache pool's origin clones whose names begin with prefix,
// which must itself begin with OriginPrefix. A listing that fails is an error,
// never an empty answer.
func (c *Client) Origins(ctx context.Context, prefix string) ([]string, error) {
	if !strings.HasPrefix(prefix, OriginPrefix) {
		return nil, fmt.Errorf("ceph: %s does not name origins, which begin %s", bounded(prefix), OriginPrefix)
	}

	names, err := c.cacheImages(ctx)
	if err != nil {
		return nil, err
	}

	var found []string

	for _, name := range names {
		if strings.HasPrefix(name, prefix) {
			found = append(found, name)
		}
	}

	return found, nil
}

// originMapping is the device this host maps an origin's head to, or "" when it
// maps none. A table that cannot be read, a row that does not say whose it is, or a
// head mapped more than once is an error.
func (c *Client) originMapping(ctx context.Context, name string) (string, error) {
	rows, incomplete, err := c.cacheMappings(ctx, name)
	if err != nil {
		return "", err
	}

	if incomplete {
		return "", fmt.Errorf("ceph: %s listed a mapped device without its pool and image, so whether "+
			"%s is mapped here cannot be told", c.bin, name)
	}

	var heads []string

	for _, row := range rows {
		switch {
		case row.Snap == "" || row.Device == "":
			return "", fmt.Errorf("ceph: %s listed %s without its snapshot and device", c.bin, name)
		case row.Snap == "-":
			heads = append(heads, row.Device)
		}
	}

	switch len(heads) {
	case 0:
		return "", nil
	case 1:
		return heads[0], nil
	}

	return "", fmt.Errorf("ceph: origin %s is mapped here %d times (%s); billet maps an origin once, "+
		"and which one its volumes read cannot be told", name, len(heads), strings.Join(heads, ", "))
}

// provideOrigin clones generation as name unless the cache pool already lists it,
// in which case it must prove to be generation's.
func (c *Client) provideOrigin(ctx context.Context, generation, name string) error {
	spec := c.cfg.CachePool + "/" + name

	exists, err := c.imageExists(ctx, spec)
	if err != nil {
		return err
	}

	if exists {
		return c.checkOrigin(ctx, generation, name)
	}

	src := c.cfg.ImagePool + "/" + generation
	if _, err := c.rbdCmd(ctx, false, "clone", src, spec); err != nil {
		if isNoSuchFile(err) {
			return fmt.Errorf("%w: %s could not be cloned as client.%s: %w", ErrNoSuchImage, src, c.cfg.User, err)
		}

		return fmt.Errorf("ceph: clone %s to the origin %s as client.%s: %w", src, spec, c.cfg.User, err)
	}

	return c.metaSet(ctx, spec, originGenerationKey, generation)
}

// checkOrigin proves an existing origin is generation's.
func (c *Client) checkOrigin(ctx context.Context, generation, name string) error {
	spec := c.cfg.CachePool + "/" + name

	recorded, ok, err := c.metaGet(ctx, spec, originGenerationKey)
	if err != nil {
		return err
	}

	if ok {
		if recorded != generation {
			return fmt.Errorf("ceph: origin %s was cloned from %s, not %s", name, bounded(recorded),
				bounded(generation))
		}

		return nil
	}

	// A CLONE WHOSE METADATA A CRASH KEPT FROM BEING WRITTEN is adopted only while
	// its parent still names the generation's own snapshot, which a reap would have
	// renamed.
	parent, err := c.parentOf(ctx, spec)
	if err != nil {
		return err
	}

	image, snapshot, _ := strings.Cut(generation, "@")
	if parent.Pool != c.cfg.ImagePool || parent.Namespace != "" || parent.Image != image ||
		parent.Snapshot != snapshot {
		return fmt.Errorf("ceph: origin %s records no generation and its parent is %s/%s@%s, so it is "+
			"not proved to be %s", name, parent.Pool, parent.Image, parent.Snapshot, bounded(generation))
	}

	return c.metaSet(ctx, spec, originGenerationKey, generation)
}

// imageParent is the part of `rbd info --format json`'s parent this reads.
type imageParent struct {
	Pool      string `json:"pool"`
	Namespace string `json:"pool_namespace"`
	Image     string `json:"image"`
	Snapshot  string `json:"snapshot"`
}

// parentOf reads an image's parent. An image with none is an error here: every
// origin is a clone.
func (c *Client) parentOf(ctx context.Context, spec string) (imageParent, error) {
	out, err := c.rbdCmd(ctx, true, "info", spec)
	if err != nil {
		return imageParent{}, fmt.Errorf("ceph: inspect %s: %w", spec, err)
	}

	var info struct {
		Parent *imageParent `json:"parent"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return imageParent{}, fmt.Errorf("ceph: %s did not describe %s as json; is it the rbd command?", c.bin, spec)
	}

	if info.Parent == nil {
		return imageParent{}, fmt.Errorf("ceph: %s has no parent, so it is no origin clone", spec)
	}

	return *info.Parent, nil
}

// imageSize is an image's size in bytes.
func (c *Client) imageSize(ctx context.Context, spec string) (int64, error) {
	out, err := c.rbdCmd(ctx, true, "info", spec)
	if err != nil {
		return 0, fmt.Errorf("ceph: inspect %s: %w", spec, err)
	}

	var info struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(out, &info); err != nil || info.Size <= 0 {
		return 0, fmt.Errorf("ceph: %s did not describe %s as json with a positive size; is it the rbd "+
			"command?", c.bin, spec)
	}

	return info.Size, nil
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

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
	defer cancel()

	if unmapErr := c.unmapAll(cleanupCtx, name); unmapErr != nil {
		return "", errors.Join(err, fmt.Errorf("ceph: and what the map may have left of %s is still "+
			"mapped here: %w", spec, unmapErr))
	}

	return "", err
}

// checkOriginName refuses a name that is not an origin's.
func checkOriginName(name string) error {
	if err := checkCloneName(name); err != nil {
		return err
	}

	if !strings.HasPrefix(name, OriginPrefix) || len(name) == len(OriginPrefix) {
		return fmt.Errorf("ceph: %s is not an origin's name, which begins %s", bounded(name), OriginPrefix)
	}

	return nil
}
