package nodeclient_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
)

// THE RUN IS NAMED ONLY TO A PLANE THAT READS IT (VersionCacheRunHint), and only a
// positive one; below the version the question is the one an older plane always
// answered, and the provisional flag it sends back is carried to the node.
func TestTheRunIsNamedOnlyFromTheVersionThatReadsIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version int
		hint    int64
		want    string
	}{
		{nodeapi.VersionCacheRunHint - 1, 31, ""},
		{nodeapi.VersionCacheRunHint, 31, "31"},
		{nodeapi.VersionCacheRunHint, 0, ""},
	} {
		asked := make(chan string, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/register" {
				if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
					Version: tc.version, LeaseTTLSeconds: 60, PollSeconds: 30,
				}); err != nil {
					t.Errorf("answer the registration: %v", err)
				}

				return
			}
			if r.URL.Path != "/v1/nodes/n1/leases/l1/cache-authority" {
				t.Errorf("asked %s", r.URL.Path)
			}
			asked <- r.URL.Query().Get(nodeapi.CacheAuthorityRunParam)
			if err := json.NewEncoder(w).Encode(nodeapi.CacheAuthorityResponse{Authority: nodeapi.CacheAuthority{
				LeaseID: "l1", JobID: "github-job-9", Proven: true, Provisional: true,
			}}); err != nil {
				t.Errorf("answer the question: %v", err)
			}
		}))
		t.Cleanup(srv.Close)

		c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}
		if err := c.Register(t.Context(), testRegistration()); err != nil {
			t.Fatalf("register: %v", err)
		}
		a, err := c.CacheAuthorityFor(t.Context(), "l1", tc.hint)
		if err != nil {
			t.Fatalf("v%d: CacheAuthorityFor: %v", tc.version, err)
		}
		if got := <-asked; got != tc.want {
			t.Errorf("v%d with run %d named run %q, want %q", tc.version, tc.hint, got, tc.want)
		}
		if !a.Provisional {
			t.Errorf("v%d: the plane's provisional answer was not carried: %+v", tc.version, a)
		}
	}
}
