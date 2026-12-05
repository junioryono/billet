package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// cephNodeConfig is the smallest firecracker node whose site keeps its caches in Ceph, with
// a control plane beside it.
const cephNodeConfig = `
server:
  listen: 127.0.0.1:7717
  state_dir: /nonexistent/billet/server
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 2
  private_key_path: /etc/billet/app-private-key.pem
node:
  name: epyc-1
  server_addr: 127.0.0.1:7717
  provider: firecracker
  state_dir: /nonexistent/billet/node
  firecracker:
    kernel_image: /var/lib/billet/kernels/vmlinux
    bridge: billet0
  ceph:
    image_pool: billet-images
    cache_pool: billet-cache
tiers:
  - label: small
    provider: firecracker
    vcpu: 2
    memory: 4GiB
    image: ubuntu-2404-x64@verified
`

// writeCephNodeConfig writes cephNodeConfig where a command can load it.
func writeCephNodeConfig(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(cephNodeConfig), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

// --to IS A PERCENTAGE WITH ITS SIGN OR A BYTE SIZE, and nothing else, each refusal by
// the rule it broke.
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

	for to, want := range map[string]string{
		"": "--to is required", "100%": "is not a percentage", "-1%": "is not a percentage",
		"NaN%": "is not a percentage", "forty%": "is not a percentage", "0B": "is neither", "1.5B": "is neither",
		"lotsB": "is neither", "40": "has no unit", "1024": "has no unit", "75.5": "has no unit", "1.5": "has no unit",
	} {
		if got, err := parseEvictGoal(to); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--to %q = %+v, %v; want it refused: %q", to, got, err, want)
		}
	}
}

// poolFake is a cache pool a test describes, which records every goal it is asked to
// evict to.
type poolFake struct {
	reading ceph.PoolReading
	plan    []ceph.PlannedGeneration
	report  ceph.EvictToReport
	err     error
	asked   *[]ceph.EvictGoal
}

func (p poolFake) PoolFill(context.Context) (ceph.PoolReading, error) { return p.reading, nil }

func (p poolFake) PressurePlan(context.Context) ([]ceph.PlannedGeneration, error) { return p.plan, nil }

func (p poolFake) EvictTo(_ context.Context, goal ceph.EvictGoal) (ceph.EvictToReport, error) {
	*p.asked = append(*p.asked, goal)

	return p.report, p.err
}

// THE COMMAND EVICTS TO THE GOAL IT PARSED AND SAYS WHAT BECAME OF IT, AND A DRY RUN ASKS
// FOR NO EVICTION AT ALL, through the command an operator runs.
//
// Not parallel: it replaces the package's openPoolEvictor.
func TestTheEvictCommandEvictsOnlyWhenNotADryRun(t *testing.T) {
	saved := openPoolEvictor
	t.Cleanup(func() { openPoolEvictor = saved })

	cfgPath := writeCephNodeConfig(t)
	used := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		args   []string
		err    error
		unread bool
		asked  []ceph.EvictGoal
		want   []string
		absent []string
	}{
		"a dry run": {args: []string{"--to", "40%", "--dry-run"},
			want: []string{"billet-cache is 60.0% full", "billet-cache/cache-g-1-a", "would take an estimated 1 generation(s)"}},
		"an eviction": {args: []string{"--to", "40%"}, asked: []ceph.EvictGoal{{Fill: 0.4}},
			want: []string{"billet-cache was 60.0% full", "the goal, 40.0% full, is met"}},
		"an eviction that failed": {args: []string{"--to", "1TiB"}, err: errors.New("rbd: timeout"),
			asked: []ceph.EvictGoal{{Stored: 1 << 40}}, want: []string{"1.0 TiB stored, is met"}},
		// A POOL IT COULD NOT READ IS SAID BY ITS ERROR, never as 0% full.
		"a pool it could not read": {args: []string{"--to", "40%"}, err: errors.New("ceph df refused"), unread: true,
			asked: []ceph.EvictGoal{{Fill: 0.4}}, absent: []string{"full", "goal"}},
	} {
		t.Run(name, func(t *testing.T) {
			var asked []ceph.EvictGoal
			openPoolEvictor = func(cfg *config.CephConfig) (poolEvictor, error) {
				if cfg.CachePool != "billet-cache" {
					t.Errorf("the store was opened for %q, not the configured pool", cfg.CachePool)
				}

				return poolFake{reading: ceph.PoolReading{Fill: 0.6, Stored: 3 << 40, StoredRead: true},
					plan: []ceph.PlannedGeneration{{Handle: "billet-cache/cache-g-1-a", Keys: []string{"k"}, LastUsed: used}},
					report: ceph.EvictToReport{Read: !tc.unread, Before: ceph.PoolReading{Fill: 0.6},
						After: ceph.PoolReading{Fill: 0.4}, Evicted: 2, Met: true}, err: tc.err, asked: &asked}, nil
			}

			var out bytes.Buffer
			err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
				append([]string{"evict", "--config", cfgPath}, tc.args...))
			if !errors.Is(err, tc.err) {
				t.Errorf("billet cache evict = %v, want %v", err, tc.err)
			}

			if !slices.Equal(asked, tc.asked) {
				t.Errorf("asked to evict to %v, want %v", asked, tc.asked)
			}

			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("said:\n%s\nwant it to say %q", out.String(), w)
				}
			}

			for _, a := range tc.absent {
				if strings.Contains(out.String(), a) {
					t.Errorf("said:\n%s\nwant it not to say %q", out.String(), a)
				}
			}
		})
	}
}

// A DRY RUN NAMES WHAT WOULD GO, OLDEST FIRST, AND WHAT IS KEPT, no more than planShown of
// them, and a goal met already names nothing.
func TestADryRunNamesWhatWouldGoAndWhatIsKept(t *testing.T) {
	t.Parallel()

	used := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	plan := []ceph.PlannedGeneration{
		{Handle: "billet-cache/cache-g-1-a", Keys: []string{"acme/api/go"}, LastUsed: used},
		{Handle: "billet-cache/cache-g-2-b", Keys: []string{"acme/api/npm"}, LastUsed: used, Held: true},
		{Handle: "billet-cache/cache-g-3-c", Keys: []string{"acme/api/bazel"}, LastUsed: used, Fresh: true},
	}
	for i := range planShown + 2 {
		plan = append(plan, ceph.PlannedGeneration{Handle: "billet-cache/cache-g-9-" + string(rune('a'+i)),
			LastUsed: used.Add(time.Hour)})
	}

	pool := poolFake{reading: ceph.PoolReading{Fill: 0.6, Stored: 3 << 40, StoredRead: true}, plan: plan}

	var out bytes.Buffer
	if err := planEviction(t.Context(), &out, pool, ceph.EvictGoal{Fill: 0.4}, "billet-cache"); err != nil {
		t.Fatalf("planEviction: %v", err)
	}

	for _, want := range []string{
		"billet-cache is 60.0% full and stores 3.0 TiB; the goal is 40.0% full",
		"2026-12-01T09:00:00Z  billet-cache/cache-g-1-a  acme/api/go",
		"(and 3 more)", "would take an estimated 23 generation(s)", "keeps 1 a job holds and 1 used within the hour",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("said:\n%s\nwant it to say %q", out.String(), want)
		}
	}

	if strings.Contains(out.String(), "cache-g-2-b") || strings.Contains(out.String(), "cache-g-3-c") {
		t.Errorf("said:\n%s\nwant only what would go named", out.String())
	}

	out.Reset()
	if err := planEviction(t.Context(), &out, pool, ceph.EvictGoal{Stored: 4 << 40}, "billet-cache"); err != nil ||
		!strings.Contains(out.String(), "the goal is 4.0 TiB stored") ||
		!strings.Contains(out.String(), "the goal is met already") || strings.Contains(out.String(), "cache-g-1-a") {
		t.Errorf("planEviction = %v, said:\n%s\nwant a goal already met to name nothing", err, out.String())
	}
}

// AN EVICTION SAYS WHERE THE POOL WAS AND IS, AND WHY IT STOPPED SHORT, when it did.
func TestAnEvictionSaysWhereThePoolIsAndWhyItStopped(t *testing.T) {
	t.Parallel()

	report := ceph.EvictToReport{Before: ceph.PoolReading{Fill: 0.6, Stored: 3 << 40, StoredRead: true},
		After: ceph.PoolReading{Fill: 0.45, Stored: 2 << 40, StoredRead: true}, Evicted: 40,
		Stopped: "nothing more could be taken"}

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

	// BYTES `ceph df` DID NOT GIVE ARE SAID SO, never as none.
	out.Reset()
	printEviction(&out, "billet-cache", ceph.EvictGoal{Fill: 0.4}, ceph.EvictToReport{
		Before: ceph.PoolReading{Fill: 0.6}, After: ceph.PoolReading{Fill: 0.4}, Met: true})
	if !strings.Contains(out.String(), "was 60.0% full storing what `ceph df` did not say") ||
		strings.Contains(out.String(), "0 B") {
		t.Errorf("said:\n%s\nwant the bytes not given said so", out.String())
	}

	// AND A DRY RUN TOWARD A GOAL OF BYTES THEY CANNOT TELL REFUSES, as the eviction does.
	if err := planEviction(t.Context(), &out, poolFake{reading: ceph.PoolReading{Fill: 0.6}},
		ceph.EvictGoal{Stored: 1 << 40}, "billet-cache"); err == nil ||
		!strings.Contains(err.Error(), "did not say how many bytes the cache pool stores") {
		t.Errorf("planEviction = %v, want a goal of bytes refused without them", err)
	}
}

// THE COMMAND IS `billet cache evict`, AND ITS GOAL IS ASKED FOR BEFORE ANYTHING IS READ;
// --json and --why are not asked for together.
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

// THE POOL'S DOCUMENT IS READ FROM A STORE THAT EVICTS AT THE CONFIGURED FILL, so its
// target and threshold are the node's.
func TestThePoolsDocumentIsReadAtTheConfiguredFill(t *testing.T) {
	t.Parallel()

	parsed, err := parser.ParseFile(token.NewFileSet(), "cachejson.go", nil, 0)
	if err != nil {
		t.Fatalf("parse cachejson.go: %v", err)
	}

	found := false
	ast.Inspect(parsed, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if ok && types.ExprString(call.Fun) == "ceph.New" && len(call.Args) == 2 {
			found = found || types.ExprString(call.Args[1]) == "ceph.WithPoolFillPercent(cfg.Node.CachePoolFillPercent())"
		}

		return true
	})

	if !found {
		t.Error("openPoolStatus builds its store without ceph.WithPoolFillPercent(cfg.Node.CachePoolFillPercent())")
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
	if r.CeilingRead && r.Ceiling < 0.6 {
		return r.Ceiling
	}

	return 0.6
}

// THE STATUS'S --json IS THE POOL'S DOCUMENT AND NOTHING ELSE, and without it the status
// is the text it always was, through the command an operator runs.
//
// Not parallel: it replaces the package's openPoolStatus, nodeCacheNamespace and
// openKeyGenerations.
func TestTheStatusIsJSONOnlyWhenAskedFor(t *testing.T) {
	savedStatus, savedNamespace, savedKeys := openPoolStatus, nodeCacheNamespace, openKeyGenerations
	t.Cleanup(func() {
		openPoolStatus, nodeCacheNamespace, openKeyGenerations = savedStatus, savedNamespace, savedKeys
	})

	cfgPath := writeCephNodeConfig(t)
	report := ceph.GenerationReport{Generations: 1, Keys: []ceph.KeyGenerations{
		{Key: "dep/site.scoped/untrusted/acme/api/amd64/go", Generations: 1}}}
	openPoolStatus = func(*config.Config) (poolStatusReader, error) {
		return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}}, nil
	}
	nodeCacheNamespace = func(*config.Config) (string, error) { return "dep/site", nil }
	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) { return keyReader{report: report}, nil }

	var out bytes.Buffer
	if err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"status", "--config", cfgPath,
		"--json"}); err != nil {
		t.Fatalf("billet cache status --json: %v\n%s", err, out.String())
	}

	var doc poolStatus
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || len(doc.Keys) != 1 || doc.Keys[0].Repository == nil ||
		*doc.Keys[0].Repository != "acme/api" {
		t.Errorf("--json printed:\n%s\nwant the pool's document alone (%v)", out.String(), err)
	}

	// WITHOUT IT, TEXT, whose ledger this host does not have.
	out.Reset()
	if err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"status", "--config", cfgPath}); err == nil {
		t.Error("the status without --json opened a ledger this host does not have")
	}
	if json.Valid(out.Bytes()) || !strings.Contains(out.String(), "cache generations in billet-cache") {
		t.Errorf("the status without --json printed:\n%s\nwant its text", out.String())
	}
}

// THE POOL'S DOCUMENT SUMS EACH REPOSITORY'S KEYS UNDER THE NODE'S NAMESPACE, AND THE KEYS
// NO REPOSITORY SCOPES UNDER A NULL ONE, beside its fill and ceiling, with whatever it
// could not read said; a namespace it cannot read names no repository at all.
//
// Not parallel: it replaces the package's openPoolStatus and nodeCacheNamespace.
func TestThePoolsDocumentSumsItsKeysByRepository(t *testing.T) {
	savedStatus, savedNamespace := openPoolStatus, nodeCacheNamespace
	t.Cleanup(func() { openPoolStatus, nodeCacheNamespace = savedStatus, savedNamespace })

	const namespace = "3f2a9c/home/rack-2"
	used := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	report := ceph.GenerationReport{Generations: 10, Unrecorded: 1, Unreadable: 2, Keys: []ceph.KeyGenerations{
		// THE LATER USE FIRST, so the sum keeps the latest, not the last it saw.
		{Key: namespace + ".scoped/untrusted/acme/api/amd64/go", Generations: 4, Superseded: 3, Fresh: 2, Held: 1,
			Current: "billet-cache/cache-g-1-a", LastUsed: used.Add(time.Hour)},
		{Key: namespace + ".scoped/untrusted/acme/api/amd64/sticky/npm", Generations: 2, Superseded: 1, LastUsed: used},
		{Key: namespace + ".scoped/trusted/acme/web/amd64/docker", Generations: 1},
		{Key: namespace + ".scoped/trusted/acme/cli/amd64/docker", Generations: 1},
		{Key: namespace + "/docker-images/amd64", Generations: 2, Superseded: 1, LastUsed: used},
	}}
	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}

	wantRepositories := []string{
		`{"repository":"acme/api","keys":2,"generations":6,"superseded":4,"last_used":"2026-12-05T10:00:00Z"}`,
		`{"repository":null,"keys":1,"generations":2,"superseded":1,"last_used":"2026-12-05T09:00:00Z"}`,
		// EQUAL COUNTS, BY NAME.
		`{"repository":"acme/cli","keys":1,"generations":1,"superseded":0}`,
		`{"repository":"acme/web","keys":1,"generations":1,"superseded":0}`,
	}

	for name, tc := range map[string]struct {
		fake         statusFake
		namespaceErr error
		check        func(t *testing.T, doc poolStatus)
	}{
		"a fill and its ceiling": {fake: statusFake{report: report,
			reading: ceph.PoolReading{Fill: 0.5, Stored: 1 << 40, StoredRead: true, Ceiling: 0.55, CeilingRead: true}},
			check: func(t *testing.T, doc poolStatus) {
				t.Helper()
				if f := doc.Fill; f == nil || f.Fill != 0.5 || f.Ceiling == nil || *f.Ceiling != 0.55 || f.Target != 0.6 ||
					f.Threshold != 0.55 || f.StoredBytes == nil || *f.StoredBytes != 1<<40 || f.CeilingUnread != "" {
					t.Errorf("fill %+v, want 0.5 of a ceiling of 0.55 binding a target of 0.6", f)
				}
			}},
		"a ceiling it could not tell": {fake: statusFake{report: report,
			reading: ceph.PoolReading{Fill: 0.5, CeilingUnread: errors.New("two device classes")}},
			check: func(t *testing.T, doc poolStatus) {
				t.Helper()
				if f := doc.Fill; f == nil || f.Ceiling != nil || f.CeilingUnread != "two device classes" ||
					f.Threshold != 0.6 || f.StoredBytes != nil {
					t.Errorf("fill %+v, want no ceiling and why", f)
				}
			}},
		"a fill it could not read": {fake: statusFake{report: report, readingErr: errors.New("ceph df refused")},
			check: func(t *testing.T, doc poolStatus) {
				t.Helper()
				if doc.Fill != nil || doc.FillUnread != "ceph df refused" {
					t.Errorf("document %+v, want no fill and why", doc)
				}
			}},
		"a ceiling not read and no reason": {fake: statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}},
			check: func(t *testing.T, doc poolStatus) {
				t.Helper()
				if f := doc.Fill; f == nil || f.Ceiling != nil || f.CeilingUnread != "not read" || f.Threshold != 0.6 {
					t.Errorf("fill %+v, want no ceiling and \"not read\"", f)
				}
			}},
		"a namespace it could not read": {fake: statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}},
			namespaceErr: errors.New("this node has no deployment identity yet"),
			check: func(t *testing.T, doc poolStatus) {
				t.Helper()
				if doc.RepositoriesUnread != "this node has no deployment identity yet" || len(doc.Repositories) != 0 ||
					len(doc.Keys) != 5 || slices.ContainsFunc(doc.Keys, func(k keyStatus) bool { return k.Repository != nil }) {
					t.Errorf("document %+v, want every key, none named a repository, and why", doc)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			openPoolStatus = func(*config.Config) (poolStatusReader, error) { return tc.fake, nil }
			nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, tc.namespaceErr }

			var out bytes.Buffer
			if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
				t.Fatalf("reportPoolJSON: %v", err)
			}

			var doc poolStatus
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("the document is not json: %v\n%s", err, out.String())
			}

			tc.check(t, doc)

			if doc.Pool != "billet-cache" || doc.Generations != 10 || doc.Unrecorded != 1 || doc.Unreadable != 2 {
				t.Errorf("document %+v, want the pool's totals", doc)
			}

			if first := doc.Keys[0]; first.Fresh != 2 || first.Held != 1 || first.Superseded != 3 ||
				first.Current != "billet-cache/cache-g-1-a" {
				t.Errorf("the first key %+v, want its fresh, held, superseded and current", first)
			}

			if tc.namespaceErr != nil {
				return
			}

			if len(doc.Repositories) != len(wantRepositories) {
				t.Fatalf("repositories %+v, want %d", doc.Repositories, len(wantRepositories))
			}
			for i, r := range doc.Repositories {
				got, err := json.Marshal(r)
				if err != nil || string(got) != wantRepositories[i] {
					t.Errorf("repositories[%d] = %s (%v), want %s", i, got, err, wantRepositories[i])
				}
			}
		})
	}
}

// THE POOL'S DOCUMENT IS REFUSED ON A NODE THAT KEEPS ITS CACHES IN NO CEPH CACHE POOL, as on
// AWS metal, whose Ceph holds root disks alone.
func TestThePoolsDocumentNeedsANodeWithACachePool(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"},
		EBSS3: &config.EBSS3Config{}}}

	var out bytes.Buffer
	if err := reportPoolJSON(t.Context(), &out, cfg); err == nil ||
		!strings.Contains(err.Error(), "keeps its caches in no Ceph cache pool") || out.Len() != 0 {
		t.Errorf("reportPoolJSON = %v, said %q; want it refused before anything is read", err, out.String())
	}
}
