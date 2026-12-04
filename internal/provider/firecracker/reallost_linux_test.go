//go:build linux

package firecracker

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
)

// A LISTED CI JOB WHOSE RULES SOMETHING ELSE REMOVED, AND WHOSE NODE CANNOT PUT THEM BACK, IS CLOSED AND
// NAMED FOR ITS END (#1450), on a real Firecracker guest in a sandbox of its own: it reaches its list
// and is refused the rest; with billet's tables deleted it reaches anything; the node's next process,
// which cannot read its gateway and so cannot restore its rules, closes it, so it reaches nothing,
// names it to the node with the egress-unrestored reason, and its destroy takes off everything of it.
//
// It skips wherever requireRealHost does. Its guest reaches example.com through the sandbox's
// uplink, and 1.1.1.1 stands for an address off its list.
func TestRealFirecrackerALostListedJobIsClosedAndNamedForItsEnd(t *testing.T) { //nolint:paralleltest // it owns the sandbox's egress tables.
	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	dir := t.TempDir()

	host := egress.NewHost(dir, slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a guest's list: %v", err)
	}

	p, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	policy, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	name := provider.InstanceName(env.lease)

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: name, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Command: []string{"sleep", "1800"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration", GuestAttach: true, Egress: policy,
	}); err != nil {
		t.Fatalf("Launch a listed guest: %v", err)
	}

	// DESTROYED WHATEVER FAILS FROM HERE, by this provider until the next process's takes it.
	t.Cleanup(func() { destroyWithin(t, p, name, "cleanup the guest") })

	session := awaitTerminal(t, p, name)

	reach := func(op, url string) int {
		t.Helper()

		_, status := tunnelRun(t, session, op, guestCurl+"-s -m 8 -o /dev/null "+url)

		return status
	}

	// ITS LIST, AND NOTHING ELSE.
	if got := reach("reach its list", "https://example.com/"); got != 0 {
		t.Fatalf("a listed guest could not reach its list: curl exit %d", got)
	}

	if got := reach("reach off its list", "http://1.1.1.1/"); got != curlCouldNotConnect {
		t.Fatalf("a listed guest reaching off its list: curl exit %d, want refused", got)
	}

	// THE NODE'S PROCESS ENDS, AND SOMETHING ELSE TAKES BILLET'S TABLES.
	host.Close()

	for _, table := range []string{"bridge billet_egress", "inet billet_egress_routed", "ip billet_egress_nat"} {
		args := append([]string{"delete", "table"}, strings.Fields(table)...)
		if out, err := exec.CommandContext(t.Context(), "nft", args...).CombinedOutput(); err != nil {
			t.Fatalf("nft %v: %v: %s", args, err, out)
		}
	}

	// OPEN NOW, OR NOTHING BELOW CLOSED ANYTHING.
	if got := reach("reach off its list with no rules", "http://1.1.1.1/"); got != 0 {
		t.Fatalf("control: with its rules gone it could not reach 1.1.1.1: curl exit %d", got)
	}

	t.Log("MEASURED: with billet's tables deleted the listed guest reached 1.1.1.1")

	// THE NEXT PROCESS CANNOT READ ITS GATEWAY, SO ITS RULES CANNOT GO BACK.
	next := egress.NewHost(dir, slog.Default(), egress.WithGateway(func(string) (netip.Prefix, error) {
		return netip.Prefix{}, errors.New("no such device")
	}))
	t.Cleanup(next.Close)
	next.Prepare(t.Context())

	np, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second), WithEgress(next))
	if err != nil {
		t.Fatalf("New for the next process: %v", err)
	}

	t.Cleanup(func() { destroyWithin(t, np, name, "cleanup the guest") })

	next.Reconcile(t.Context(), map[string]bool{name: true})

	out, err := exec.CommandContext(t.Context(), "nft", "list", "chain", "bridge", "billet_egress", "job_"+name).
		CombinedOutput()
	if err != nil {
		t.Fatalf("list its chain: %v: %s", err, out)
	}

	var rules []string

	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "table") &&
			!strings.HasPrefix(line, "chain") && line != "}" {
			rules = append(rules, line)
		}
	}

	if !slices.Equal(rules, []string{"ether type arp accept", "drop"}) {
		t.Fatalf("its chain is not closed: %q", rules)
	}

	if got := next.Ending(); !slices.Equal(got, []string{name}) {
		t.Fatalf("Ending() = %v, want its job owed its end", got)
	}

	if got := reach("reach its list once closed", "https://example.com/"); got == 0 {
		t.Fatal("a closed guest reached its list")
	}

	if got := reach("reach off its list once closed", "http://1.1.1.1/"); got == 0 {
		t.Fatal("a closed guest reached 1.1.1.1")
	}

	t.Log("MEASURED: the next process closed the guest, which then reached neither its list nor 1.1.1.1")

	// NAMED TO THE NODE, WITH ITS OWN REASON.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	notice, err := np.NextInterruption(ctx)
	if err != nil {
		t.Fatalf("NextInterruption: %v", err)
	}

	found, ok, err := np.Find(t.Context(), name)
	if err != nil || !ok {
		t.Fatalf("Find: %v, %v", ok, err)
	}

	if notice.InstanceID != found.ID || notice.Reason != lease.EgressUnrestoredReason {
		t.Fatalf("notice = %+v, want %s under %q", notice, found.ID, lease.EgressUnrestoredReason)
	}

	// ITS DESTROY TAKES OFF EVERYTHING OF IT.
	destroyWithin(t, np, name, "destroy the closed guest")

	ruleset, err := exec.CommandContext(t.Context(), "nft", "list", "ruleset").CombinedOutput()
	if err != nil {
		t.Fatalf("list the ruleset: %v: %s", err, ruleset)
	}

	if strings.Contains(string(ruleset), name) {
		t.Fatalf("what is left of it after its destroy:\n%s", ruleset)
	}

	if got := next.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v after its destroy", got)
	}
}
