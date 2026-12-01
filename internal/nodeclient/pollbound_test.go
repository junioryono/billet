package nodeclient_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// largestSet is a deliver carrying a set at every bound at once: every value of the
// union's bound, and every other name a path at its longest, of the characters JSON
// writes longest.
func largestSet() nodeapi.Command {
	set := &nodeapi.SecretSet{Epoch: 1, Sequence: 1}

	per := workspacesecret.MaxFileValue
	for i := range workspacesecret.MaxUnion / per {
		set.Entries = append(set.Entries, nodeapi.SecretEntry{Target: "file", Name: fmt.Sprintf("big/%d", i),
			Value: nodeapi.NewSecretBytes(bytes.Repeat([]byte{0xff}, per))})
	}

	for i := len(set.Entries); i < workspacesecret.MaxEntries; i++ {
		// FOUR COMPONENTS OF AT MOST 255 BYTES, of the characters the wire's JSON writes
		// longest: `&`, six bytes each, and U+2028, three written as six.
		part := strings.Repeat("&", 250)
		if i%2 == 1 {
			part = strings.Repeat("\u2028", 83)
		}

		name := fmt.Sprintf("d/%04d/", i) + strings.Join([]string{part, part, part, part}, "/")
		set.Entries = append(set.Entries, nodeapi.SecretEntry{Target: "file", Name: name,
			Value: nodeapi.NewSecretBytes(nil)})
	}

	return nodeapi.Command{ID: "cmd-1", Kind: nodeapi.CommandWorkspaceDeliver, Workspace: &nodeapi.WorkspaceCommand{
		Compute: "c1", Workspace: "w1", Repository: "acme/web",
		Deliveries: []nodeapi.WorkspaceDelivery{{Kind: nodeapi.DeliveryWorkspaceSecrets, Secrets: set}},
	}}
}

// pollingPlane registers a node at the current wire and answers its poll with cmd.
type pollingPlane struct {
	t   *testing.T
	cmd nodeapi.Command
}

func (s *pollingPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var answer any

	switch {
	case r.URL.Path == "/v1/register":
		answer = nodeapi.RegisterResponse{Version: nodeapi.Version, LeaseTTLSeconds: 60, PollSeconds: 30}
	case strings.HasSuffix(r.URL.Path, "/poll"):
		answer = s.cmd
	default:
		w.WriteHeader(http.StatusNotFound)

		return
	}

	if err := json.NewEncoder(w).Encode(answer); err != nil {
		s.t.Errorf("encode: %v", err)
	}
}

// A POLL'S ANSWER CARRYING THE LARGEST SET THE RULES ALLOW IS READ WHOLE (#1008): past
// the bound every other answer is read to, which would have cut it short, and the plane
// had already marked it delivered.
func TestAPollCarryingTheLargestSetIsReadWhole(t *testing.T) {
	t.Parallel()

	cmd := largestSet()
	if err := cmd.Workspace.Deliveries[0].Check(); err != nil {
		t.Fatalf("the largest set is refused by the rules: %v", err)
	}

	encoded, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}

	if len(encoded) <= 1<<20 {
		t.Fatalf("the largest set encodes to %d bytes, which proves nothing past the usual bound", len(encoded))
	}

	srv := httptest.NewServer(&pollingPlane{t: t, cmd: cmd})
	t.Cleanup(srv.Close)

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Register(t.Context(), nodeclient.Registration{Provider: config.ProviderDocker, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory}); err != nil {
		t.Fatalf("register: %v", err)
	}

	got, took, err := c.Poll(t.Context())
	if err != nil || !took || got.Workspace == nil || len(got.Workspace.Deliveries) != 1 {
		t.Fatalf("the poll read %+v, %t, %v", got, took, err)
	}

	if n := len(got.Workspace.Deliveries[0].Secrets.Entries); n != workspacesecret.MaxEntries {
		t.Errorf("the poll read %d of %d secrets", n, workspacesecret.MaxEntries)
	}
}
