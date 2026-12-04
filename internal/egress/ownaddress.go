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

// ErrOwnAddressUnlearned refuses a full workspace's or a browser session's start on a node that
// learns its own address and has learned none (#1437): every public address would be reached,
// its router's among them.
var ErrOwnAddressUnlearned = errors.New("egress: this node learns its own public address " +
	"(node.egress.own_address) and has learned none yet, so it starts no workspace whose egress is full " +
	"and no browser session")

// OwnAddresses is a node's own public IPv4 addresses, as its probe answered them
// (node.egress.own_address, #1437): every one answered within OwnAddressKeep of the newest,
// at most MaxOwnAddresses, kept in a file under the node's state directory so a probe that
// fails after a restart still refuses what was learned before it. They are added to what
// every workspace is refused, beside the host's own networks.
//
// THE PROBE'S ANSWER CAN ONLY ADD AN ADDRESS TO REFUSE, never open one: a probe that lies
// refuses some public address to workspaces, and one that answers nothing keeps what was
// learned. It is trusted to name the address in use, as it must be to learn one at all: one that
// lies about it, by answering the old address after a change or others enough to age the real
// one out, leaves that address unrefused. Nothing it answered is logged above debug or quoted:
// on a node at home it is the owner's home address.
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
	// unread is the last reason the record could not be read, said once until it changes,
	// since every attach and sweep reads what is held.
	unread string
	// unsaved says what is held has not been written since it changed: written again at every
	// Learn, whatever the probe answers, until it is.
	unsaved bool
}

// Refuses says whether this node refuses its own address: it learns one and holds at least one.
func (o *OwnAddresses) Refuses() bool { return len(o.Held()) > 0 }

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

	recorded, err := o.read()
	if err != nil {
		if err.Error() != o.unread {
			o.unread = err.Error()
			o.log.Error("could not read the own addresses this node learned before, so only those it learns now "+
				"are refused to workspaces, and the record is not written over; it is read again at every sweep",
				"path", o.path, "error", err)
		}

		return
	}

	// WHAT THIS PROCESS LEARNED IS NEWER THAN ANYTHING RECORDED BEFORE IT: a record read only now,
	// written while the clock ran ahead, must not age out what was answered meanwhile.
	o.loaded, o.unread = true, ""
	o.seen = mergeSeen(after(o.seen, newestOf(recorded)), recorded)
}

// newestOf is the newest time seen holds, zero for none.
func newestOf(seen []seenAddress) time.Time {
	var newest time.Time

	for _, s := range seen {
		if s.last.After(newest) {
			newest = s.last
		}
	}

	return newest
}

// after is seen with every time after floor, their order kept: walked from the oldest, each is
// moved to just after the one before it (floor for the first) when it is not already later.
func after(seen []seenAddress, floor time.Time) []seenAddress {
	out := slices.Clone(seen)

	slices.SortStableFunc(out, func(x, y seenAddress) int { return x.last.Compare(y.last) })

	for i := range out {
		if !out[i].last.After(floor) {
			out[i].last = floor.Add(time.Nanosecond)
		}

		floor = out[i].last
	}

	return out
}

// read reads o's record: none when it is not there. HELD TO WHAT THE WRITER WRITES AND THE PROBE
// ADMITS, one document and public addresses alone: a damaged record that named an internal or
// unspecified address would otherwise have the node say it refuses its own address.
func (o *OwnAddresses) read() ([]seenAddress, error) {
	raw, err := regularfile.ReadFile(o.path, maxOwnAddressRecord, regularfile.Options{NoFollow: true})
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

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) || rec.Schema != ownAddressSchema ||
		rec.Addresses == nil || len(rec.Addresses) > MaxOwnAddresses {
		return nil, errors.New("egress: the own-address record is not one this billet writes")
	}

	out := make([]seenAddress, 0, len(rec.Addresses))

	for _, r := range rec.Addresses {
		a, err := netip.ParseAddr(r.Address)
		if err != nil || !a.Is4() || !o.public(a) || r.LastSeen.IsZero() {
			return nil, errors.New("egress: the own-address record holds an entry that is not a public IPv4 " +
				"address seen")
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

// ownAddressWords stands for an own address in an error.
const ownAddressWords = "[this node's own address]"

// scrubbedError is an error whose words named an own address, with each written as
// ownAddressWords. It matches what the original matches (errors.Is, errors.As) and unwraps to
// nothing, so no chain reaches the original's words.
type scrubbedError struct {
	msg  string
	orig error
}

func (e *scrubbedError) Error() string        { return e.msg }
func (e *scrubbedError) Is(target error) bool { return errors.Is(e.orig, target) }

//nolint:forbidigo // As's own contract takes any target, so it can only hand the target on as errors.As does.
func (e *scrubbedError) As(target any) bool { return errors.As(e.orig, target) }

// scrub is err with every address this node holds as its own written as ownAddressWords: nft
// quotes a script's line it refuses, and a workspace's rules name the address (#1437), which
// must reach no log, no command result and no ledger. An error naming none is err.
func (o *OwnAddresses) scrub(err error) error {
	held := o.Held()
	if err == nil || len(held) == 0 {
		return err
	}

	msg := err.Error()
	scrubbed := msg

	for _, a := range held {
		scrubbed = strings.ReplaceAll(scrubbed, a.String(), ownAddressWords)
	}

	if scrubbed == msg {
		return err
	}

	return &scrubbedError{msg: scrubbed, orig: err}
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

	seen, err := o.read()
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
// node that learns no address. What is held and not yet written is written, whatever the probe
// answered, over a record read again first: one that cannot be read is never written over, and
// one that changed is merged.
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
	}

	o.mu.Lock()
	o.loadLocked()

	if err == nil {
		o.seen = mergeSeen(o.seen, []seenAddress{{addr: addr, last: answeredAt(o.seen, o.now().UTC())}})
		o.unsaved = true
	}

	loaded, unsaved, held := o.loaded, o.unsaved, len(o.seen)
	o.mu.Unlock()

	if err == nil {
		o.log.Debug("this node's own-address probe answered", "address", addr, "held", held)
	}

	// A RECORD THAT COULD NOT BE READ IS NOT WRITTEN OVER: what it held is not known, and this
	// process refuses what it learned all the same.
	if !loaded || !unsaved {
		return
	}

	recorded, err := o.read()
	if err != nil {
		o.log.Error("could not read the own addresses this node keeps before writing them, so it does not write "+
			"over them; it refuses what it learned all the same, and tries again at the next sweep", "error", err)

		return
	}

	o.mu.Lock()

	o.seen = mergeSeen(o.seen, recorded)
	keep := slices.Clone(o.seen)
	o.mu.Unlock()

	if err := o.write(keep); err != nil {
		o.log.Error("could not keep this node's own addresses for its next process, which refuses only what it "+
			"learns itself until this is written; it is written again at the next sweep", "error", err)

		return
	}

	o.mu.Lock()
	o.unsaved = false
	o.mu.Unlock()
}

// answeredAt is when an answer is seen: now, or just after the newest time held when the clock is
// not ahead of it. NO ADDRESS IS NEWER THAN THE ONE JUST ANSWERED, and a clock that stepped back
// would otherwise judge the address in use a week older than one it recorded, or tie it with the
// others and order it by its bytes; times recorded are never rewritten, so the clock's return ages
// nothing out early.
func answeredAt(seen []seenAddress, now time.Time) time.Time {
	if newest := newestOf(seen); !now.After(newest) {
		return newest.Add(time.Nanosecond)
	}

	return now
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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.probe, http.NoBody)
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
