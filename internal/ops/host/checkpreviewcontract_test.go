package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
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
				"access's included", "no other service sets a cookie on previews.example-preview.net or a domain above it",
				"no application in a workspace is issued the edge's audience (billet-edge, access-aud)"}, tc.want...) {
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
		`billet_edge_preview_stripped_total{reason="other"} 0` + "\n" +
		`billet_edge_preview_stripped_totally{reason="x"} 100` + "\n" +
		`billet_scrape_up{source="ledger"} 1` + "\n"

	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    map[string]float64
		err     string
	}{
		"every reason summed": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition) //nolint:errcheck // the test reads what came back
		}, want: map[string]float64{"assertion": 2, "cloudflare_access": 0, "issuer_token": 5, "other": 0}},
		// A SAMPLE THIS CHECK DOES NOT READ EXACTLY IS NO ANSWER: a label that only ends
		// in reason, or a value followed by something that is not a timestamp.
		"a label that only ends in reason": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Replace(exposition, `{reason="issuer_token"}`, //nolint:errcheck // as above
				`{previous_reason="issuer_token"}`, 1))
		}, err: "sample this check does not read"},
		"a value with something after it": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Replace(exposition, `{reason="issuer_token"} 5`, //nolint:errcheck // as above
				`{reason="issuer_token"} 0 junk 5`, 1))
		}, err: "sample this check does not read"},
		"other missing": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Replace(exposition, `billet_edge_preview_stripped_total{reason="other"} 0`+"\n", //nolint:errcheck // as above
				"", 1))
		}, err: `reports no billet_edge_preview_stripped_total{reason="other"}`},
		"a sample that is not a number": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Replace(exposition, `{reason="issuer_token"} 5`, //nolint:errcheck // as above
				`{reason="issuer_token"} NaN`, 1))
		}, err: "not a count"},
		"a negative sample": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Replace(exposition, `{reason="issuer_token"} 5`, //nolint:errcheck // as above
				`{reason="issuer_token"} -9`, 1))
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
		}, err: "did not answer as a metrics endpoint does"},
		// AN ANSWER CUT SHORT, OR WRITTEN TWICE, IS NO ANSWER: a reason missing could be the
		// one that counts, and two of one could be another endpoint's.
		"a reason missing": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `billet_edge_preview_stripped_total{reason="assertion"} 0`+"\n") //nolint:errcheck // as above
		}, err: `reports no billet_edge_preview_stripped_total{reason="cloudflare_access"}`},
		"a reason twice": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition+`billet_edge_preview_stripped_total{reason="assertion"} 0`+"\n") //nolint:errcheck // as above
		}, err: `reason="assertion"} twice`},
		"a sample of no reason": {handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, exposition+"billet_edge_preview_stripped_total 3\n") //nolint:errcheck // as above
		}, err: "sample this check does not read"},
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
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err) ||
				strings.Contains(err.Error(), "planted-secret-value")):
				t.Errorf("read %v, %v; want an error saying %q", got, err, tc.err)
			}
		})
	}
}

// BILLET CHECK STATES THE CONTRACT, reading the real endpoint: runCheck itself calls
// reportPreviewContract with scrapeStripped, skipping it only when the probes are.
func TestCheckStatesThePreviewContract(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	called := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runCheck" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "reportPreviewContract" && len(call.Args) == 5 {
				skip, sok := call.Args[3].(*ast.Ident)
				scrape, ok := call.Args[4].(*ast.Ident)
				called = called || (ok && sok && scrape.Name == "scrapeStripped" && skip.Name == "skipNetworkProbes")
			}

			return true
		})
	}

	if !called {
		t.Error("runCheck does not state the preview contract, reading the control plane's endpoint")
	}
}

// THE CHECK'S REASONS ARE THE EDGE'S: a reason the edge counts by and the check does not
// require would let an answer missing it read as complete.
func TestTheChecksReasonsAreTheEdges(t *testing.T) {
	t.Parallel()

	if !slices.Equal(strippedReasons, edge.PreviewBreaches()) {
		t.Errorf("the check requires %v; the edge counts by %v", strippedReasons, edge.PreviewBreaches())
	}
}

// THE ENDPOINT IS READ AT AN ADDRESS, NEVER A NAME, and what it answers is never quoted:
// a name is could-not-tell before anything is dialled, and a malformed status line is
// said in the check's own words.
func TestTheEndpointIsReadAtAnAddressAndNeverQuoted(t *testing.T) {
	t.Parallel()

	if _, err := scrapeStripped(t.Context(), "metrics.example.internal:9464"); err == nil ||
		!strings.Contains(err.Error(), "names a host rather than an address") {
		t.Errorf("a name was read as %v; want could-not-tell", err)
	}
	// AN ADDRESS OF ANOTHER HOST is could-not-tell before anything is dialled.
	if _, err := scrapeStripped(t.Context(), "192.0.2.1:9464"); err == nil ||
		!strings.Contains(err.Error(), "is not an address of this host") {
		t.Errorf("another host's address was read as %v; want could-not-tell", err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.ReadAll(io.LimitReader(conn, 1))                               //nolint:errcheck // the request is not read
		_, _ = io.WriteString(conn, "HTTP/1.1 2xx planted-secret-value\r\n\r\n") //nolint:errcheck // nor is the answer checked
	}()

	_, err = scrapeStripped(t.Context(), ln.Addr().String())
	if err == nil || strings.Contains(err.Error(), "planted-secret-value") ||
		!strings.Contains(err.Error(), "did not answer as a metrics endpoint does") {
		t.Errorf("a malformed answer was read as %v; want the check's own words and nothing the answer wrote", err)
	}

	// A BODY THAT FAILS AS IT IS READ, by a trailer line that does not parse, which Go's
	// reader quotes, is said in the check's own words too.
	trailer, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = trailer.Close() })
	go func() {
		conn, err := trailer.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.ReadAll(io.LimitReader(conn, 1)) //nolint:errcheck // the request is not read
		body := "billet_scrape_up 1\n"
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n"+
			"planted-secret-value\r\n\r\n", len(body), body)
	}()

	_, err = scrapeStripped(t.Context(), trailer.Addr().String())
	if err == nil || strings.Contains(err.Error(), "planted-secret-value") ||
		!strings.Contains(err.Error(), "could not be read whole") {
		t.Errorf("a body that failed as it was read was read as %v; want the check's own words", err)
	}
}
