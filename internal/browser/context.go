package browser

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A CONTEXT (#1023) is an application's saved browser state, owned by the application
// and named by an external id it chooses. Each save is a version, sealed and kept in an
// object store, and a session starts from the context's READY version. One persisting
// session at a time is a context's writer.

// VersionState is where a version is in its life. The vocabulary is closed in Go.
type VersionState string

const (
	// VersionSaving is a save in flight: its writer's release was asked, and its object
	// not yet proved kept.
	VersionSaving VersionState = "saving"
	// VersionReady is a version whose sealed object was read back and verified: the one
	// a session starts from.
	VersionReady VersionState = "ready"
	// VersionFailed is a save that kept nothing new, with its reason. The READY version
	// before it is kept.
	VersionFailed VersionState = "failed"
	// VersionSuperseded is a READY version a newer one replaced, whose object is removed
	// once no open session started from it.
	VersionSuperseded VersionState = "superseded"
)

// Valid reports whether s is one of the closed vocabulary.
func (s VersionState) Valid() bool {
	switch s {
	case VersionSaving, VersionReady, VersionFailed, VersionSuperseded:
		return true
	default:
		return false
	}
}

// Status is what a context's state is, as the API answers it, derived by
// StatusOf from its versions and its writer.
type Status string

const (
	// StatusEmpty is a context no save has made READY.
	StatusEmpty Status = "empty"
	// StatusReady is a context a session starts from its READY version.
	StatusReady Status = "ready"
	// StatusLocked is a context a persisting session holds: another persisting session
	// is refused (context_locked), and a session that does not persist starts from its
	// READY version.
	StatusLocked Status = "locked"
	// StatusSaving is a context whose writer's save is in flight: a persisting session
	// is refused until it settles (context_not_ready).
	StatusSaving Status = "saving"
	// StatusFailed is a context whose newest save failed; a READY version before it, if
	// any, is still the one a session starts from.
	StatusFailed Status = "failed"
)

// Writer is a context's open persisting session, as a context's admission reads it.
type Writer struct {
	SessionID string
	// Releasing is a writer whose release was asked: its save is in flight.
	Releasing   bool
	RequestedAt time.Time
}

// Context is a context as the ledger holds it.
type Context struct {
	ID            string
	ApplicationID string
	ExternalID    string
	// Chosen is the identity a session's browser chooses, as one JSON object of its
	// chosen fields.
	Chosen string
	// Pinned is the whole identity the context is pinned to, as one JSON object, with
	// the golden and Chrome build it was verified on: empty until a version is READY,
	// and moved forward only by a READY version saved on a newer golden.
	Pinned         string
	PinnedGoldenID string
	PinnedChrome   string
	// EgressPool is the egress the context prefers (#1027), recorded and not acted on.
	EgressPool string
	// Stealth is always false: #1033 does not exist yet, and a context asking for it is
	// refused.
	Stealth      bool
	ReadyVersion string
	Epoch        int64
	CreatedAt    time.Time
	CreatedBy    string
	DeletedAt    time.Time
	DeletedBy    string
}

// Stands reports whether the context is not deleted.
func (c *Context) Stands() bool { return c.DeletedAt.IsZero() }

// Version is one save of a context as the ledger holds it.
type Version struct {
	ID        string
	ContextID string
	SessionID string
	State     VersionState
	// GoldenID, Chrome and Identity are the golden, Chrome build and identity its writer
	// ran with, which a READY version pins its context to.
	GoldenID string
	Chrome   string
	Identity string
	// ObjectKey is where its sealed object is, in the store Store names, and DataKeyID the
	// data key it is sealed under.
	ObjectKey string
	Store     string
	DataKeyID string
	// PlainSize and PlainDigest are what its writer's node said of the profile it
	// saved; SealedSize is its object's size.
	PlainSize   int64
	PlainDigest string
	SealedSize  int64
	Reason      string
	SaveBy      time.Time
	CreatedAt   time.Time
	SettledAt   time.Time
	// BlobGoneAt is when its object was proved gone.
	BlobGoneAt time.Time
}

// StatusOf is a context's status from its writer, if it has one, and its newest version.
func StatusOf(c *Context, writer *Writer, newest *Version) Status {
	switch {
	case writer != nil && writer.Releasing:
		return StatusSaving
	case writer != nil:
		return StatusLocked
	case newest != nil && newest.State == VersionSaving:
		// A SAVE STILL RECORDED IN FLIGHT whose writer has ended: it settles failed in the
		// transaction that ended its writer, so this is a moment's reading.
		return StatusSaving
	case newest != nil && newest.State == VersionFailed:
		return StatusFailed
	case c.ReadyVersion != "":
		return StatusReady
	default:
		return StatusEmpty
	}
}

// MaxExternalID bounds an external id, and MaxEgressPool an egress pool's name.
const (
	MaxExternalID = 256
	MaxEgressPool = 64
)

// CheckExternalID says an external id is one billet keeps: 1 to 256 bytes of printable
// UTF-8, with no space at either end and no U+FFFD. An application names one context a
// connection of its own end user, so the id is the application's, never parsed.
func CheckExternalID(id string) error {
	return checkName("an external id", id, MaxExternalID)
}

// CheckEgressPool says an egress pool's name is one billet keeps: empty for none, or 1
// to 64 bytes of printable UTF-8 with no space at either end and no U+FFFD.
func CheckEgressPool(pool string) error {
	if pool == "" {
		return nil
	}

	return checkName("an egress pool", pool, MaxEgressPool)
}

func checkName(what, s string, limit int) error {
	switch {
	case s == "" || len(s) > limit:
		return fmt.Errorf("%s is 1 to %d bytes", what, limit)
	case !utf8.ValidString(s):
		return fmt.Errorf("%s is UTF-8", what)
	case strings.TrimSpace(s) != s:
		return fmt.Errorf("%s has no space at either end", what)
	}

	for _, r := range s {
		// NO REPLACEMENT CHARACTER: a JSON decoder writes one for every byte that is not
		// UTF-8, so two different names sent malformed would be one name kept.
		if r == utf8.RuneError {
			return fmt.Errorf("%s holds no replacement character (U+FFFD)", what)
		}

		if !unicode.IsPrint(r) {
			return fmt.Errorf("%s holds only printable characters, not %U", what, r)
		}
	}

	return nil
}

// ErrNotChrome is a product that is not Chrome/<build>.
var ErrNotChrome = errors.New("browser: not a Chrome build")

// ChromeBuild is the build a product names: "Chrome/158.0.7600.12" is 158.0.7600.12.
func ChromeBuild(product string) (string, error) {
	build, ok := strings.CutPrefix(product, "Chrome/")
	if !ok {
		return "", ErrNotChrome
	}

	if _, err := parseBuild(build); err != nil {
		return "", err
	}

	return build, nil
}

// CompareBuilds orders two Chrome builds by their four numbers: negative when a is
// older, zero when the same, positive when newer.
func CompareBuilds(a, b string) (int, error) {
	pa, err := parseBuild(a)
	if err != nil {
		return 0, err
	}

	pb, err := parseBuild(b)
	if err != nil {
		return 0, err
	}

	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1, nil
			}

			return 1, nil
		}
	}

	return 0, nil
}

func parseBuild(build string) ([4]int, error) {
	var out [4]int

	parts := strings.Split(build, ".")
	if len(parts) != len(out) {
		return out, fmt.Errorf("%w: %q has not four numbers", ErrNotChrome, build)
	}

	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || len(p) > 6 || (len(p) > 1 && p[0] == '0') {
			return out, fmt.Errorf("%w: %q", ErrNotChrome, build)
		}

		out[i] = n
	}

	return out, nil
}
