package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspacenet"
)

const (
	// OwnAddressKeep is how long an address the probe answered is kept after the newest one
	// was last seen (#1437): a node behind several uplinks, or carrier-grade NAT, can be
	// answered another at each probe, and each is refused.
	OwnAddressKeep = 7 * 24 * time.Hour
	// MaxOwnAddresses is the most addresses kept: the newest seen, past which the oldest
	// goes.
	MaxOwnAddresses = 8
	// ownAddressTimeout bounds one probe whole, its connection, its TLS and its body.
	ownAddressTimeout = 5 * time.Second
	// maxOwnAddressBody is the most a probe's answer may be: an address and its newline,
	// with room for a server that pads it.
	maxOwnAddressBody = 256
	// maxOwnAddressRecord bounds the record a node keeps.
	maxOwnAddressRecord = 4096
	ownAddressSchema    = 1
)

// ErrOwnAddressUnknown is a probe whose answer is not one public IPv4 address, or that
// answered nothing. Nothing the probe answered is quoted.
var ErrOwnAddressUnknown = errors.New("egress: the probe did not answer one public IPv4 address")

// ErrOwnAddressUnlearned refuses a full workspace's start on a node that learns its own
// address and has learned none (#1437): every public address would be reached, its router's
// among them.
var ErrOwnAddressUnlearned = errors.New("egress: this node learns its own public address " +
	"(node.egress.own_address) and has learned none yet, so it starts no workspace whose egress is full")

// OwnAddresses is a node's own public IPv4 addresses, as its probe answered them
// (node.egress.own_address, #1437): every one answered within OwnAddressKeep of the newest,
// at most MaxOwnAddresses, kept in a file under the node's state directory so a probe that
// fails after a restart still refuses what was learned before it. They are added to what
// every workspace is refused, beside the host's own networks.
//
// THE PROBE'S ANSWER CAN ONLY ADD AN ADDRESS TO REFUSE, never open one: a probe that lies
// refuses some public address to workspaces, and one that answers nothing keeps what was
// learned. Nothing it answered is logged above debug or quoted: on a node at home it is the
// owner's home address.
type OwnAddresses struct {
	path  string
	probe string
	log   *slog.Logger
	files durablefile.Installer
	// client asks the probe; public says whether an answer is a public address, which a test
	// widens to the documentation networks; now is the clock an answer is seen at.
	client  *http.Client
	public  func(netip.Addr) bool
	now     func() time.Time
	timeout time.Duration

	// learning is held across one probe and its record, so two never race their writes; mu
	// guards what is held, which a sweep reads while a probe runs.
	learning sync.Mutex
	mu       sync.Mutex
	loaded   bool
	seen     []seenAddress
}

type seenAddress struct {
	addr netip.Addr
	last time.Time
}

// ownAddressRecord is the file's shape.
type ownAddressRecord struct {
	Schema    int                `json:"schema"`
	Addresses []ownAddressRecent `json:"addresses"`
}

type ownAddressRecent struct {
	Address  string    `json:"address"`
	LastSeen time.Time `json:"last_seen"`
}

// NewOwnAddresses returns a node's own addresses as probe answers them, kept at path. An
// empty probe is a node that learns none.
func NewOwnAddresses(path, probe string, log *slog.Logger) *OwnAddresses {
	return &OwnAddresses{
		path: path, probe: probe, log: log,
		client: ownAddressClient(), public: workspacenet.IsPublic, now: time.Now, timeout: ownAddressTimeout,
	}
}

// ownAddressClient is billet's own bounded client for the probe: no proxy from the
// environment, no redirect, no connection kept, the system's roots, and a bound on its
// headers; the caller bounds the whole of it in time.
func ownAddressClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 16 << 10,
			TLSHandshakeTimeout:    ownAddressTimeout,
			ResponseHeaderTimeout:  ownAddressTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Configured says whether this node learns its own address at all.
func (o *OwnAddresses) Configured() bool { return o != nil && o.probe != "" }

// Held is every address this node refuses as its own, newest first: none for a node that
// learns none, or has learned none yet. A record that cannot be read is said, and what this
// process learned is held all the same.
func (o *OwnAddresses) Held() []netip.Addr {
	if !o.Configured() {
		return nil
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	o.loadLocked()

	out := make([]netip.Addr, 0, len(o.seen))
	for _, s := range o.seen {
		out = append(out, s.addr)
	}

	return out
}

// prefixes is Held as /32s.
func (o *OwnAddresses) prefixes() []netip.Prefix {
	held := o.Held()

	out := make([]netip.Prefix, 0, len(held))
	for _, a := range held {
		out = append(out, netip.PrefixFrom(a, 32))
	}

	return out
}

// loadLocked reads the record once it can: a record that is not there is none, and one that
// cannot be read is asked again next time, holding what this process learned meanwhile.
// The caller holds mu.
func (o *OwnAddresses) loadLocked() {
	if o.loaded {
		return
	}

	recorded, err := readOwnAddresses(o.path)
	if err != nil {
		o.log.Error("could not read the own addresses this node learned before, so only those it learns now are "+
			"refused to workspaces; this is read again at the next sweep", "path", o.path, "error", err)

		return
	}

	o.loaded = true
	o.seen = mergeSeen(o.seen, recorded)
}

// readOwnAddresses reads the record at path: none when it is not there.
func readOwnAddresses(path string) ([]seenAddress, error) {
	raw, err := regularfile.ReadFile(path, maxOwnAddressRecord, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var rec ownAddressRecord
	if err := dec.Decode(&rec); err != nil {
		return nil, errors.New("egress: the own-address record is not one this billet writes")
	}

	if dec.More() || rec.Schema != ownAddressSchema || len(rec.Addresses) > MaxOwnAddresses {
		return nil, errors.New("egress: the own-address record is not one this billet writes")
	}

	out := make([]seenAddress, 0, len(rec.Addresses))

	for _, r := range rec.Addresses {
		a, err := netip.ParseAddr(r.Address)
		if err != nil || !a.Is4() || r.LastSeen.IsZero() {
			return nil, errors.New("egress: the own-address record holds an entry that is not an IPv4 address seen")
		}

		out = append(out, seenAddress{addr: a, last: r.LastSeen})
	}

	return out, nil
}

// mergeSeen is a and b together, each address once at the later of its times, newest first,
// and only those seen within OwnAddressKeep of the newest, at most MaxOwnAddresses.
func mergeSeen(a, b []seenAddress) []seenAddress {
	byAddr := map[netip.Addr]time.Time{}

	for _, s := range slices.Concat(a, b) {
		if t, ok := byAddr[s.addr]; !ok || s.last.After(t) {
			byAddr[s.addr] = s.last
		}
	}

	out := make([]seenAddress, 0, len(byAddr))
	for addr, last := range byAddr {
		out = append(out, seenAddress{addr: addr, last: last})
	}

	slices.SortFunc(out, func(x, y seenAddress) int {
		if c := y.last.Compare(x.last); c != 0 {
			return c
		}

		return x.addr.Compare(y.addr)
	})

	// KEPT BY THE NEWEST, never by the clock: a probe that fails for a week keeps every
	// address it learned, the one in use among them.
	if len(out) > 0 {
		newest := out[0].last
		out = slices.DeleteFunc(out, func(s seenAddress) bool { return newest.Sub(s.last) > OwnAddressKeep })
	}

	if len(out) > MaxOwnAddresses {
		out = out[:MaxOwnAddresses]
	}

	return out
}

// OwnAddressSeen is one address a node refuses as its own, and when its probe last answered it.
type OwnAddressSeen struct {
	Address  netip.Addr
	LastSeen time.Time
}

// Recorded is what the node's record holds now, newest first, read afresh and changing
// nothing: what `billet check` reports. None for a record that is not there; an error for one
// that cannot be read.
func (o *OwnAddresses) Recorded() ([]OwnAddressSeen, error) {
	if !o.Configured() {
		return nil, nil
	}

	seen, err := readOwnAddresses(o.path)
	if err != nil {
		return nil, err
	}

	out := make([]OwnAddressSeen, 0, len(seen))
	for _, s := range mergeSeen(nil, seen) {
		out = append(out, OwnAddressSeen{Address: s.addr, LastSeen: s.last})
	}

	return out, nil
}

// Ask asks the probe once and keeps nothing: what `billet check` asks. Its error quotes
// nothing the probe said, nor its URL.
func (o *OwnAddresses) Ask(ctx context.Context) (netip.Addr, error) {
	if !o.Configured() {
		return netip.Addr{}, fmt.Errorf("%w: this node learns no own address", ErrOwnAddressUnknown)
	}

	return o.ask(ctx)
}

// Learn asks the probe once and keeps what it answered: a changed address is added, and one
// seen again is seen later. A probe that answers nothing certain changes nothing, and so does a
// node that learns no address.
func (o *OwnAddresses) Learn(ctx context.Context) {
	if !o.Configured() {
		return
	}

	o.learning.Lock()
	defer o.learning.Unlock()

	addr, err := o.ask(ctx)
	if err != nil {
		// NEVER THE ADDRESS, never the URL: a URL may carry a token, and an answer is the owner's.
		o.log.Warn("this node's own-address probe answered nothing certain, so the addresses it learned before "+
			"stay refused to workspaces; it is asked again at the next sweep", "error", err)

		return
	}

	o.mu.Lock()
	o.loadLocked()
	o.seen = mergeSeen(o.seen, []seenAddress{{addr: addr, last: o.now().UTC()}})
	loaded, keep := o.loaded, slices.Clone(o.seen)
	o.mu.Unlock()

	o.log.Debug("this node's own-address probe answered", "address", addr, "held", len(keep))

	// A RECORD THAT COULD NOT BE READ IS NOT WRITTEN OVER: what it held is not known, and this
	// process refuses what it learned all the same.
	if !loaded {
		return
	}

	if err := o.write(keep); err != nil {
		o.log.Error("could not keep this node's own addresses for its next process, which refuses only what it "+
			"learns itself until this is written; it is written again at the next sweep", "error", err)
	}
}

// write installs keep as the record, whole.
func (o *OwnAddresses) write(keep []seenAddress) error {
	rec := ownAddressRecord{Schema: ownAddressSchema, Addresses: make([]ownAddressRecent, 0, len(keep))}
	for _, s := range keep {
		rec.Addresses = append(rec.Addresses, ownAddressRecent{Address: s.addr.String(), LastSeen: s.last})
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	dir := filepath.Dir(o.path)
	if err := o.files.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	_, err = o.files.Install(dir, filepath.Base(o.path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})

	return err
}

// ask is one probe: an HTTPS GET within ownAddressTimeout, answered 200 with one public
// IPv4 address and nothing else but white space, in at most maxOwnAddressBody bytes.
func (o *OwnAddresses) ask(ctx context.Context) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.probe, nil)
	if err != nil || req.URL.Scheme != "https" {
		return netip.Addr{}, fmt.Errorf("%w: its URL is not one billet asks", ErrOwnAddressUnknown)
	}

	req.Header.Set("Accept", "text/plain")

	resp, err := o.client.Do(req)
	if err != nil {
		// THE ERROR NAMES THE URL, so it is not wrapped: only whether it timed out is said.
		if ctx.Err() != nil {
			return netip.Addr{}, fmt.Errorf("%w: it did not answer within %s", ErrOwnAddressUnknown, o.timeout)
		}

		return netip.Addr{}, fmt.Errorf("%w: it could not be reached", ErrOwnAddressUnknown)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("%w: it answered HTTP %d", ErrOwnAddressUnknown, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOwnAddressBody+1))

	switch {
	case err != nil:
		return netip.Addr{}, fmt.Errorf("%w: its answer could not be read whole", ErrOwnAddressUnknown)
	case len(body) > maxOwnAddressBody:
		return netip.Addr{}, fmt.Errorf("%w: its answer is over %d bytes", ErrOwnAddressUnknown, maxOwnAddressBody)
	}

	addr, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil || !addr.Is4() || !o.public(addr) {
		return netip.Addr{}, fmt.Errorf("%w: its answer is not one", ErrOwnAddressUnknown)
	}

	return addr, nil
}
