package ceph

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// RunnerVersionKey is where a published image records the actions/runner it carries.
//
// ON THE IMAGE BECAUSE THE IMAGE IS THE ONLY THING THAT KNOWS. billet compiles a
// pinned runner version into its own binary, and that says what a build WOULD install
// rather than what the running fleet HAS. The two part company the moment a scheduled
// rebuild takes up a newer release — and the question anyone actually asks is about
// the fleet: GitHub stops sending jobs to a runner more than thirty days behind a
// release, and it is the guests that are behind or not, never the binary.
// The full key is this plus "." plus the generation.
const RunnerVersionKey = "billet.runner_version"

// KernelKey records WHICH KERNEL FILE a generation is paired with.
//
// PER GENERATION, FOR THE SAME REASON THE RUNNER VERSION IS. The kernel and the
// root filesystem are a matched pair -- a guest booted with a different kernel
// fails in the middle of somebody's job -- and two generations of one image can
// want different kernels. An operator pointing one config at both has no other way
// to know which.
//
// THE FILE NAME, NOT THE VERSION, and that distinction is load-bearing. The reaper
// decides what to delete by comparing this against the names on disk, so a version
// matches nothing: files are called `vmlinux-6.1.155-ea1d42638d13`. And a version
// does not identify a kernel anyway -- two builds can produce the same version
// from different sources, and reaping on it would remove a kernel a generation is
// verified against.
const KernelKey = "billet.kernel"

// GuestContractKey records which host/guest protocol a generation speaks.
//
// PER GENERATION because compatibility belongs to the immutable root filesystem,
// not to the mutable image head or to the billet binary inspecting it. A host
// upgrade reads this before it drains working services, so it can keep a compatible
// verified generation without downloading another multi-gigabyte image and can
// refuse an incompatible one before any runner is restarted against it.
const GuestContractKey = "billet.guest_contract"

// RunnerVersion reports which actions/runner a specific generation carries.
//
// THE GENERATION, NOT THE HEAD, AND THAT DISTINCTION IS THE WHOLE POINT. Generations
// are immutable and promotion is deliberate, so a fleet can sit on last month's
// generation while the head advances every week. Reading the head would report the
// newest BUILD as though it were the fleet — saying everything is current while the
// guests that jobs actually boot age past the deadline, which is the outage this is
// meant to catch, hidden by the thing meant to catch it.
//
// A MISSING KEY IS NOT AN ERROR AND NOT A VERSION. A generation published before
// billet recorded this, or by hand, has nothing to say — and answering "" lets the
// caller tell that apart from an answer, which is the difference between "cannot
// tell" and "here is the number".
func (c *Client) RunnerVersion(ctx context.Context, image string) (string, bool, error) {
	name, generation, found := strings.Cut(strings.TrimSpace(image), "@")
	if strings.TrimSpace(name) == "" {
		return "", false, fmt.Errorf("ceph: no image to read %s from", RunnerVersionKey)
	}

	if !found || strings.TrimSpace(generation) == "" {
		// A bare image name is not something a tier can boot — the provider refuses
		// one — so there is no generation to answer about.
		return "", false, nil
	}

	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "get", name,
		RunnerVersionKey+"."+generation)
	if err != nil {
		// `rbd` exits 2 for a key that is not there, which is the ordinary answer for
		// a generation published before this was recorded rather than a failure to
		// read.
		//
		// NOT --format json, MEASURED. `rbd image-meta get` rejects it outright —
		// `unrecognised option '--format'`, exit 1 — unlike almost every other rbd
		// subcommand this package calls. Asking for it made every lookup fail, and
		// the caller's fallback swallowed that silently, so the wrong answer looked
		// exactly like a generation with no metadata.
		if isNoSuchFile(err) {
			// ENOENT MEANS TWO THINGS HERE AND THEY ARE NOT THE SAME. `rbd` exits 2
			// both for "that key is not set" — ordinary, for a generation published
			// before billet recorded this — and for "no such image or pool", which
			// is a deployment pointing at storage that is not there.
			//
			// Reporting the second as the first sends the caller down its "cannot
			// tell, use the compiled-in pin" path, so a mistyped pool reads as an
			// image with no metadata and the operator is told a version that
			// describes nothing. Asking whether the image exists separates them.
			if _, existsErr := c.rbdCmd(ctx, true, "-p", c.cfg.ImagePool, "info", name); existsErr != nil {
				return "", false, fmt.Errorf("ceph: %s/%s is not there to read a runner version "+
					"from: %w", c.cfg.ImagePool, name, existsErr)
			}

			return "", false, nil
		}

		return "", false, fmt.Errorf("ceph: read the runner version of %s/%s: %w",
			c.cfg.ImagePool, image, err)
	}

	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", false, nil
	}

	return version, true, nil
}

// SetRunnerVersion records which actions/runner a generation carries.
//
// THE COUNTERPART TO RunnerVersion, KEYED THE SAME WAY. A single head-level key
// would describe the last thing published rather than what any job runs, and an
// alarm reading it reports the newest image as though it were the fleet — staying
// green right through the expiry it exists to catch.
//
// WRITTEN AFTER THE SNAPSHOT EXISTS, by every caller. The value describes a
// generation, so recording it against one that was never published leaves a key
// nothing will ever read and nothing will ever clean up.
func (c *Client) SetRunnerVersion(ctx context.Context, image, generation, version string) error {
	// THE VALIDATION LIVES IN setGenerationMeta, shared with every other
	// generation-keyed value, so it cannot drift between them: a key written against
	// a malformed generation is one nothing reads and nothing reaps, and that has to
	// be true of all of them or none.
	return c.setGenerationMeta(ctx, RunnerVersionKey, image, generation, version)
}

// setGenerationMeta writes one generation-keyed metadata value.
//
// SHARED BY EVERY CALLER, so the validation cannot drift between them: a key
// written against a malformed generation is one nothing reads and nothing reaps,
// and that has to be true of all of them or none.
func (c *Client) setGenerationMeta(
	ctx context.Context,
	key, image, generation, value string,
) error {
	if err := checkCloneName(image); err != nil {
		return err
	}

	if !isPublishedSnapshot(generation) {
		return fmt.Errorf("ceph: %q is not a generation billet published, so recording %s "+
			"against it would write a key nothing reads and nothing reaps", generation, key)
	}

	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("ceph: refusing to record an empty %s for %s@%s, which reads back "+
			"as though nothing was recorded", key, image, generation)
	}

	if _, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "set", image,
		key+"."+generation, value); err != nil {
		return fmt.Errorf("ceph: could not record %s for %s@%s: %w", key, image, generation, err)
	}

	return nil
}

// removeGenerationMetadata removes fields that described a generation which no
// longer exists. Cleanup is best-effort because the snapshot is already gone: a
// stale key is harmless, while reporting its removal failure cannot restore the
// generation or make the original operation more correct.
func (c *Client) removeGenerationMetadata(
	ctx context.Context,
	image, generation string,
	keys ...string,
) {
	for _, key := range keys {
		//nolint:errcheck // the generation is gone; a stale key cannot justify failing its removal
		_, _ = c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "remove", image,
			key+"."+generation)
	}
}

// SetKernel records which kernel FILE a generation is paired with.
func (c *Client) SetKernel(ctx context.Context, image, generation, file string) error {
	return c.setGenerationMeta(ctx, KernelKey, image, generation, file)
}

// SetGuestContract records which host/guest protocol a generation speaks.
func (c *Client) SetGuestContract(ctx context.Context, image, generation, contract string) error {
	return c.setGenerationMeta(ctx, GuestContractKey, image, generation, contract)
}

// NeededKernels reports every kernel file the given generations name, and how many
// of them name none.
//
// THE UNKNOWN COUNT IS RETURNED SEPARATELY BECAUSE IT CANNOT BE INFERRED FROM THE
// SET. Two generations sharing a kernel collapse into one entry, so a caller
// cannot compare len(needed) against the number of generations to find out whether
// anything is unaccounted for -- and "unaccounted for" is the one fact that
// decides whether reaping is safe at all. A generation that names no kernel still
// boots one, and that file on disk is indistinguishable from an orphan.
func (c *Client) NeededKernels(
	ctx context.Context,
	image string,
	generations []Generation,
) (map[string]bool, int, error) {
	needed := map[string]bool{}

	unknown := 0

	for _, generation := range generations {
		file, found, err := c.Kernel(ctx, image, generation.Name)
		if err != nil {
			return nil, 0, err
		}

		if !found || file == "" {
			unknown++

			continue
		}

		needed[file] = true
	}

	// A COMPLETION ROOT'S KERNEL IS NEEDED WHILE THE ROOT EXISTS. The root is not a
	// generation, so the caller's list leaves it out, and the completion microVM
	// boots it with that kernel.
	roots, err := c.completionRoots(ctx, image)
	if err != nil {
		return nil, 0, err
	}

	for _, root := range roots {
		file, found, err := c.Kernel(ctx, image, root)
		if err != nil {
			return nil, 0, err
		}

		if found && file != "" {
			needed[file] = true
		}
	}

	return needed, unknown, nil
}

// Kernel reports which kernel file a generation is paired with.
func (c *Client) Kernel(ctx context.Context, image, generation string) (string, bool, error) {
	if err := checkCloneName(image); err != nil {
		return "", false, err
	}

	// A COMPLETION ROOT TOO, because the completion microVM boots one and the
	// launch reads its kernel and contract the way it reads a generation's.
	if !isPublishedSnapshot(generation) {
		return "", false, fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "get", image,
		KernelKey+"."+generation)
	if err != nil {
		if isNoSuchFile(err) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("ceph: could not read %s for %s@%s: %w",
			KernelKey, image, generation, err)
	}

	return strings.TrimSpace(string(out)), true, nil
}

// GuestContract reports which host/guest protocol a generation speaks.
func (c *Client) GuestContract(
	ctx context.Context,
	image, generation string,
) (string, bool, error) {
	if err := checkCloneName(image); err != nil {
		return "", false, err
	}

	// A COMPLETION ROOT TOO, because the completion microVM boots one and the
	// launch reads its kernel and contract the way it reads a generation's.
	if !isPublishedSnapshot(generation) {
		return "", false, fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "get", image,
		GuestContractKey+"."+generation)
	if err != nil {
		if isNoSuchFile(err) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("ceph: could not read %s for %s@%s: %w",
			GuestContractKey, image, generation, err)
	}

	contract := strings.TrimSpace(string(out))
	if contract == "" {
		return "", false, nil
	}

	return contract, true, nil
}

// Images lists the images in the pool billet publishes to.
//
// NEEDED BECAUSE THE KERNEL DIRECTORY IS SHARED AND THE POOL IS NOT ONE IMAGE.
// Reaping was scoped to the image named on the command line while the kernels of
// every image sit in one directory, so reaping one image could delete a kernel
// another image's generations are paired with -- and the failure lands on the next
// job that boots the other image, with nothing connecting it to the reap.
func (c *Client) Images(ctx context.Context) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "-p", c.cfg.ImagePool, "ls")
	if err != nil {
		return nil, fmt.Errorf("ceph: could not list the images in %s: %w", c.cfg.ImagePool, err)
	}

	var names []string
	if err := json.Unmarshal(out, &names); err != nil || names == nil {
		return nil, fmt.Errorf("ceph: %s did not list %s as json", c.bin, c.cfg.ImagePool)
	}

	// THE LOCK IMAGE IS NOT A GUEST IMAGE. It carries no generations, and asking
	// about its snapshots is a wasted round trip that also reads oddly in an error.
	kept := names[:0]

	for _, name := range names {
		if name == LockImageName || name == GenerationLockName {
			continue
		}

		kept = append(kept, name)
	}

	return kept, nil
}

// KernelFor reports which kernel file a generation was paired with.
//
// THE NAME THE PROVIDER'S INTERFACE ASKS FOR. Kernel() is the same lookup; this
// exists so the provider can declare the operation it needs without the store
// having to rename a method that other callers already use.
func (c *Client) KernelFor(ctx context.Context, image, generation string) (string, bool, error) {
	return c.Kernel(ctx, image, generation)
}
