package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/junioryono/billet/internal/workspacenet"
)

// cidrElements is the prefixes a script adds to key's cidr set, failing when it adds none.
func cidrElements(t *testing.T, script, key string) []netip.Prefix {
	t.Helper()

	marker := "add element inet billet_egress_routed cidr_" + key + " { "

	start := strings.Index(script, marker)
	if start < 0 {
		t.Fatalf("the script adds nothing to cidr_%s:\n%s", key, script)
	}

	body, _, closed := strings.Cut(script[start+len(marker):], " }")
	if !closed {
		t.Fatalf("cidr_%s's elements are not closed:\n%s", key, script)
	}

	var out []netip.Prefix

	for _, raw := range strings.Split(body, ", ") {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			t.Fatalf("cidr_%s holds %q: %v", key, raw, err)
		}

		out = append(out, p)
	}

	return out
}

// covered reports whether any of prefixes holds addr.
func covered(prefixes []netip.Prefix, addr string) bool {
	a := netip.MustParseAddr(addr)

	return slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(a) })
}

// workspaceListing is what nft lists of tables holding a workspace's rules rendered from b,
// each rule its own entry, as a sweep reads them.
func workspaceListing(b binding) func(call string) string {
	verdict := func(name, key, chain string) string {
		return `{"map":{"name":"` + name + `","elem":[[` + key + `,{"jump":{"target":"` + chain + `"}}]]}}`
	}

	iface, number := fmt.Sprintf("%q", b.iface), strconv.FormatUint(uint64(b.mark), 10)
	rules := workspacenet.ScriptRules(baseScript() + attachScript(b))

	return func(call string) string {
		var (
			table   string
			entries []string
		)

		switch {
		case strings.Contains(call, "inet billet_egress_routed"):
			table = "inet billet_egress_routed "
			entries = []string{verdict("guests", iface, "job_"+b.key), verdict("replies", number, "reply_"+b.key)}
		case strings.Contains(call, "ip billet_egress_nat"):
			table = "ip billet_egress_nat "
			entries = []string{verdict("jobs", number, "dns_"+b.key), verdict("owners", number, "own_"+b.key)}
		default:
			table = "bridge billet_egress "
		}

		for chain, n := range rules {
			if name, ours := strings.CutPrefix(chain, table); ours {
				for range n {
					entries = append(entries, `{"rule":{"chain":"`+name+`"}}`)
				}
			}
		}

		return `{"nftables":[` + strings.Join(entries, ",") + `]}`
	}
}

// mutableLocals is a host's addresses a test changes between sweeps.
type mutableLocals struct {
	mu    sync.Mutex
	local []netip.Prefix
}

func (m *mutableLocals) read() ([]netip.Prefix, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.local), nil
}

func (m *mutableLocals) set(local ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.local = nil
	for _, raw := range local {
		m.local = append(m.local, netip.MustParsePrefix(raw))
	}
}

// A PUBLIC WORKSPACE REACHES EVERY PUBLIC DESTINATION AND NOTHING ELSE (#1320): its cidr set is
// written whole with every public range but the host's own networks, after the refusal of
// every internal range, its file is schema 3 and reads back public, and its resolver answers
// every name.
func TestAPublicWorkspaceReachesEveryPublicDestinationAndNothingElse(t *testing.T) {
	t.Parallel()

	locals := &mutableLocals{}
	locals.set("45.12.7.130/26", "10.9.0.5/24")

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Ready(); err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	cidr := cidrElements(t, script, guestKey)

	for _, reached := range []string{"1.1.1.1", "8.8.8.8", "140.82.112.3", "45.12.7.127", "45.12.7.192"} {
		if !covered(cidr, reached) {
			t.Errorf("a public workspace's list does not reach %s", reached)
		}
	}

	// THE HOST'S OWN NETWORK, public addresses and all, and everything else not public.
	for _, refused := range []string{"45.12.7.129", "45.12.7.191", "10.9.0.7", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "127.0.0.1", "224.0.0.251", "255.255.255.255"} {
		if covered(cidr, refused) {
			t.Errorf("a public workspace's list reaches %s", refused)
		}
	}

	// THE INTERNAL RANGES ARE REFUSED BEFORE THE LIST IS READ, and its set is written whole.
	deny := strings.Index(script, "ip daddr { 10.0.0.0/8")
	accept := strings.Index(script, "ip daddr @cidr_"+guestKey+" accept")

	if deny < 0 || accept < 0 || deny > accept ||
		!strings.Contains(script, "flush set inet billet_egress_routed cidr_"+guestKey) {
		t.Errorf("the internal ranges are not refused before the public list, or its set is not written whole:\n%s",
			script)
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if file.Schema != publicSchema || !file.Public || !file.Listed || len(file.Allow) != 0 {
		t.Errorf("the public workspace's file is %+v, want schema %d, public and listed, with no list", file,
			publicSchema)
	}

	back, err := policyOf(file)
	if err != nil || !back.IsPublic() || !back.Listed() {
		t.Errorf("the file reads back as %+v (%v), want the public policy", back, err)
	}

	if !h.live[guestKey].fwd.policy.AllowsName("anything.at.all.example") {
		t.Error("a public workspace's resolver refuses a name")
	}
}

// THE HOST'S NETWORKS ARE READ AGAIN AT EVERY SWEEP (#1320): a network the host joined since a
// public workspace's rules were written is taken out of its list at once, never left inside a
// public range.
func TestAPublicWorkspacesListFollowsTheHostsNetworks(t *testing.T) {
	t.Parallel()

	locals := &mutableLocals{}
	locals.set("10.9.0.5/24")

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	// ITS RULES HELD AS WRITTEN, so a sweep judges only whether the host's networks moved.
	local, err := locals.read()
	if err != nil {
		t.Fatal(err)
	}

	listing := workspaceListing(h.live[guestKey].binding(local))

	f.mu.Lock()
	f.tableListing = listing
	f.mu.Unlock()

	before := len(f.allScripts())

	if first := cidrElements(t, scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey), guestKey); !covered(first, "45.12.7.140") {
		t.Fatal("a public workspace's first list does not reach 45.12.7.140")
	}

	// THE SAME NETWORKS: nothing is written again.
	h.verify(t.Context())

	if n := len(f.allScripts()); n != before {
		t.Fatalf("a sweep with the host's networks unchanged wrote %d scripts", n-before)
	}

	locals.set("10.9.0.5/24", "45.12.7.130/26")
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("a sweep after the host joined a network wrote nothing")
	}

	if now := cidrElements(t, scripts[len(scripts)-1], guestKey); covered(now, "45.12.7.140") ||
		!covered(now, "8.8.8.8") || !strings.Contains(scripts[len(scripts)-1], "flush set inet billet_egress_routed cidr_"+guestKey) {
		t.Errorf("after the host joined 45.12.7.128/26 the public list was written as %v", now)
	}
}

// ONLY A WORKSPACE'S EGRESS IS EVERY PUBLIC DESTINATION (#1320): a tier's bridge guest has no
// rules keeping it from the internal ranges but the role's guard, so it is refused one.
func TestAPublicPolicyIsAWorkspacesAlone(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	err := h.Attach(t.Context(), aGuest(), Public())
	if err == nil || !strings.Contains(err.Error(), "only a workspace's egress is every public destination") {
		t.Fatalf("a bridge guest given a public policy = %v, want refused", err)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "job_"+guestKey) {
			t.Fatalf("a refused public bridge guest had rules written:\n%s", s)
		}
	}
}

// A PUBLIC GUEST'S RECORD IS SCHEMA 3 AND ONLY ITS, read as strictly as every record: public on
// another schema, schema 3 without it, or public with a list, unlisted or on a bridge, is a file
// this cannot read as it says.
func TestAPublicGuestsRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	good := attachmentFile{Schema: publicSchema, Key: guestKey, Interface: "bw-7", Kind: Routed, Network: "bw-7",
		Listed: true, Public: true, Gateway: "127.0.0.1/30", Upstream: "127.0.0.1:5353"}

	encode := func(f attachmentFile) []byte {
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}

		return raw
	}

	if _, err := parseRecord(encode(good), guestKey); err != nil {
		t.Fatalf("a public guest's record was refused: %v", err)
	}

	for name, mutate := range map[string]func(*attachmentFile){
		"public on schema 2":    func(f *attachmentFile) { f.Schema = recordSchema },
		"schema 3, not public":  func(f *attachmentFile) { f.Public = false },
		"public with a list":    func(f *attachmentFile) { f.Allow = []string{"example.com"} },
		"public and not listed": func(f *attachmentFile) { f.Listed = false },
		"public on a bridge":    func(f *attachmentFile) { f.Kind = BridgePort },
	} {
		bad := good
		mutate(&bad)

		if _, err := parseRecord(encode(bad), guestKey); err == nil {
			t.Errorf("%s: the record was read", name)
		}
	}
}

// A PUBLIC GUEST'S RESOLVER ANSWERS EVERY NAME AND ADMITS NOTHING (#1320): every public address
// is on its list already, and its bounded set would fill and fail its queries; the names are
// still recorded.
func TestAPublicGuestsResolverAnswersEveryNameAndAdmitsNothing(t *testing.T) {
	t.Parallel()

	j := &journal{}
	f := aForwarder(Public(), j, errors.New("the set is full"))
	q := aQuery(t, "anything.example.", dnsmessage.TypeA)

	resp := f.answer(t.Context(), q, func(context.Context, []byte) ([]byte, error) {
		j.add("forwarded")

		return anAnswer(t, q, nil, anAddr), nil
	})

	if got := rcode(t, resp); got != dnsmessage.RCodeSuccess {
		t.Fatalf("rcode = %v, want an answer", got)
	}

	if got := j.all(); !slices.Equal(got, []string{"forwarded"}) {
		t.Fatalf("events = %q, want the query forwarded and nothing admitted", got)
	}

	if rec := f.rec.freeze(counts{}); !slices.Equal(rec.Names[anAddr], []string{"anything.example"}) {
		t.Errorf("the name answered was not recorded: %+v", rec.Names)
	}
}
