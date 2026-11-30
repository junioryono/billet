package ceph

import (
	"context"
	"errors"
	"fmt"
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
		name := strings.TrimPrefix(entity, "billet-home-billet-")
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
	case key == "auth get client.admin", key == "auth ls", strings.HasPrefix(key, "fs subvolume ls"), key == "fs volume ls":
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

func homesConfig() config.CephConfig {
	return config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache",
		ConfPath: "/etc/ceph/site.conf",
		Homes: &config.CephHomesConfig{FS: "homes", Group: "billet", User: "billet-homes",
			KeyringPath: "/etc/ceph/ceph.client.billet-homes.keyring", Size: config.GiB,
			PublicNetwork: []string{"10.20.0.0/24"}}}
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

// ENSURE CREATES AN ISOLATED HOME, AUTHORIZES IT, PROVES THE KEY AND RETURNS IT.
func TestEnsureProvisionsAnIsolatedHomeAndProvesItsKey(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)

	home, err := h.Ensure(t.Context(), homeOwner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	name := h.Name(homeOwner)
	if home.Key.Reveal() != homeKey || home.Entity != "billet-home-billet-"+name || home.FS != "homes" ||
		home.Monitors[0].String() != "10.20.0.5:3300" || !strings.HasPrefix(home.Path, "/volumes/billet/"+name+"/") {
		t.Errorf("the home is not the one provisioned: %#v", home)
	}

	got := f.commands()
	want := []string{
		"fs subvolume create homes " + name + " --group_name billet --size 1073741824 --namespace-isolated --mode 0700",
		"fs subvolume info homes " + name + " --group_name billet",
		"fs subvolume authorize homes " + name + " billet-home-billet-" + name + " --group_name billet --access_level rw",
		"auth get client.billet-home-billet-" + name,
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

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner)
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

		if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner); err == nil {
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

		if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner); !errors.Is(err, ErrIsolationUnproved) {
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

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", label, err)
		}
	}

	f := newHomesFake()
	f.answer["fs subvolume info"] = reply{out: []byte("{" + good + "}")}

	if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner); err != nil {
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
	own := entry("client.billet-home-billet-"+name, homeKey)

	for label, answer := range map[string]reply{
		"a failure": {err: cacheExitError{code: 110, message: "timed out"}},
		"not json":  {out: []byte("key = " + homeKey)},
		// EACH WITH EXACTLY THE CONFINED CAPS, so only the guard it names refuses it.
		"two entities":   {out: []byte("[" + own + ", " + own + "]")},
		"another entity": {out: []byte("[" + entry("client.admin", adminKey) + "]")},
	} {
		f := newHomesFake()
		f.answer["auth get client.billet-home-"] = answer

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner)
		if !errors.Is(err, ErrIsolationUnproved) {
			t.Errorf("%s: %v", label, err)
		}

		if err != nil && (strings.Contains(err.Error(), homeKey) || strings.Contains(err.Error(), adminKey)) {
			t.Errorf("%s: the refusal quotes a key: %v", label, err)
		}
	}
}

// A MONITOR A GUEST COULD NOT REACH, OR COULD NOT REACH OVER msgr2, IS REFUSED.
func TestEnsureRefusesAMonitorAGuestCannotReach(t *testing.T) {
	t.Parallel()

	for label, tc := range map[string]struct {
		edit func(*homesFake)
		want string
	}{
		"outside public_network": {func(f *homesFake) { f.monAddr = "10.30.0.5:3300" }, "outside node.ceph.homes.public_network"},
		// ONE GOOD MONITOR BESIDE IT, so the list is not empty and only msgr2's guard refuses.
		"no msgr2": {func(f *homesFake) {
			f.mons = `[{"name": "a", "public_addrs": {"addrvec": [{"type": "v2", "addr": "10.20.0.5:3300"}]}}, ` +
				`{"name": "b", "public_addrs": {"addrvec": [{"type": "v1", "addr": "10.20.0.6:6789"}]}}]`
		}, "monitor b has no msgr2 address"},
	} {
		f := newHomesFake()
		tc.edit(f)

		_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner)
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

	if err := h.Revoke(t.Context(), homeOwner); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	name := h.Name(homeOwner)
	if got := f.commands(); !slices.Equal(got, []string{
		"fs subvolume deauthorize homes " + name + " billet-home-billet-" + name + " --group_name billet",
		"fs subvolume evict homes " + name + " --group_name billet --auth_id billet-home-billet-" + name,
		"auth get client.billet-home-billet-" + name,
	}) {
		t.Errorf("commands: %q", got)
	}

	// ENOENT FROM THE VOLUMES MODULE IS ANSWERED BY THE KEY'S OWN ABSENCE: gone, it is
	// revoked; still there (the subvolume missing, say), it is not.
	f = newHomesFake()
	f.revoked = true
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT: auth ID doesn't exist"}}
	f.answer["fs subvolume evict"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner); err != nil {
		t.Errorf("a key already gone is not revoked: %v", err)
	}

	f = newHomesFake()
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT: subvolume does not exist"}}

	err := newTestHomes(t, f).Revoke(t.Context(), homeOwner)
	if err == nil || !strings.Contains(err.Error(), "still exists") {
		t.Errorf("a key the module could not find and Ceph still holds reads as revoked: %v", err)
	}

	if err != nil && strings.Contains(err.Error(), homeKey) {
		t.Errorf("the refusal quotes the key: %v", err)
	}

	f = newHomesFake()
	f.answer["auth get client.billet-home-"] = reply{err: cacheExitError{code: 110, message: "timed out"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner); err == nil || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("an unreadable absence reads as revoked: %v", err)
	}

	f = newHomesFake()
	f.answer["fs subvolume deauthorize"] = reply{err: cacheExitError{code: exitEACCES, message: "Error EACCES"}}

	if err := newTestHomes(t, f).Revoke(t.Context(), homeOwner); err == nil {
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
		}, "can read client.admin's key, so a node holding it"},
		"auth ls answers": {func(f *homesFake) {
			f.answer["auth ls"] = reply{out: []byte(`[]`)}
		}, "can list every entity, so a node holding it"},
		// mgr "allow *": the monitors refuse it, the manager does not.
		"the manager answers": {func(f *homesFake) {
			f.answer["fs subvolume ls"] = reply{out: []byte(`[]`)}
		}, "can list its group's homes, so a node holding it"},
		"every volume answers": {func(f *homesFake) {
			f.answer["fs volume ls"] = reply{out: []byte(`[]`)}
		}, "can list every volume, so a node holding it"},
		"could not tell": {func(f *homesFake) {
			f.answer["auth get client.admin"] = reply{err: errors.New("timed out")}
		}, "could not tell"},
		"no group": {func(f *homesFake) {
			f.answer["fs subvolumegroup getpath"] = reply{err: cacheExitError{code: exitEACCES, message: "EACCES"}}
		}, "the group billet"},
		"no volume": {func(f *homesFake) {
			f.answer["fs ls"] = reply{out: []byte(`[]`)}
		}, "no CephFS volume homes"},
		"a monitor outside": {func(f *homesFake) { f.monAddr = "10.30.0.5:3300" }, "outside node.ceph.homes.public_network"},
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
	if mon != `allow r, allow command "auth get" with entity prefix client.billet-home-billet-` {
		t.Errorf("mon caps %q", mon)
	}

	for _, c := range []string{"create", "info", "authorize", "deauthorize", "evict"} {
		if !strings.Contains(mgr, `allow command "fs subvolume `+c+`" with vol_name=homes group_name=billet`) {
			t.Errorf("mgr caps lack %s: %s", c, mgr)
		}
	}

	if strings.Contains(mgr, "rm") || strings.Contains(mgr, "allow *") {
		t.Errorf("mgr caps grant more than provisioning: %s", mgr)
	}
}

func TestNewHomesRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()

	run := withHomesRunner(newHomesFake().run)

	cfg := homesConfig()
	cfg.Homes = nil

	if _, err := NewHomes(cfg, homesDeployment, run); err == nil || !strings.Contains(err.Error(), "node.ceph.homes is not set") {
		t.Errorf("a ceph block without homes: %v", err)
	}

	cfg = homesConfig()
	cfg.Homes.User = "billet"

	if _, err := NewHomes(cfg, homesDeployment, run); err == nil || !strings.Contains(err.Error(), "the same identity as node.ceph.user") {
		t.Errorf("a homes identity shared with the rbd identity: %v", err)
	}

	if _, err := NewHomes(homesConfig(), "not-a-deployment", run); err == nil || !strings.Contains(err.Error(), "deployment identity") {
		t.Errorf("a bad deployment identity: %v", err)
	}

	if _, err := NewHomes(homesConfig(), homesDeployment, run); err != nil {
		t.Errorf("the control: %v", err)
	}
}

// THE HOST ROLE GRANTS THE CAPS ProvisioningCaps NAMES: the same commands, in the
// same volume and group, and the same entity prefix for `auth get`.
func TestTheRoleGrantsTheProvisioningCaps(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ansible_collections", "junioryono", "billet", "roles",
		"host", "tasks", "ceph-homes.yml"))
	if err != nil {
		t.Fatal(err)
	}

	role := string(raw)

	start := strings.Index(role, "billet_homes_mgr_commands:\n")
	if start < 0 {
		t.Fatal("the role lists no billet_homes_mgr_commands")
	}

	var listed []string

	for _, line := range strings.Split(role[start:], "\n")[1:] {
		item, ok := strings.CutPrefix(strings.TrimSpace(line), "- ")
		if !ok {
			break
		}

		listed = append(listed, item)
	}

	if !slices.Equal(listed, provisioningCommands) {
		t.Errorf("the role grants %q, and a node runs %q", listed, provisioningCommands)
	}

	for _, want := range []string{
		`allow r, allow command "auth get" with entity prefix client.billet-home-{{ billet_homes_group }}-`,
		`'allow command "\1" with vol_name=' ~ billet_homes_fs ~ ' group_name=' ~ billet_homes_group`,
	} {
		if !strings.Contains(role, want) {
			t.Errorf("the role's caps do not carry %q", want)
		}
	}

	mon, mgr := ProvisioningCaps("FS", "GROUP")
	if mon != "allow r, allow command \"auth get\" with entity prefix client.billet-home-GROUP-" ||
		!strings.HasPrefix(mgr, `allow command "fs subvolume create" with vol_name=FS group_name=GROUP, `) {
		t.Errorf("ProvisioningCaps no longer has the shape the role renders: %q %q", mon, mgr)
	}
}
