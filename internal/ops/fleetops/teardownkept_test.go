package fleetops

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A SCALE SET GITHUB DELETED TAKES ITS KEPT ASSIGNMENTS WITH IT (#950): GitHub sends no
// cancellation for them and assigns each job again where a scale set has its label at
// its deadline (assignment-protocol.md U9), so the teardown that deleted it is the
// only thing that can end them. Another tier's are left alone.
func TestATeardownForgetsTheDeletedTiersKeptAssignments(t *testing.T) {
	cfgPath := writeTargetConfig(t, "  org: acme", "")
	ledgerDir := filepath.Join(filepath.Dir(cfgPath), "server")

	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatalf("state dir: %v", err)
	}

	ledgertest.Seed(t, ledgerDir)
	keptRows(t, ledgerDir, `INSERT INTO kept_assignments (tier, job_id, run_id, request_id, received_at) VALUES
		('billet-4vcpu', 'job-a', 1, -1, '2026-12-02T02:05:00.000000000Z'),
		('billet-4vcpu', 'job-b', 2, -2, '2026-12-02T02:06:00.000000000Z'),
		('another-tier', 'job-c', 3, -3, '2026-12-02T02:07:00.000000000Z')`)

	fake := fakeactions.New(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "runnergroups"):
			fakeactions.WriteJSON(t, w, fakeactions.ListJSON(
				map[string]any{"id": 1, "name": "default", "isDefaultGroup": true}))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "runnerscalesets"):
			name := r.URL.Query().Get("name")
			fakeactions.WriteJSON(t, w, fakeactions.ListJSON(fakeactions.ScaleSetJSON(7, name, "default", name)))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "runnerscalesets"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	prevWeb, prevAPI := app.ScaleSetGitHubURL, app.GitHubAPIBase
	app.ScaleSetGitHubURL, app.GitHubAPIBase = fake.URL, fake.URL+"/api/v3"
	t.Cleanup(func() { app.ScaleSetGitHubURL, app.GitHubAPIBase = prevWeb, prevAPI })

	if err := os.WriteFile(filepath.Join(filepath.Dir(cfgPath), "app.pem"), []byte(fake.PrivateKeyPEM()), 0o600); err != nil {
		t.Fatalf("write the key: %v", err)
	}

	var err error

	out := capture(t, func() {
		err = Teardown(t.Context(), processEnv(), []string{"--config", cfgPath, "--all", "--yes"})
	})
	if err != nil {
		t.Fatalf("teardown --all: %v\n%s", err, out)
	}

	if !strings.Contains(out, "billet-4vcpu: forgot 2 assignment(s) it kept") {
		t.Errorf("the report does not say the deleted tier's two kept assignments were forgotten:\n%s", out)
	}

	db, err := state.Open(t.Context(), ledgerDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() { _ = db.Close() }()

	for tier, want := range map[string]int{"billet-4vcpu": 0, "another-tier": 1} {
		rows, err := state.ReadQueries(db.Reader()).ListKeptAssignments(t.Context(), tier)
		if err != nil || len(rows) != want {
			t.Errorf("after the teardown %s keeps %v, %v; want %d", tier, rows, err, want)
		}
	}
}

// A SCALE SET NO DECLARED TIER USES, IN ITS GROUP, OWES NOTHING ANYONE KEPT: a set left
// under a tier's old name or runner group, which `--tier --runner-group` reaches with a
// tier made up for it, may share its name with a live tier's label, whose kept
// assignments are the live set's (Codex review, 2026-12-02).
func TestOnlyTheDeclaredTiersOwnSetForgetsItsKeptAssignments(t *testing.T) {
	cfg := &config.Config{Tiers: []config.Tier{
		{Label: "billet-4vcpu"},
		{Label: "small", RunsOn: "ci-small", RunnerGroup: "trusted"},
	}}

	for _, c := range []struct {
		name string
		tier config.Tier
		want string
	}{
		{"a set named like a live tier's label, left by its old runs_on", config.Tier{Label: "small",
			RunnerGroup: "trusted"}, ""},
		{"the declared set, left in another group", config.Tier{Label: "billet-4vcpu", RunnerGroup: "retired"}, ""},
		{"the declared set", config.Tier{Label: "billet-4vcpu"}, "billet-4vcpu"},
		{"the declared set, its default group named", config.Tier{Label: "billet-4vcpu", RunnerGroup: "Default"},
			"billet-4vcpu"},
		{"a runs_on set, spelt in another case", config.Tier{Label: "CI-small", RunnerGroup: "Trusted"}, "small"},
	} {
		got, ok := keptTier(cfg, c.tier)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s: keptTier = %q, %v; want %q", c.name, got, ok, c.want)
		}
	}
}

// keptRows writes rows into the ledger at dir, as an earlier control plane would have.
func keptRows(t *testing.T, dir, insert string) {
	t.Helper()

	db, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), insert)

		return err
	}); err != nil {
		t.Fatalf("seed kept assignments: %v", err)
	}
}
