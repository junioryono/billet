// Package containerimage is a Docker node's record of the containers `billet
// images pull` made from billet's published guest image (ADR-037): which docker
// image each `<name>@verified` a Docker tier names resolves to, kept under
// node.state_dir so the node's launch and the image commands agree on it.
//
// A leaf: the standard library, durablefile and regularfile, nothing else of
// billet's. The image commands write the record and the node reads it, and
// neither may import the other.
package containerimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// FileName is the record's name under node.state_dir.
const FileName = "container-images.json"

// LockName is the lock every writer of the record holds, beside it: the record
// and its lock live where the node and a root pull both find them, which a
// per-user lock directory is not.
const LockName = "container-images.lock"

// schema is the record's schema number.
const schema = 1

// limit bounds a read. A node keeps a handful of images, so a longer file is not
// one billet wrote.
const limit = 1 << 20

// maxImages bounds what a record may hold, for the same reason.
const maxImages = 64

var (
	namePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	generationPattern = regexp.MustCompile(`^g\d{14}$`)
	idPattern         = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	deploymentPattern = regexp.MustCompile(`^[0-9a-f]{1,64}$`)
	componentPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	versionPattern    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+:~_-]{0,63}$`)
	machinePattern    = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

// Image is one container this node made from a published guest image and proved.
type Image struct {
	// Name is the published image's name, what a tier names before `@verified`.
	Name string `json:"name"`
	// Generation names when this node made it, in the layout a Firecracker
	// generation uses, so a newer one sorts after an older one.
	Generation string `json:"generation"`
	// ID is the docker image the launch runs, by content, never by tag.
	ID string `json:"id"`
	// Tag is the local name that keeps the image from being pruned as dangling.
	Tag string `json:"tag"`
	// Machine is what the image runs on, as `uname -m` spells it.
	Machine string `json:"machine"`
	// BuiltAt is when billet built the published image, from its signed manifest.
	BuiltAt time.Time `json:"built_at"`
	// RunnerVersion is the Actions runner the image carries, as its manifest says
	// and the verification proved.
	RunnerVersion string `json:"runner_version"`
	// GuestContract is the contract the published image declared; recorded for
	// the reader, and decides nothing at a launch, where no guest agent runs.
	GuestContract string `json:"guest_contract"`
	// LeftOut is what the published image leaves out, sorted; empty when nothing.
	LeftOut []string `json:"left_out"`
	// Installed is the version installed of each component this node completed.
	Installed map[string]string `json:"installed"`
	// VerifiedAt is when the verification that recorded it passed.
	VerifiedAt time.Time `json:"verified_at"`
	// Withdrawn says an operator withdrew it (`billet images unpromote`): `@verified`
	// never resolves to it, and it stays recorded only until docker has removed it,
	// which a container still using it delays.
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// Record is every image a node keeps.
type Record struct {
	Schema int `json:"schema"`
	// Deployment is the identity of the deployment whose node made them: a
	// record of another deployment is no record of this one's.
	Deployment string  `json:"deployment"`
	Images     []Image `json:"images"`
}

// Path is the record's path under a node's state directory.
func Path(stateDir string) string { return filepath.Join(stateDir, FileName) }

// install is the one call a write makes into the durable installer, a seam so a
// test can fail it. 0644: the record names no secret, and a node running as its
// operator reads what a root pull wrote.
var install = func(dir, name string, write func(io.Writer) error) (string, error) {
	return durablefile.Installer{}.Install(dir, name, 0o644, write)
}

// Read returns the record under stateDir. A record that is not there answers
// false with no error; one that is there and cannot be read or parsed is an
// error, never absence, because a launch that read absence would refuse to run
// what the node has, and a pull that read it would forget images it must reap.
func Read(stateDir string) (Record, bool, error) {
	path := Path(stateDir)

	body, err := regularfile.ReadFile(path, limit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}

	if err != nil {
		return Record{}, false, fmt.Errorf("read this node's container images: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var rec Record
	if err := dec.Decode(&rec); err != nil {
		return Record{}, false, fmt.Errorf("this node's container images at %s are not a record "+
			"billet wrote: %w", path, err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Record{}, false, fmt.Errorf("this node's container images at %s have more after "+
			"their record", path)
	}

	if rec.Schema != schema {
		return Record{}, false, fmt.Errorf("this node's container images at %s are schema %d, and "+
			"this billet reads schema %d", path, rec.Schema, schema)
	}

	if err := rec.validate(); err != nil {
		return Record{}, false, fmt.Errorf("this node's container images at %s: %w", path, err)
	}

	return rec, true, nil
}

// Newest is the newest image of name in the record deployment wrote, and whether
// there is one. A record of another deployment holds none of this one's.
func Newest(stateDir, deployment, name string) (Image, bool, error) {
	rec, ok, err := Read(stateDir)
	if err != nil || !ok || rec.Deployment != deployment {
		return Image{}, false, err
	}

	img, found := rec.Newest(name)

	return img, found, nil
}

// Newest is the newest image of name the record holds that is not withdrawn: what
// `<name>@verified` runs.
func (r Record) Newest(name string) (Image, bool) {
	var (
		newest Image
		found  bool
	)

	for i := range r.Images {
		if img := &r.Images[i]; img.Name == name && !img.Withdrawn && (!found || img.Generation > newest.Generation) {
			newest, found = *img, true
		}
	}

	return newest, found
}

// Of is every image of name the record holds that is not withdrawn, newest first.
func (r Record) Of(name string) []Image {
	var out []Image

	for i := range r.Images {
		if r.Images[i].Name == name && !r.Images[i].Withdrawn {
			out = append(out, r.Images[i])
		}
	}

	slices.SortFunc(out, func(a, b Image) int {
		switch {
		case a.Generation > b.Generation:
			return -1
		case a.Generation < b.Generation:
			return 1
		default:
			return 0
		}
	})

	return out
}

// Withdrawn is every withdrawn image the record holds, of every name.
func (r Record) Withdrawn() []Image {
	var out []Image

	for i := range r.Images {
		if r.Images[i].Withdrawn {
			out = append(out, r.Images[i])
		}
	}

	return out
}

// NewestGeneration is the newest generation of name the record holds, withdrawn or
// not, and whether it holds any: an image made before it is one a later pull
// superseded.
func (r Record) NewestGeneration(name string) (string, bool) {
	newest := ""

	for i := range r.Images {
		if r.Images[i].Name == name && r.Images[i].Generation > newest {
			newest = r.Images[i].Generation
		}
	}

	return newest, newest != ""
}

// ErrAnotherDeployment is a record another deployment's node wrote under this
// state directory. Its images carry that deployment's tags, so they are neither
// this deployment's to boot nor its to forget.
var ErrAnotherDeployment = errors.New("the container images recorded here are another deployment's")

// Add records img as deployment's, beside what the record holds. The caller
// holds the lock (Lock), so two writers never replace each other's entry.
func Add(stateDir, deployment string, img Image) error {
	rec, err := ownRecord(stateDir, deployment)
	if err != nil {
		return err
	}

	for i := range rec.Images {
		if have := &rec.Images[i]; have.Name == img.Name && have.Generation == img.Generation {
			return fmt.Errorf("%s@%s is recorded already", img.Name, img.Generation)
		}
	}

	rec.Images = append(rec.Images, normalized(img))

	return write(stateDir, rec)
}

// Remove withdraws name@generation from deployment's record. An entry already
// absent is not an error, so a removal that crashed after `docker rmi` finishes.
func Remove(stateDir, deployment, name, generation string) error {
	rec, err := ownRecord(stateDir, deployment)
	if err != nil {
		return err
	}

	kept := rec.Images[:0]
	for i := range rec.Images {
		if img := &rec.Images[i]; img.Name != name || img.Generation != generation {
			kept = append(kept, *img)
		}
	}

	rec.Images = kept

	return write(stateDir, rec)
}

// Withdraw marks name@generation withdrawn in deployment's record, so `@verified`
// resolves past it at the next launch while docker may still be unable to remove it.
func Withdraw(stateDir, deployment, name, generation string) error {
	rec, err := ownRecord(stateDir, deployment)
	if err != nil {
		return err
	}

	for i := range rec.Images {
		if img := &rec.Images[i]; img.Name == name && img.Generation == generation {
			img.Withdrawn = true

			return write(stateDir, rec)
		}
	}

	return fmt.Errorf("%s@%s is not recorded", name, generation)
}

// CheckGeneration refuses what is not a generation billet names, so a label read off
// an image is judged only once it is one.
func CheckGeneration(generation string) error {
	if !generationPattern.MatchString(generation) {
		return fmt.Errorf("%q is not a generation billet names", generation)
	}

	return nil
}

// CheckName refuses a name no record could hold, so a pull says so before it fetches
// anything.
func CheckName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%q is not an image name: lowercase letters, digits, '.', '_' and '-'", name)
	}

	return nil
}

// CheckOwner refuses a state directory whose record another deployment wrote, so a
// pull says so before it fetches anything rather than when it records.
func CheckOwner(stateDir, deployment string) error {
	_, err := ownRecord(stateDir, deployment)

	return err
}

// ownRecord is deployment's record, empty when there is none, and a refusal when
// the record is another deployment's.
func ownRecord(stateDir, deployment string) (Record, error) {
	if !deploymentPattern.MatchString(deployment) {
		return Record{}, errors.New("a container image is recorded only with the deployment that made it")
	}

	rec, ok, err := Read(stateDir)
	if err != nil {
		return Record{}, err
	}

	if !ok {
		return Record{Schema: schema, Deployment: deployment, Images: []Image{}}, nil
	}

	if rec.Deployment != deployment {
		return Record{}, fmt.Errorf("%w (%s): remove their images with `docker rmi` and then %s, or "+
			"give this node a state directory of its own", ErrAnotherDeployment, rec.Deployment,
			Path(stateDir))
	}

	return rec, nil
}

func write(stateDir string, rec Record) error {
	if rec.Images == nil {
		rec.Images = []Image{}
	}

	if err := rec.validate(); err != nil {
		return err
	}

	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode this node's container images: %w", err)
	}

	body = append(body, '\n')

	if _, err := install(stateDir, FileName, func(w io.Writer) error {
		_, err := w.Write(body)

		return err
	}); err != nil {
		return fmt.Errorf("record this node's container images in %s: %w", stateDir, err)
	}

	return nil
}

// normalized is img with its lists in the one order the record keeps.
func normalized(img Image) Image {
	img.LeftOut = slices.Clone(img.LeftOut)
	slices.Sort(img.LeftOut)

	if img.LeftOut == nil {
		img.LeftOut = []string{}
	}

	if img.Installed == nil {
		img.Installed = map[string]string{}
	}

	img.BuiltAt = img.BuiltAt.UTC()
	img.VerifiedAt = img.VerifiedAt.UTC()

	return img
}

// validate refuses a record billet would not have written: a reader that took one
// would hand docker an image it never proved.
func (r Record) validate() error {
	if !deploymentPattern.MatchString(r.Deployment) {
		return errors.New("the record names no deployment")
	}

	if r.Images == nil {
		return errors.New("the record names no image list")
	}

	if len(r.Images) > maxImages {
		return fmt.Errorf("the record holds %d images, past the %d it may", len(r.Images), maxImages)
	}

	seen := map[string]bool{}

	for i := range r.Images {
		img := &r.Images[i]
		key := img.Name + "@" + img.Generation
		if seen[key] {
			return fmt.Errorf("the record names %s twice", key)
		}

		seen[key] = true

		if err := img.validate(); err != nil {
			return fmt.Errorf("image %d: %w", i, err)
		}
	}

	return nil
}

func (img Image) validate() error {
	switch {
	case !namePattern.MatchString(img.Name):
		return errors.New("its name is not an image name")
	case !generationPattern.MatchString(img.Generation):
		return errors.New("its generation is not one billet names")
	case !idPattern.MatchString(img.ID):
		return errors.New("its id is not a docker image id")
	case img.Tag == "" || len(img.Tag) > 255:
		return errors.New("it names no tag")
	case !machinePattern.MatchString(img.Machine):
		return errors.New("its machine is not one uname names")
	case img.BuiltAt.IsZero() || img.VerifiedAt.IsZero():
		return errors.New("it names no build or verification time")
	case !versionPattern.MatchString(img.RunnerVersion):
		return errors.New("its runner version is not one billet records")
	case img.GuestContract == "" || len(img.GuestContract) > 16:
		return errors.New("it names no guest contract")
	case img.LeftOut == nil || img.Installed == nil:
		return errors.New("it names no component lists")
	}

	for _, name := range img.LeftOut {
		if !componentPattern.MatchString(name) {
			return errors.New("it leaves out a component billet cannot name")
		}
	}

	for name, version := range img.Installed {
		if !slices.Contains(img.LeftOut, name) {
			return errors.New("it installed a component its image did not leave out")
		}

		if !versionPattern.MatchString(version) {
			return errors.New("it installed a component with no version billet records")
		}
	}

	return nil
}

// lockPoll is how often a waiting Lock asks again.
const lockPoll = 500 * time.Millisecond

// Lock takes the record's lock under stateDir, waiting until ctx ends, and
// returns its release. Every writer of the record and every change to the images
// it names holds it, so a pull and a reap never act on each other's half-made
// image.
func Lock(ctx context.Context, stateDir string) (func() error, error) {
	_, release, err := lock(ctx, stateDir)

	return release, err
}

// lock is Lock, with the file it holds, so a test can share its descriptor as a
// forked child would.
func lock(ctx context.Context, stateDir string) (*os.File, func() error, error) {
	path := filepath.Join(stateDir, LockName)

	// #nosec G304 -- the lock beside the record, under the configured state dir.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, nil, fmt.Errorf("open the container image lock %s: %w", path, err)
	}

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()

			return nil, nil, fmt.Errorf("take the container image lock %s: %w", path, err)
		}

		timer := time.NewTimer(lockPoll)

		select {
		case <-ctx.Done():
			timer.Stop()

			_ = f.Close()

			return nil, nil, fmt.Errorf("waiting for the container image lock %s, which another billet "+
				"holds: %w", path, ctx.Err())
		case <-timer.C:
		}
	}

	// UNLOCKED BEFORE IT IS CLOSED: a flock belongs to the open file, so a child that
	// inherited the descriptor would otherwise hold it after this process let go.
	return f, func() error {
		return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
	}, nil
}

// MountName is the file under a node's state directory naming the mount a pull holds
// while it reads billet's guest image: written before the mount is taken and removed
// once it is proved down, so a pull killed between the two leaves the next pull or
// reap the one mount to take down.
const MountName = "container-images.mount"

// mountLimit bounds a read of the mount's file, which holds one path.
const mountLimit = 4096

// Mount is the mount a pull recorded: its point, and where it was taken. A mount
// exists only in the mount namespace that took it, which a systemd unit's PrivateTmp
// makes its own, and only until the host next boots.
type Mount struct {
	Point string
	// Boot is /proc/sys/kernel/random/boot_id where the mount was taken.
	Boot string
	// Namespace is /proc/self/ns/mnt's link, `mnt:[<inode>]`, where it was taken.
	Namespace string
}

var (
	bootPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	namespacePattern = regexp.MustCompile(`^mnt:\[\d+\]$`)
)

// Check refuses a mount whose point is not a pull's, or whose boot or namespace is not
// in the form the kernel gives it.
func (m Mount) Check() error {
	if err := CheckMount(m.Point); err != nil {
		return err
	}

	if !bootPattern.MatchString(m.Boot) {
		return fmt.Errorf("%q is not a boot id", m.Boot)
	}

	if !namespacePattern.MatchString(m.Namespace) {
		return fmt.Errorf("%q is not a mount namespace", m.Namespace)
	}

	return nil
}

// RecordMount names m as the mount a pull is about to take, durably, before it is
// taken, with the state directory whose lock the pull holds. Called only under that
// lock.
func RecordMount(stateDir string, m Mount) error {
	if err := m.Check(); err != nil {
		return err
	}

	mnt := m.Point

	own, err := filepath.Abs(stateDir)
	if err != nil {
		return fmt.Errorf("cannot resolve %s: %w", stateDir, err)
	}

	// NOTHING IS RECORDED THAT COULD NOT BE READ BACK: a pull mounts only over a record
	// the next one can act on.
	payload := own + "\n" + m.Boot + "\n" + m.Namespace + "\n" + mnt + "\n"
	if strings.ContainsAny(own, "\n\x00") || len(payload) > mountLimit {
		return fmt.Errorf("the state directory %q cannot be named in a mount's record", own)
	}

	_, err = durablefile.Installer{}.Install(stateDir, MountName, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, payload)

		return err
	})
	if err != nil {
		return fmt.Errorf("cannot record the mount %s will take: %w", mnt, err)
	}

	return nil
}

// PendingMount returns the mount a pull recorded and did not prove down. No file
// answers false with no error. Anything else that is not the record this process's own
// user wrote for this state directory is an error, could not tell: a file another
// account owns or may write, one moved here from another state directory (whose lock
// is not the one held), or one that names something other than a pull's mount point.
// THE STATE DIRECTORY IS THE SERVICE ACCOUNT'S, so its word is no proof; the owner is.
func PendingMount(stateDir string) (Mount, bool, error) {
	path := filepath.Join(stateDir, MountName)

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Mount{}, false, nil
	}

	if err != nil {
		return Mount{}, false, fmt.Errorf("cannot read %s: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(st.Uid) != int64(mountOwner()) || info.Mode().Perm()&0o022 != 0 {
		return Mount{}, false, fmt.Errorf("%s was not written by this pull's own user alone", path)
	}

	body, err := regularfile.ReadAllLimited(f, path, mountLimit)
	if err != nil {
		return Mount{}, false, err
	}

	lines := strings.Split(string(body), "\n")
	if len(lines) != 5 || lines[4] != "" {
		return Mount{}, false, fmt.Errorf("%s is not a state directory, a boot, a namespace and a mount point", path)
	}

	own, err := filepath.Abs(stateDir)
	if err != nil {
		return Mount{}, false, fmt.Errorf("cannot resolve %s: %w", stateDir, err)
	}

	if lines[0] != own {
		return Mount{}, false, fmt.Errorf("%s was written for another state directory", path)
	}

	m := Mount{Boot: lines[1], Namespace: lines[2], Point: lines[3]}
	if err := m.Check(); err != nil {
		return Mount{}, false, fmt.Errorf("%s: %w", path, err)
	}

	return m, true, nil
}

// mountOwner is the user a mount's record must be owned by: this process's, which is
// root for every pull that mounts.
var mountOwner = os.Geteuid

// ClearMount removes the record of a mount, once it is proved down.
func ClearMount(stateDir string) error {
	if err := os.Remove(filepath.Join(stateDir, MountName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot clear the record of a mount: %w", err)
	}

	return nil
}

// CheckMount refuses a path that is not a pull's mount point, `<staging>/pull-*/rootfs`
// or `<staging>/sideload-*/rootfs`, absolute and clean: the one shape a pull makes,
// and the only one a later pull may take down on the file's word.
func CheckMount(mnt string) error {
	parent := filepath.Base(filepath.Dir(mnt))
	pulls := strings.HasPrefix(parent, "pull-") || strings.HasPrefix(parent, "sideload-")

	if !filepath.IsAbs(mnt) || filepath.Clean(mnt) != mnt || filepath.Base(mnt) != "rootfs" || !pulls ||
		strings.ContainsAny(mnt, "\n\x00") {
		return fmt.Errorf("%q is not a pull's mount point", mnt)
	}

	return nil
}
