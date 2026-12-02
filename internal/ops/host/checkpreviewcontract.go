package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// strippedFamily is the counter the edge reports a breach of the preview contract on.
const strippedFamily = "billet_edge_preview_stripped_total"

// scrapeBudget bounds the one read of the control plane's own metrics endpoint.
const scrapeBudget = 2 * time.Second

// maxScrapeBytes bounds what is read of it.
const maxScrapeBytes = 4 << 20

// reportPreviewContract states the preview contract (ADR-045): what the deployment
// must keep for a workspace's previews to reach their guests without the edge's
// credentials. Where the control plane's metrics endpoint is configured and the probes
// run, it also says how many preview requests carried what a front end adds, which
// any count but zero says the contract is not kept. ADVISORY: it decides nothing.
func reportPreviewContract(ctx context.Context, env cli.Env, cfg *config.Config, skipNetworkProbes bool,
	scrape func(ctx context.Context, listen string) (map[string]float64, error),
) {
	if cfg.Server == nil || cfg.Server.Edge == nil || cfg.Server.Edge.Previews == nil {
		return
	}

	e := cfg.Server.Edge
	domain := e.Previews.Domain

	var audiences, fronted []string
	for n := range e.OIDC {
		i := &e.OIDC[n]
		if i.Audience != "" && !slices.Contains(audiences, i.Audience) {
			audiences = append(audiences, i.Audience)
		}
		if i.Assertion != nil {
			fronted = append(fronted, i.Name)
		}
	}

	front := "no identity front end"
	if len(fronted) > 0 {
		front = "no identity front end, " + strings.Join(fronted, " and ") + "'s included,"
	}
	audience := ""
	if len(audiences) > 0 {
		audience = " (" + strings.Join(audiences, ", ") + ")"
	}

	fmt.Fprintf(env.Stdout, "previews the preview contract (ADR-045) is the deployment's to keep: %s covers %s; "+
		"no other service sets a cookie on %s or a domain above it; and no application in a workspace is issued "+
		"the edge's audience%s\n", front, domain, domain, audience)

	if skipNetworkProbes || cfg.Server.Metrics == nil {
		return
	}

	counts, err := scrape(ctx, cfg.Server.Metrics.Listen)
	if err != nil {
		fmt.Fprintf(env.Stdout, "previews could not tell whether a preview request breached the contract: %v\n",
			err)

		return
	}

	// EACH REASON'S COUNT, never a sum: one request showing several reasons counts once
	// under each.
	var seen []string
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		if counts[reason] > 0 {
			seen = append(seen, reason+" "+strconv.FormatFloat(counts[reason], 'f', -1, 64))
		}
	}
	if len(seen) > 0 {
		fmt.Fprintf(env.Stdout, "previews WARN since the control plane started, preview requests carried what an "+
			"identity front end adds (%s, by reason: %s): the edge took it out, but the contract is not kept unless "+
			"a client sent it itself\n", strippedFamily, strings.Join(seen, ", "))
	}
}

// scrapeStripped is the edge's breach counter by reason, read from the control plane's
// metrics endpoint at listen: loopback for an unspecified address, directly and never
// through a proxy the environment names, bounded, following no redirect and quoting
// nothing of the answer.
func scrapeStripped(ctx context.Context, listen string) (map[string]float64, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, fmt.Errorf("server.metrics.listen %q is not a host and a port", listen)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}

	ctx, cancel := context.WithTimeout(ctx, scrapeBudget)
	defer cancel()

	url := "http://" + net.JoinHostPort(host, port) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}

	client := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the metrics endpoint redirected")
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the control plane's metrics endpoint at %s could not be read (is it running?): %w",
			listen, errors.Unwrap(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the control plane's metrics endpoint at %s answered %d", listen, resp.StatusCode)
	}

	// ONE BYTE PAST THE BOUND tells an answer cut short from one that ended there.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxScrapeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the metrics endpoint's answer could not be read: %w", err)
	}
	if len(body) > maxScrapeBytes {
		return nil, fmt.Errorf("the metrics endpoint's answer is larger than %d bytes", maxScrapeBytes)
	}

	return strippedCounts(bytes.NewReader(body))
}

// reasonLabel is how a sample of the breach counter names its reason.
var reasonLabel = regexp.MustCompile(`reason="([a-z_]+)"`)

// strippedCounts is each sample of the breach counter in an exposition, by its reason,
// or why it could not be read: an endpoint that reports no such family is a control
// plane that serves no edge counter, and a sample that is not a count (negative, NaN or
// infinite) is no answer; both are could-not-tell, never zero.
func strippedCounts(r io.Reader) (map[string]float64, error) {
	counts := map[string]float64{}

	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for lines.Scan() {
		line := lines.Text()
		if !strings.HasPrefix(line, strippedFamily+"{") && !strings.HasPrefix(line, strippedFamily+" ") {
			continue
		}
		// THE VALUE FOLLOWS THE LABELS, or the name of a sample with none.
		rest := strings.TrimPrefix(line, strippedFamily)
		if end := strings.LastIndex(rest, "}"); end >= 0 {
			rest = rest[end+1:]
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return nil, fmt.Errorf("the metrics endpoint wrote a %s sample with no value", strippedFamily)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("the metrics endpoint wrote a %s sample that is not a count", strippedFamily)
		}
		reason := "unlabelled"
		if m := reasonLabel.FindStringSubmatch(line); m != nil {
			reason = m[1]
		}
		counts[reason] += v
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("the metrics endpoint's answer could not be read: %w", err)
	}
	if len(counts) == 0 {
		return nil, fmt.Errorf("the metrics endpoint reports no %s; a control plane older than this billet, or "+
			"one serving no edge, counts none", strippedFamily)
	}

	return counts, nil
}
