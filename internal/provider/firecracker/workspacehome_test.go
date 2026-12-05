package firecracker

import (
	"encoding/json"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// homeKey is a cephx key's shape, which a home's document carries and nothing else may.
const homeKey = "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA=="

func aHome() agentauth.GuestHome {
	return agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &agentauth.Home{
		FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
		Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
		FS:       "homes", Path: "/volumes/billet/h0/x", Entity: "billet-home-homes-billet-h0-c0", Key: homeKey,
	}}
}

// homeHarness is a checkout harness whose guard keeps every veth off the storage network
// a home is reached on, 10.20.0.0/24, but by the mark, as the host role's does: what a
// workspace carrying a home is attached under.
func homeHarness(t *testing.T) (*harness, *fakeReceiver, func(spec provider.Spec) (*provider.Instance, error)) {
	t.Helper()

	h, w := checkoutHarness(t)

	set := `{"set":{"family":"inet","name":"storage_v4","table":"billet_guard","elem":[` +
		`{"prefix":{"addr":"10.20.0.0","len":24}}]}}`
	table := `{"table":{"family":"inet","name":"billet_guard"}},{"chain":{"family":"inet","table":"billet_guard",` +
		`"name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}}`
	drop := `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","comment":"` +
		egress.WorkspaceStorageUnmarkedComment + `","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"` + workspacenet.LinkPrefix + `*"}},` +
		`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},"right":` + strconv.Itoa(int(egress.StorageMark)) + `}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},` +
		`"right":{"set":[3300,6789,{"range":[6800,7568]}]}}},{"drop":null}]}}`

	w.kernel.mu.Lock()
	w.kernel.guardTable = `{"nftables":[` + table + `,` + set + `,` + drop + `]}`
	w.kernel.mu.Unlock()

	r, launch := receiverOn(t, h)

	return h, r, launch
}

// aHomeSpec is a checkout's spec carrying a home, its egress reaching the storage network
// the node gives a workspace with one.
func aHomeSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)

	withStorage, err := spec.Egress.WithStorage([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	home := aHome()
	spec.Egress = withStorage
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Home: &home}
	spec.Workspace.Name = "feature-x"

	return spec
}

// A WORKSPACE'S HOME IS PUSHED ONLY AFTER ITS FORK IS PROVED AND RELEASED, AND BEFORE ITS
// GUEST IS TOLD ITS CHECKOUT (#513): the restore's metadata names the home's kind alone,
// never its key, and the receiver is handed the whole document before checkout-bytes.
func TestAHomeIsPushedAfterReleaseAndBeforeTheCheckout(t *testing.T) {
	t.Parallel()

	_, r, launch := homeHarness(t)

	spec := aHomeSpec(t)
	spec.Workspace.AgentConversation, spec.Workspace.AgentResume = "550e8400-e29b-41d4-a716-446655440000", true

	if _, err := launch(spec); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	r.mu.Lock()
	homes, signalled, released := r.homes, r.homeSignalled, r.homeReleased
	r.mu.Unlock()

	if len(homes) != 1 {
		t.Fatalf("the receiver was handed %d homes, want one", len(homes))
	}

	got, err := agentauth.ParseGuestHome(homes[0])
	if err != nil || got.Ceph == nil || got.Ceph.Key.Reveal() != homeKey || got.Ceph.Entity != aHome().Ceph.Entity {
		t.Errorf("the receiver was handed %v, %v", got, err)
	}

	if signalled[0] {
		t.Error("the home was pushed after the guest was told its checkout")
	}

	if !released[0] {
		t.Error("the home was pushed to a fork its hold had not proved unique and released")
	}

	v := r.vmm()

	body, ok := v.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	if got := metadataValue(body, homeMetadataKey); got != agentauth.HomeKindCephFS {
		t.Errorf("the restore's metadata says home %v, want its kind", got)
	}

	if got := metadataValue(body, "workspace-name"); got != "feature-x" {
		t.Errorf("the restore's metadata names the workspace %v", got)
	}

	// THE CONVERSATION BILLET CHOSE, AND THAT IT IS RESUMED (#1037).
	if got := metadataValue(body, "agent-conversation"); got != "550e8400-e29b-41d4-a716-446655440000" {
		t.Errorf("the restore's metadata names the conversation %v", got)
	}

	if got := metadataValue(body, "agent-resume"); got != "1" {
		t.Errorf("the restore's metadata says resume %v, want 1", got)
	}

	if got := metadataValue(body, "deliveries"); got != "[]" {
		t.Errorf("the restore's metadata names deliveries %v; a home is never one of the kinds an agent compares", got)
	}

	told := false

	for _, p := range append([]recordedPut{{path: "/mmds", body: body}}, patched(v)...) {
		raw, err := json.Marshal(p.body)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(raw), homeKey) {
			t.Errorf("the home's key reached the guest's metadata: %s %s", p.path, raw)
		}

		told = told || (p.path == "/mmds" && checkoutSignal(p) != "")
	}

	if !told {
		t.Error("the guest was never told its checkout")
	}
}

// A LAUNCH ASKED AGAIN AFTER THE GUEST WAS TOLD ITS CHECKOUT PUSHES NO KEY: past the
// checkout's mark the owner's code may run as root in the guest, and the home was mounted
// before the mark on every path.
func TestAHomeIsNeverPushedAgainOnceTheCheckoutIsMarked(t *testing.T) {
	t.Parallel()

	_, r, launch := homeHarness(t)

	spec := aHomeSpec(t)
	if _, err := launch(spec); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if _, err := launch(spec); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	r.mu.Lock()
	pushed := len(r.homes)
	r.mu.Unlock()

	if pushed != 1 {
		t.Errorf("the receiver was handed the home %d times, want once, before the checkout was marked", pushed)
	}
}

// A LAUNCH ASKED AGAIN WITH A HOME, ITS CHECKOUT MARKED BY ONE WITHOUT, IS NOT STARTED: no key
// goes past the mark, and nothing says its guest mounted one, so answering it started would
// start the owner's workspace without the home it carries.
func TestAMarkedCheckoutWithoutAHomeIsNotStartedWithOne(t *testing.T) {
	t.Parallel()

	_, r, launch := homeHarness(t)

	spec := aHomeSpec(t)
	homeless := spec
	ws := *spec.Workspace
	ws.Deliveries.Home = nil
	homeless.Workspace = &ws

	if _, err := launch(homeless); err != nil {
		t.Fatalf("LaunchWorkspace without a home: %v", err)
	}

	if _, err := launch(spec); err == nil || !strings.Contains(err.Error(), "recorded to mount this home") {
		t.Errorf("a marked checkout asked again with a home answered %v, want refused", err)
	}

	r.mu.Lock()
	pushed := len(r.homes)
	r.mu.Unlock()

	if pushed != 0 {
		t.Errorf("a marked checkout was handed a home %d times", pushed)
	}
}

// A LAUNCH ASKED AGAIN WITH ANOTHER HOME THAN ITS GUEST MOUNTED IS NOT STARTED: a store
// that moved since gives the same compute a home elsewhere, which its guest never mounted.
func TestAMarkedCheckoutIsNotStartedWithAnotherHome(t *testing.T) {
	t.Parallel()

	_, r, launch := homeHarness(t)

	spec := aHomeSpec(t)
	if _, err := launch(spec); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// EACH PART OF WHERE A HOME IS, changed alone, is another home.
	for name, change := range map[string]func(*agentauth.Home){
		"cluster": func(h *agentauth.Home) { h.FSID = "0b9f2d6a-1c3e-4f5a-8b7c-9d0e1f2a3b4c" },
		"volume":  func(h *agentauth.Home) { h.FS = "other" },
		"path":    func(h *agentauth.Home) { h.Path = "/volumes/billet/h0/y" },
		"entity":  func(h *agentauth.Home) { h.Entity += "-2" },
	} {
		moved := spec
		ws := *spec.Workspace
		home := *ws.Deliveries.Home
		ceph := *home.Ceph
		change(&ceph)
		home.Ceph = &ceph
		ws.Deliveries.Home = &home
		moved.Workspace = &ws

		if _, err := launch(moved); err == nil || !strings.Contains(err.Error(), "recorded to mount this home") {
			t.Errorf("%s: a marked checkout asked again with another home answered %v, want refused", name, err)
		}
	}

	// NOR WITHOUT THE HOME ITS GUEST MOUNTED.
	homeless := spec
	bare := *spec.Workspace
	bare.Deliveries.Home = nil
	homeless.Workspace = &bare

	if _, err := launch(homeless); err == nil || !strings.Contains(err.Error(), "not started without it") {
		t.Errorf("a marked checkout asked again without the home its guest mounted answered %v, want refused", err)
	}

	if _, err := launch(spec); err != nil {
		t.Errorf("a marked checkout asked again with the home it mounted answered %v", err)
	}

	r.mu.Lock()
	pushed := len(r.homes)
	r.mu.Unlock()

	if pushed != 1 {
		t.Errorf("the receiver was handed a home %d times, want once", pushed)
	}
}

// A GUEST WHOSE PROOF SAYS ITS RECEIVER MOUNTS NO HOME IS PUSHED NOTHING, AND ITS START
// FAILS NAMING THE GOLDEN TO BUILD AGAIN: a workspace whose home is configured never
// starts without it (#513), and asking again of the same golden changes nothing.
func TestAGuestThatMountsNoHomeFailsItsStart(t *testing.T) {
	t.Parallel()

	for name, revision := range map[string]int{
		"secrets alone": guesthold.SecretsRevision, "neither": guesthold.MinBarrierRevision,
		"a clone, no home": guesthold.CloneRevision,
	} {
		h, r, launch := homeHarness(t)
		h.hold.mu.Lock()
		h.hold.revision = revision
		h.hold.mu.Unlock()

		_, err := launch(aHomeSpec(t))
		if !errors.Is(err, errHomeUnsupported) || !strings.Contains(err.Error(), "build the golden again") {
			t.Errorf("%s: a start on an older golden answered %v, want errHomeUnsupported", name, err)
		}

		r.mu.Lock()
		pushed := len(r.homes)
		r.mu.Unlock()

		if pushed != 0 {
			t.Errorf("%s: a guest that mounts no home was handed %d", name, pushed)
		}

		if _, found, ferr := h.p.Find(t.Context(), theInstance); ferr != nil || found {
			t.Errorf("%s: the fork is found %t (%v), want it ended", name, found, ferr)
		}
	}
}

// A HOME NOT MOUNTED LEAVES THE FORK RUNNING, never told its checkout and never ended, and
// the start is asked again; one the guest's own rules refuse is its golden's billet older
// than this one's, which ends the fork as one that mounts no home.
func TestAHomeNotMountedLeavesTheForkRunningAndAsksAgain(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		reason string
		want   error
		ended  bool
	}{
		"a mount that failed": {guestsecrets.HomeReasonMount, errHomeUnanswered, false},
		"a garbled exchange":  {guestsecrets.HomeReasonMalformed, errHomeUnanswered, false},
		"the guest's rules":   {guestsecrets.HomeReasonRules, errHomeUnsupported, true},
	} {
		h, r, launch := homeHarness(t)
		r.homeAnswer = func([]byte) guestsecrets.HomeAnswer {
			return guestsecrets.HomeAnswer{Outcome: guestsecrets.HomeRefused, Reason: c.reason}
		}

		_, err := launch(aHomeSpec(t))
		if !errors.Is(err, c.want) || strings.Contains(err.Error(), homeKey) {
			t.Errorf("%s: answered %v, want %v", name, err, c.want)

			continue
		}

		_, found, ferr := h.p.Find(t.Context(), theInstance)
		if ferr != nil || found == c.ended {
			t.Errorf("%s: the fork is found %t (%v), want found %t", name, found, ferr, !c.ended)
		}

		if c.ended {
			continue
		}

		for _, p := range patched(r.vmm()) {
			if p.path == "/mmds" && checkoutSignal(p) != "" {
				t.Errorf("%s: a guest whose home was not mounted was told its checkout", name)
			}
		}

		// ASKED AGAIN WITHOUT THE HOME, NOTHING GOES ON: the guest may hold it, whatever it
		// answered.
		homeless := aHomeSpec(t)
		bare := *homeless.Workspace
		bare.Deliveries.Home = nil
		homeless.Workspace = &bare

		if _, err := launch(homeless); err == nil || !strings.Contains(err.Error(), "not started without it") {
			t.Errorf("%s: the launch asked again without its home answered %v, want refused", name, err)
		}

		// ASKED AGAIN, AND MOUNTED THIS TIME, THE LAUNCH FINISHES.
		r.homeAnswer = nil

		if _, err := launch(aHomeSpec(t)); err != nil {
			t.Errorf("%s: the launch asked again: %v", name, err)
		}
	}
}

// ONLY A WORKSPACE'S FORK RECORDED PROVED UNIQUE AND RELEASED, BY THE HOST'S OWN RECORD,
// IS HANDED A HOME, and the refusal quotes no key.
func TestAHomeReachesOnlyAProvedReleasedWorkspace(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		change func(*resources)
		says   string
	}{
		"never recorded proved":          {func(res *resources) { res.Unique = nil }, "never recorded proved unique"},
		"never recorded released":        {func(res *resources) { res.Released = false }, "never recorded proved unique"},
		"recorded for another workspace": {func(res *resources) { res.Workspace.WorkspaceID = strings.Repeat("e", 32) }, "not recorded as workspace"},
		"a browser session's":            {func(res *resources) { res.Browser = "session" }, "only a workspace is given"},
	} {
		h, r, launch := homeHarness(t)

		if _, err := launch(aCheckoutSpec(t)); err != nil {
			t.Fatalf("LaunchWorkspace: %v", err)
		}

		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		c.change(&res)

		err = h.p.pushHomeLocked(t.Context(), j, res, theWorkspaceID, aHome())
		if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), homeKey) {
			t.Errorf("a fork %s was handed a home: %v, want it refused saying %q", name, err, c.says)
		}

		if r.dialled() != 0 {
			t.Errorf("the receiver of a fork %s was dialled", name)
		}
	}
}

// A HOME THE GUEST COULD NOT REACH IS REFUSED BEFORE ANYTHING IS RESTORED: a workspace with
// a home carries the storage network the node gives it.
func TestAHomeWithoutItsStorageNetworkIsRefused(t *testing.T) {
	t.Parallel()

	spec := aHomeSpec(t)
	spec.Egress = aCheckoutSpec(t).Egress

	if err := checkWorkspaceLaunch(spec); err == nil || !strings.Contains(err.Error(), "reaches no storage network") {
		t.Errorf("a home with no storage egress: %v", err)
	}
}

// A HOME'S PERSISTED DIRECTORIES ARE NAMED TO ITS GUEST BESIDE ITS KIND, AND A GUEST OLDER
// THAN THEIR LINKS IS STARTED ALL THE SAME AND SAID (#1339): the restore's metadata carries
// the list as one JSON string only with a home, and a fork whose proof is below
// PersistRevision answers HomePersistUnsupported, its home pushed all the same.
func TestAHomesPersistedDirectoriesAreNamedAndAnOlderGuestIsSaid(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		revision    int
		persist     []string
		unsupported bool
	}{
		{"this billet's guest", guesthold.PersistRevision, []string{".aws/sso", ".config/gcloud"}, false},
		{"an older guest", guesthold.PersistRevision - 1, []string{".aws/sso"}, true},
		{"an older guest asked nothing", guesthold.PersistRevision - 1, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, r, launch := homeHarness(t)

			h.hold.mu.Lock()
			h.hold.revision = tc.revision
			h.hold.mu.Unlock()

			spec := aHomeSpec(t)
			spec.Workspace.HomePersist = tc.persist

			inst, err := launch(spec)
			if err != nil || inst == nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			if inst.HomePersistUnsupported != tc.unsupported {
				t.Errorf("the launch answered home-persist-unsupported %t, want %t", inst.HomePersistUnsupported,
					tc.unsupported)
			}

			r.mu.Lock()
			homes := len(r.homes)
			r.mu.Unlock()

			if homes != 1 {
				t.Errorf("the receiver was handed %d homes, want one whatever the guest persists", homes)
			}

			body, ok := r.vmm().bodyPut("/mmds")
			if !ok {
				t.Fatal("the restore placed no metadata")
			}

			if len(tc.persist) == 0 {
				if namesMetadataKey(body, homePersistMetadataKey) {
					t.Errorf("a home persisting nothing named %q to its guest",
						metadataValue(body, homePersistMetadataKey))
				}

				return
			}

			var named []string
			if err := json.Unmarshal([]byte(metadataValue(body, homePersistMetadataKey)), &named); err != nil ||
				strings.Join(named, ",") != strings.Join(tc.persist, ",") {
				t.Errorf("the restore's metadata names persisted directories %q (%v), want %q",
					metadataValue(body, homePersistMetadataKey), err, tc.persist)
			}
		})
	}
}

// A WORKSPACE WITH NO HOME NAMES NO PERSISTED DIRECTORIES, whatever its spec carries: they
// are kept only in a home, and its launch says nothing of them.
func TestNoHomeNamesNoPersistedDirectories(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	h.hold.mu.Lock()
	h.hold.revision = guesthold.PersistRevision - 1
	h.hold.mu.Unlock()

	spec := aCheckoutSpec(t)
	spec.Workspace.HomePersist = []string{".aws/sso"}

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	inst, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want)
	if err != nil || inst == nil || vmm == nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// NOTHING TO PERSIST WITHOUT A HOME, so nothing a golden older than the links fails to do.
	if inst.HomePersistUnsupported {
		t.Error("a workspace with no home answered that its golden predates the persisted directories' links")
	}

	body, ok := vmm.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	if namesMetadataKey(body, homePersistMetadataKey) {
		t.Errorf("a workspace with no home named %q to its guest", metadataValue(body, homePersistMetadataKey))
	}
}
