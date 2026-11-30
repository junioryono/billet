package workspacenet

import (
	"errors"
	"net/netip"
	"testing"
)

// EACH DEVICE INDEX HAS ITS OWN /30 OF THE RANGE, the host's end first: two workspaces
// never share an address, and the name is the index's.
func TestEachDeviceIndexHasItsOwnLink(t *testing.T) {
	t.Parallel()

	pool := netip.MustParsePrefix("10.77.0.0/18")

	for _, tc := range []struct {
		index          int
		host, hostAddr string
		namespace      string
	}{
		{0, "bw-0", "10.77.0.1/30", "10.77.0.2/30"},
		{1, "bw-1", "10.77.0.5/30", "10.77.0.6/30"},
		{64, "bw-64", "10.77.1.1/30", "10.77.1.2/30"},
		{MaxLinks - 1, "bw-4095", "10.77.63.253/30", "10.77.63.254/30"},
	} {
		l, err := LinkFor(pool, tc.index)
		if err != nil {
			t.Fatalf("LinkFor(%d): %v", tc.index, err)
		}

		if l.Host != tc.host || l.HostAddr.String() != tc.hostAddr || l.NamespaceAddr.String() != tc.namespace {
			t.Errorf("LinkFor(%d) = %+v, want %s %s %s", tc.index, l, tc.host, tc.hostAddr, tc.namespace)
		}

		if back, err := LinkIndex(l.Host); err != nil || back != tc.index {
			t.Errorf("LinkIndex(%q) = %d, %v, want %d", l.Host, back, err, tc.index)
		}
	}

	for _, tc := range []struct {
		pool  string
		index int
	}{
		{"10.77.0.0/18", MaxLinks},
		{"10.77.0.0/18", -1},
		{"10.77.0.0/24", 64},
		{"10.77.0.1/18", 0},
		{"fd00::/48", 0},
	} {
		if l, err := LinkFor(netip.MustParsePrefix(tc.pool), tc.index); err == nil {
			t.Errorf("LinkFor(%s, %d) = %+v, want a refusal", tc.pool, tc.index, l)
		}
	}

	for _, name := range []string{"bw-", "bw-07", "bw--1", "bw-4096", "bt-1", "bw-1x", "bw-+1"} {
		if _, err := LinkIndex(name); !errors.Is(err, errNotLink) {
			t.Errorf("LinkIndex(%q) = %v, want it refused", name, err)
		}
	}
}
