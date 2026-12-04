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

		entries = append(entries, baseChains(call)...)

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
	local, err := h.networks()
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

	many := make([]string, MaxDeny+1)
	for i := range many {
		many[i] = fmt.Sprintf("198.51.%d.0/24", i)
	}

	for name, c := range map[string]struct {
		mutate func(*attachmentFile)
		want   string
	}{
		"public on schema 2":      {func(f *attachmentFile) { f.Schema = recordSchema }, "is schema 2, public true"},
		"schema 3, not public":    {func(f *attachmentFile) { f.Public = false }, "is schema 3, public false"},
		"public with a list":      {func(f *attachmentFile) { f.Allow = []string{"example.com"} }, "is public and names a list"},
		"public and not listed":   {func(f *attachmentFile) { f.Listed = false }, "is public and names a list"},
		"public on a bridge":      {func(f *attachmentFile) { f.Kind = BridgePort }, "is public and names a list"},
		"a deny list on a bridge": {func(f *attachmentFile) { f.Kind, f.Public, f.Deny = BridgePort, false, []string{"203.0.113.7/32"} }, "names a deny list and is not"},
		"a deny list unlisted":    {func(f *attachmentFile) { f.Listed, f.Public, f.Deny = false, false, []string{"203.0.113.7/32"} }, "names a deny list and is not"},
		"a deny list too long":    {func(f *attachmentFile) { f.Deny = many }, fmt.Sprintf("names more than %d", MaxDeny)},
	} {
		bad := good
		c.mutate(&bad)

		if _, err := parseRecord(encode(bad), guestKey); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the record answered %v, want refused saying %q", name, err, c.want)
		}
	}

	// A FIELD SCHEMA 3 DOES NOT HAVE is a record this cannot read as it says, and a deny entry
	// that does not parse reads as no policy.
	unknown := strings.Replace(string(encode(good)), `"public":true`, `"public":true,"denny":["203.0.113.7/32"]`, 1)
	if unknown == string(encode(good)) {
		t.Fatal("the record has changed, so this edit tests nothing")
	}

	if _, err := parseRecord([]byte(unknown), guestKey); err == nil || !strings.Contains(err.Error(),
		"a field \"denny\" it does not have") {
		t.Errorf("a schema 3 record with a field it does not have answered %v, want refused", err)
	}

	// TWICE, OR SPELLED IN ANOTHER CASE: encoding/json takes the last of two, and any case.
	for name, c := range map[string]struct{ edit, want string }{
		"twice":        {`"public":true,"listed":true`, `names "listed" twice`},
		"a null":       {`"public":true,"deny":null`, `names "deny" as null`},
		"another case": {`"Public":true`, `a field "Public" it does not have`},
	} {
		bad := strings.Replace(string(encode(good)), `"public":true`, c.edit, 1)
		if bad == string(encode(good)) {
			t.Fatalf("%s: the record has changed, so this edit tests nothing", name)
		}

		if _, err := parseRecord([]byte(bad), guestKey); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: a schema 3 record answered %v, want refused saying %q", name, err, c.want)
		}
	}

	unparsed := good
	unparsed.Deny = []string{"203.0.113.7"}

	file, err := parseRecord(encode(unparsed), guestKey)
	if err != nil {
		t.Fatalf("a record with a deny entry that does not parse was refused before its policy: %v", err)
	}

	if _, err := policyOf(file); err == nil || !strings.Contains(err.Error(), "203.0.113.7") {
		t.Errorf("a deny entry that does not parse answered %v, want refused", err)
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

// refusedRanges is the prefixes a workspace's script refuses whatever its list, failing when it
// refuses none.
func refusedRanges(t *testing.T, script string) []netip.Prefix {
	t.Helper()

	key := guestKey

	for _, line := range strings.Split(script, "\n") {
		body, ok := strings.CutPrefix(line, "add rule inet billet_egress_routed job_"+key+" ip daddr { ")
		if !ok || !strings.HasSuffix(body, " } goto deny_"+key) {
			continue
		}

		var out []netip.Prefix

		for _, raw := range strings.Split(strings.TrimSuffix(body, " } goto deny_"+key), ", ") {
			if p, err := netip.ParsePrefix(raw); err == nil {
				out = append(out, p)
			}
		}

		if len(out) > 1 {
			return out
		}
	}

	t.Fatalf("the script refuses no ranges of %s:\n%s", key, script)

	return nil
}

// A WORKSPACE IS REFUSED THE HOST'S NETWORKS AND THE OPERATOR'S DENY LIST AT EVERY LEVEL (#1320):
// a limited one whose list names the host's public LAN and a denied address is refused both
// before its list is read, the networks its interfaces and its link routes are on and the deny
// list among the internal ranges; and its file keeps the deny list, as schema 3.
func TestAWorkspaceIsRefusedTheHostsNetworksAndTheDenyListAtEveryLevel(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}, nil
	}
	h.locals = func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26"), netip.MustParsePrefix("10.9.0.5/24")}, nil
	}
	h.Prepare(t.Context())

	p, err := listed(t, "45.12.7.0/24", "203.0.113.0/24", "example.com").WithDeny(
		[]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), p); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	refused := refusedRanges(t, script)

	for _, want := range []string{"45.12.7.128/26", "203.0.114.0/24", "203.0.113.7/32", "10.0.0.0/8", "169.254.0.0/16"} {
		if !slices.Contains(refused, netip.MustParsePrefix(want)) {
			t.Errorf("a workspace's refusal %v does not hold %s", refused, want)
		}
	}

	// BEFORE ITS LIST IS READ.
	deny := strings.Index(script, "ip daddr { 10.0.0.0/8")
	if deny < 0 || deny > strings.Index(script, "ip daddr @allow_"+guestKey+" accept") ||
		deny > strings.Index(script, "ip daddr @cidr_"+guestKey+" accept") {
		t.Errorf("the refusal does not come before the list:\n%s", script)
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if file.Schema != publicSchema || file.Public || !slices.Equal(file.Deny, []string{"203.0.113.7/32"}) {
		t.Errorf("the workspace's file is schema %d, public %v, deny %v; want schema %d with its deny list",
			file.Schema, file.Public, file.Deny, publicSchema)
	}

	back, err := policyOf(file)
	if err != nil || !slices.Equal(back.Deny(), []netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")}) {
		t.Errorf("the file reads back with deny %v (%v)", back.Deny(), err)
	}

	// A BRIDGE GUEST HAS NO DENY LIST: the host's guard judges it.
	if err := h.Attach(t.Context(), aGuest(), p); err == nil || !strings.Contains(err.Error(), "a deny list is a "+
		"workspace's") {
		t.Errorf("a bridge guest given a deny list answered %v, want refused", err)
	}
}

// A WORKSPACE'S REFUSAL FOLLOWS THE HOST'S NETWORKS, a list's as a public guest's (#1320): a
// network the host reaches by a new link route is refused at the next sweep; a rewrite that fails
// is tried again at the one after, never taken for done.
func TestAWorkspacesRefusalFollowsTheHostsNetworks(t *testing.T) {
	t.Parallel()

	var routes []netip.Prefix

	var mu sync.Mutex

	f := newFakeNft()
	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(routes), nil
	}
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	listing := workspaceListing(h.live[guestKey].binding(local))

	f.mu.Lock()
	f.tableListing = listing
	f.mu.Unlock()

	mu.Lock()
	routes = []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24")}
	mu.Unlock()

	// THE FIRST REWRITE FAILS: nothing is taken for written.
	f.mu.Lock()
	failed := 0
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "203.0.114.0/24") && failed == 0 {
			failed++

			return errors.New("nft is busy")
		}

		return nil
	}
	f.mu.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	f.mu.Lock()
	tried := failed
	f.mu.Unlock()

	if tried != 1 || len(f.allScripts()) != before {
		t.Fatalf("a sweep after the host reached a new network tried %d rewrites", tried)
	}

	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("the sweep after a failed rewrite wrote nothing")
	}
	if last := scripts[len(scripts)-1]; !slices.Contains(refusedRanges(t, last), netip.MustParsePrefix("203.0.114.0/24")) {
		t.Errorf("after a failed rewrite the next sweep wrote:\n%s", last)
	}

	// WRITTEN, the same networks write nothing more.
	settled := len(f.allScripts())
	h.verify(t.Context())

	if n := len(f.allScripts()); n != settled {
		t.Errorf("a sweep with the host's networks unchanged wrote %d scripts", n-settled)
	}
}

// A PUBLIC GUEST A PROCESS CANNOT SERVE IS CLOSED WHOLE (#1320): its rules reach every public
// address by its literal one, and a process that cannot write them again when the host's
// networks change must not leave them standing.
func TestAPublicGuestThatCannotBeServedIsClosedWhole(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), Public())
	h.locals = func() ([]netip.Prefix, error) { return nil, errors.New("no addresses") }
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if !strings.Contains(strings.Join(f.allScripts(), "\n"), "add rule inet billet_egress_routed job_"+guestKey+" drop") {
		t.Errorf("a public guest no process could serve was not closed whole:\n%s", strings.Join(f.allScripts(), "\n"))
	}
}

// A PUBLIC POLICY IS A WORKSPACE'S AT INSTALL, which every path that writes rules goes through; an
// adoption's own refusal of a workspace's record found on a bridge is
// TestAWorkspacesRecordFoundOnABridgeIsNotInstalledThere's.
func TestEveryInstallRefusesAPublicBridgeGuest(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	a := &attached{Attachment: aGuest(), listed: true, policy: Public(), fwd: &forwarder{}}

	if err := h.install(t.Context(), a, a.binding(hostNets{})); err == nil ||
		!strings.Contains(err.Error(), "only a workspace's egress is every public destination") {
		t.Errorf("an install of a public bridge guest answered %v, want refused", err)
	}
}

// A FULL WORKSPACE WITH A CREDENTIAL HOME REACHES ITS STORAGE AS A LIST DOES (#1320): its file
// keeps both, and reads back as both.
func TestAPublicWorkspaceKeepsItsStorage(t *testing.T) {
	t.Parallel()

	storage := []netip.Prefix{netip.MustParsePrefix("10.70.0.0/24")}

	p, err := Public().WithStorage(storage)
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeNft()
	h := aHost(t, f)
	keepFile(t, h, aWorkspace(), p)

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	back, err := policyOf(file)
	if err != nil || !back.IsPublic() || !slices.Equal(back.Storage(), storage) {
		t.Errorf("a public workspace with storage read back as public %v, storage %v (%v)", back.IsPublic(),
			back.Storage(), err)
	}
}
