package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// profileOfBytes is a pack's size and SHA-256.
func profileOfBytes(b []byte) nodeapi.BrowserProfile {
	sum := sha256.Sum256(b)

	return nodeapi.BrowserProfile{Size: int64(len(b)), Digest: hex.EncodeToString(sum[:])}
}

// profilingRunner is browsingRunner keeping profiles, its ledger charging the launch's
// compute here as a browser session.
func profilingRunner(t *testing.T, host *browsingHost) (*Runner, nodeapi.WorkspaceCommand) {
	t.Helper()

	launch := aBrowserLaunch(t)

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{launch.Compute: workspace.KindBrowserSession}},
		node, &fakeJIT{setID: 7}, host, nil, WithBrowserProfiles(filepath.Join(t.TempDir(), "browser-profiles")))

	return r, launch
}

// saveOf is the save of launch's session.
func saveOf(launch nodeapi.WorkspaceCommand) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: launch.Compute, Provider: launch.Provider,
		Browser: &nodeapi.BrowserStart{Session: launch.Browser.Session}}
}

// A SAVE KEEPS THE PACK IN ITS OWN SPOOL AND ANSWERS IT AGAIN: the engine is stopped with
// its profile saved once, the pack is kept private to the node, and a save asked again
// answers the pack it kept and stops nothing more.
func TestASaveKeepsThePackAndAnswersItAgain(t *testing.T) {
	t.Parallel()

	pack := bytes.Repeat([]byte("profile"), 1000)
	engine := &fakeEngine{pack: pack}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	first := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false)
	if !first.OK || first.Workspace.Saved == nil || first.Workspace.Saved.Profile == nil ||
		*first.Workspace.Saved.Profile != profileOfBytes(pack) {
		t.Fatalf("the save answered %+v (%s), want the pack", first.Workspace.Saved, first.Error)
	}

	path, err := r.profilePath(launch.Compute, launch.Browser.Session, profileSaved)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the spool is %v, %v; want a file only the node reads", info, err)
	}

	again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false)
	if !again.OK || again.Workspace.Saved == nil || *again.Workspace.Saved.Profile != profileOfBytes(pack) {
		t.Fatalf("the save asked again answered %+v (%s)", again.Workspace.Saved, again.Error)
	}

	if len(engine.stopped) != 1 {
		t.Errorf("the engine was stopped %d times, want once", len(engine.stopped))
	}

	// THE SPOOL GOES WITH ITS COMPUTE.
	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: launch.Compute, Provider: launch.Provider}, false); !res.OK {
		t.Fatalf("the destroy failed: %s", res.Error)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after its compute was destroyed the spool is still there: %v", err)
	}

	// AND WITH A COMPUTE ALREADY GONE: a destroy that finds no VMM still removes what was
	// left for it.
	if err := os.WriteFile(path, pack, 0o600); err != nil {
		t.Fatal(err)
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: launch.Compute, Provider: launch.Provider}, false); !res.OK {
		t.Fatalf("the destroy of a gone VMM failed: %s", res.Error)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after a destroy that found no VMM the spool is still there: %v", err)
	}
}

// A SAVE THE ENGINE KEPT NOTHING OF IS SAID SO: a browser that exited on its own, or a
// pack it could not make whole, is a definitive answer, never a pack and never an error
// the plane would ask again; a VMM proved gone is the same answer.
func TestASaveTheEngineKeptNothingOfIsSaidSo(t *testing.T) {
	t.Parallel()

	for name, stopErr := range map[string]error{
		"an unclean exit":  guestbrowser.ErrUncleanExit,
		"a pack too large": guestbrowser.ErrPackTooLarge,
		"a pack not one":   guestbrowser.ErrPackInvalid,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := &fakeEngine{stopErr: stopErr}
			r, launch := profilingRunner(t, newBrowsingHost(t, engine))

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
				t.Fatalf("the launch failed: %s", res.Error)
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false)
			if !res.OK || res.Workspace.Saved == nil || !res.Workspace.Saved.NothingKept {
				t.Errorf("the save answered %+v (%s), want nothing kept", res.Workspace.Saved, res.Error)
			}
		})
	}

	t.Run("a VMM gone", func(t *testing.T) {
		t.Parallel()

		r, launch := profilingRunner(t, newBrowsingHost(t, &fakeEngine{}))

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false)
		if !res.OK || res.Workspace.Saved == nil || !res.Workspace.Saved.NothingKept {
			t.Errorf("the save of a VMM proved gone answered %+v (%s), want nothing kept", res.Workspace.Saved,
				res.Error)
		}
	})

	// A BUSY ENGINE, OR ONE THAT KEPT ITS PROFILE FOR A SAVE ASKED AGAIN, IS NOT A NO: asked
	// again later.
	for name, stopErr := range map[string]error{"a busy engine": guestbrowser.ErrBusy,
		"a profile kept for another asking": guestbrowser.ErrInternal} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := &fakeEngine{stopErr: stopErr}
			r, launch := profilingRunner(t, newBrowsingHost(t, engine))

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
				t.Fatalf("the launch failed: %s", res.Error)
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false)
			if res.OK || res.Workspace.Saved != nil {
				t.Errorf("the save answered %+v, want could-not-tell", res.Workspace.Saved)
			}
		})
	}
}

// openProfile opens a profile stream of launch's session.
func openProfile(t *testing.T, r *Runner, launch nodeapi.WorkspaceCommand, direction string,
	p nodeapi.BrowserProfile,
) (io.ReadWriteCloser, error) {
	t.Helper()

	return r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserProfile, Compute: launch.Compute,
		Session: launch.Browser.Session,
		Profile: &nodeapi.ProfileTransfer{Direction: direction, Size: p.Size, Digest: p.Digest}})
}

// loadOver writes pack to a load stream, ends its half, and answers the node's verdict.
func loadOver(t *testing.T, stream io.ReadWriteCloser, pack []byte) string {
	t.Helper()

	defer func() { _ = stream.Close() }()

	if _, err := stream.Write(pack); err != nil {
		t.Fatalf("write the pack: %v", err)
	}

	closer, ok := stream.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("a load stream cannot be half-closed")
	}

	if err := closer.CloseWrite(); err != nil {
		t.Fatalf("end the pack: %v", err)
	}

	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatalf("read the verdict: %v", err)
	}

	return strings.TrimSuffix(line, "\n")
}

// A PROFILE STREAM SERVES THE SAVED PACK AND TAKES THE PACK A START RESTORES: the saved
// pack reads back whole; a pushed pack is kept only once it is the pack its open names,
// and a start naming it restores it and removes the spool; a start naming a pack the node
// does not hold asks nothing of its backend and says so.
func TestAProfileStreamCarriesThePackBothWays(t *testing.T) {
	t.Parallel()

	pack := bytes.Repeat([]byte("saved"), 5000)
	engine := &fakeEngine{pack: pack}
	host := newBrowsingHost(t, engine)
	r, launch := profilingRunner(t, host)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, saveOf(launch), false); !res.OK {
		t.Fatalf("the save failed: %s", res.Error)
	}

	served, err := openProfile(t, r, launch, nodeapi.ProfileSave, profileOfBytes(pack))
	if err != nil {
		t.Fatalf("open the saved pack: %v", err)
	}

	got, err := io.ReadAll(served)
	if cerr := served.Close(); cerr != nil && err == nil {
		err = cerr
	}

	if err != nil || !bytes.Equal(got, pack) {
		t.Fatalf("the saved pack read back %d bytes, %v; want %d", len(got), err, len(pack))
	}

	// AN OPEN NAMING ANOTHER SIZE IS NOT OF THIS PACK, and is served nothing.
	other := profileOfBytes(pack)
	other.Size++

	if served, err := openProfile(t, r, launch, nodeapi.ProfileSave, other); err == nil ||
		!strings.Contains(err.Error(), "is not the one the open names") {
		if served != nil {
			_ = served.Close()
		}

		t.Errorf("an open naming another size: %v, want it refused", err)
	}

	// A NEW SESSION ON ANOTHER COMPUTE RESTORES IT.
	next := aBrowserLaunch(t)
	next.Compute = strings.Repeat("e", workspace.IDLength)
	next.Browser.Session = strings.Repeat("7", workspace.IDLength)
	next.Browser.Profile = &nodeapi.BrowserProfile{}
	*next.Browser.Profile = profileOfBytes(pack)

	ledger, ok := r.alloc.(workspaceLedger)
	if !ok {
		t.Fatalf("the runner's ledger is %T", r.alloc)
	}

	r.alloc = workspaceLedger{Allocator: ledger.Allocator, open: map[string]workspace.Kind{
		launch.Compute: workspace.KindBrowserSession, next.Compute: workspace.KindBrowserSession}}

	// NOT YET PUSHED: nothing asked of the backend, and said so.
	launched := len(host.launched)

	absent := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, next, false)
	if absent.OK || !absent.Workspace.ProfileAbsent || !absent.Workspace.NotAttempted || len(host.launched) != launched {
		t.Fatalf("a start of a profile not pushed answered %+v (%s), launching %d", absent.Workspace, absent.Error,
			len(host.launched)-launched)
	}

	// A PACK THAT IS NOT THE ONE ITS OPEN NAMES IS REFUSED, and kept nowhere.
	wrong, err := openProfile(t, r, next, nodeapi.ProfileLoad, profileOfBytes(pack))
	if err != nil {
		t.Fatalf("open a load: %v", err)
	}

	tampered := slices.Clone(pack)
	tampered[0] ^= 1

	if verdict := loadOver(t, wrong, tampered); verdict != nodeapi.StreamNotPermitted {
		t.Fatalf("a tampered pack was answered %q, want %q", verdict, nodeapi.StreamNotPermitted)
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, next, false); !res.Workspace.ProfileAbsent {
		t.Fatalf("after a refused pack the start answered %+v (%s)", res.Workspace, res.Error)
	}

	load, err := openProfile(t, r, next, nodeapi.ProfileLoad, profileOfBytes(pack))
	if err != nil {
		t.Fatalf("open a load: %v", err)
	}

	if verdict := loadOver(t, load, pack); verdict != nodeapi.ProfileLoaded {
		t.Fatalf("the pack was answered %q, want %q", verdict, nodeapi.ProfileLoaded)
	}

	// A START NAMING ANOTHER PACK THAN THE ONE PUSHED restores none of it, and starts
	// nothing.
	elsewhere := next
	elsewhere.Browser = new(*next.Browser)
	elsewhere.Browser.Profile = &nodeapi.BrowserProfile{Size: int64(len(pack)), Digest: strings.Repeat("0", 64)}
	launched = len(host.launched)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, elsewhere, false); res.OK ||
		!res.Workspace.ProfileAbsent || len(host.launched) != launched {
		t.Fatalf("a start naming another pack answered %+v (%s), launching %d", res.Workspace, res.Error,
			len(host.launched)-launched)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, next, false)
	if !res.OK || res.Workspace.Browser == nil {
		t.Fatalf("the start of the pushed profile answered %+v (%s)", res.Workspace, res.Error)
	}

	if last := engine.restored[len(engine.restored)-1]; !bytes.Equal(last, pack) {
		t.Errorf("the engine restored %d bytes, want the %d pushed", len(last), len(pack))
	}

	path, err := r.profilePath(next.Compute, next.Browser.Session, profileLoaded)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after its start the pushed profile's spool is still there: %v", err)
	}

	// ASKED AGAIN, THE START IS ANSWERED WITHOUT ITS PROFILE, which the engine holds now.
	if again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, next, false); !again.OK {
		t.Errorf("the start asked again answered %+v (%s)", again.Workspace, again.Error)
	}
}

// A PROFILE STREAM REACHES ONLY A BROWSER SESSION'S OWN SPOOL: a compute that is not one,
// a session it does not hold, and an open naming no profile are each refused by their
// closed codes, and a ledger that cannot say is could-not-tell.
func TestAProfileStreamReachesOnlyABrowserSessionsSpool(t *testing.T) {
	t.Parallel()

	pack := []byte("a pack")
	launch := aBrowserLaunch(t)

	for name, tc := range map[string]struct {
		open map[string]workspace.Kind
		err  error
		edit func(*nodeapi.StreamOpen)
		want string
	}{
		"a workspace": {open: map[string]workspace.Kind{launch.Compute: workspace.KindWorkspace},
			want: nodeapi.StreamNotFound},
		"a ledger that cannot say": {err: errors.New("no answer"), want: nodeapi.StreamUnavailable},
		"no profile": {open: map[string]workspace.Kind{launch.Compute: workspace.KindBrowserSession},
			edit: func(o *nodeapi.StreamOpen) { o.Profile = nil }, want: nodeapi.StreamNotPermitted},
		"no direction": {open: map[string]workspace.Kind{launch.Compute: workspace.KindBrowserSession},
			edit: func(o *nodeapi.StreamOpen) { o.Profile.Direction = "both" }, want: nodeapi.StreamNotPermitted},
		"a pack never saved": {open: map[string]workspace.Kind{launch.Compute: workspace.KindBrowserSession},
			want: nodeapi.StreamNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, node := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: tc.open, err: tc.err}, node, &fakeJIT{setID: 7},
				newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(t.TempDir()))

			p := profileOfBytes(pack)
			open := nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserProfile, Compute: launch.Compute,
				Session: launch.Browser.Session,
				Profile: &nodeapi.ProfileTransfer{Direction: nodeapi.ProfileSave, Size: p.Size, Digest: p.Digest}}

			if tc.edit != nil {
				tc.edit(&open)
			}

			_, err := r.OpenStream(t.Context(), open)
			if got := refusalCode(t, err); got != tc.want {
				t.Errorf("refused %s (%v), want %s", got, err, tc.want)
			}
		})
	}
}

// older makes name look written an hour before this test's runner was made.
func older(t *testing.T, dir, name string) {
	t.Helper()

	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, name), then, then); err != nil {
		t.Fatal(err)
	}
}

// A NODE'S RECOVERY REMOVES THE PROFILES NO SESSION HERE HOLDS AND KEEPS A SESSION'S OWN:
// what an earlier process left staged goes too, at any recovery; a staged file written
// since this process began may be its own save still being written, and stays; a file
// that is no spool of billet's stays always; and a ledger that cannot say removes nothing.
func TestARecoveryRemovesProfilesNoSessionHolds(t *testing.T) {
	t.Parallel()

	held := strings.Repeat("a", workspace.IDLength)
	gone := strings.Repeat("b", workspace.IDLength)
	session := strings.Repeat("c", workspace.IDLength)
	heldSpool, goneSpool := held+"-"+session+profileSaved, gone+"-"+session+profileLoaded

	listed := func(t *testing.T, dir string) []string {
		t.Helper()

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}

		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}

		return names
	}

	write := func(t *testing.T, dir string, names ...string) {
		t.Helper()

		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("a ledger that answers", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{held: workspace.KindBrowserSession}},
			node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(dir))
		dir = spoolsOf(t, r)

		write(t, dir, heldSpool, goneSpool, ".durable-1", "notes.txt")
		older(t, dir, ".durable-1")

		if err := r.Recover(t.Context()); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		if got, want := listed(t, dir), []string{heldSpool, "notes.txt"}; !slices.Equal(got, want) {
			t.Fatalf("after the first recovery %v are left, want %v", got, want)
		}

		// A LATER RECOVERY LEAVES WHAT THIS PROCESS STAGED, which may be its own save, and
		// removes what an earlier one staged, which no write finishes.
		write(t, dir, goneSpool, ".durable-2", ".durable-3")
		older(t, dir, ".durable-3")

		if err := r.Recover(t.Context()); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		if got, want := listed(t, dir), []string{".durable-2", heldSpool, "notes.txt"}; !slices.Equal(got, want) {
			t.Errorf("after a later recovery %v are left, want %v", got, want)
		}
	})

	t.Run("a ledger that cannot say", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a, err: errors.New("no answer")}, node, &fakeJIT{setID: 7},
			newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(dir))
		dir = spoolsOf(t, r)

		write(t, dir, heldSpool, goneSpool, ".durable-1")

		r.sweepProfiles(t.Context())

		if got := listed(t, dir); len(got) != 3 {
			t.Errorf("a sweep whose ledger could not say left %v, want everything", got)
		}
	})
}

// A PUSHED PROFILE GOES WITH A START THAT WILL NEVER BE: an engine that refuses for good
// ends its fork, nothing started is proved, no destroy follows, and the pack pushed for it
// is removed then rather than left until a recovery.
func TestAPushedProfileGoesWithAStartThatWillNeverBe(t *testing.T) {
	t.Parallel()

	pack := []byte("a signed-in profile")
	r, launch := profilingRunner(t, newBrowsingHost(t, &fakeEngine{startErr: guestbrowser.ErrChromeAbsent}))
	launch.Browser.Profile = &nodeapi.BrowserProfile{}
	*launch.Browser.Profile = profileOfBytes(pack)

	load, err := openProfile(t, r, launch, nodeapi.ProfileLoad, profileOfBytes(pack))
	if err != nil {
		t.Fatalf("open a load: %v", err)
	}

	if verdict := loadOver(t, load, pack); verdict != nodeapi.ProfileLoaded {
		t.Fatalf("the pack was answered %q", verdict)
	}

	path, err := r.profilePath(launch.Compute, launch.Browser.Session, profileLoaded)
	if err != nil {
		t.Fatal(err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if res.OK || res.Workspace == nil || !res.Workspace.NothingStarted {
		t.Fatalf("a start the engine refused for good answered %+v (%s), want nothing started", res.Workspace,
			res.Error)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after a start proved never to be, its pushed profile is still there: %v", err)
	}
}

// A SAVE IS HELD TO WHAT ITS PLANE HAS LEFT OF ITS BOUND: an engine whose stop never answers
// keeps the node's command no longer than the save says, and is could-not-tell, never a
// pack and never nothing kept.
func TestASaveIsHeldToItsBound(t *testing.T) {
	t.Parallel()

	// RELEASED BEFORE THE TEST'S CLEANUPS, which wait for the engine's held stop.
	hold := make(chan struct{})
	defer close(hold)

	entered := make(chan struct{}, 1)
	engine := &fakeEngine{pack: []byte("a profile"), stopHold: hold, stopEntered: entered}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	save := saveOf(launch)
	save.Browser.SaveWithin = 2000

	answered := make(chan nodeapi.CommandResult, 1)
	began := time.Now()

	go func() { answered <- r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, save, false) }()

	select {
	case res := <-answered:
		if res.OK || res.Workspace == nil || res.Workspace.Saved != nil {
			t.Errorf("a save past its bound answered %+v (%s), want could-not-tell", res.Workspace, res.Error)
		}

		// NEAR ITS 2S: enough to reach the engine on a loaded machine, and far short of any
		// bound of the engine's own (30s and more).
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("a save bounded at 2s answered after %s", took)
		}

		select {
		case <-entered:
		default:
			t.Error("the save answered before its engine was asked to stop, so its bound was never what ended it")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a save whose engine never answered held the node past its bound")
	}
}

// A SAVE WHOSE BOUND WAS SPENT WHILE IT WAITED IS ANSWERED AT ONCE, touching nothing: no
// engine is stopped and no spool is read, and the answer is could-not-tell.
func TestASpentSaveTouchesNothing(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{pack: []byte("a profile")}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	// A PACK ALREADY KEPT: a spent save answers even it not, so its check comes first.
	path, err := r.profilePath(launch.Compute, launch.Browser.Session, profileSaved)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("a kept pack"), 0o600); err != nil {
		t.Fatal(err)
	}

	save := saveOf(launch)
	save.Browser.SaveWithin = -1

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, save, false)
	if res.OK || (res.Workspace != nil && res.Workspace.Saved != nil) ||
		!strings.Contains(res.Error, "bound passed while it waited") {
		t.Errorf("a spent save answered %+v (%s), want could-not-tell", res.Workspace, res.Error)
	}

	engine.mu.Lock()
	stopped := len(engine.stopped)
	engine.mu.Unlock()

	if stopped != 0 {
		t.Errorf("a spent save stopped the engine %d times", stopped)
	}
}

// A NODE'S PERIODIC SWEEP REMOVES A SPOOL NO SESSION HOLDS, not only its recovery: a removal
// that failed once, of what may be an end user's profile in plaintext, is tried again on a
// node that may not register again for days.
func TestThePeriodicSweepRemovesASpoolNoSessionHolds(t *testing.T) {
	t.Parallel()

	held := strings.Repeat("a", workspace.IDLength)
	gone := strings.Repeat("b", workspace.IDLength)
	session := strings.Repeat("c", workspace.IDLength)
	dir := t.TempDir()

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{held: workspace.KindBrowserSession}},
		node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(dir))
	dir = spoolsOf(t, r)

	heldSpool, goneSpool := held+"-"+session+profileSaved, gone+"-"+session+profileLoaded

	for _, name := range []string{heldSpool, goneSpool} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, goneSpool)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after a periodic sweep the spool no session holds reads %v, want it gone", err)
	}

	if _, err := os.Stat(filepath.Join(dir, heldSpool)); err != nil {
		t.Errorf("a periodic sweep removed a session's own spool: %v", err)
	}
}

// refusingLedger refuses every inventory, as the plane refuses one naming compute it
// charges to another node, and runs placed, when set, as its charges are read: a session
// placed here between the node's listing of its spools and its asking the ledger.
type refusingLedger struct {
	workspaceLedger

	refuse error
	placed func()
	// reconciled counts the inventories asked of it.
	reconciled *atomic.Int64
}

func (l refusingLedger) Reconcile(ctx context.Context, node string, running []string) (int, error) {
	if l.reconciled != nil {
		l.reconciled.Add(1)
	}

	if l.refuse != nil {
		return 0, l.refuse
	}

	return l.workspaceLedger.Reconcile(ctx, node, running)
}

func (l refusingLedger) OpenWorkspaceComputeIDs(ctx context.Context, node string) (map[string]workspace.Kind,
	error,
) {
	if l.placed != nil {
		l.placed()
	}

	return l.workspaceLedger.OpenWorkspaceComputeIDs(ctx, node)
}

// A PERIODIC SWEEP WHOSE INVENTORY THE PLANE REFUSED REMOVES NO SPOOL: the refused list
// names a session the ledger charges to another name, whose save may yet be pulled from its
// spool, which this host's own charges omit. And one accepted judges only the spools it
// listed before it asked the ledger: a session placed meanwhile keeps its pushed profile.
func TestAPeriodicSweepRemovesNoSpoolWithoutItsListAccepted(t *testing.T) {
	t.Parallel()

	held := strings.Repeat("a", workspace.IDLength)
	elsewhere := strings.Repeat("b", workspace.IDLength)
	placed := strings.Repeat("d", workspace.IDLength)
	session := strings.Repeat("c", workspace.IDLength)
	elsewhereSpool := elsewhere + "-" + session + profileSaved
	placedSpool := placed + "-" + session + profileLoaded

	write := func(t *testing.T, path string) {
		t.Helper()

		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a list refused", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		a, node := newAllocatorWithHost(t)
		ledger := refusingLedger{workspaceLedger: workspaceLedger{Allocator: a,
			open: map[string]workspace.Kind{held: workspace.KindBrowserSession}},
			refuse: errors.New("the list names compute charged to another node"), reconciled: new(atomic.Int64)}
		r := New(ledger, node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(dir))
		dir = spoolsOf(t, r)

		write(t, filepath.Join(dir, elsewhereSpool))

		// THE REFUSAL REACHED, and the sweep answered: a host listing nothing hands its refusal
		// to its log and carries on, removing nothing on the word of a list not accepted.
		sweepErr := r.Sweep(t.Context())

		if n := ledger.reconciled.Load(); n == 0 {
			t.Fatalf("the sweep never asked the ledger to take its list (%v)", sweepErr)
		}

		if _, err := os.Stat(filepath.Join(dir, elsewhereSpool)); err != nil {
			t.Errorf("a sweep whose list was refused removed a spool: %v", err)
		}
	})

	t.Run("a session placed meanwhile", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		a, node := newAllocatorWithHost(t)
		ledger := refusingLedger{workspaceLedger: workspaceLedger{Allocator: a,
			open: map[string]workspace.Kind{held: workspace.KindBrowserSession}},
			placed: func() { write(t, filepath.Join(dir, placedSpool)) }}
		r := New(ledger, node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(dir))
		dir = spoolsOf(t, r)

		write(t, filepath.Join(dir, elsewhereSpool))

		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		if _, err := os.Stat(filepath.Join(dir, elsewhereSpool)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a spool no session holds reads %v after an accepted sweep, want it gone", err)
		}

		if _, err := os.Stat(filepath.Join(dir, placedSpool)); err != nil {
			t.Errorf("the profile pushed for a session placed meanwhile was removed: %v", err)
		}
	})
}

// A SPOOL IS HASHED ONLY UNTIL ITS CALLER'S BOUND: a pack measured for a save with no time
// left answers that bound, never a digest, so a save never holds the node past it.
func TestASpoolIsHashedOnlyUntilItsBound(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pack")
	if err := os.WriteFile(path, bytes.Repeat([]byte("p"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	if got, err := profileOf(ended, path); !errors.Is(err, context.Canceled) {
		t.Errorf("a spool hashed past its bound answered %+v, %v; want its bound", got, err)
	}

	if got, err := profileOf(t.Context(), path); err != nil || got.Size != 1<<20 {
		t.Errorf("a spool hashed within its bound answered %+v, %v", got, err)
	}
}

// spoolsOf is r's own spools' directory, made: where its node name's spools are kept.
func spoolsOf(t *testing.T, r *Runner) string {
	t.Helper()

	if err := os.MkdirAll(r.profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	return r.profiles
}

// A SPOOL ANOTHER NODE NAME WROTE IS NEVER JUDGED BY THIS ONE: a host that restarts under a
// new name, its old name's session's VMM gone and its save not yet pulled, lists nothing,
// has its empty list accepted, and still leaves that save's spool for its old name.
func TestASpoolAnotherNodeNameWroteIsNeverJudgedByThisOne(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{}}, node, &fakeJIT{setID: 7},
		newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(root))

	// WHERE THE OLD NAME'S RUNNER, on the same host, kept its save.
	oldName := New(workspaceLedger{Allocator: a}, "the-old-name", &fakeJIT{setID: 7},
		newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(root))

	pending, err := oldName.profilePath(strings.Repeat("b", workspace.IDLength), strings.Repeat("c", workspace.IDLength),
		profileSaved)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(pending), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pending, []byte("a save not yet pulled"), 0o600); err != nil {
		t.Fatal(err)
	}

	// AND THIS NAME'S OWN SPOOL NO SESSION HOLDS goes at each, so each judged its own.
	own := filepath.Join(spoolsOf(t, r), strings.Repeat("e", workspace.IDLength)+"-"+
		strings.Repeat("c", workspace.IDLength)+profileSaved)

	for name, sweep := range map[string]func(context.Context) error{"Sweep": r.Sweep, "Recover": r.Recover} {
		if err := os.WriteFile(own, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := sweep(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if _, err := os.Stat(own); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after %s this name's own spool no session holds reads %v, want it gone", name, err)
		}

		if _, err := os.Stat(pending); err != nil {
			t.Errorf("%s removed a spool its old node name wrote under a new one: %v", name, err)
		}
	}

	if r.profiles == root || filepath.Dir(r.profiles) != root {
		t.Errorf("this node keeps its spools at %s, want a directory of its name under %s", r.profiles, root)
	}

	// TWO NAMES A CASE-FOLDING FILESYSTEM WOULD TAKE FOR ONE are two directories.
	if a, b := spoolDirOf("Worker"), spoolDirOf("worker"); strings.EqualFold(a, b) {
		t.Errorf("Worker and worker keep their spools in %q and %q, one directory to a case-folding filesystem", a, b)
	}
}

// cancelling counts its reads and ends its context at the first.
type cancelling struct {
	r      io.Reader
	cancel context.CancelFunc
	reads  int
}

func (c *cancelling) Read(p []byte) (int, error) {
	c.reads++
	c.cancel()

	return c.r.Read(p)
}

// A HASH STOPS READING AT ITS BOUND, never only answering it after reading the rest: a
// source whose bound ends during its first read is never read a second time.
func TestAHashStopsReadingAtItsBound(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	src := &cancelling{r: bytes.NewReader(bytes.Repeat([]byte("p"), 1<<20)), cancel: cancel}

	if _, err := hashOf(ctx, src); !errors.Is(err, context.Canceled) {
		t.Errorf("a hash past its bound answered %v, want its bound", err)
	}

	if src.reads != 1 {
		t.Errorf("a source whose bound ended in its first read was read %d times, want once", src.reads)
	}
}

// ANOTHER NODE NAME'S SPOOLS ARE SAID ONCE, BY THAT NAME, WHATEVER THE PLANE ANSWERS: a host
// renamed, whose list the plane refuses, still says which old name's profiles it keeps, and
// says it once a process, never its own name's.
func TestAnotherNodeNamesSpoolsAreSaidOnceByThatName(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	a, node := newAllocatorWithHost(t)

	// THE OLD NAME'S SAVE, beside the marker its runner wrote.
	oldName := New(workspaceLedger{Allocator: a}, "the-old-name", &fakeJIT{setID: 7},
		newBrowsingHost(t, &fakeEngine{}), nil, WithBrowserProfiles(root))

	if err := oldName.ensureProfiles(); err != nil {
		t.Fatal(err)
	}

	pending, err := oldName.profilePath(strings.Repeat("b", workspace.IDLength), strings.Repeat("c", workspace.IDLength),
		profileSaved)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(pending, []byte("a save not yet pulled"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer

	ledger := refusingLedger{workspaceLedger: workspaceLedger{Allocator: a, open: map[string]workspace.Kind{}},
		refuse: errors.New("the list names compute charged to another node"), reconciled: new(atomic.Int64)}
	r := New(ledger, node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}),
		slog.New(slog.NewTextHandler(&logged, nil)), WithBrowserProfiles(root))

	// THIS NAME'S OWN SPOOL, which is never said as another's.
	ownSpool, err := r.profilePath(strings.Repeat("e", workspace.IDLength), strings.Repeat("c", workspace.IDLength),
		profileSaved)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.ensureProfiles(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(ownSpool, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		_ = r.Sweep(t.Context()) //nolint:errcheck // the refusal is the case; what was said is the assertion
	}

	if n := ledger.reconciled.Load(); n != 2 {
		t.Fatalf("the plane was asked to take %d lists, want both sweeps'", n)
	}

	said := logged.String()
	if n := strings.Count(said, "another node name wrote"); n != 1 {
		t.Errorf("the old name's spools were said %d times over two sweeps, want once:\n%s", n, said)
	}

	if !strings.Contains(said, "node_name=the-old-name") || !strings.Contains(said, "files=1") ||
		strings.Contains(said, filepath.Base(r.profiles)) {
		t.Errorf("the warning does not name the old node, or names this one's own directory:\n%s", said)
	}

	if _, err := os.Stat(pending); err != nil {
		t.Errorf("saying the old name's spools removed one: %v", err)
	}
}

// A MARKER IS READ AS A NODE NAME OR NOT AT ALL: one that is a link, or names a node whose
// directory this is not, is unrecorded, so no other file's contents and no stranger's name
// reach the log.
func TestASpoolMarkerIsReadAsANodeNameOrNotAtAll(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dir := filepath.Join(root, spoolDirOf("the-old-name"))

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(dir, spoolNameFile)

	// A LINK TO A FILE HOLDING THE VERY NAME: only refusing the link keeps it from being read.
	secret := filepath.Join(root, "secret")
	if err := os.WriteFile(secret, []byte("the-old-name"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(secret, marker); err != nil {
		t.Fatal(err)
	}

	if got, err := nameOfSpools(dir); err != nil || got != "(unrecorded)" {
		t.Errorf("a marker that is a link read as %q, %v; want unrecorded", got, err)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(marker, []byte("another-name"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := nameOfSpools(dir); err != nil || got != "(unrecorded)" {
		t.Errorf("a marker naming another node read as %q, %v; want unrecorded", got, err)
	}

	if err := os.WriteFile(marker, []byte("the-old-name"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := nameOfSpools(dir); err != nil || got != "the-old-name" {
		t.Errorf("the directory's own marker read as %q, %v; want its name", got, err)
	}
}
