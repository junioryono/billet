package ceph

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
)

const (
	homesDeployment = "0123456789abcdef0123456789abcdef"
	homeKey         = "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA=="
	adminKey        = "AQADMINADMINADMINADMINADMINADMINADMINAA=="
)

// homesFake answers the ceph commands Homes runs as a cluster on 20.2.0 does
// (docs/reference/records/credential-homes.md), and records every argv.
type homesFake struct {
	mu    sync.Mutex
	calls [][]string

	// namespace and caps are what info and auth get answer; edit them to break
	// the proof.
	namespace string
	caps      string
	quota     string
	monAddr   string
	monType   string
	poolQuota string
	// mons replaces the monitor map's list of monitors, as JSON, when it is set.
	mons string
	// release is the managers' Ceph version, as `versions` names it.
	release string
	// revoked is set by a deauthorize, after which `auth get` of a home's key
	// answers that the entity does not exist, as Ceph does.
	revoked bool
	// answer overrides a command's answer by its joined words after --format json.
	answer map[string]reply
}

// reply is one command's answer: its output, or its failure.
type reply struct {
	out []byte
	err error
}

func newHomesFake() *homesFake {
	return &homesFake{
		namespace: "fsvolumens__billet_NAME",
		quota:     "1073741824",
		monAddr:   "10.20.0.5:3300",
		monType:   "v2",
		poolQuota: "536870912",
		release:   "20.2.0",
		answer:    map[string]reply{},
	}
}

func (f *homesFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.mu.Unlock()

	i := slices.Index(args, "json")
	words := args[i+1:]
	key := strings.Join(words, " ")

	for prefix, r := range f.answer {
		if strings.HasPrefix(key, prefix) {
			return r.out, r.err
		}
	}

	switch {
	// AN AUTHORIZE OUTSIDE THE HOMES' PREFIX, refused by the cap, as on 20.2.0.
	case strings.HasPrefix(key, "fs subvolume authorize homes billet-check-absent "),
		key == "auth get client.billet-home-homes-billetx-probe", key == "fs subvolumegroup getpath homes billetx":
		return nil, cacheExitError{code: exitEACCES, message: "exit status 13: Error EACCES: access denied"}
	case strings.HasPrefix(key, "fs subvolume create"), strings.HasPrefix(key, "fs subvolume authorize"),
		strings.HasPrefix(key, "fs subvolumegroup getpath"):
		return nil, nil
	case strings.HasPrefix(key, "fs subvolume info"):
		name := words[4]
		ns := strings.ReplaceAll(f.namespace, "NAME", name)

		return fmt.Appendf(nil, `{"bytes_quota": %s, "data_pool": "cephfs.homes.data", "path": "/volumes/billet/%s/630acf60-1373-4b66-97ea-36306f84bb09", "pool_namespace": %q, "state": "complete", "type": "subvolume", "mon_addrs": ["10.20.0.5:6789"]}`,
			f.quota, name, ns), nil
	case strings.HasPrefix(key, "auth get client.billet-home-") && f.revoked:
		return nil, cacheExitError{code: exitENOENT, message: "exit status 2: Error ENOENT: failed to find it in keyring"}
	case strings.HasPrefix(key, "auth get client.billet-home-"):
		entity := strings.TrimPrefix(words[2], "client.")
		// THE HOME'S NAME, before the compute the key is named for.
		name, _, _ := strings.Cut(strings.TrimPrefix(entity, "billet-home-homes-billet-"), "-")
		caps := f.caps
		if caps == "" {
			caps = fmt.Sprintf(`{"mds": "allow rw path=/volumes/billet/%s/630acf60-1373-4b66-97ea-36306f84bb09", "mon": "allow r", "osd": "allow rw pool=cephfs.homes.data namespace=%s"}`,
				name, strings.ReplaceAll(f.namespace, "NAME", name))
		}

		return fmt.Appendf(nil, `[{"entity": "client.%s", "key": %q, "caps": %s}]`, entity, homeKey, caps), nil
	case key == "mon dump" && f.mons != "":
		return fmt.Appendf(nil, `{"fsid": "3ca15a40-d93c-4e23-8289-ff75d0d39b85", "mons": %s}`, f.mons), nil
	case key == "mon dump":
		return fmt.Appendf(nil, `{"fsid": "3ca15a40-d93c-4e23-8289-ff75d0d39b85", "mons": [{"name": "a", "public_addrs": {"addrvec": [{"type": %q, "addr": %q, "nonce": 0}, {"type": "v1", "addr": "10.20.0.5:6789", "nonce": 0}]}}]}`,
			f.monType, f.monAddr), nil
	case key == "versions":
		v := "ceph version " + f.release + " (69f84cc2651aa259a15bc192ddaabd3baba07489) tentacle (stable)"

		return fmt.Appendf(nil, `{"mon": {%q: 1}, "mgr": {%q: 1}, "overall": {%q: 2}}`, v, v, v), nil
	case key == "fs ls":
		return []byte(`[{"name": "homes", "metadata_pool": "cephfs.homes.meta", "data_pools": ["cephfs.homes.data"]}]`), nil
	case strings.HasPrefix(key, "osd pool get-quota"):
		return fmt.Appendf(nil, `{"pool_name": "cephfs.homes.data", "quota_max_objects": 0, "quota_max_bytes": %s}`, f.poolQuota), nil
	case strings.HasPrefix(key, "osd pool application get "):
		return []byte(`{"cephfs": {"billet_homes": "billet", "data": "homes"}}`), nil
	case key == "fs subvolumegroup ls homes":
		return []byte(`[{"name": "billet"}]`), nil
	case key == "fs subvolume ls homes":
		return []byte(`[]`), nil
	case key == "auth get client.admin", key == "auth ls", key == "fs volume ls":
		return nil, cacheExitError{code: exitEACCES, message: "exit status 13: Error EACCES: access denied"}
	case strings.HasPrefix(key, "fs subvolume deauthorize"):
		f.mu.Lock()
		f.revoked = true
		f.mu.Unlock()

		return nil, nil
	case strings.HasPrefix(key, "fs subvolume evict"):
		return nil, nil
	}

	return nil, fmt.Errorf("homesFake: no answer for %q", key)
}

func (f *homesFake) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string

	for _, c := range f.calls {
		i := slices.Index(c, "json")
		out = append(out, strings.Join(c[i+1:], " "))
	}

	return out
}

func homesConfig() config.CephFSHomesConfig {
	return config.CephFSHomesConfig{ConfPath: "/etc/ceph/site.conf", FS: "homes", Group: "billet",
		User: "billet-homes", KeyringPath: "/etc/ceph/ceph.client.billet-homes.keyring", Size: config.GiB}
}

func newTestHomes(t *testing.T, f *homesFake) *Homes {
	t.Helper()

	h, err := NewHomes(homesConfig(), homesDeployment, withHomesRunner(f.run))
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	return h
}

var homeOwner = agentauth.Owner{Org: 42, User: 7}

// homeCompute is the compute a home's key is named for.
const homeCompute = "0123456789abcdef0123456789abcdef"

// ENSURE CREATES AN ISOLATED HOME, AUTHORIZES IT, PROVES THE KEY AND RETURNS IT.
func TestEnsureProvisionsAnIsolatedHomeAndProvesItsKey(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)

	home, err := h.Ensure(t.Context(), homeOwner, homeCompute)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	name := h.Name(homeOwner)
	if home.Key.Reveal() != homeKey || home.Entity != "billet-home-homes-billet-"+name+"-"+homeCompute || home.FS != "homes" ||
		home.Monitors[0].String() != "10.20.0.5:3300" || !strings.HasPrefix(home.Path, "/volumes/billet/"+name+"/") {
		t.Errorf("the home is not the one provisioned: %#v", home)
	}

	got := f.commands()
	want := []string{
		"fs subvolume create homes " + name + " --group_name billet --size 1073741824 --namespace-isolated --mode 0700",
		"fs subvolume info homes " + name + " --group_name billet",
		"fs subvolume authorize homes " + name + " billet-home-homes-billet-" + name + "-" + homeCompute + " --group_name billet --access_level rw",
		"auth get client.billet-home-homes-billet-" + name + "-" + homeCompute,
		"fs ls",
		"osd pool application get cephfs.homes.data",
		"osd pool application get cephfs.homes.meta",
		"fs subvolumegroup ls homes",
		"fs subvolume ls homes",
		"mon dump",
	}
	if !slices.Equal(got, want) {
		t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// AS ITS OWN IDENTITY, from its own keyring, against the site's cluster: never
	// the rbd user, the default identity or the default conf.
	first := strings.Join(f.calls[0], " ")
	if !strings.HasPrefix(first, "--id billet-homes --conf /etc/ceph/site.conf --keyring "+
		"/etc/ceph/ceph.client.billet-homes.keyring --format json ") {
		t.Errorf("the command does not authenticate as the provisioning identity: %v", first)
	}
}

// A HOME'S NAME IS THE DEPLOYMENT'S AND THE OWNER'S, AND NOTHING ELSE'S.
func TestAHomeIsNamedForItsDeploymentAndOwner(t *testing.T) {
	t.Parallel()

	h := newTestHomes(t, newHomesFake())

	other, err := NewHomes(homesConfig(), "fedcba9876543210fedcba9876543210", withHomesRunner(newHomesFake().run))
	if err != nil {
		t.Fatal(err)
	}

	a, b := h.Name(homeOwner), h.Name(agentauth.Owner{Org: 42, User: 8})
	if a == b || a == other.Name(homeOwner) || a == h.Name(agentauth.Owner{Org: 7, User: 42}) {
		t.Errorf("two homes share a name: %s %s %s", a, b, other.Name(homeOwner))
	}

	if len(a) != 33 || a[0] != 'h' {
		t.Errorf("the name %q is not h and 32 hex digits", a)
	}
}

// WHERE THE HOMES ARE IS THE CLUSTER'S OWN FSID, AS ITS MONITORS ANSWER, with the volume
// and the group: a configuration repointed at another cluster answers another place, and
// a monitor that does not answer is no place at all.
func TestWhereTheHomesAreIsTheClustersOwnIdentity(t *testing.T) {
	t.Parallel()

	got, err := newTestHomes(t, newHomesFake()).Where(t.Context())
	if err != nil || got != "cephfs 3ca15a40-d93c-4e23-8289-ff75d0d39b85 homes/billet" {
		t.Errorf("Where answered %q, %v", got, err)
	}

	f := newHomesFake()
	f.answer["mon dump"] = reply{err: cacheExitError{code: 110, message: "timed out"}}

	if got, err := newTestHomes(t, f).Where(t.Context()); err == nil {
		t.Errorf("a cluster whose monitors did not answer is at %q", got)
	}

	// A MAP NAMING NO FSID IS NO PLACE, and two of them must never compare equal.
	for _, dump := range []string{`{"mons": []}`, `{"fsid": "not-a-uuid", "mons": []}`} {
		f = newHomesFake()
		f.answer["mon dump"] = reply{out: []byte(dump)}

		if got, err := newTestHomes(t, f).Where(t.Context()); err == nil {
			t.Errorf("a monitor map %s is at %q", dump, got)
		}
	}

	// A MONITOR MAP THAT CHANGED DOES NOT MOVE THE CLUSTER: where it is holds no
	// revocation hostage to the mon map.
	f = newHomesFake()
	f.mons = `[{"name": "a", "public_addrs": {"addrvec": [{"type": "v2", "addr": "192.0.2.9:3300", "nonce": 0}]}}]`

	if got, err := newTestHomes(t, f).Where(t.Context()); err != nil ||
		got != "cephfs 3ca15a40-d93c-4e23-8289-ff75d0d39b85 homes/billet" {
		t.Errorf("a cluster with another monitor is at %q, %v", got, err)
	}
}

// THE LONGEST VOLUME AND GROUP CONFIG ADMITS STILL NAME A KEY A GUEST MOUNTS WITH: the
// entity is one token of at most 128 characters in the kernel mount's source, which
// config's bound on the two names is reckoned from.
func TestTheLongestNamesConfigAdmitsMakeAKeyAGuestMounts(t *testing.T) {
	t.Parallel()

	fs, group := strings.Repeat("f", config.MaxCephHomesNames/2), strings.Repeat("g", config.MaxCephHomesNames/2)

	cfg := homesConfig()
	cfg.FS, cfg.Group, cfg.User = fs, group, "billet-homes"

	h, err := NewHomes(cfg, homesDeployment, withHomesRunner(newHomesFake().run))
	if err != nil {
		t.Fatalf("NewHomes with the longest names config admits: %v", err)
	}

	entity := h.Entity(h.Name(homeOwner), homeCompute)
	if len(entity) != 128 {
		t.Errorf("the key's name is %d characters, and config's bound is reckoned for 128", len(entity))
	}

	home := agentauth.Home{FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85", Monitors: []netip.AddrPort{
		netip.MustParseAddrPort("10.20.0.5:3300")}, FS: fs, Path: "/volumes/" + group + "/x/y", Entity: entity,
		Key: homeKey}
	if err := home.Validate(); err != nil {
		t.Errorf("a guest refuses the longest key's name config admits: %v", err)
	}

	longer := cfg
	longer.FS += "f"

	if errs := config.CheckCephFSHomes(longer, "billet"); len(errs) != 1 ||
		!strings.Contains(errs[0].Error(), "a home key's name leaves them") {
		t.Errorf("config admits one character more than a key's name leaves the two: %v", errs)
	}
}

// A HOME'S KEY IS ITS COMPUTE'S (#513): each compute of one owner has its own, under
// the prefix the provisioning identity may read, and a key asked for anything but a
// compute's id is refused before any command runs.
func TestAHomesKeyIsNamedForItsCompute(t *testing.T) {
	t.Parallel()

	h := newTestHomes(t, newHomesFake())
	name := h.Name(homeOwner)

	first, second := h.Entity(name, homeCompute), h.Entity(name, strings.Repeat("f", 32))
	if first == second || !strings.HasPrefix(first, EntityPrefix("homes", "billet")+name+"-") {
		t.Errorf("two computes' keys are %s and %s", first, second)
	}

	for _, compute := range []string{"", "ABCDEF0123456789ABCDEF0123456789", strings.Repeat("a", 31), "../" + homeCompute,
		homeCompute + "-x"} {
		f := newHomesFake()

		if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, compute); !errors.Is(err, ErrNotACompute) {
			t.Errorf("Ensure for %q: %v", compute, err)
		}

		if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, compute); !errors.Is(err, ErrNotACompute) {
			t.Errorf("Revoke for %q: %v", compute, err)
		}

		f.mu.Lock()
		calls := len(f.calls)
		f.mu.Unlock()

		if calls != 0 {
			t.Errorf("a key for %q ran %d commands", compute, calls)
		}
	}
}

// A KEY WHOSE CAPS ARE NOT EXACTLY THE CONFINED THREE IS NEVER HANDED OUT.
func TestEnsureRefusesAKeyItCannotProveConfined(t *testing.T) {
	t.Parallel()

	confined := func(name string) string {
		return fmt.Sprintf(`"mds": "allow rw path=/volumes/billet/%s/630acf60-1373-4b66-97ea-36306f84bb09", "mon": "allow r", "osd": "allow rw pool=cephfs.homes.data namespace=fsvolumens__billet_%s"`, name, name)
	}

	h := newTestHomes(t, newHomesFake())
	name := h.Name(homeOwner)

	for label, caps := range map[string]string{
		"a pool-wide osd cap": strings.Replace(confined(name), " namespace=fsvolumens__billet_"+name, "", 1),
		"mon allow *":         strings.Replace(confined(name), `"mon": "allow r"`, `"mon": "allow *"`, 1),
		"an mds p flag":       strings.Replace(confined(name), `"allow rw path`, `"allow rwp path`, 1),
		"an mds s flag":       strings.Replace(confined(name), `"allow rw path`, `"allow rws path`, 1),
		"the volume's root":   strings.Replace(confined(name), "path=/volumes/billet/"+name+"/630acf60-1373-4b66-97ea-36306f84bb09", "path=/", 1),
		"another home's ns":   strings.Replace(confined(name), "namespace=fsvolumens__billet_"+name, "namespace=fsvolumens__billet_hother", 1),
		"an extra mgr cap":    confined(name) + `, "mgr": "allow *"`,
		"no osd cap":          strings.Replace(confined(name), `, "osd": "allow rw pool=cephfs.homes.data namespace=fsvolumens__billet_`+name+`"`, "", 1),
		"a second pool":       strings.Replace(confined(name), "namespace=fsvolumens__billet_"+name+`"`, "namespace=fsvolumens__billet_"+name+`, allow rw pool=billet-cache"`, 1),
	} {
		f := newHomesFake()
		f.caps = "{" + caps + "}"

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
		if !errors.Is(err, ErrIsolationUnproved) {
			t.Errorf("%s: Ensure did not refuse: %v", label, err)
		}

		if err != nil && strings.Contains(err.Error(), homeKey) {
			t.Errorf("%s: the refusal quotes the key: %v", label, err)
		}
	}
}

// A HOME WITHOUT ITS OWN NAMESPACE, OF THE WRONG SIZE, OR READ BACK UNREADABLY IS
// REFUSED BEFORE ITS KEY IS AUTHORIZED.
func TestEnsureRefusesAHomeThatIsNotIsolated(t *testing.T) {
	t.Parallel()

	for label, edit := range map[string]func(*homesFake){
		"no namespace":    func(f *homesFake) { f.namespace = "" },
		"another quota":   func(f *homesFake) { f.quota = "104857600" },
		"no quota at all": func(f *homesFake) { f.quota = `"infinite"` },
		"unreadable info": func(f *homesFake) {
			f.answer["fs subvolume info"] = reply{out: []byte("not json")}
		},
	} {
		f := newHomesFake()
		edit(f)

		if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err == nil {
			t.Errorf("%s: Ensure handed out a key", label)
		}

		if slices.ContainsFunc(f.commands(), func(c string) bool { return strings.HasPrefix(c, "fs subvolume authorize") }) {
			t.Errorf("%s: the key was authorized before the home was proved", label)
		}
	}

	for label, ns := range map[string]string{
		"no namespace": "",
		// 19.2.3's: one group's identity could be given a key to it (measured).
		"a namespace without the group": "fsvolumens_NAME",
		"another group's":               "fsvolumens__other_NAME",
	} {
		f := newHomesFake()
		f.namespace = ns

		if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); !errors.Is(err, ErrIsolationUnproved) {
			t.Errorf("%s: not refused as unproved isolation: %v", label, err)
		}

		if slices.ContainsFunc(f.commands(), func(c string) bool { return strings.HasPrefix(c, "fs subvolume authorize") }) {
			t.Errorf("%s: the key was authorized before the home was proved", label)
		}
	}

	// AND EACH OF info'S OTHER GUARDS, ALONE.
	name := newTestHomes(t, newHomesFake()).Name(homeOwner)
	good := `"bytes_quota": 1073741824, "data_pool": "cephfs.homes.data", "path": "/volumes/billet/` + name +
		`/630acf60-1373-4b66-97ea-36306f84bb09", "pool_namespace": "fsvolumens__billet_` + name +
		`", "state": "complete", "type": "subvolume"`

	for label, tc := range map[string]struct{ old, new, want string }{
		"still being made": {`"state": "complete"`, `"state": "pending"`, "not a complete subvolume"},
		"a clone":          {`"type": "subvolume"`, `"type": "clone"`, "not a complete subvolume"},
		"no data pool":     {`"data_pool": "cephfs.homes.data"`, `"data_pool": ""`, "names no data pool"},
		"another group":    {`"path": "/volumes/billet/`, `"path": "/volumes/other/`, "not under its group"},
		"a climb":          {`/630acf60-1373-4b66-97ea-36306f84bb09"`, `/630acf60/../../x"`, "not under its group"},
	} {
		doc := strings.Replace(good, tc.old, tc.new, 1)
		if doc == good {
			t.Fatalf("%s: the case changed nothing", label)
		}

		f := newHomesFake()
		f.answer["fs subvolume info"] = reply{out: []byte("{" + doc + "}")}

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", label, err)
		}
	}

	f := newHomesFake()
	f.answer["fs subvolume info"] = reply{out: []byte("{" + good + "}")}

	if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Errorf("the control, info as Ceph answers it, was refused: %v", err)
	}
}

// AN UNREADABLE `auth get` IS COULD-NOT-TELL, NEVER A KEY.
func TestEnsureRefusesAKeyItCouldNotRead(t *testing.T) {
	t.Parallel()

	name := newTestHomes(t, newHomesFake()).Name(homeOwner)
	confined := `{"mds": "allow rw path=/volumes/billet/` + name + `/630acf60-1373-4b66-97ea-36306f84bb09", ` +
		`"mon": "allow r", "osd": "allow rw pool=cephfs.homes.data namespace=fsvolumens__billet_` + name + `"}`
	entry := func(entity, key string) string {
		return `{"entity": "` + entity + `", "key": "` + key + `", "caps": ` + confined + `}`
	}
	own := entry("client.billet-home-homes-billet-"+name+"-"+homeCompute, homeKey)

	for label, answer := range map[string]reply{
		"a failure": {err: cacheExitError{code: 110, message: "timed out"}},
		"not json":  {out: []byte("key = " + homeKey)},
		// EACH WITH EXACTLY THE CONFINED CAPS, so only the guard it names refuses it.
		"two entities":   {out: []byte("[" + own + ", " + own + "]")},
		"another entity": {out: []byte("[" + entry("client.admin", adminKey) + "]")},
	} {
		f := newHomesFake()
		f.answer["auth get client.billet-home-"] = answer

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
		if !errors.Is(err, ErrIsolationUnproved) {
			t.Errorf("%s: %v", label, err)
		}

		if err != nil && (strings.Contains(err.Error(), homeKey) || strings.Contains(err.Error(), adminKey)) {
			t.Errorf("%s: the refusal quotes a key: %v", label, err)
		}
	}
}

// A MONITOR A GUEST COULD NOT REACH OVER msgr2 IS REFUSED; one outside a node's public
// network is that node's to refuse, since the control plane serves nodes at every site.
func TestEnsureRefusesAMonitorAGuestCannotReach(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.monAddr = "10.30.0.5:3300"

	if home, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err != nil ||
		len(home.Monitors) != 1 || home.Monitors[0].String() != "10.30.0.5:3300" {
		t.Errorf("a monitor on another network was not handed on as it is: %v, %v", home.Monitors, err)
	}

	// A DUAL-STACK MONITOR IS HANDED ON BY ITS IPv4 ADDRESS ALONE, the one a guest reaches.
	f = newHomesFake()
	f.mons = `[{"name": "a", "public_addrs": {"addrvec": [{"type": "v2", "addr": "[fd00::5]:3300"}, ` +
		`{"type": "v2", "addr": "10.20.0.5:3300"}]}}]`

	if home, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err != nil ||
		len(home.Monitors) != 1 || home.Monitors[0].String() != "10.20.0.5:3300" {
		t.Errorf("a dual-stack monitor was handed on as %v, %v, want its IPv4 address alone", home.Monitors, err)
	}

	for label, tc := range map[string]struct {
		edit func(*homesFake)
		want string
	}{
		// ONE GOOD MONITOR BESIDE IT, so the list is not empty and only msgr2's guard refuses.
		"no msgr2": {func(f *homesFake) {
			f.mons = `[{"name": "a", "public_addrs": {"addrvec": [{"type": "v2", "addr": "10.20.0.5:3300"}]}}, ` +
				`{"name": "b", "public_addrs": {"addrvec": [{"type": "v1", "addr": "10.20.0.6:6789"}]}}]`
		}, "monitor b has no IPv4 msgr2 address"},
		// AN IPv6 MSGR2 ADDRESS ALONE IS NONE A GUEST REACHES.
		"only IPv6": {func(f *homesFake) {
			f.mons = `[{"name": "a", "public_addrs": {"addrvec": [{"type": "v2", "addr": "10.20.0.5:3300"}]}}, ` +
				`{"name": "c", "public_addrs": {"addrvec": [{"type": "v2", "addr": "[fd00::6]:3300"}]}}]`
		}, "monitor c has no IPv4 msgr2 address"},
	} {
		f := newHomesFake()
		tc.edit(f)

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", label, err)
		}
	}
}

// REVOKE REMOVES THE KEY, THEN EVICTS, so no session opens between the two; A KEY
// ALREADY GONE IS REVOKED, AND ANY OTHER FAILURE IS NOT.
func TestRevokeEvictsThenRemovesTheKey(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)

	if err := h.Revoke(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	name := h.Name(homeOwner)
	if got := f.commands(); !slices.Equal(got, []string{
		"fs subvolume deauthorize homes " + name + " billet-home-homes-billet-" + name + "-" + homeCompute + " --group_name billet",
		"fs subvolume evict homes " + name + " --group_name billet --auth_id billet-home-homes-billet-" + name + "-" + homeCompute,
		"auth get client.billet-home-homes-billet-" + name + "-" + homeCompute,
	}) {
		t.Errorf("commands: %q", got)
	}

	// ENOENT FROM THE VOLUMES MODULE IS ANSWERED BY THE KEY'S OWN ABSENCE: gone, it is
	// revoked; still there (the subvolume missing, say), it is not.
	f = newHomesFake()
	f.revoked = true
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT: auth ID doesn't exist"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute); err != nil {
		t.Errorf("a key already gone is not revoked: %v", err)
	}

	// AN EVICTION THAT FOUND NO SUBVOLUME, OF A HOME THAT IS THERE, EVICTED NOTHING: could
	// not tell.
	f = newHomesFake()
	f.answer["fs subvolume evict"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute); err == nil || !strings.Contains(err.Error(), "could not tell whether") {
		t.Errorf("a failed eviction read as revoked: %v", err)
	}

	// AN OWNER'S FIRST START WHOSE ENSURE FAILED BEFORE THE SUBVOLUME WAS MADE: the group is
	// read, the subvolume is not in it, so no session of it can be evicted and the release
	// is proved by the key's absence. A group that cannot be read is still could-not-tell.
	enoent := reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}
	timedOut := reply{err: cacheExitError{code: 110, message: "timed out"}}

	for label, c := range map[string]struct {
		group, info reply
		ok          bool
	}{
		"the group read, the home not in it": {reply{}, enoent, true},
		"the group not read":                 {timedOut, enoent, false},
		"the group not there":                {enoent, enoent, false},
		"the home not read":                  {reply{}, timedOut, false},
	} {
		f = newHomesFake()
		f.revoked = true
		f.answer["fs subvolume evict"] = enoent
		f.answer["fs subvolume info"] = c.info
		f.answer["fs subvolumegroup getpath"] = c.group

		err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute)
		if (err == nil) != c.ok {
			t.Errorf("%s: the release of a home never made answered %v, want proved %v", label, err, c.ok)
		}
	}

	f = newHomesFake()
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT: subvolume does not exist"}}

	err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute)
	if err == nil || !strings.Contains(err.Error(), "still exists") {
		t.Errorf("a key the module could not find and Ceph still holds reads as revoked: %v", err)
	}

	if err != nil && strings.Contains(err.Error(), homeKey) {
		t.Errorf("the refusal quotes the key: %v", err)
	}

	f = newHomesFake()
	f.answer["auth get client.billet-home-"] = reply{err: cacheExitError{code: 110, message: "timed out"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute); err == nil || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("an unreadable absence reads as revoked: %v", err)
	}

	f = newHomesFake()
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitEACCES, message: "Error EACCES"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner, homeCompute); err == nil {
		t.Error("a refused deauthorize reads as revoked")
	}
}

// CHECK PASSES A NARROW IDENTITY ON A QUOTA'D POOL, AND FAILS EACH THING THAT IS
// NOT, INCLUDING EVERYTHING IT COULD NOT TELL.
func TestCheckFailsWhatAHomeCannotRestOn(t *testing.T) {
	t.Parallel()

	report, err := newTestHomes(t, newHomesFake()).Check(t.Context())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	if report.PoolQuota["cephfs.homes.data"] != 536870912 || len(report.Monitors) != 1 {
		t.Errorf("report: %+v", report)
	}

	for label, tc := range map[string]struct {
		edit func(*homesFake)
		want string
	}{
		"no pool quota": {func(f *homesFake) { f.poolQuota = "0" }, "has no quota"},
		"an administrator": {func(f *homesFake) {
			f.answer["auth get client.admin"] = reply{out: []byte(`[{"key":"` + adminKey + `"}]`)}
		}, "can read client.admin's key, so a host holding it"},
		"auth ls answers": {func(f *homesFake) {
			f.answer["auth ls"] = reply{out: []byte(`[]`)}
		}, "can list every entity, so a host holding it"},
		// mgr "allow *", or an authorize cap without its prefix: the manager reaches
		// the command and answers that the subvolume does not exist.
		"authorize unprefixed": {func(f *homesFake) {
			f.answer["fs subvolume authorize homes billet-check-absent"] = reply{
				err: cacheExitError{code: exitENOENT, message: "Error ENOENT: subvolume does not exist"}}
		}, "could not tell whether billet-homes can authorize a key outside its homes' prefix"},
		"another group in the volume": {func(f *homesFake) {
			f.answer["fs subvolumegroup ls homes"] = reply{out: []byte(`[{"name": "billet"}, {"name": "other"}]`)}
		}, `holds the group "other"`},
		"no group in the volume": {func(f *homesFake) {
			f.answer["fs subvolumegroup ls homes"] = reply{out: []byte(`[]`)}
		}, "does not hold the group billet"},
		"a subvolume outside a group": {func(f *homesFake) {
			f.answer["fs subvolume ls homes"] = reply{out: []byte(`[{"name": "x"}]`)}
		}, "1 subvolumes outside a group"},
		"a wider auth get prefix": {func(f *homesFake) {
			f.answer["auth get client.billet-home-homes-billetx-probe"] = reply{
				err: cacheExitError{code: exitENOENT, message: "Error ENOENT: failed to find"}}
		}, "could not tell whether billet-homes can read a key outside its homes' prefix"},
		"caps without the group": {func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billetx"] = reply{
				err: cacheExitError{code: exitENOENT, message: "Error ENOENT: group does not exist"}}
		}, "could not tell whether billet-homes can reach another group"},
		"an unmarked pool": {func(f *homesFake) {
			f.answer["osd pool application get cephfs.homes.meta"] = reply{out: []byte(`{"cephfs": {"data": "homes"}}`)}
		}, "is not marked billet's homes volume for group billet"},
		"another group's mark": {func(f *homesFake) {
			f.answer["osd pool application get cephfs.homes.data"] = reply{out: []byte(`{"cephfs": {"billet_homes": "other"}}`)}
		}, "is not marked billet's homes volume for group billet"},
		"groups unreadable": {func(f *homesFake) {
			f.answer["fs subvolumegroup ls homes"] = reply{err: cacheExitError{code: exitEACCES, message: "EACCES"}}
		}, "could not list the groups"},
		"every volume answers": {func(f *homesFake) {
			f.answer["fs volume ls"] = reply{out: []byte(`[]`)}
		}, "can list every volume, so a host holding it"},
		"could not tell": {func(f *homesFake) {
			f.answer["auth get client.admin"] = reply{err: errors.New("timed out")}
		}, "could not tell"},
		"no group": {func(f *homesFake) {
			f.answer["fs subvolumegroup getpath"] = reply{err: cacheExitError{code: exitEACCES, message: "EACCES"}}
		}, "the group billet"},
		"no volume": {func(f *homesFake) {
			f.answer["fs ls"] = reply{out: []byte(`[]`)}
		}, "no CephFS volume homes"},
		// 19.2.3's volumes module leaves the group out of a home's namespace (measured).
		"an older release": {func(f *homesFake) { f.release = "19.2.3" }, "credential homes need Ceph 20 or later"},
		"no release":       {func(f *homesFake) { f.answer["versions"] = reply{out: []byte(`{}`)} }, "did not say which release"},
		"an unreadable quota": {func(f *homesFake) {
			f.answer["osd pool get-quota"] = reply{out: []byte(`{"pool_name": "cephfs.homes.data"}`)}
		}, "is not what `osd pool get-quota` prints"},
	} {
		f := newHomesFake()
		tc.edit(f)

		_, err := newTestHomes(t, f).Check(t.Context())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", label, err)
		}

		if err != nil && strings.Contains(err.Error(), adminKey) {
			t.Errorf("%s: the failure quotes the key it was handed: %v", label, err)
		}
	}
}

// THE CAPS THE OPERATING PAGE AND THE HOST ROLE GRANT ARE THE ONES MEASURED.
func TestTheProvisioningCapsAreTheMeasuredOnes(t *testing.T) {
	t.Parallel()

	mon, mgr := ProvisioningCaps("homes", "billet")
	if mon != `allow r, allow command "auth get" with entity prefix client.billet-home-homes-billet-` {
		t.Errorf("mon caps %q", mon)
	}

	for _, c := range []string{"create", "info", "deauthorize", "evict"} {
		if !strings.Contains(mgr, `allow command "fs subvolume `+c+`" with vol_name=homes group_name=billet,`) {
			t.Errorf("mgr caps lack %s: %s", c, mgr)
		}
	}

	// AUTHORIZE ONLY FOR ITS HOMES' KEYS: without the prefix it handed out client.admin's.
	if !strings.Contains(mgr, `allow command "fs subvolume authorize" with vol_name=homes group_name=billet `+
		`auth_id prefix billet-home-homes-billet-,`) {
		t.Errorf("authorize is not confined to the homes' keys: %s", mgr)
	}

	for _, c := range []string{"fs subvolumegroup ls", "fs subvolume ls"} {
		if !strings.Contains(mgr, `allow command "`+c+`" with vol_name=homes`) {
			t.Errorf("mgr caps lack the listing %s: %s", c, mgr)
		}
	}

	if strings.Contains(mgr, "rm") || strings.Contains(mgr, "allow *") {
		t.Errorf("mgr caps grant more than provisioning: %s", mgr)
	}
}

func TestNewHomesRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()

	run := withHomesRunner(newHomesFake().run)

	if _, err := NewHomes(config.CephFSHomesConfig{}, homesDeployment, run); err == nil ||
		!strings.Contains(err.Error(), "never the administrator") {
		t.Errorf("a homes block that names no identity: %v", err)
	}

	cfg := homesConfig()
	cfg.User = "admin"

	if _, err := NewHomes(cfg, homesDeployment, run); err == nil || !strings.Contains(err.Error(), "never the administrator") {
		t.Errorf("the administrator as the homes identity: %v", err)
	}

	if _, err := NewHomes(homesConfig(), "not-a-deployment", run); err == nil || !strings.Contains(err.Error(), "deployment identity") {
		t.Errorf("a bad deployment identity: %v", err)
	}

	if _, err := NewHomes(homesConfig(), homesDeployment, run); err != nil {
		t.Errorf("the control: %v", err)
	}
}

// THE HOST ROLE GRANTS EXACTLY THE CAPS ProvisioningCaps NAMES: its two folded
// scalars, rendered with a volume and a group, are the function's two strings.
func TestTheRoleGrantsTheProvisioningCaps(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ansible_collections", "junioryono", "billet", "roles",
		"host", "tasks", "ceph-homes.yml"))
	if err != nil {
		t.Fatal(err)
	}

	// folded reads a `key: >-` scalar as YAML folds it: its lines, trimmed, joined by
	// a space, up to the first line indented no deeper than the key.
	folded := func(key string) string {
		lines := strings.Split(string(raw), "\n")

		for i, line := range lines {
			if strings.TrimSpace(line) != key+": >-" {
				continue
			}

			indent := len(line) - len(strings.TrimLeft(line, " "))

			var parts []string

			for _, next := range lines[i+1:] {
				if strings.TrimSpace(next) == "" || len(next)-len(strings.TrimLeft(next, " ")) <= indent {
					break
				}

				parts = append(parts, strings.TrimSpace(next))
			}

			return strings.Join(parts, " ")
		}

		t.Fatalf("the role has no %s", key)

		return ""
	}

	render := func(s string) string {
		return strings.NewReplacer("{{ billet_homes_fs }}", "FS", "{{ billet_homes_group }}", "GROUP").Replace(s)
	}

	mon, mgr := ProvisioningCaps("FS", "GROUP")

	if got := render(folded("billet_homes_mon_caps")); got != mon {
		t.Errorf("the role's mon caps are\n%s\nand a node needs\n%s", got, mon)
	}

	if got := render(folded("billet_homes_mgr_caps")); got != mgr {
		t.Errorf("the role's mgr caps are\n%s\nand a node needs\n%s", got, mgr)
	}
}

// A VOLUME ANOTHER GROUP SHARES IS REFUSED AT THE MOMENT A KEY WOULD BE HANDED OUT:
// that group's identity could add its own caps to the key, or reach every object.
func TestEnsureRefusesAVolumeItDoesNotHoldAlone(t *testing.T) {
	t.Parallel()

	for label, edit := range map[string]func(*homesFake){
		// FILES AT THE VOLUME'S ROOT ARE IN NO LISTING: only the marker says the
		// volume was made for these homes.
		"a volume not marked billet's": func(f *homesFake) {
			f.answer["osd pool application get cephfs.homes.data"] = reply{out: []byte(`{"cephfs": {"data": "homes"}}`)}
		},
		"another group": func(f *homesFake) {
			f.answer["fs subvolumegroup ls homes"] = reply{out: []byte(`[{"name": "billet"}, {"name": "other"}]`)}
		},
		"a subvolume outside a group": func(f *homesFake) {
			f.answer["fs subvolume ls homes"] = reply{out: []byte(`[{"name": "x"}]`)}
		},
		"unreadable": func(f *homesFake) {
			f.answer["fs subvolume ls homes"] = reply{err: cacheExitError{code: 110, message: "timed out"}}
		},
	} {
		f := newHomesFake()
		edit(f)

		home, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
		if !errors.Is(err, ErrIsolationUnproved) {
			t.Errorf("%s: %v", label, err)
		}

		if home.Key.Reveal() != "" {
			t.Errorf("%s: a key was handed out", label)
		}
	}
}
