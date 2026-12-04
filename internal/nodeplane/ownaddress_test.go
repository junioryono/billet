package nodeplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE'S OWN ADDRESS IS RECORDED AS ITS REGISTRATION SAID IT ONLY AT THE WIRE THAT SAYS IT
// (#1437): below it, unknown whatever it sent; at it, absent is a node that learns none, and a
// word the wire does not send is one that could not tell, never yes.
func TestANodesOwnAddressIsReadOnlyAtTheWireThatSaysIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version int
		said    string
		want    string
	}{
		{"refused at the wire", nodeapi.VersionOwnAddress, nodeapi.OwnAddressRefused, alloc.OwnAddressYes},
		{"unlearned at the wire", nodeapi.VersionOwnAddress, nodeapi.OwnAddressUnlearned, alloc.OwnAddressCouldNotTell},
		{"absent at the wire", nodeapi.VersionOwnAddress, "", alloc.OwnAddressNo},
		{"another word at the wire", nodeapi.VersionOwnAddress, "no", alloc.OwnAddressCouldNotTell},
		{"refused below the wire", nodeapi.VersionOwnAddress - 1, nodeapi.OwnAddressRefused, ""},
		{"absent below the wire", nodeapi.VersionOwnAddress - 1, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
				OwnAddress: tc.said}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got := reg.last
			reg.mu.Unlock()

			if got.OwnAddress != tc.want || !got.RunsWorkspaces {
				t.Errorf("recorded own address %q (runs %v), want %q", got.OwnAddress, got.RunsWorkspaces, tc.want)
			}
		})
	}
}
