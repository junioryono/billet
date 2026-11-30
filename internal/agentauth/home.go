package agentauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Home is what a guest needs to mount its owner's credential home: one CephFS
// subvolume, reached with a key whose caps name that subvolume's path and its own
// RADOS namespace and nothing else (measured, docs/reference/records/credential-homes.md).
type Home struct {
	// FSID is the cluster's id, which the kernel client's mount source names.
	FSID string
	// Monitors are the cluster's msgr2 monitor addresses.
	Monitors []netip.AddrPort
	// FS is the CephFS volume.
	FS string
	// Path is the subvolume's path inside the volume, the one the key may mount.
	Path string
	// Entity is the key's cephx name, without `client.`.
	Entity string
	// Key is the entity's cephx secret.
	Key Secret
}

// maxMonitors bounds a home's monitor list: a cluster has an odd handful.
const maxMonitors = 16

var (
	// uuidRe is a cluster fsid as `ceph fsid` prints it.
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// cephTokenRe is a volume or entity name that is one token in the kernel
	// client's mount source, `<entity>@<fsid>.<fs>=<path>`: no `@`, `=`, `/`, `,`
	// or whitespace, each of which would move a boundary in it.
	cephTokenRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// cephxKeyBytes is the length of a cephx secret once decoded: a two-byte type, an
// eight-byte creation time, a two-byte length and sixteen bytes of key (every key
// measured on 19.2.3 and 20.2.0 is 40 base64 characters).
const cephxKeyBytes = 28

// Validate refuses a home a guest could not mount as written, or could mount
// somewhere it should not.
func (h Home) Validate() error {
	if !uuidRe.MatchString(h.FSID) {
		return errors.New("agentauth: a home's fsid is not a cluster id")
	}

	if len(h.Monitors) == 0 || len(h.Monitors) > maxMonitors {
		return fmt.Errorf("agentauth: a home names %d monitors, and it needs 1 to %d", len(h.Monitors), maxMonitors)
	}

	for _, m := range h.Monitors {
		if !m.IsValid() || !m.Addr().Is4() || m.Port() == 0 {
			return errors.New("agentauth: a home's monitor is not an IPv4 address and port")
		}
	}

	if !cephTokenRe.MatchString(h.FS) {
		return errors.New("agentauth: a home's fs is not one token of a mount source")
	}

	if !cephTokenRe.MatchString(h.Entity) {
		return errors.New("agentauth: a home's entity is not one token of a mount source")
	}

	// A SUBVOLUME'S PATH, as `fs subvolume info` prints it: absolute, clean, and
	// under /volumes, so a document that names `/` or `..` is refused here rather
	// than relying on the MDS alone to refuse its mount.
	if !strings.HasPrefix(h.Path, "/volumes/") || path.Clean(h.Path) != h.Path ||
		strings.ContainsAny(h.Path, "\x00,\n") || len(h.Path) > 4096 {
		return errors.New("agentauth: a home's path is not a subvolume's path")
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(h.Key.Reveal())
	if err != nil || len(raw) != cephxKeyBytes {
		return errors.New("agentauth: a home's key is not a cephx secret")
	}

	return nil
}

// homeDocument is a home as MMDS carries it, the one shape with the key in it.
type homeDocument struct {
	FSID     string   `json:"fsid"`
	Monitors []string `json:"monitors"`
	FS       string   `json:"fs"`
	Path     string   `json:"path"`
	Entity   string   `json:"entity"`
	Key      string   `json:"key"`
}

// Document is the home as the guest's metadata carries it, key included. It is the
// only rendering that writes the key, and it refuses a home that is not valid, so
// nothing malformed reaches a guest.
func (h Home) Document() (string, error) {
	if err := h.Validate(); err != nil {
		return "", err
	}

	doc := homeDocument{FS: h.FS, FSID: h.FSID, Path: h.Path, Entity: h.Entity, Key: h.Key.Reveal()}
	for _, m := range h.Monitors {
		doc.Monitors = append(doc.Monitors, m.String())
	}

	b, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("agentauth: encode a home: %w", err)
	}

	return string(b), nil
}

// ParseHome reads a home's document back, refusing anything Document would not
// have written. Its errors never quote the document.
func ParseHome(s string) (Home, error) {
	var doc homeDocument
	if err := decodeStrict(s, &doc); err != nil {
		return Home{}, fmt.Errorf("agentauth: a home's document: %w", err)
	}

	h := Home{FSID: doc.FSID, FS: doc.FS, Path: doc.Path, Entity: doc.Entity, Key: Secret(doc.Key)}

	for _, m := range doc.Monitors {
		addr, err := netip.ParseAddrPort(m)
		if err != nil {
			return Home{}, errors.New("agentauth: a home's monitor is not an address and port")
		}

		h.Monitors = append(h.Monitors, addr)
	}

	if err := h.Validate(); err != nil {
		return Home{}, err
	}

	return h, nil
}

// decodeStrict decodes one bounded JSON object with no field Document would not
// have written, and nothing after it.
func decodeStrict(s string, into any) error {
	if len(s) > maxDocument {
		return fmt.Errorf("it is %d bytes, over %d", len(s), maxDocument)
	}

	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.DisallowUnknownFields()

	if err := dec.Decode(into); err != nil {
		return errors.New("it is not the document billet writes")
	}

	// THE END OF INPUT, NOT ONLY NO FURTHER ELEMENT: More answers false before a stray
	// closing bracket, so the next token must be the end.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("it carries more than one document")
	}

	return nil
}

func (h Home) redacted() string {
	return "agentauth.Home{fs=" + strconv.Quote(h.FS) + ", path=" + strconv.Quote(h.Path) +
		", entity=" + strconv.Quote(h.Entity) + ", key=" + h.Key.String() + "}"
}

// String covers %v and %s.
func (h Home) String() string { return h.redacted() }

// GoString covers %#v.
func (h Home) GoString() string { return h.redacted() }

// Format catches every other verb.
func (h Home) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, h.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the key.
func (h Home) MarshalJSON() ([]byte, error) { return json.Marshal(h.redacted()) }

// LogValue is the slog-safe rendering.
func (h Home) LogValue() slog.Value { return slog.StringValue(h.redacted()) }
