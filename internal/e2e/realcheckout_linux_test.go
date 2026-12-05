//go:build linux

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// guestShell is a terminal in a workspace's guest, through the node's relay channel as the
// edge opens one, on which a test runs commands as the workspace's owner.
type guestShell struct {
	t      *testing.T
	stream io.ReadWriteCloser
	frames chan relay.Frame
	n      int
}

func openGuestShell(t *testing.T, s *stack, compute string) *guestShell {
	t.Helper()

	var stream io.ReadWriteCloser

	waitUntilWithin(t, 2*time.Minute, "the workspace's terminal to answer", func() bool {
		got, err := s.wire.OpenNodeStream(t.Context(), s.node, nodeapi.StreamOpen{
			Kind: nodeapi.StreamWorkspaceTerminal, Compute: compute,
		})
		if err != nil {
			return false
		}

		stream = got

		return true
	})

	if err := relay.WriteFrame(stream, relay.KindResize, relay.ResizePayload(24, 200)); err != nil {
		t.Fatalf("size the terminal: %v", err)
	}

	g := &guestShell{t: t, stream: stream, frames: make(chan relay.Frame, 256)}

	// ENDS WITH THE TEST: the cleanup closes the stream, and a frame nobody reads any
	// more is dropped rather than held.
	go func() {
		defer close(g.frames)

		for {
			f, err := relay.ReadFrame(stream)
			if err != nil {
				return
			}

			select {
			case g.frames <- f:
			case <-t.Context().Done():
				return
			}
		}
	}()

	t.Cleanup(func() { _ = stream.Close() })

	return g
}

// run runs line in the guest's shell and fails the test unless it exits 0.
func (g *guestShell) run(line string) {
	g.t.Helper()

	g.n++
	marker := fmt.Sprintf("BILLET-DONE-%d-", g.n)
	ended := regexp.MustCompile(regexp.QuoteMeta(marker) + `(\d+)`)

	if err := relay.WriteFrame(g.stream, relay.KindData, []byte(line+"; echo "+marker+"$?\n")); err != nil {
		g.t.Fatalf("type into the guest's terminal: %v", err)
	}

	var seen strings.Builder

	deadline := time.After(2 * time.Minute)

	for {
		select {
		case f, ok := <-g.frames:
			if !ok {
				g.t.Fatalf("the guest's terminal ended while it ran %q:\n%s", line, seen.String())
			}

			if f.Kind != relay.KindData {
				continue
			}

			seen.Write(f.Payload)

			if m := ended.FindStringSubmatch(seen.String()); m != nil {
				if m[1] != "0" {
					g.t.Fatalf("%q exited %s in the guest:\n%s", line, m[1], seen.String())
				}

				return
			}
		case <-deadline:
			g.t.Fatalf("%q did not finish in the guest:\n%s", line, seen.String())
		}
	}
}

// guestReport reads what the workspace's guest says its checkout holds, through the node's
// relay channel as the edge's read does.
func guestReport(t *testing.T, s *stack, compute string) (guestcheckout.Report, error) {
	t.Helper()

	stream, err := s.wire.OpenNodeStream(t.Context(), s.node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceCheckout, Compute: compute,
	})
	if err != nil {
		return guestcheckout.Report{}, err
	}
	defer stream.Close()

	// BOUNDED AS THE EDGE'S READ IS: a guest that never answers ends the read, by closing
	// its stream, rather than the test's whole budget.
	ctx, cancel := context.WithTimeout(t.Context(), guestcheckout.AnswerBound)
	defer cancel()

	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	return guestcheckout.ReadReport(bufio.NewReader(stream))
}

// A REMOVAL ON A REAL FIRECRACKER HOST IS BOUND TO WHAT ITS GUEST'S CHECKOUT HOLDS (#1039):
// a workspace whose checkout holds an uncommitted file and an unpushed commit is read as
// holding both, through the relay; its removal without discard is refused when carried out
// under a freeze; refused again when its guest serves no checkout; and once both are pushed
// it is carried out, the VMM stopped while the checkout is frozen and the workspace
// destroyed on the node's proof.
//
// It skips wherever requireRealWorkspaceHost does. Its golden generation's image must carry
// this branch's billet and agent (the checkout service's unit), and every image, volume,
// jail and snapshot it makes is named for it and removed.
func TestRealFirecrackerRemovalIsBoundToItsCheckout(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	var (
		current         provider.Provider
		compute, volume string
		golden          workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()

		if current != nil && compute != "" {
			if _, err := current.Destroy(ctx, provider.InstanceName(compute)); err != nil {
				t.Logf("cleanup: destroy the workspace's VMM: %v", err)
			}
		}

		if volume != "" {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
		}

		if compute != "" {
			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}},
					PreviewPorts: []uint16{8080}},
			}
		}))
	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "checkout-bound",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	compute, volume = ws.CurrentCompute, ws.Volume

	waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to run", func() bool {
		return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
	})

	// WORK THAT IS NOWHERE ELSE, made by its owner in their checkout: a commit pushed to a
	// remote, then a commit not pushed and a file not committed. The remote is a network
	// URL, as a clone's is, which this guest cannot reach, so a push is recorded as a fetch
	// after it records it, in the remote's tracking ref: a push to anywhere in the guest
	// is no push, and the report says so.
	sh := openGuestShell(t, s, compute)
	sh.run("cd /run/billet/checkout && git init -q -b main && git config user.email octocat@example.com && " +
		"git config user.name octocat && echo one > a.txt && git add a.txt && git commit -qm first && " +
		"git remote add origin https://example.com/acme/test.git && git update-ref refs/remotes/origin/main main")
	sh.run("echo two > b.txt && git add b.txt && git commit -qm 'work not pushed' && echo draft > notes.txt")

	waitUntilWithin(t, 2*time.Minute, "the guest's checkout service to answer", func() bool {
		_, err := guestReport(t, s, compute)

		return err == nil
	})

	began := time.Now()

	rep, err := guestReport(t, s, compute)
	if err != nil {
		t.Fatalf("read the checkout: %v", err)
	}

	t.Logf("the checkout was read in %s: %+v", time.Since(began).Round(time.Millisecond), rep)

	if rep.State != guestcheckout.Unsaved || !strings.Contains(strings.Join(rep.Uncommitted, " "), "notes.txt") ||
		!strings.Contains(strings.Join(rep.Unpushed, " "), "work not pushed") {
		t.Fatalf("the guest reported %+v, want notes.txt uncommitted and the commit unpushed", rep)
	}

	remove := func(why string) workspace.Workspace {
		t.Helper()

		if err := s.alloc.RequestRemoval(t.Context(), ws.ID, "octocat", true); err != nil {
			t.Fatalf("RequestRemoval: %v", err)
		}

		var got workspace.Workspace

		waitUntilWithin(t, 3*time.Minute, why, func() bool {
			got = workspaceIn(t, s, ws.ID)

			return !got.GuardedRemoval() || got.State == workspace.StateDestroyed
		})

		return got
	}

	// REFUSED WHEN CARRIED OUT: the frozen checkout still holds the work, and the VMM runs on.
	if got := remove("the removal of a checkout holding work to be carried out"); got.State !=
		workspace.StateRunning || got.RemovalRefusal != workspace.RemovalUnsaved {
		t.Fatalf("a removal of a checkout holding work left %s, refusal %q", got.State, got.RemovalRefusal)
	}

	// THE FREEZE WAS LET GO: one left held blocks this write in the kernel, which no signal
	// ends, and the shell's own deadline fails the test.
	sh.run("echo still-writable >> notes.txt")

	// REFUSED WHEN THE GUEST DOES NOT ANSWER.
	sh.run("sudo systemctl stop billet-guest-checkout.service")

	if got := remove("the removal of a checkout nobody answers for to be carried out"); got.State !=
		workspace.StateRunning || got.RemovalRefusal != workspace.RemovalUnread {
		t.Fatalf("a removal whose guest does not answer left %s, refusal %q", got.State, got.RemovalRefusal)
	}

	sh.run("sudo systemctl start billet-guest-checkout.service")
	sh.run("git add notes.txt && git commit -qm notes && git update-ref refs/remotes/origin/main main")

	waitUntilWithin(t, time.Minute, "the guest to report its checkout saved", func() bool {
		rep, err := guestReport(t, s, compute)

		return err == nil && rep.State == guestcheckout.Saved
	})

	// CARRIED OUT ONCE IT IS PUSHED.
	began = time.Now()

	if got := remove("the removal of a pushed checkout to be carried out"); got.State != workspace.StateDestroyed &&
		got.State != workspace.StateDestroying {
		t.Fatalf("a removal of a pushed checkout left %s, refusal %q", got.State, got.RemovalRefusal)
	}

	waitUntilWithin(t, 3*time.Minute, "the workspace to be destroyed", func() bool {
		return workspaceIn(t, s, ws.ID).State == workspace.StateDestroyed
	})

	t.Logf("the pushed checkout's removal was carried out and the workspace destroyed in %s",
		time.Since(began).Round(time.Millisecond))

	if listed(t, s.provider, provider.InstanceName(compute)) {
		t.Fatal("the removed workspace's VMM is still listed")
	}
}
