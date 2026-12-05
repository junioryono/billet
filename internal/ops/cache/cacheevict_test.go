package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// --to IS A PERCENTAGE WITH ITS SIGN OR A BYTE SIZE, and nothing else.
func TestAnEvictionsGoalIsAPercentageOrASize(t *testing.T) {
	t.Parallel()

	for to, want := range map[string]ceph.EvictGoal{
		"40%":    {Fill: 0.4},
		"0%":     {Fill: 0},
		"62.5%":  {Fill: 0.625},
		"1.5TiB": {Stored: 3 << 39},
		"500GiB": {Stored: 500 << 30},
	} {
		got, err := parseEvictGoal(to)
		if err != nil || got != want {
			t.Errorf("--to %s = %+v, %v; want %+v", to, got, err, want)
		}
	}

	for _, to := range []string{"", "100%", "-1%", "NaN%", "forty%", "0", "1.5", "lots"} {
		if got, err := parseEvictGoal(to); err == nil {
			t.Errorf("--to %q = %+v, want it refused", to, got)
		}
	}
}

// poolFake is a cache pool a test describes.
type poolFake struct {
	reading ceph.PoolReading
	plan    []ceph.PlannedGeneration
	report  ceph.EvictToReport
	err     error
	asked   *[]ceph.EvictGoal
}

func (p poolFake) PoolFill(context.Context) (ceph.PoolReading, error) { return p.reading, p.err }

func (p poolFake) PressurePlan(context.Context) ([]ceph.PlannedGeneration, error) { return p.plan, nil }

func (p poolFake) EvictTo(_ context.Context, goal ceph.EvictGoal) (ceph.EvictToReport, error) {
	*p.asked = append(*p.asked, goal)

	return p.report, p.err
}

// A DRY RUN NAMES WHAT WOULD GO, OLDEST FIRST, AND WHAT IS KEPT, and takes nothing.
func TestADryRunNamesWhatWouldGoAndTakesNothing(t *testing.T) {
	t.Parallel()

	used := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	var asked []ceph.EvictGoal
	pool := poolFake{reading: ceph.PoolReading{Fill: 0.6, Stored: 3 << 40}, asked: &asked, plan: []ceph.PlannedGeneration{
		{Handle: "billet-cache/cache-g-1-a", Keys: []string{"acme/api/go"}, LastUsed: used},
		{Handle: "billet-cache/cache-g-2-b", Keys: []string{"acme/api/npm"}, LastUsed: used, Held: true},
		{Handle: "billet-cache/cache-g-3-c", Keys: []string{"acme/api/bazel"}, LastUsed: used, Fresh: true},
	}}

	var out bytes.Buffer
	if err := planEviction(t.Context(), &out, pool, ceph.EvictGoal{Fill: 0.4}, "billet-cache"); err != nil {
		t.Fatalf("planEviction: %v", err)
	}

	for _, want := range []string{
		"billet-cache is 60.0% full and stores 3.0 TiB; the goal is 40.0% full",
		"2026-12-01T09:00:00Z  billet-cache/cache-g-1-a  acme/api/go",
		"would take these 1 generation(s)", "keeps 1 a job holds and 1 used within the hour",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("said:\n%s\nwant it to say %q", out.String(), want)
		}
	}

	if strings.Contains(out.String(), "cache-g-2-b") || strings.Contains(out.String(), "cache-g-3-c") || len(asked) != 0 {
		t.Errorf("said:\n%s\nasked %v; want only what would go named and nothing taken", out.String(), asked)
	}

	out.Reset()
	if err := planEviction(t.Context(), &out, pool, ceph.EvictGoal{Fill: 0.7}, "billet-cache"); err != nil ||
		!strings.Contains(out.String(), "the goal is met already") || strings.Contains(out.String(), "cache-g-1-a") {
		t.Errorf("planEviction = %v, said:\n%s\nwant a goal already met to name nothing", err, out.String())
	}
}

// AN EVICTION SAYS WHERE THE POOL WAS AND IS, AND WHY IT STOPPED SHORT, when it did.
func TestAnEvictionSaysWhereThePoolIsAndWhyItStopped(t *testing.T) {
	t.Parallel()

	report := ceph.EvictToReport{Before: ceph.PoolReading{Fill: 0.6, Stored: 3 << 40},
		After: ceph.PoolReading{Fill: 0.45, Stored: 2 << 40}, Evicted: 40, Stopped: "nothing more could be taken"}

	var out bytes.Buffer
	printEviction(&out, "billet-cache", ceph.EvictGoal{Fill: 0.4}, report)

	for _, want := range []string{
		"billet-cache was 60.0% full storing 3.0 TiB, and is 45.0% full storing 2.0 TiB; 40 generation(s) taken",
		"the goal, 40.0% full, is not met: nothing more could be taken",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("said:\n%s\nwant it to say %q", out.String(), want)
		}
	}
}

// THE COMMAND IS `billet cache evict`, AND ITS GOAL IS ASKED FOR BEFORE ANYTHING IS READ.
func TestTheEvictCommandIsDispatchedAndNeedsItsGoal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"evict"})
	if err == nil || !strings.Contains(err.Error(), "--to is required") {
		t.Errorf("billet cache evict = %v, want its goal asked for", err)
	}

	err = Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"status", "--json", "--why", "k"})
	if err == nil || !strings.Contains(err.Error(), "--why is not described in --json") {
		t.Errorf("billet cache status --json --why = %v, want the pair refused", err)
	}
}

// THE STATUS'S --json IS THE POOL'S DOCUMENT, from the loaded config, and the evict
// command asks the store for the goal it parsed: each call site, read from the source.
func TestTheJSONAndEvictionCallSitesUseWhatWasParsed(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	files := map[string]string{"cachestatus.go": "reportPoolJSON", "cacheevict.go": "EvictTo"}
	for file, callee := range files {
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		found := false
		ast.Inspect(parsed, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			var name string
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				name = fun.Name
			case *ast.SelectorExpr:
				name = fun.Sel.Name
			}
			if name != callee {
				return true
			}

			last, ok := call.Args[len(call.Args)-1].(*ast.Ident)
			found = found || ok && (last.Name == "cfg" || last.Name == "goal")

			return true
		})

		if !found {
			t.Errorf("%s does not call %s with what it parsed", file, callee)
		}
	}
}

// statusFake is a pool whose generations and fill a test describes.
type statusFake struct {
	report     ceph.GenerationReport
	reading    ceph.PoolReading
	readingErr error
}

func (s statusFake) KeyGenerations(context.Context) (ceph.GenerationReport, error) {
	return s.report, nil
}

func (s statusFake) PoolFill(context.Context) (ceph.PoolReading, error) {
	return s.reading, s.readingErr
}

func (s statusFake) FillTarget() float64 { return 0.6 }

func (s statusFake) Threshold(r ceph.PoolReading) float64 {
	if r.CeilingUnread == nil && r.Ceiling < 0.6 {
		return r.Ceiling
	}

	return 0.6
}

// THE POOL'S DOCUMENT SUMS EACH REPOSITORY'S KEYS, AND THE KEYS NO REPOSITORY SCOPES
// UNDER A NULL ONE, beside its fill and ceiling, with a fill it could not read said.
//
// Not parallel: it replaces the package's openPoolStatus.
func TestThePoolsDocumentSumsItsKeysByRepository(t *testing.T) {
	saved := openPoolStatus
	t.Cleanup(func() { openPoolStatus = saved })

	used := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	report := ceph.GenerationReport{Generations: 9, Unrecorded: 1, Keys: []ceph.KeyGenerations{
		{Key: "dep.scoped/untrusted/acme/api/amd64/go", Generations: 4, Superseded: 3, LastUsed: used},
		{Key: "dep.scoped/untrusted/acme/api/amd64/sticky/npm", Generations: 2, Superseded: 1,
			LastUsed: used.Add(time.Hour)},
		{Key: "dep.scoped/trusted/acme/web/amd64/docker", Generations: 1},
		{Key: "dep/docker-images/amd64", Generations: 2, Superseded: 1, LastUsed: used},
	}}
	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}

	for name, tc := range map[string]struct {
		fake  statusFake
		check func(t *testing.T, doc map[string]any)
	}{
		"a fill and its ceiling": {fake: statusFake{report: report,
			reading: ceph.PoolReading{Fill: 0.5, Stored: 1 << 40, Ceiling: 0.55}},
			check: func(t *testing.T, doc map[string]any) {
				t.Helper()
				fill, _ := doc["fill"].(map[string]any)
				if fill["fill"] != 0.5 || fill["ceiling"] != 0.55 || fill["target"] != 0.6 || fill["threshold"] != 0.55 ||
					fill["stored_bytes"] != float64(1<<40) {
					t.Errorf("fill %v, want 0.5 of a ceiling of 0.55 binding a target of 0.6", fill)
				}
			}},
		"a ceiling it could not tell": {fake: statusFake{report: report,
			reading: ceph.PoolReading{Fill: 0.5, CeilingUnread: errors.New("two device classes")}},
			check: func(t *testing.T, doc map[string]any) {
				t.Helper()
				fill, _ := doc["fill"].(map[string]any)
				if _, ok := fill["ceiling"]; ok || fill["ceiling_unread"] != "two device classes" || fill["threshold"] != 0.6 {
					t.Errorf("fill %v, want no ceiling and why", fill)
				}
			}},
		"a fill it could not read": {fake: statusFake{report: report, readingErr: errors.New("ceph df refused")},
			check: func(t *testing.T, doc map[string]any) {
				t.Helper()
				if _, ok := doc["fill"]; ok || doc["fill_unread"] != "ceph df refused" {
					t.Errorf("document %v, want no fill and why", doc)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			openPoolStatus = func(*config.Config) (poolStatusReader, error) { return tc.fake, nil }

			var out bytes.Buffer
			if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
				t.Fatalf("reportPoolJSON: %v", err)
			}

			var doc map[string]any
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("the document is not json: %v\n%s", err, out.String())
			}

			tc.check(t, doc)

			repositories, _ := doc["repositories"].([]any)
			want := []string{
				`{"generations":6,"keys":2,"last_used":"2026-12-05T10:00:00Z","repository":"acme/api","superseded":4}`,
				`{"generations":2,"keys":1,"last_used":"2026-12-05T09:00:00Z","repository":null,"superseded":1}`,
				`{"generations":1,"keys":1,"repository":"acme/web","superseded":0}`,
			}
			if len(repositories) != len(want) {
				t.Fatalf("repositories %v, want %d", repositories, len(want))
			}
			for i, r := range repositories {
				got, _ := json.Marshal(r)
				if string(got) != want[i] {
					t.Errorf("repositories[%d] = %s, want %s", i, got, want[i])
				}
			}

			if doc["pool"] != "billet-cache" || doc["generations"] != float64(9) || doc["unrecorded"] != float64(1) {
				t.Errorf("document %v, want the pool's totals", doc)
			}

			keys, _ := doc["keys"].([]any)
			if first, _ := keys[0].(map[string]any); len(keys) != 4 || first["repository"] != "acme/api" ||
				first["key"] != "dep.scoped/untrusted/acme/api/amd64/go" {
				t.Errorf("keys %v, want all four, the first acme/api's", keys)
			}
		})
	}
}
