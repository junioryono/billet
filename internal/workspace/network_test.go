package workspace

import (
	"errors"
	"strings"
	"testing"
)

// A RECORDED NETWORK READS BACK AS IT WAS WRITTEN; NONE IS ErrNoNetwork, AND ONE THAT
// DOES NOT READ, OR THAT A NODE COULD NOT APPLY, IS AN ERROR, never an open guest.
func TestARecordedNetworkReadsBackOrIsRefused(t *testing.T) {
	t.Parallel()

	n := Network{Allow: []string{"registry.npmjs.org", "*.example.com"}, PreviewPorts: []uint16{3000}}

	raw, err := n.Encode()
	if err != nil {
		t.Fatal(err)
	}

	back, err := ParseNetwork(raw)
	if err != nil || len(back.Allow) != 2 || back.Allow[1] != "*.example.com" || back.PreviewPorts[0] != 3000 {
		t.Fatalf("ParseNetwork(%s) = %+v, %v", raw, back, err)
	}

	// AN EMPTY LIST IS A LIST: recorded as [], never as null.
	empty, err := Network{}.Encode()
	if err != nil || empty != `{"allow":[],"preview_ports":[]}` {
		t.Fatalf("an empty network encodes as %s, %v", empty, err)
	}

	if _, err := ParseNetwork(empty); err != nil {
		t.Errorf("an empty list did not read back: %v", err)
	}

	if _, err := ParseNetwork(""); !errors.Is(err, ErrNoNetwork) {
		t.Errorf("an unrecorded network = %v, want ErrNoNetwork", err)
	}

	for name, raw := range map[string]string{
		"not json":         "allow everything",
		"null":             "null",
		"no allow":         `{"preview_ports":[]}`,
		"a null allow":     `{"allow":null,"preview_ports":[]}`,
		"no ports":         `{"allow":[]}`,
		"an unread entry":  `{"allow":["not a name!"],"preview_ports":[]}`,
		"port zero":        `{"allow":[],"preview_ports":[0]}`,
		"a port too large": `{"allow":[],"preview_ports":[70000]}`,
	} {
		if _, err := ParseNetwork(raw); err == nil || errors.Is(err, ErrNoNetwork) {
			t.Errorf("%s: ParseNetwork = %v, want a refusal", name, err)
		}
	}
}

// A REQUEST'S NETWORK IS WITHIN THE CONFIGURED ONE ONLY WHEN EVERY ENTRY IS COVERED AND
// EVERY PORT NAMED THERE.
func TestARequestedNetworkIsWithinTheConfiguredOneOrRefused(t *testing.T) {
	t.Parallel()

	ceiling := Network{Allow: []string{"*.example.com", "203.0.113.0/24", "registry.npmjs.org"},
		PreviewPorts: []uint16{3000, 8080}}

	for _, ok := range []Network{
		{},
		{Allow: []string{"api.example.com", "203.0.113.7"}, PreviewPorts: []uint16{8080}},
		ceiling,
	} {
		if err := ok.Within(ceiling); err != nil {
			t.Errorf("%+v is refused: %v", ok, err)
		}
	}

	for _, tc := range []struct {
		n    Network
		says string
	}{
		{Network{Allow: []string{"example.com"}}, `"example.com"`},
		{Network{Allow: []string{"npmjs.org"}}, `"npmjs.org"`},
		{Network{Allow: []string{"203.0.0.0/16"}}, `"203.0.0.0/16"`},
		{Network{PreviewPorts: []uint16{22}}, "preview port 22"},
	} {
		if err := tc.n.Within(ceiling); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%+v.Within = %v, want a refusal naming %s", tc.n, err, tc.says)
		}
	}
}
