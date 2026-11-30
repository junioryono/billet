package ceph

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"
)

// A golden's files are shared beside its disk, as two images in the cache pool:
// GoldenPrefix+builder+goldenStateSuffix and +goldenMemorySuffix. Each records its
// exact size and the deployment that shared it, and the state's records the golden's
// compatibility record. The record is written last, so a share interrupted anywhere
// before it is a share that is not there (SharedGolden).
const (
	goldenSizeKey   = goldenMetaPrefix + "size"
	goldenRecordKey = goldenMetaPrefix + "record"
	// maxSharedRecord bounds the compatibility record a share carries, which is a few
	// hundred bytes.
	maxSharedRecord = 64 << 10
)

// ShareTimeout bounds copying one of a golden's files into or out of the cluster:
// a memory file is the guest's whole memory, and measured on the reference node
// (2026-11-30) 64 MiB took 0.52 s in and 0.14 s out, so a 64 GiB guest is minutes.
const ShareTimeout = 30 * time.Minute

// ShareGoldenFiles copies a golden's published state and memory into the cache pool
// beside its disk, with its compatibility record, so another node of this cluster can
// fetch it (FetchGoldenFiles). deployment is the deployment sharing it, which a
// reclaim is scoped by.
//
// ONLY A GOLDEN deployment PUBLISHED: the disk beside which the files go must record
// deployment, so a share can neither attach files to another deployment's golden nor
// replace files another deployment shared, which are refused as they are.
//
// THE MEMORY FIRST AND THE STATE'S RECORD LAST, so the record is the last thing a
// share writes: a share interrupted anywhere before it is one SharedGolden finds
// unfinished. IDEMPOTENT: a file already shared whole, at the size given and with this
// record, is left as it is, and one of this deployment's shared partially, or with
// another size or record, is removed and shared again.
//
// BY PATH, from billet's own store: `rbd import` reads the published file, which is
// 0444 and owned by billet, and creates the image, refusing (exit 17, measured
// 2026-11-30) an image that already exists. Measured the same day: an import keeps the
// file's exact size, 70,001 bytes included, and an export writes exactly it.
func (c *Client) ShareGoldenFiles(
	ctx context.Context, builder, deployment, statePath, memoryPath string, record []byte,
) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	if err := checkGoldenMeta(map[string]string{"deployment": deployment, "builder": builder}); err != nil {
		return err
	}

	if len(record) == 0 || len(record) > maxSharedRecord {
		return fmt.Errorf("ceph: a golden's record is %d bytes, and a shared one is 1 to %d", len(record),
			maxSharedRecord)
	}

	disk := c.cfg.CachePool + "/" + GoldenPrefix + builder

	meta, err := c.goldenMeta(ctx, disk)
	if err != nil {
		return fmt.Errorf("ceph: share the files of %s: %w", disk, err)
	}

	if meta["deployment"] != deployment {
		return fmt.Errorf("ceph: %s records deployment %s, not %s, so its files are not shared beside it",
			disk, bounded(meta["deployment"]), bounded(deployment))
	}

	encoded := base64.StdEncoding.EncodeToString(record)

	for _, f := range []struct {
		path, suffix string
		record       bool
	}{
		{memoryPath, goldenMemorySuffix, false},
		{statePath, goldenStateSuffix, true},
	} {
		info, err := os.Stat(f.path)
		if err != nil {
			return fmt.Errorf("ceph: read the golden's file %s to share it: %w", f.path, err)
		}

		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return fmt.Errorf("ceph: %s is not a golden's file to share", f.path)
		}

		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + f.suffix

		want := map[string]string{goldenSizeKey: strconv.FormatInt(info.Size(), 10),
			goldenMetaPrefix + "deployment": deployment}
		if f.record {
			want[goldenRecordKey] = encoded
		}

		if err := c.shareOne(ctx, image, f.path, deployment, want); err != nil {
			return err
		}
	}

	return nil
}

// shareOne makes image a whole copy of path carrying want, the record key last. An
// image another deployment's label names is refused, never replaced.
func (c *Client) shareOne(ctx context.Context, image, path, deployment string, want map[string]string) error {
	have, err := c.rawMeta(ctx, image)

	switch {
	case err == nil && sameMeta(have, want):
		return nil
	case err == nil && have[goldenMetaPrefix+"deployment"] != "" &&
		have[goldenMetaPrefix+"deployment"] != deployment:
		return fmt.Errorf("ceph: %s was shared by deployment %s, and is not replaced by %s", image,
			bounded(have[goldenMetaPrefix+"deployment"]), bounded(deployment))
	case err == nil:
		// THIS DEPLOYMENT'S, OR UNLABELLED BESIDE A DISK PROVED THIS DEPLOYMENT'S, and
		// not whole: removed and shared again.
		if err := c.removeShared(ctx, image); err != nil {
			return err
		}
	case !errors.Is(err, ErrNoSuchGolden):
		return err
	}

	if err := c.rbdCmdWithin(ctx, ShareTimeout, "import", "--image-feature", cacheImageFeatures, path,
		image); err != nil {
		return fmt.Errorf("ceph: share %s as %s as client.%s: %w", path, image, c.cfg.User, err)
	}

	for _, key := range []string{goldenSizeKey, goldenMetaPrefix + "deployment", goldenRecordKey} {
		value, ok := want[key]
		if !ok {
			continue
		}

		if _, err := c.rbdCmd(ctx, false, "image-meta", "set", image, key, value); err != nil {
			return fmt.Errorf("ceph: record what %s holds as client.%s: %w", image, c.cfg.User, err)
		}
	}

	return nil
}

// sameMeta reports whether have carries every key of want with its value.
func sameMeta(have, want map[string]string) bool {
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}

	return true
}

// rawMeta reads every metadata key an image carries, ErrNoSuchGolden for no image.
func (c *Client) rawMeta(ctx context.Context, image string) (map[string]string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", image)
	if err != nil {
		if isNoSuchFile(err) {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchGolden, image)
		}

		return nil, fmt.Errorf("ceph: read what %s holds: %w", image, err)
	}

	meta := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &meta); err != nil || meta == nil {
			return nil, fmt.Errorf("ceph: %s did not answer with the metadata of %s as a json object", c.bin,
				image)
		}
	}

	return meta, nil
}

// SharedGolden reads what a share of builder's golden holds, before anything is
// copied: the compatibility record, the deployment that shared it, and the exact size
// of the state and the memory, each as recorded and as the cluster sizes the image.
//
// A SHARE THAT IS NOT WHOLE IS NOT THERE (ErrNoSuchGolden): a missing image, a missing
// record, or an image whose size is not the size recorded for it.
func (c *Client) SharedGolden(ctx context.Context, builder string) ([]byte, string, int64, int64, error) {
	var (
		record     []byte
		deployment string
	)

	if !isLeaseID(builder) {
		return nil, "", 0, 0, fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	sizes := make([]int64, 2)

	for i, suffix := range []string{goldenStateSuffix, goldenMemorySuffix} {
		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + suffix

		meta, err := c.rawMeta(ctx, image)
		if err != nil {
			return nil, "", 0, 0, err
		}

		recorded, err := strconv.ParseInt(meta[goldenSizeKey], 10, 64)
		if err != nil || recorded <= 0 {
			return nil, "", 0, 0, fmt.Errorf("%w: %s records no size, so its share never finished",
				ErrNoSuchGolden, image)
		}

		actual, err := c.imageSize(ctx, image)
		if err != nil {
			return nil, "", 0, 0, err
		}

		if actual != recorded {
			return nil, "", 0, 0, fmt.Errorf("%w: %s is %d bytes and records %d", ErrNoSuchGolden, image,
				actual, recorded)
		}

		sizes[i] = recorded

		owner := meta[goldenMetaPrefix+"deployment"]
		if i == 0 {
			deployment = owner

			encoded, ok := meta[goldenRecordKey]
			if !ok {
				return nil, "", 0, 0, fmt.Errorf("%w: %s records no compatibility record, so its share "+
					"never finished", ErrNoSuchGolden, image)
			}

			if record, err = base64.StdEncoding.DecodeString(encoded); err != nil || len(record) == 0 ||
				len(record) > maxSharedRecord {
				return nil, "", 0, 0, fmt.Errorf("ceph: %s records a compatibility record that is not one",
					image)
			}
		} else if owner != deployment {
			return nil, "", 0, 0, fmt.Errorf("ceph: the shared files of %s%s name deployments %s and %s",
				GoldenPrefix, builder, bounded(deployment), bounded(owner))
		}
	}

	return record, deployment, sizes[0], sizes[1], nil
}

// imageSize is an image's size in bytes, as the cluster reports it.
func (c *Client) imageSize(ctx context.Context, image string) (int64, error) {
	out, err := c.rbdCmd(ctx, true, "info", image)
	if err != nil {
		if isNoSuchFile(err) {
			return 0, fmt.Errorf("%w: %s", ErrNoSuchGolden, image)
		}

		return 0, fmt.Errorf("ceph: read the size of %s: %w", image, err)
	}

	var info struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(out, &info); err != nil || info.Size <= 0 {
		return 0, fmt.Errorf("ceph: %s did not answer with the size of %s", c.bin, image)
	}

	return info.Size, nil
}

// FetchGoldenFiles copies the shared state and memory of builder's golden to state
// and memory, at most stateSize and memorySize bytes each, and exactly that many.
//
// THE BOUND IS ENFORCED AS IT IS COPIED (`rbd export <image> -` through a capped
// writer), never only checked afterwards: the sizes were read before the copy, and an
// image resized or replaced since would otherwise fill the node's disk before anything
// refused it. Nothing here is trusted beyond that: the caller digests what arrived.
func (c *Client) FetchGoldenFiles(
	ctx context.Context, builder string, state, memory io.Writer, stateSize, memorySize int64,
) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	for _, f := range []struct {
		suffix string
		w      io.Writer
		size   int64
	}{
		{goldenStateSuffix, state, stateSize},
		{goldenMemorySuffix, memory, memorySize},
	} {
		if f.size <= 0 {
			return fmt.Errorf("ceph: a fetch of %s%s%s was given no size to hold it to", GoldenPrefix, builder,
				f.suffix)
		}

		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + f.suffix
		capped := &cappedWriter{w: f.w, left: f.size}

		if err := c.streamWithin(ctx, ShareTimeout, capped, "export", image, "-"); err != nil {
			switch {
			case errors.Is(err, errOverBound):
				return fmt.Errorf("ceph: %s is larger than the %d bytes its share recorded: %w", image, f.size, err)
			case isNoSuchFile(err):
				return fmt.Errorf("%w: %s could not be fetched: %w", ErrNoSuchGolden, image, err)
			default:
				return fmt.Errorf("ceph: fetch %s as client.%s: %w", image, c.cfg.User, err)
			}
		}

		if capped.written != f.size {
			return fmt.Errorf("ceph: %s gave %d bytes, and its share recorded %d", image, capped.written, f.size)
		}
	}

	return nil
}

// removeSharedGolden removes a golden's shared files on a reclaim's behalf: only a
// file that records deployment, or records none when the reclaim proved the disk was
// deployment's (diskProved), because a share interrupted before its metadata was
// written records nothing and is still this golden's.
func (c *Client) removeSharedGolden(ctx context.Context, builder, deployment string, diskProved bool) error {
	for _, suffix := range []string{goldenStateSuffix, goldenMemorySuffix} {
		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + suffix

		meta, err := c.rawMeta(ctx, image)
		if errors.Is(err, ErrNoSuchGolden) {
			continue
		}

		if err != nil {
			return fmt.Errorf("ceph: reclaim %s: %w", image, err)
		}

		owner := meta[goldenMetaPrefix+"deployment"]

		switch {
		case owner == deployment:
		case owner == "" && diskProved:
		case owner == "":
			return fmt.Errorf("ceph: %s records no deployment, and the golden's disk that would prove it %s's "+
				"is gone, so it is left for an operator", image, bounded(deployment))
		default:
			return fmt.Errorf("ceph: %s was shared by deployment %s, not %s, and is not reclaimed", image,
				bounded(owner), bounded(deployment))
		}

		if err := c.removeShared(ctx, image); err != nil {
			return err
		}
	}

	return nil
}

// removeShared removes one shared file's image, an absent one being success. Never a
// clone's parent, so `rbd rm` and not the trash.
func (c *Client) removeShared(ctx context.Context, image string) error {
	if err := c.rbdCmdWithin(ctx, PurgeTimeout, "rm", image); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove %s as client.%s: %w", image, c.cfg.User, err)
	}

	return nil
}
