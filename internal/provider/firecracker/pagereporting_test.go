package firecracker

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// withPageReporting turns node.firecracker.free_page_reporting on and answers the
// version asked of the binary the jailer is given, passing every other command to the
// harness's runner. A version asked of any other binary answers one too old.
func withPageReporting(version string, versionErr error) Option {
	return func(p *Provider) {
		p.cfg.FreePageReporting = true

		inner := p.run
		p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if len(args) == 1 && args[0] == "--version" {
				if bin != p.execPath {
					return []byte("Firecracker v1.0.0\n"), nil
				}

				return []byte(version), versionErr
			}

			return inner(ctx, bin, args)
		}
	}
}

// A BALLOON ONLY WHERE THE NODE ASKS (#753): deflated, reporting on, statistics and
// hinting off, so nothing billet decides reads what the guest's driver says.
func TestABalloonOnlyWhereTheNodeAsks(t *testing.T) {
	t.Parallel()

	for _, asked := range []bool{false, true} {
		var opts []Option
		if asked {
			opts = append(opts, withPageReporting("Firecracker v1.16.1\n", nil))
		}

		h := newHarness(t, opts...)

		var vmm *fakeVMM

		h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }

		if _, err := h.p.Launch(t.Context(), aSpec()); err != nil {
			t.Fatalf("asked %t: Launch: %v", asked, err)
		}

		body, ok := vmm.bodyPut("/balloon")
		if ok != asked {
			t.Fatalf("asked %t: a balloon was configured: %t", asked, ok)
		}

		if !asked {
			continue
		}

		// JSON's numbers come back as floats.
		want := map[string]any{"amount_mib": float64(0), "deflate_on_oom": true,
			"stats_polling_interval_s": float64(0), "free_page_reporting": true}
		if len(body) != len(want) {
			t.Errorf("the balloon was configured as %v, want exactly %v", body, want)
		}

		for key, value := range want {
			if body[key] != value {
				t.Errorf("the balloon's %s is %v, want %v", key, body[key], value)
			}
		}

		// BEFORE THE BOOT, which is the only time Firecracker takes the device.
		calls := vmm.calls()
		if b, start := indexOf(calls, "PUT /balloon"), indexOf(calls, "PUT /actions"); b < 0 || start < 0 || b > start {
			t.Errorf("the balloon was not configured before the start: %v", calls)
		}
	}
}

// A VMM THAT WOULD REFUSE THE FIELD IS REFUSED, and so is one whose version billet
// cannot read, since every launch on it would fail at configuration.
func TestFreePageReportingNeedsAVMMThatTakesIt(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		version string
		err     error
		ok      bool
	}{
		{version: "Firecracker v1.16.1\n", ok: true},
		{version: "Firecracker v1.14.0\n\nsomething else\n", ok: true},
		{version: "Firecracker v2.0.0\n", ok: true},
		{version: "Firecracker v1.15.0-rc.1\n", ok: true},
		{version: "Firecracker v1.14.0-rc.1\n"},
		{version: "Firecracker v1.14.0-dev\n"},
		{version: "Firecracker v1.13.2\n"},
		{version: "Firecracker v0.99.9\n"},
		{version: "Firecracker\n"},
		{version: ""},
		{err: errors.New("exec: no such file or directory")},
	} {
		h := newHarness(t, withPageReporting(c.version, c.err))

		err := h.p.RequirePageReporting(t.Context())
		if c.ok && err != nil {
			t.Errorf("%q: refused: %v", c.version, err)
		}

		if !c.ok && (err == nil || !strings.Contains(err.Error(), "free_page_reporting")) {
			t.Errorf("%q (%v): accepted, or refused without naming the setting: %v", c.version, c.err, err)
		}

		// A BINARY THAT WOULD NOT ANSWER IS REFUSED FOR THAT, not for an empty line.
		if c.err != nil && !errors.Is(err, c.err) {
			t.Errorf("a version that could not be run was refused without its cause: %v", err)
		}
	}
}

// AND billet check SAYS THE SAME, on a host whose VMM was replaced after the start.
func TestTheHostCheckRefusesAVMMTooOldForPageReporting(t *testing.T) {
	t.Parallel()
	requireKVM(t)

	h := newHarness(t, withPageReporting("Firecracker v1.16.1\n", nil))
	h.p.run = func(_ context.Context, bin string, _ []string) ([]byte, error) {
		if bin == ipBinary {
			return nil, nil
		}

		return []byte("Firecracker v1.13.0\n"), nil
	}

	if _, err := h.p.CheckHost(t.Context(), false); err == nil || !strings.Contains(err.Error(), "v1.14.0") {
		t.Fatalf("CheckHost accepted a VMM too old for free page reporting: %v", err)
	}
}

// A PROVIDER NOT ASKED ASKS THE VMM NOTHING.
func TestAProviderNotAskedForPageReportingRunsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := h.p.RequirePageReporting(t.Context()); err != nil {
		t.Fatalf("refused a provider not asked: %v", err)
	}

	if h.ranWith("--version") {
		t.Error("a provider not asked for free page reporting ran --version")
	}
}
