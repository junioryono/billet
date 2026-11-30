package provider

import (
	"strings"
	"testing"
)

// A WORKSPACE'S PREVIEW PORTS ARE WHAT A RULE CAN HOLD, and only those are permitted.
func TestAWorkspaceNamesOnlyPortsARuleCanHold(t *testing.T) {
	t.Parallel()

	many := make([]uint16, maxPreviewPorts+1)
	for i := range many {
		many[i] = uint16(1000 + i)
	}

	for _, tc := range []struct {
		name  string
		ports []uint16
		says  string
	}{
		{"port zero", []uint16{8080, 0}, "port 0"},
		{"a repeat", []uint16{8080, 3000, 8080}, "8080 twice"},
		{"too many", many, "more than 64"},
	} {
		err := WorkspaceSpec{PreviewPorts: tc.ports}.CheckPreviewPorts()
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Check = %v, want an error saying %q", tc.name, err, tc.says)
		}
	}

	w := WorkspaceSpec{PreviewPorts: []uint16{8080, 3000}}
	if err := w.CheckPreviewPorts(); err != nil {
		t.Fatalf("Check = %v, want two distinct ports accepted", err)
	}

	for port, want := range map[uint16]bool{8080: true, 3000: true, 22: false, 0: false} {
		if got := w.Permits(port); got != want {
			t.Errorf("Permits(%d) = %v, want %v", port, got, want)
		}
	}

	if (WorkspaceSpec{}).Permits(8080) {
		t.Error("a workspace naming no preview ports permits one")
	}
}
