package metrics

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// THE EDGE'S BREACHES ARE COUNTED BY REASON, every reason at zero from the start and
// a reason from elsewhere as other.
func TestTheEdgesBreachesAreCountedByReason(t *testing.T) {
	t.Parallel()

	reg, err := New("server")
	if err != nil {
		t.Fatal(err)
	}
	o, err := reg.EdgeObserver([]string{"assertion", "cloudflare_access", "issuer_token"})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := Listen(t.Context(), "127.0.0.1:0", reg.Handler(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		if err := srv.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	code, body := get(t, srv, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("/metrics answered %d", code)
	}
	if !strings.Contains(body, `billet_edge_preview_stripped_total{reason="issuer_token"} 0`+"\n") {
		t.Error("a reason nothing has happened to yet is not reported at zero")
	}

	o.PreviewStripped("assertion")
	o.PreviewStripped("assertion")
	o.PreviewStripped("cloudflare_access")
	o.PreviewStripped("a reason from somewhere else")

	_, body = get(t, srv, "/metrics")
	for _, want := range []string{
		`billet_edge_preview_stripped_total{reason="assertion"} 2`,
		`billet_edge_preview_stripped_total{reason="cloudflare_access"} 1`,
		`billet_edge_preview_stripped_total{reason="issuer_token"} 0`,
		`billet_edge_preview_stripped_total{reason="other"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("/metrics does not say %s", want)
		}
	}
}
