package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// previewContractConfig is a control plane serving previews of domain behind an issuer
// with an identity front end's assertion, with metrics when listen is set.
func previewContractConfig(listen string) *config.Config {
	cfg := &config.Config{Server: &config.ServerConfig{Edge: &config.EdgeConfig{
		OIDC: []config.EdgeOIDCIssuer{
			{Name: "corp", Audience: "billet-edge"},
			{Name: "access", Audience: "access-aud", Assertion: &config.EdgeAssertion{}},
		},
		Previews: &config.EdgePreviewsConfig{Domain: "previews.example-preview.net"},
	}}}
	if listen != "" {
		cfg.Server.Metrics = &config.MetricsConfig{Listen: listen}
	}

	return cfg
}

// THE PREVIEW CONTRACT IS STATED, AND A BREACH COUNTED IS SAID (ADR-045): the line names
// the preview domain, the front end of an issuer with an assertion and the edge's
// audiences; a count above zero warns, zero says nothing more, a read that fails is
// could-not-tell, and with no metrics endpoint or the probes skipped nothing is read.
func TestThePreviewContractIsStatedAndABreachSaid(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		listen string
		skip   bool
		count  map[string]float64
		err    error
		want   []string
		absent []string
		reads  int
	}{
		"no count": {listen: "127.0.0.1:9464", count: map[string]float64{"assertion": 0, "issuer_token": 0},
			reads: 1, absent: []string{"WARN", "could not tell"}},
		"a count": {listen: "127.0.0.1:9464",
			count: map[string]float64{"assertion": 2, "cloudflare_access": 0, "issuer_token": 1}, reads: 1,
			want:   []string{"WARN", "by reason: assertion 2, issuer_token 1)", "billet_edge_preview_stripped_total"},
			absent: []string{"cloudflare_access 0", "3"}},
		"a read that fails": {listen: "127.0.0.1:9464", err: errors.New("connection refused"), reads: 1,
			want:   []string{"could not tell whether a preview request breached the contract: connection refused"},
			absent: []string{"WARN"}},
		"no metrics endpoint": {absent: []string{"WARN", "could not tell"}},
		"the probes skipped":  {listen: "127.0.0.1:9464", skip: true, absent: []string{"WARN", "could not tell"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reads := 0
			scrape := func(_ context.Context, listen string) (map[string]float64, error) {
				reads++
				if listen != tc.listen {
					t.Errorf("scraped %q, want the configured %q", listen, tc.listen)
				}

				return tc.count, tc.err
			}

			var out bytes.Buffer
			reportPreviewContract(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, previewContractConfig(tc.listen),
				tc.skip, scrape)
			said := out.String()

			for _, w := range append([]string{"preview contract (ADR-045)", "covers previews.example-preview.net",
				"access's included", "(billet-edge, access-aud)"}, tc.want...) {
				if !strings.Contains(said, w) {
					t.Errorf("check said %q, want %q", said, w)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(said, a) {
					t.Errorf("check said %q, which it should not", said)
				}
			}
			if reads != tc.reads {
				t.Errorf("the endpoint was read %d times, want %d", reads, tc.reads)
			}
		})
	}
}

// A DEPLOYMENT WITHOUT PREVIEWS IS TOLD NOTHING OF THEIR CONTRACT.
func TestNoPreviewsStateNoContract(t *testing.T) {
	t.Parallel()

	cfg := previewContractConfig("127.0.0.1:9464")
	cfg.Server.Edge.Previews = nil

	var out bytes.Buffer
	reportPreviewContract(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, false,
		func(context.Context, string) (map[string]float64, error) {
			t.Error("the endpoint was read for a deployment without previews")

			return nil, nil
		})
	if out.Len() != 0 {
		t.Errorf("a deployment without previews was told %q", out.String())
	}
}

// THE COUNT IS READ FROM THE ENDPOINT AS IT WRITES IT: every reason's sample summed, an
// endpoint without the family could-not-tell rather than zero, a redirect refused, and
// a refusal said with its status.
func TestTheBreachCountIsReadFromTheEndpoint(t *testing.T) {
	t.Parallel()

	exposition := "# HELP billet_edge_preview_stripped_total x\n# TYPE billet_edge_preview_stripped_total counter\n" +
		`billet_edge_preview_stripped_total{reason="assertion"} 2` + "\n" +
		`billet_edge_preview_stripped_total{reason="cloudflare_access"} 0` + "\n" +
		`billet_edge_preview_stripped_total{reason="issuer_token"} 5` + "\n" +
		`billet_edge_preview_stripped_totally{reason="x"} 100` + "\n" +
		`billet_scrape_up{source="ledger"} 1` + "\n"

	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    map[string]float64
		err     string
	}{
		"every reason summed": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition) //nolint:errcheck // the test reads what came back
		}, want: map[string]float64{"assertion": 2, "cloudflare_access": 0, "issuer_token": 5}},
		"a sample that is not a number": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition+`billet_edge_preview_stripped_total{reason="x"} NaN`+"\n") //nolint:errcheck // as above
		}, err: "not a count"},
		"a negative sample": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition+`billet_edge_preview_stripped_total{reason="x"} -9`+"\n") //nolint:errcheck // as above
		}, err: "not a count"},
		// AN ANSWER PAST THE BOUND is could-not-tell, never what fitted: a positive sample
		// beyond it would otherwise read as none.
		"an answer past the bound": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `billet_edge_preview_stripped_total{reason="assertion"} 0`+"\n"+ //nolint:errcheck // as above
				"# "+strings.Repeat("x", maxScrapeBytes)+"\n"+
				`billet_edge_preview_stripped_total{reason="issuer_token"} 4`+"\n")
		}, err: "larger than"},
		"no such family": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `billet_scrape_up{source="ledger"} 1`+"\n") //nolint:errcheck // as above
		}, err: "reports no billet_edge_preview_stripped_total"},
		// A REDIRECT TO A PLACE THAT WOULD ANSWER is refused all the same.
		"a redirect": {handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/metrics" {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)

				return
			}
			_, _ = io.WriteString(w, exposition) //nolint:errcheck // the test reads what came back
		}, err: "could not be read"},
		"a refusal": {handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, err: "answered 503"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)

			got, err := scrapeStripped(t.Context(), strings.TrimPrefix(srv.URL, "http://"))
			switch {
			case tc.err == "" && (err != nil || !maps.Equal(got, tc.want)):
				t.Errorf("read %v, %v; want %v", got, err, tc.want)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Errorf("read %v, %v; want an error saying %q", got, err, tc.err)
			}
		})
	}
}

// BILLET CHECK STATES THE CONTRACT, reading the real endpoint: the call is in runCheck's
// source, right after the previews' own report, with scrapeStripped.
func TestCheckStatesThePreviewContract(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "reportEdgePreviews(env, cfg)\n\t\treportPreviewContract(ctx, env, cfg, "+
		"skipNetworkProbes, scrapeStripped)\n") {
		t.Error("billet check does not state the preview contract after the previews' report, reading the " +
			"control plane's endpoint")
	}
}
