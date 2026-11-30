package ceph

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
// RANDOM, SO A NAME IS NEVER MADE AGAIN. An interrupted trash move is finished by
// moving the name again, which is safe only for a name nothing can make again
// meanwhile (resumeTrashMove), and a released origin is not recreated under its
// name: the next one of the same generation gets a name of its own.
var originName = regexp.MustCompile(`^billet-origin-[0-9a-f]{16}-[0-9a-f]{24}$`)

// originPrefixShape is what OriginPrefixFor answers.
var originPrefixShape = regexp.MustCompile(`^billet-origin-[0-9a-f]{16}-$`)

// originGenerationKey is the image metadata an origin carries naming the
// generation it was cloned from, written image@snapshot.
//
// THE CLONE'S PARENT DOES NOT SAY IT ONCE THE GENERATION IS REAPED: `snap rm` of a
// snapshot a clone still reads moves it to the trash namespace under a new name,
// and the clone's parent then names that one (measured on Ceph 20.2.0,
// 2026-11-30: snapshot `g1` became `ae829724-…`, namespace `trash (user g1)`).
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

// NewOriginName is a name no origin has had, under prefix (OriginPrefixFor).
func NewOriginName(prefix string) (string, error) {
	if !originPrefixShape.MatchString(prefix) {
		return "", fmt.Errorf("ceph: %s is not an origin prefix", bounded(prefix))
	}

	suffix := make([]byte, 12)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("ceph: draw an origin name: %w", err)
	}

	return prefix + hex.EncodeToString(suffix), nil
}

// EnsureOrigin makes the origin clone name of generation (image@snapshot, in the
// image pool) if the cache pool does not hold it, maps it read-only on this host if
// this host does not already, and answers the device and the image's size in bytes.
//
// ONE CALLER AT A TIME PER NAME, which the caller provides. Mapping is not
// idempotent (a second read-only map of an image gives it a second device,
// measured on Ceph 20.2.0, 2026-11-30), so this reads the kernel's table first and
// two callers reading it together would each map.
//
// THE DEVICE ANSWERED IS PROVED THIS GENERATION'S ORIGIN, by the image's id. The
// generation is proved of the image the name resolves to (its record, or for a
// clone a crash left unrecorded, its parent still naming the generation's own
// snapshot), read between two reads of that image's id, and the device is proved
// to map that id, read-only and the head, from the kernel's own record of it.
// A name alone proves neither: a mapped image renamed keeps its old name in the
// kernel's table and sysfs (measured, Ceph 20.2.0 and kernel 7.0, 2026-11-30), so
// the name can resolve to another image while the table still names the device.
//
// A CLONE THIS CALL MADE IS REMOVED if anything after it fails. One it found is
// left, for the caller's reclaim (Origins), which knows whether a volume reads it.
func (c *Client) EnsureOrigin(ctx context.Context, generation, name string) (string, int64, error) {
	if !snapshotSpec.MatchString(generation) {
		return "", 0, fmt.Errorf("ceph: %s is not a generation, written image@snapshot", bounded(generation))
	}

	if err := checkOriginName(name); err != nil {
		return "", 0, err
	}

	row, mapped, err := c.originRow(ctx, name)
	if err != nil {
		return "", 0, err
	}

	created := false
	if !mapped {
		if created, err = c.provideOrigin(ctx, generation, name); err != nil {
			return "", 0, c.abandonOrigin(ctx, name, created, err)
		}
	}

	id, size, err := c.provenOrigin(ctx, generation, name)
	if err != nil {
		return "", 0, c.abandonOrigin(ctx, name, created, err)
	}

	if mapped {
		if err := c.checkMapping(row, id); err != nil {
			return "", 0, err
		}

		return row.Device, size, nil
	}

	device, err := c.mapOrigin(ctx, name)
	if err != nil {
		return "", 0, c.abandonOrigin(ctx, name, created, err)
	}

	row, mapped, err = c.originRow(ctx, name)
	switch {
	case err != nil:
	case !mapped || row.Device != device:
		err = fmt.Errorf("ceph: %s mapped the origin %s at %s and the kernel's table does not say so", c.bin, name,
			bounded(device))
	default:
		err = c.checkMapping(row, id)
	}

	if err != nil {
		return "", 0, c.abandonOrigin(ctx, name, created, errors.Join(err, c.unmapOrigin(ctx, name)))
	}

	return device, size, nil
}

// ReleaseOrigin unmaps every mapping of an origin on this host and moves it to the
// trash. Idempotent, as DiscardRoot is.
//
// THE KERNEL REFUSES IT WHILE A THIN VOLUME READS THE ORIGIN: unmapping a device
// dm-thin holds as an external origin answers EBUSY (measured on kernel 7.0 with
// Ceph 20.2.0, 2026-11-30), so a release that races a volume fails rather than
// taking the origin from under a running guest. That holds only if every mapping is
// asked, so a table that cannot say whose a row is refuses the release rather than
// moving a mapped origin to the trash.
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

	return mappedDevice{}, false, fmt.Errorf("ceph: origin %s is mapped here as %s; billet maps an origin's head once, and "+
		"which mapping its volumes read cannot be told", name, strings.Join(devices, ", "))
}

// unmapOrigin unmaps every mapping of the origin this host has, by device.
func (c *Client) unmapOrigin(ctx context.Context, name string) error {
	rows, err := c.originRows(ctx, name)
	if err != nil {
		return err
	}

	for _, row := range rows {
		if err := c.unmapDevice(ctx, row.Device, name); err != nil {
			return err
		}
	}

	return nil
}

// provideOrigin clones generation as name unless the cache pool already lists it,
// and reports whether it made it.
func (c *Client) provideOrigin(ctx context.Context, generation, name string) (bool, error) {
	spec := c.cfg.CachePool + "/" + name

	exists, err := c.imageExists(ctx, spec)
	if err != nil || exists {
		return false, err
	}

	src := c.cfg.ImagePool + "/" + generation
	if _, err := c.rbdCmd(ctx, false, "clone", src, spec); err != nil {
		if isNoSuchFile(err) {
			return false, fmt.Errorf("%w: %s could not be cloned as client.%s: %w", ErrNoSuchImage, src,
				c.cfg.User, err)
		}

		// A CLONE CUT SHORT CAN HAVE BEEN MADE, so the caller removes the name.
		return true, fmt.Errorf("ceph: clone %s to the origin %s as client.%s: %w", src, spec, c.cfg.User, err)
	}

	return true, c.metaSet(ctx, spec, originGenerationKey, generation)
}

// abandonOrigin removes an origin this call made, after whatever this host maps of
// it, and answers cause with whatever that removal could not do.
func (c *Client) abandonOrigin(ctx context.Context, name string, created bool, cause error) error {
	if !created {
		return cause
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
	defer cancel()

	if err := c.ReleaseOrigin(cleanupCtx, name); err != nil {
		return errors.Join(cause, fmt.Errorf("ceph: and the origin %s this made could not be removed, so it "+
			"holds pool space until the node reclaims it: %w", name, err))
	}

	return cause
}

// originInfo is the part of `rbd info --format json` an origin is judged on.
type originInfo struct {
	ID     string       `json:"id"`
	Size   int64        `json:"size"`
	Parent *imageParent `json:"parent"`
}

// imageParent is an image's parent as `rbd info` names it.
type imageParent struct {
	Pool      string `json:"pool"`
	Namespace string `json:"pool_namespace"`
	Image     string `json:"image"`
	Snapshot  string `json:"snapshot"`
}

// provenOrigin proves the image name resolves to is generation's origin, and
// answers its id and size: the generation is read between two reads of the
// image's id, so an image renamed or replaced meanwhile is refused.
func (c *Client) provenOrigin(ctx context.Context, generation, name string) (string, int64, error) {
	spec := c.cfg.CachePool + "/" + name

	before, err := c.originInfo(ctx, spec)
	if err != nil {
		return "", 0, err
	}

	recorded, ok, err := c.metaGet(ctx, spec, originGenerationKey)
	if err != nil {
		return "", 0, err
	}

	switch {
	case ok && recorded != generation:
		return "", 0, fmt.Errorf("ceph: origin %s was cloned from %s, not %s", name, bounded(recorded),
			bounded(generation))
	case !ok:
		// A CLONE WHOSE METADATA A CRASH KEPT FROM BEING WRITTEN is adopted only while
		// its parent still names the generation's own snapshot, which a reap renames.
		image, snapshot, _ := strings.Cut(generation, "@")
		parent := before.Parent
		if parent == nil || parent.Pool != c.cfg.ImagePool || parent.Namespace != "" || parent.Image != image ||
			parent.Snapshot != snapshot {
			return "", 0, fmt.Errorf("ceph: origin %s records no generation and its parent is %+v, so it is "+
				"not proved to be %s", name, parent, bounded(generation))
		}

		if err := c.metaSet(ctx, spec, originGenerationKey, generation); err != nil {
			return "", 0, err
		}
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

// originInfo reads an origin's id, size and parent.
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

// checkMapping proves a row of the kernel's table maps image id's head, read-only,
// in the cache pool's default namespace, from the kernel's own record of the device.
func (c *Client) checkMapping(row mappedDevice, id string) error {
	if strings.Trim(row.ID, "0123456789") != "" || row.Device != "/dev/rbd"+row.ID {
		return fmt.Errorf("ceph: the kernel's table maps the origin at %s as device %s, which billet cannot "+
			"read the record of", bounded(row.Device), bounded(row.ID))
	}

	root := c.sysfs
	if root == "" {
		root = "/sys"
	}

	device := filepath.Join(root, "bus", "rbd", "devices", row.ID)
	want := map[string]string{
		filepath.Join(device, "image_id"):                         id,
		filepath.Join(device, "pool"):                             c.cfg.CachePool,
		filepath.Join(device, "pool_ns"):                          "",
		filepath.Join(device, "current_snap"):                     "-",
		filepath.Join(root, "class", "block", "rbd"+row.ID, "ro"): "1",
	}

	for path, value := range want {
		got, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("ceph: read the kernel's record of %s: %w", row.Device, err)
		}

		if strings.TrimSpace(string(got)) != value {
			return fmt.Errorf("ceph: the kernel says %s's %s is %q, not %q, so it is not this origin mapped "+
				"read-only", row.Device, filepath.Base(path), bounded(strings.TrimSpace(string(got))), value)
		}
	}

	return nil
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

	if unmapErr := c.unmapOrigin(cleanupCtx, name); unmapErr != nil {
		return "", errors.Join(err, fmt.Errorf("ceph: and what the map may have left of %s is still "+
			"mapped here: %w", spec, unmapErr))
	}

	return "", err
}

// checkOriginName refuses a name that is not an origin's.
func checkOriginName(name string) error {
	if !originName.MatchString(name) {
		return fmt.Errorf("ceph: %s is not an origin's name (%s, sixteen and twenty-four hex characters)",
			bounded(name), OriginPrefix)
	}

	return nil
}
