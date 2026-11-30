package firecracker

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

// compatibilityFormat is the version of the compatibility record. A record of any
// other version is refused rather than read, because a field this binary does not
// know about is a condition it cannot check. Format 2 added the golden's system
// disk and the generation it was cloned from; a format 1 record names no disk, so
// nothing a restore could clone is known to be the one its memory was taken with.
// Format 3 added the evidence a restore is checked against: the deployment, the
// builder's lease and the digests of the state and memory. Format 4 added the scope
// the plane admitted the build for, the host's fingerprint and the count of empty
// cache drive slots the golden's VMM declared, and a restore now also checks the
// digest of the record itself (provider.SnapshotEvidence.Record). Format 5 added the
// golden's network (goldenNetwork), which a restore into a workspace's own namespace
// needs; a format 4 record still restores, on the bridge, and is refused a namespace.
const compatibilityFormat = 5

// minCompatibilityFormat is the earliest record this reads: format 4 is format 5 with
// no network recorded.
const minCompatibilityFormat = 4

// compatibilityFile is the record beside a published snapshot's state and memory.
const compatibilityFile = "compatibility.json"

// maxCompatibilityRecord bounds what is read of one, which is a few hundred bytes.
const maxCompatibilityRecord = 64 << 10

// errSnapshotIncompatible is a published snapshot taken on a host, a VMM or a guest
// kernel other than the ones this restore would use.
//
// FIRECRACKER'S OWN RULE, NOT A CAUTION OF BILLET'S: "Snapshots must be resumed on
// an software and hardware configuration which is identical to what they were
// generated on" (docs/snapshotting/snapshot-support.md). Firecracker checks only a
// CRC of the state file before loading, so a mismatch is not refused by the VMM: it
// is a guest that misbehaves after it resumes. So billet refuses it before the load.
var errSnapshotIncompatible = fmt.Errorf("the snapshot was taken where it cannot be restored: %w",
	provider.ErrGoldenIncompatible)

// compatibility is what a snapshot was taken on, and what a restore must match
// exactly. Every field is a string compared whole: there is no notion here of a
// newer value being good enough, because Firecracker gives none.
type compatibility struct {
	Format int `json:"format"`
	// CPU is the processor's identity, every distinct one the host reports:
	// vendor, family, model and stepping, and the microcode revision, because a
	// microcode update can change what the guest was told the CPU supports.
	CPU string `json:"cpu"`
	// CPUFeatures is a digest of the feature flags the host reports.
	CPUFeatures string `json:"cpu_features"`
	// HostKernel is the running kernel's release and build.
	HostKernel string `json:"host_kernel"`
	// VMM is a digest of the Firecracker binary.
	VMM string `json:"vmm"`
	// GuestKernel is a digest of the kernel the guest booted.
	GuestKernel string `json:"guest_kernel"`
	// VCPUs and Memory are the guest's shape, which the snapshot fixes: a restore
	// must ask for exactly this, because admission charges a microVM by its spec.
	// Not part of the host's description, so mismatch leaves them to the restore.
	VCPUs  int   `json:"vcpus"`
	Memory int64 `json:"memory_bytes"`
	// Image is the generation the captured guest's root disk was cloned from, which
	// pairs a restore with the kernel that guest was verified against.
	Image string `json:"image"`
	// Disk is the golden's system disk, written golden@generation: the disk this
	// memory was taken with, and the only one a restore may put under it.
	Disk string `json:"disk"`
	// Deployment is the deployment whose node captured the golden, and Builder the
	// lease whose microVM it was.
	Deployment string `json:"deployment"`
	Builder    string `json:"builder"`
	// StateDigest and MemoryDigest are the SHA-256 of the published state and
	// memory, computed as they were copied out of the jail.
	StateDigest  string `json:"state_digest"`
	MemoryDigest string `json:"memory_digest"`
	// Scope is what the control plane admitted the golden's build for, and
	// Fingerprint the digest of the host fields above (fingerprint), which the plane
	// compares with a node's before it places a restore there.
	Scope       string `json:"scope"`
	Fingerprint string `json:"fingerprint"`
	// DriveSlots is how many empty cache drive slots the golden's VMM declared, which a
	// fork's VMM reopens by path and its caches attach through: a restore refuses a
	// golden whose count is not the one it gives a fork (provider.MaxVolumes).
	DriveSlots int `json:"drive_slots"`
	// Network is the captured guest's network, when the capture could read it, which a
	// fork restored into a namespace of its own resumes holding. Bound by the record's
	// digest like every field here. Absent, the golden restores only on the bridge.
	Network *goldenNetwork `json:"network,omitempty"`
}

// goldenNetwork is what a captured guest's network was, from the host's own records: the
// address the bridge's DHCP leased to the hardware address billet gave it, and the
// bridge it leased it on. A fork resumes holding all of it, so a workspace's namespace
// recreates it: a tap carrying the gateway's address and hardware address, and a DHCP
// server granting the guest its address again.
type goldenNetwork struct {
	// Address is the guest's IPv4 address, and MAC its hardware address.
	Address string `json:"address"`
	MAC     string `json:"mac"`
	// Gateway is the bridge's address and subnet, written address/length, and
	// GatewayMAC the bridge's hardware address, which the guest's neighbour cache holds.
	Gateway    string `json:"gateway"`
	GatewayMAC string `json:"gateway_mac"`
}

// fingerprint is the digest of what a host must be for a snapshot taken on it to be
// restored there: the fields mismatch compares, in its order, each length-prefixed so
// no two hosts' fields can run together into one digest.
func (c compatibility) fingerprint() string {
	hash := sha256.New()

	for _, field := range []string{c.CPU, c.CPUFeatures, c.HostKernel, c.VMM, c.GuestKernel} {
		fmt.Fprintf(hash, "%d:%s\n", len(field), field)
	}

	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

// recordDigest is the digest of a compatibility record's bytes as published.
func recordDigest(raw []byte) string {
	sum := sha256.Sum256(raw)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// errSnapshotNotExpected is a published snapshot that is not the golden the restore
// was told to expect, or a restore told nothing to expect.
var errSnapshotNotExpected = fmt.Errorf("the snapshot is not the golden the restore expects: %w",
	provider.ErrGoldenNotExpected)

// evidence is what this record, published as bytes whose digest is record, says its
// golden is.
//
// THE EVIDENCE A RESTORE IS CHECKED AGAINST IS THE CALLER'S, NOT THE RECORD'S. It is
// what the control plane recorded when it admitted the golden's build, carried to the
// node by the command that asks for the restore, so a snapshot of another deployment,
// another build or other bytes under the same name is refused before it is loaded.
// Reading the expectation from the record would check the record against itself.
//
// THE DIGESTS ARE TAKEN AT PUBLICATION, NOT AT EVERY RESTORE. The store is billet's,
// writable by no one else and its files 0444, which is the host Firecracker's threat
// model trusts; what crosses a trust boundary is a golden moved to another node, and
// that is where its files are digested again (FetchGolden). A restore digests only the
// record, a few hundred bytes, because digesting the memory again would cost about
// 0.7 s per GiB (measured on the reference node, 2026-10-22) of a restore that takes
// under half a second.
func (c compatibility) evidence(record string) provider.SnapshotEvidence {
	return provider.SnapshotEvidence{
		Deployment: c.Deployment, Builder: c.Builder, Scope: c.Scope, Disk: c.Disk,
		Fingerprint: c.Fingerprint, Record: record, State: c.StateDigest, Memory: c.MemoryDigest,
	}
}

// expected refuses a record, published as bytes whose digest is record, that is not
// the golden want names, or that this deployment (owner) did not publish.
//
// ZERO VALUES REFUSE: evidence with any field empty is no evidence of that field,
// and a restore told nothing is a restore of whatever happens to hold the name.
//
// FIELD BY FIELD, THEN THE RECORD WHOLE. The fields name what differs; the record's
// digest binds what no field names (the shape, the image, the host fields), so a
// record changed anywhere is refused even where every field still agrees.
func (c compatibility) expected(want provider.SnapshotEvidence, record, owner, path string) error {
	if missing := want.Missing(); missing != "" {
		return fmt.Errorf("firecracker: %w: the restore of %s was given no %s to check it against",
			errSnapshotNotExpected, path, missing)
	}

	if c.Deployment != owner {
		return fmt.Errorf("firecracker: %w: %s was published by deployment %s, not this one",
			errSnapshotNotExpected, path, bounded(c.Deployment))
	}

	got := c.evidence(record)

	for _, f := range []struct{ name, got, want string }{
		{"deployment", got.Deployment, want.Deployment}, {"builder", got.Builder, want.Builder},
		{"scope", got.Scope, want.Scope}, {"system disk", got.Disk, want.Disk},
		{"fingerprint", got.Fingerprint, want.Fingerprint}, {"state", got.State, want.State},
		{"memory", got.Memory, want.Memory}, {"record", got.Record, want.Record},
	} {
		if f.got != f.want {
			return fmt.Errorf("firecracker: %w: %s has %s %s, and the restore expects %s",
				errSnapshotNotExpected, path, f.name, bounded(f.got), bounded(f.want))
		}
	}

	// THE RECORD'S OWN FINGERPRINT, recomputed: a record whose host fields do not give
	// the fingerprint it names describes a host other than the one it claims.
	if fp := c.fingerprint(); fp != c.Fingerprint {
		return fmt.Errorf("firecracker: %w: %s names fingerprint %s, and its host fields give %s",
			errSnapshotNotExpected, path, bounded(c.Fingerprint), fp)
	}

	return nil
}

// mismatch names the first field two records disagree on, or "" when they agree.
func (c compatibility) mismatch(host compatibility) string {
	for _, f := range []struct{ name, ours, theirs string }{
		{"the CPU", c.CPU, host.CPU},
		{"the CPU features", c.CPUFeatures, host.CPUFeatures},
		{"the host kernel", c.HostKernel, host.HostKernel},
		{"the Firecracker build", c.VMM, host.VMM},
		{"the guest kernel", c.GuestKernel, host.GuestKernel},
	} {
		if f.ours != f.theirs {
			return fmt.Sprintf("%s: the snapshot's is %s, this host's is %s", f.name, bounded(f.ours),
				bounded(f.theirs))
		}
	}

	return ""
}

// hostCompatibility is this host's record for a guest whose kernel has that digest.
func (p *Provider) hostCompatibility(guestKernel string) (compatibility, error) {
	cpu, features, err := cpuIdentity(p.cpuinfoPath)
	if err != nil {
		return compatibility{}, err
	}

	kernel, err := p.hostKernel()
	if err != nil {
		return compatibility{}, fmt.Errorf("firecracker: read the host kernel's release: %w", err)
	}

	vmm, err := p.digests.of(p.execPath)
	if err != nil {
		return compatibility{}, fmt.Errorf("firecracker: digest the Firecracker binary %s: %w", p.execPath, err)
	}

	return compatibility{
		Format: compatibilityFormat, CPU: cpu, CPUFeatures: features, HostKernel: kernel,
		VMM: vmm, GuestKernel: guestKernel,
	}, nil
}

// cpuIdentityKeys are the /proc/cpuinfo fields that name a processor, on x86 and on
// arm64. The feature flags are digested separately; frequencies, cache sizes and
// core numbering are left out because they vary while the CPU does not.
var cpuIdentityKeys = []string{
	"vendor_id", "cpu family", "model", "model name", "stepping", "microcode",
	"CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision",
}

// cpuIdentity reads every distinct processor identity and feature set a host
// reports, so a host whose cores differ (a hybrid part, or a microcode update that
// has reached some cores) is described as it is, deterministically.
func cpuIdentity(path string) (string, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("firecracker: read the CPU's identity from %s: %w", path, err)
	}

	var (
		identities, features []string
		identity             []string
		flags                string
	)

	flush := func() {
		if len(identity) > 0 && !slices.Contains(identities, strings.Join(identity, "; ")) {
			identities = append(identities, strings.Join(identity, "; "))
		}

		if flags != "" && !slices.Contains(features, flags) {
			features = append(features, flags)
		}

		identity, flags = nil, ""
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), ":")
		if !found {
			flush()

			continue
		}

		key, value = strings.TrimSpace(key), strings.TrimSpace(value)

		switch {
		case key == "flags" || key == "Features":
			fields := strings.Fields(value)
			slices.Sort(fields)
			flags = strings.Join(fields, " ")
		case slices.Contains(cpuIdentityKeys, key):
			identity = append(identity, key+"="+value)
		}
	}

	if err := scanner.Err(); err != nil {
		return "", "", fmt.Errorf("firecracker: read the CPU's identity from %s: %w", path, err)
	}

	flush()

	if len(identities) == 0 || len(features) == 0 {
		return "", "", fmt.Errorf("firecracker: %s names no processor and its features, so this host's "+
			"CPU cannot be told apart from another's", path)
	}

	slices.Sort(identities)
	slices.Sort(features)

	digest := sha256.Sum256([]byte(strings.Join(features, "\n")))

	return strings.Join(identities, " | "), "sha256:" + hex.EncodeToString(digest[:]), nil
}

// unameKernel is the running kernel's release and build, as uname reports them.
func unameKernel() (string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", err
	}

	return unix.ByteSliceToString(u.Release[:]) + " " + unix.ByteSliceToString(u.Version[:]), nil
}

// fileDigests remembers the digest of a file for as long as it is the same file.
//
// A GUEST KERNEL IS TENS OF MEBIBYTES, and every restore needs its digest. Keyed by
// the inode and everything a rewrite changes (size, modification and change time),
// so a file replaced or edited in place is digested again, and a file merely read
// again is not.
//
// AND ONLY ONCE THE FILE HAS SETTLED. A filesystem stamps times at its clock's tick,
// not to the nanosecond (measured on Linux CI: a same-size rewrite within one tick
// kept the inode, the size and both times), so a key read moments after a write can
// equal the key after the next one. A digest is remembered only when the file's last
// change is older than settledAfter, the way git treats a "racy" index entry; a file
// still being written is digested every time.
//
// A LINK IS NOT A CHANGE. Every launch hard-links the guest kernel into its jail,
// and a link moves the inode's change time, so a digest read while another launch
// linked the file was refused as "changed while it was being read" (measured on the
// reference node, 2026-10-22: 8 of 10 concurrent restores). The read is judged by
// what a write moves, the size and the modification time; the change time stays in
// the key, so a file linked since is digested again rather than trusted.
type fileDigests struct {
	mu   sync.Mutex
	seen map[fileIdentity]string

	// now is the clock a file's settling is judged by; nil is time.Now.
	now func() time.Time

	// afterRead runs between the read and the second look at the file, so a test
	// can change the file at the one moment that matters; nil in production.
	afterRead func()
}

type fileIdentity struct {
	path                 string
	dev, ino             uint64
	size                 int64
	mtimeNsec, ctimeNsec int64
}

// sameBytes reports whether two identities are of one file whose contents no write
// has changed between them: everything but the change time, which a link moves too.
//
// ONLY FOR FILES BILLET'S OWN ACCOUNT WRITES, the kernel and the Firecracker binary,
// whose installer writes a new file and renames it: a writer that reset the
// modification time after writing would need that account. A file the jailed
// account wrote is judged by its whole identity (copyOut).
func (a fileIdentity) sameBytes(b fileIdentity) bool {
	return a.path == b.path && a.dev == b.dev && a.ino == b.ino && a.size == b.size && a.mtimeNsec == b.mtimeNsec
}

// of is the digest of the regular file at path, read through one descriptor.
func (d *fileDigests) of(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	return d.ofOpen(f, path)
}

// ofOpen is the digest of a regular file already open, read from its start.
func (d *fileDigests) ofOpen(f *os.File, path string) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", fmt.Errorf("%s is not a regular file", path)
	}

	key := identityOf(path, &st)

	d.mu.Lock()
	known, ok := d.seen[key]
	d.mu.Unlock()

	if ok {
		return known, nil
	}

	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(f, 0, st.Size)); err != nil {
		return "", err
	}

	if d.afterRead != nil {
		d.afterRead()
	}

	// THE SAME BYTES AFTER THE READ AS BEFORE IT, or the digest describes neither.
	var after unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &after); err != nil {
		return "", err
	}

	if !identityOf(path, &after).sameBytes(key) {
		return "", fmt.Errorf("%s changed while it was being read", path)
	}

	digest := "sha256:" + hex.EncodeToString(hash.Sum(nil))

	if !d.settled(&after) {
		return digest, nil
	}

	d.mu.Lock()
	if d.seen == nil {
		d.seen = map[fileIdentity]string{}
	}
	d.seen[key] = digest
	d.mu.Unlock()

	return digest, nil
}

// settledAfter is how long a file must go unchanged before its digest is
// remembered: far more than any filesystem's timestamp tick.
const settledAfter = 2 * time.Second

// settled reports whether a file's last change is old enough that a later change
// is certain to carry a later time.
func (d *fileDigests) settled(st *unix.Stat_t) bool {
	now := time.Now
	if d.now != nil {
		now = d.now
	}

	changed := time.Unix(0, max(unix.TimespecToNsec(st.Mtim), unix.TimespecToNsec(st.Ctim)))

	return now().Sub(changed) > settledAfter
}

// readCompatibility reads the record published beside a snapshot, through the
// snapshot directory already held, judging it as the state and memory are judged,
// and answers the digest of its bytes with it.
func readCompatibility(dir *os.File, path string) (compatibility, string, error) {
	record, raw, err := readCompatibilityBytes(dir, path)
	if err != nil {
		return compatibility{}, "", err
	}

	return record, recordDigest(raw), nil
}

// readCompatibilityBytes is readCompatibility, answering the record's bytes.
func readCompatibilityBytes(dir *os.File, path string) (compatibility, []byte, error) {
	fd, err := unix.Openat(int(dir.Fd()), compatibilityFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return compatibility{}, nil, fmt.Errorf("firecracker: %w: %s has no compatibility record, so where "+
				"it can be restored is unknown", errSnapshotIncompatible, path)
		}

		return compatibility{}, nil, fmt.Errorf("firecracker: could not tell where %s can be restored: %w", path, err)
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return compatibility{}, nil, fmt.Errorf("firecracker: could not tell where %s can be restored: %w", path, err)
	}

	if err := judgePublished(st, path); err != nil {
		return compatibility{}, nil, err
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxCompatibilityRecord+1))
	if err != nil {
		return compatibility{}, nil, fmt.Errorf("firecracker: could not tell where %s can be restored: %w", path, err)
	}

	if len(raw) > maxCompatibilityRecord {
		return compatibility{}, nil, fmt.Errorf("firecracker: %w: %s is larger than any compatibility record",
			errSnapshotIncompatible, path)
	}

	record, err := parseCompatibility(raw, path)
	if err != nil {
		return compatibility{}, nil, err
	}

	return record, raw, nil
}

// parseCompatibility reads a record's bytes, refusing a field this billet does not
// know and any format but its own: one published here and one fetched from another
// node are read alike.
func parseCompatibility(raw []byte, path string) (compatibility, error) {
	var record compatibility

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&record); err != nil {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s is not a compatibility record: %w",
			errSnapshotIncompatible, path, err)
	}

	if record.Format > 0 && record.Format < minCompatibilityFormat {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s is compatibility record format %d, written "+
			"by an earlier billet, which recorded no evidence of what it published; capture the golden again",
			errSnapshotIncompatible, path, record.Format)
	}

	if record.Format < minCompatibilityFormat || record.Format > compatibilityFormat {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s is compatibility record format %d, and "+
			"this billet reads %d to %d", errSnapshotIncompatible, path, record.Format, minCompatibilityFormat,
			compatibilityFormat)
	}

	// A FORMAT 4 RECORD NAMES NO NETWORK, and one that does is a format 5 record: a field
	// the format it claims does not have is a record this cannot read as it says.
	if record.Format < 5 && record.Network != nil {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s is format %d and names a network",
			errSnapshotIncompatible, path, record.Format)
	}

	return record, nil
}
