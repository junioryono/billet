package nodeplane_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspace"
)

func TestInventoryCannotGrantOwnershipAgainstLedgerPlacement(t *testing.T) {
	t.Parallel()

	for _, route := range []string{"register", "register-without-registrar", "reconcile"} {
		for _, placement := range []string{
			"bound", "escrow", "unreadable", "own",
			"compute-other", "compute-unreadable", "compute-nonode", "compute-own", "compute-gone",
			"compute-nil-lease",
		} {
			t.Run(route+"/"+placement, func(t *testing.T) {
				t.Parallel()

				lease := &alloc.Lease{ID: "l1", Epoch: 1}
				var readErr, computeErr error
				var compute *workspace.Compute
				// A WORKSPACE'S VMM IS NO LEASE (#1081): the id is the compute's, and the
				// lease read answers it absent.
				if strings.HasPrefix(placement, "compute-") {
					lease, readErr = nil, alloc.ErrLeaseNotFound
					compute = &workspace.Compute{ID: "l1", Kind: workspace.KindWorkspace,
						Phase: workspace.PhaseRunning, Node: "other"}
				}
				switch placement {
				case "bound":
					lease.Node = "other"
				case "escrow":
					lease.TargetNode = "other"
				case "unreadable":
					readErr = errors.New("ledger unavailable")
				case "own":
					lease.Node = "n1"
				case "compute-unreadable":
					compute, computeErr = nil, errors.New("ledger unavailable")
				case "compute-nonode":
					compute.Node = ""
				case "compute-own":
					compute.Node = "n1"
				case "compute-gone":
					compute.Phase = workspace.PhaseGone
				case "compute-nil-lease":
					// A STORE THAT ANSWERS NO LEASE WITH NEITHER a lease nor its sentinel is
					// asked about the compute all the same.
					readErr = nil
				}
				registrar := &fakeRegistrar{lease: lease, leaseErr: readErr, compute: compute, computeErr: computeErr}
				store := &fakeStore{lease: lease, leaseErr: readErr, compute: compute, computeErr: computeErr}
				var options []nodeplane.Option
				if route != "register-without-registrar" {
					options = append(options, nodeplane.WithRegistrar(registrar))
				}
				plane, base := serve(t, store, options...)
				client := dial(t, base)
				var err error
				if strings.HasPrefix(route, "register") {
					err = client.Register(t.Context(), nodeclient.Registration{
						Provider: config.ProviderDocker, Deployment: deployment,
						VCPU: testNodeVCPU, Memory: testNodeMemory,
						InventoryKnown: true, Instances: []string{"l1"},
					})
				} else {
					_, err = client.Reconcile(t.Context(), "n1", []string{"l1"})
				}
				owner, owned := plane.OwnerOfLease("l1")
				// AN INSTANCE THE LEDGER CHARGES THIS NODE, OR NO ONE, IS ITS NODE'S TO REPORT.
				if placement == "own" || placement == "compute-own" || placement == "compute-gone" {
					if err != nil || !owned || owner.Node != "n1" {
						t.Fatalf("legitimate inventory: err=%v owner=%+v present=%v", err, owner, owned)
					}
					return
				}
				if err == nil || owned {
					t.Fatalf("inventory granted unproved ownership: err=%v owner=%+v present=%v", err, owner, owned)
				}
				switch placement {
				case "unreadable", "compute-unreadable":
					// COULD-NOT-TELL IS AN OUTAGE THE NODE RETRIES, never a verdict.
					if !strings.Contains(err.Error(), "ledger unavailable") || errors.Is(err, nodeclient.ErrRefused) {
						t.Fatalf("inventory did not report the failed ledger read as an outage: %v", err)
					}
				case "compute-nonode":
					if errors.Is(err, nodeclient.ErrRefused) || !strings.Contains(err.Error(), "charges to no node") {
						t.Fatalf("a compute charged to no node was not could-not-tell: %v", err)
					}
				case "compute-other", "compute-nil-lease":
					// THE WAY OUT NAMED IS THE OLD NAME, the only safe one.
					if !errors.Is(err, nodeclient.ErrRefused) ||
						!strings.Contains(err.Error(), `set node.name back to "other"`) {
						t.Fatalf("an inventory naming another node's workspace compute was not refused with "+
							"its way out: %v", err)
					}
				default:
					if !errors.Is(err, nodeclient.ErrRefused) {
						t.Fatalf("foreign inventory did not receive a placement refusal: %v", err)
					}
				}
				if called, _ := registrar.reconciliation(); called {
					t.Fatal("unverified inventory reached capacity reconciliation")
				}
			})
		}
	}
}

// A PLANE WITHOUT A REGISTRAR STILL JUDGES A RECONCILIATION (#1081): its node destroys
// orphans on the answer, so the list is held to the store as a registration's is,
// rather than answered as accepted unread.
func TestAReconcileWithoutARegistrarIsJudgedAgainstTheStore(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		lease   *alloc.Lease
		compute *workspace.Compute
		refused bool
	}{
		{name: "another node's lease", lease: &alloc.Lease{ID: "l1", Node: "other"}, refused: true},
		{name: "another node's workspace", compute: &workspace.Compute{
			ID: "l1", Kind: workspace.KindWorkspace, Phase: workspace.PhaseRunning, Node: "other"}, refused: true},
		{name: "its own lease", lease: &alloc.Lease{ID: "l1", Node: "n1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{lease: tc.lease, compute: tc.compute}
			if tc.lease == nil {
				store.leaseErr = alloc.ErrLeaseNotFound
			}

			_, base := serve(t, store)

			_, err := dial(t, base).Reconcile(t.Context(), "n1", []string{"l1"})
			if tc.refused != errors.Is(err, nodeclient.ErrRefused) || !tc.refused && err != nil {
				t.Fatalf("a reconciliation over a plane without a registrar answered %v, want refused %v",
					err, tc.refused)
			}
		})
	}
}

// A RECONCILIATION WHOSE QUARANTINE COULD NOT BE RESOLVED IS STILL ACCEPTED, as a
// registration's is: its list's placement is what its node destroys orphans on, and a
// failure to free some quarantined lease would otherwise hold every orphan and every
// recovery on the host for as long as it lasted. NOT ONE WHOSE CONTROLLER COULD NOT
// ESTABLISH ITS CLAIM, lost or unread: that one answers nothing and adopts nothing.
func TestAReconcileIsAcceptedWhenItsQuarantineCannotBeResolved(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		err      error
		accepted bool
	}{
		// A FAILURE INSIDE THE RESOLVER'S TRANSACTION, after it checked the claim.
		{name: "the archive refused", accepted: true,
			err: fmt.Errorf("%w: the archive refused", alloc.ErrQuarantineUnresolved)},
		// AND ONES BEFORE IT, which leave the authority not established.
		{name: "the claim was lost", err: fmt.Errorf("begin write tx: %w", state.ErrLeadershipLost)},
		{name: "the claim could not be read", err: errors.New("state: read the controller claim to fence " +
			"this write: connection reset")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lease := &alloc.Lease{ID: "l1", Epoch: 1, Node: "n1"}
			// A COUNT WITH THE FAILURE, as the resolver can answer having freed some
			// before its transaction failed: none of it is reported freed.
			registrar := &fakeRegistrar{lease: lease, freed: 2, resolveErr: tc.err}
			plane, base := serve(t, &fakeStore{lease: lease}, nodeplane.WithRegistrar(registrar))

			freed, err := dial(t, base).Reconcile(t.Context(), "n1", []string{"l1"})

			if called, _ := registrar.reconciliation(); !called {
				t.Fatal("the reconciliation never asked to resolve the quarantine, so this proves nothing")
			}

			owner, owned := plane.OwnerOfLease("l1")

			if !tc.accepted {
				if err == nil || owned {
					t.Fatalf("a reconciliation whose controller lost its claim answered %d, %v and adopted %v",
						freed, err, owned)
				}

				return
			}

			if err != nil || freed != 0 {
				t.Fatalf("a reconciliation whose quarantine could not be resolved answered %d, %v; want 0 "+
					"and accepted", freed, err)
			}

			if !owned || owner.Node != "n1" {
				t.Fatalf("the accepted list was not adopted: %+v, %v", owner, owned)
			}
		})
	}
}

func TestAdoptedEndedInventoryDoesNotAuthorizeForeignRunnerRemoval(t *testing.T) {
	t.Parallel()

	for _, history := range []string{"n1", "n2", ""} {
		t.Run("history="+history, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{
				leaseErr:    alloc.ErrLeaseNotFound,
				historyNode: map[string]string{"l1": history},
				pool: map[string]alloc.PoolRunner{"runner": {
					LeaseID: "l1", Tier: "billet-2vcpu", RunnerID: 91,
					RunnerName: "runner", Status: alloc.PoolRunnerBusy,
				}},
			}
			jit := &returnedJIT{}
			log := slog.New(slog.DiscardHandler)
			p := nodeplane.New(log, deployment, time.Minute)
			srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
			t.Cleanup(srv.Close)
			c := dial(t, srv.URL)
			if err := c.Register(t.Context(), nodeclient.Registration{
				Provider: config.ProviderDocker, Deployment: deployment,
				VCPU: testNodeVCPU, Memory: testNodeMemory,
				InventoryKnown: true, Instances: []string{"l1"},
			}); err != nil {
				t.Fatal(err)
			}
			if owner, ok := p.OwnerOfLease("l1"); !ok || owner.Node != "n1" {
				t.Fatalf("ended inventory was not adopted: owner=%+v present=%v", owner, ok)
			}
			err := c.EnsureRunnerRemoved(t.Context(), "l1")
			if history == "n1" {
				if err != nil || len(jit.removed) != 1 || len(store.retired) != 1 {
					t.Fatalf("own ended runner removal: err=%v removed=%v retired=%v", err, jit.removed, store.retired)
				}
			} else if !errors.Is(err, nodeclient.ErrRefused) || len(jit.removed) != 0 || len(store.retired) != 0 {
				t.Fatalf("unproved ended runner removal: err=%v removed=%v retired=%v", err, jit.removed, store.retired)
			}
		})
	}
}
