package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/relay/mux"
)

// A RESTORED GUEST'S TERMINAL, REACHED THROUGH A RELAY STREAM, AND WHAT A SNAPSHOT DOES TO A
// SESSION ON IT (#511; ADR-017's vsock measurements).
//
// A golden build is captured and a fork restored from it with a terminal asked for, as a
// workspace's restore will ask: the guest's agent reaches the terminal only after the hold is
// released, so the server it starts is the fork's own. The terminal is reached as the plane
// reaches it, on a relay stream the node's side answers with DialGuest. Then, with a session
// open, the fork is paused, snapshotted through its own VMM and resumed, which is what a
// suspension's capture does to a running workspace, and the test records what the established
// session reads afterwards and whether a new one is answered.
//
// It records, rather than asserts, what the session reads after the snapshot: that is the
// measurement, and the record (docs/reference/records/workspace-snapshots.md) carries it. It
// asserts what the relay must do either way: the session ends rather than hangs, and a new
// session is answered.
//
// It skips wherever requireRealHost does: everywhere but a prepared host.
func TestRealFirecrackerTerminalAcrossARestoreAndASnapshot(t *testing.T) {
	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	p, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	goldenName := provider.InstanceName(env.lease)
	snapshot := "selftest-term-" + env.lease[:12]

	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, goldenName); err != nil {
			t.Errorf("cleanup the golden: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: goldenName, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the golden: %v", err)
	}

	published := filepath.Join(p.snapshotsDir(), snapshot)
	t.Cleanup(func() {
		if err := os.RemoveAll(published); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	goldenCID := vsockCID(t, p, goldenName)

	evidence, err := p.Capture(t.Context(), goldenName, snapshot, theScope)
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	forkLease := freshLease(t)
	forkName := provider.InstanceName(forkLease)

	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+forkLease); err != nil {
			t.Errorf("remove the fork's system disk: %v", err)
		}
	})

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, forkName); err != nil {
			t.Errorf("cleanup the fork: %v", err)
		}
	})

	restored := time.Now()

	if _, err := p.Restore(t.Context(), provider.Spec{
		Name: forkName, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Command: []string{"./run.sh"}, Trust: provider.TrustTrusted,
		JITConfig: "not-a-real-registration", GuestAttach: true,
	}, snapshot, evidence); err != nil {
		t.Fatalf("Restore with a terminal: %v", err)
	}

	// (a) THE CID: billet gives every guest one, private to its VMM, and a restore's
	// vsock_override replaces only the socket's path.
	forkCID := vsockCID(t, p, forkName)
	t.Logf("MEASURED: the golden's guest CID %d, the restored fork's %d", goldenCID, forkCID)

	// (b) A LISTENER OPEN AT CAPTURE answered after the restore: Restore released the
	// hold, over the vsock listener the golden's guest held at capture, through the
	// overridden socket, or it would have failed.
	t.Log("MEASURED: the hold's vsock listener, open at capture, answered the release after the restore")

	// (c) THE FORK'S OWN TERMINAL, through a relay stream, once its agent reaches it.
	session := awaitTerminal(t, p, forkName)
	t.Logf("MEASURED: the fork's terminal answered %s after the restore was asked",
		time.Since(restored).Round(time.Millisecond))

	marker := "billet-before-" + forkLease[:8]
	if !runIn(t, session, marker) {
		t.Fatal("the fork's terminal did not run a command before the snapshot")
	}

	// (d) A SNAPSHOT OF THE RUNNING GUEST WITH THE SESSION OPEN: paused, written, resumed,
	// as a suspension's capture leaves the original when it is resumed after an abort.
	fj := p.jailFor(forkName)
	api := p.apiFor(fj.socket())

	snapped := time.Now()

	if err := capture(t.Context(), api, snapshotFiles{State: "probe.state", Memory: "probe.mem"}); err != nil {
		t.Fatalf("snapshot the running fork: %v", err)
	}

	if err := api.patch(t.Context(), "/vm", map[string]string{"state": stateResumed}); err != nil {
		t.Fatalf("resume the fork after its snapshot: %v", err)
	}

	t.Logf("MEASURED: the fork was paused, snapshotted and resumed in %s", time.Since(snapped).Round(time.Millisecond))

	// IDLE FIRST, then typed into: a connection the snapshot reset may say so only when it is
	// written to, and the relay has to know which it is.
	reads := make(chan relay.Frame, 64)
	ended := make(chan error, 1)
	observed := make(chan struct{})

	var reader sync.WaitGroup

	// THE READER ENDS WITH THE OBSERVATION, never left blocked handing over a frame nobody
	// reads: the session is closed and the reader joined before the next session opens.
	reader.Go(func() {
		for {
			f, err := relay.ReadFrame(session)
			if err != nil {
				ended <- err

				return
			}

			select {
			case reads <- f:
			case <-observed:
				return
			}
		}
	})

	idle := watch(reads, ended, 10*time.Second, "")
	t.Logf("MEASURED: idle after the snapshot, the established session: %s", idle.said)

	// AN END WHILE IDLE IS THE ANSWER ALREADY, and is not waited for again.
	if !idle.ended {
		typed := relay.WriteFrame(session, relay.KindData, []byte("echo billet-after-snapshot\n"))
		afterTyping := watch(reads, ended, 20*time.Second, "billet-after-snapshot")
		t.Logf("MEASURED: typing into it after the snapshot answered %v, and then the session: %s", typed,
			afterTyping.said)

		// THE RELAY MUST LEARN EITHER WAY once the person types: the session ends, or the
		// command typed after the snapshot answers. Anything else would hold its stream open
		// with nobody served by it.
		if !afterTyping.ended && !afterTyping.answered {
			t.Error("an established session typed into after a snapshot neither ended nor answered the command")
		}
	}

	// THE OBSERVATION ENDS, its session closed and its reader joined, before the next
	// session opens.
	close(observed)
	_ = session.Close()
	reader.Wait()

	// AND A NEW SESSION IS ANSWERED, which is what a person reconnecting gets.
	again := awaitTerminal(t, p, forkName)
	defer again.Close()

	if !runIn(t, again, "billet-after-"+forkLease[:8]) {
		t.Error("a new session after the snapshot did not run a command")
	}
}

// vsockCID is the guest CID a running VMM reports in its configuration.
func vsockCID(t *testing.T, p *Provider, name string) int {
	t.Helper()

	var vm struct {
		Vsock *struct {
			GuestCID int `json:"guest_cid"`
		} `json:"vsock"`
	}

	if err := p.apiFor(p.jailFor(name).socket()).call(t.Context(), "GET", "/vm/config", nil, &vm); err != nil {
		t.Fatalf("read %s's configuration: %v", name, err)
	}

	if vm.Vsock == nil {
		t.Fatalf("%s has no vsock device", name)
	}

	return vm.Vsock.GuestCID
}

// awaitTerminal opens a session on a guest's terminal through a relay stream, as the plane
// reaches one, waiting for the guest's agent to have started the server.
func awaitTerminal(t *testing.T, p *Provider, name string) io.ReadWriteCloser {
	t.Helper()

	planeEnd, nodeEnd := net.Pipe()
	plane := mux.Open(t.Context(), planeEnd, mux.Options{})
	node := mux.Accept(t.Context(), nodeEnd, mux.Options{}, func(ctx context.Context, _ []byte) (io.ReadWriteCloser, error) {
		return p.DialGuest(ctx, name, guestattach.Port)
	})

	t.Cleanup(func() {
		_ = plane.Close()
		node.Wait()
	})

	deadline := time.Now().Add(2 * time.Minute)

	for {
		stream, err := plane.Open(t.Context(), []byte("terminal"))
		if err == nil {
			if err := relay.WriteFrame(stream, relay.KindResize, relay.ResizePayload(24, 80)); err != nil {
				t.Fatalf("size the terminal: %v", err)
			}

			return stream
		}

		if time.Now().After(deadline) {
			t.Fatalf("the guest's terminal never answered: %v", err)
		}

		time.Sleep(2 * time.Second)
	}
}

// runIn runs echo marker in a session and reports whether its output came back.
func runIn(t *testing.T, session io.ReadWriter, marker string) bool {
	t.Helper()

	if err := relay.WriteFrame(session, relay.KindData, []byte("echo "+marker+"\n")); err != nil {
		t.Fatalf("type into the terminal: %v", err)
	}

	var seen bytes.Buffer

	done := make(chan bool, 1)

	go func() {
		for {
			f, err := relay.ReadFrame(session)
			if err != nil {
				done <- false

				return
			}

			if f.Kind == relay.KindData {
				seen.Write(f.Payload)

				// THE ECHO OF THE TYPED LINE AND THE COMMAND'S OUTPUT BOTH CARRY IT.
				if strings.Count(seen.String(), marker) >= 2 {
					done <- true

					return
				}
			}
		}
	}()

	select {
	case ok := <-done:
		return ok
	case <-time.After(30 * time.Second):
		return false
	}
}

// watched is what a session's reader saw: whether it ended, whether output carrying the
// marker came back, and what it was in words.
type watched struct {
	ended, answered bool
	said            string
}

// watch says what a session's reader saw within limit: the end of the stream, an error,
// output carrying marker (twice: the typed line's echo and the command's output), the
// frames it read, or nothing.
func watch(reads <-chan relay.Frame, ended <-chan error, limit time.Duration, marker string) watched {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()

	frames := 0

	var seen bytes.Buffer

	for {
		select {
		case f := <-reads:
			frames++

			if f.Kind == relay.KindData {
				seen.Write(f.Payload)
			}

			if marker != "" && strings.Count(seen.String(), marker) >= 2 {
				return watched{answered: true, said: fmt.Sprintf("the command's output, after %d frames", frames)}
			}
		case err := <-ended:
			if errors.Is(err, io.EOF) {
				return watched{ended: true, said: fmt.Sprintf("the end of the stream, after %d frames (%d bytes)",
					frames, seen.Len())}
			}

			return watched{ended: true, said: fmt.Sprintf("an error after %d frames (%d bytes): %v", frames,
				seen.Len(), err)}
		case <-deadline.C:
			if frames == 0 {
				return watched{said: "nothing within " + limit.String()}
			}

			return watched{said: fmt.Sprintf("%d frames (%d bytes) and no end within %s", frames, seen.Len(), limit)}
		}
	}
}
