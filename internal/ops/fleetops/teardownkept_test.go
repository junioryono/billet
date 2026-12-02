package fleetops

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// keptTeardown runs a teardown with args against a scripted GitHub on whose word a scale
// set of every name asked for is present (or none, without present) and deleted, over a
// ledger holding two kept assignments of billet-4vcpu, the tier the config declares,
// and one of another tier. It returns what the teardown printed and how many kept
// assignments each tier has left.
func keptTeardown(t *testing.T, present bool, args ...string) (string, map[string]int) {
	t.Helper()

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
			name := r.URL.Query().Get("groupName")
			fakeactions.WriteJSON(t, w, fakeactions.ListJSON(
				map[string]any{"id": 1, "name": name, "isDefaultGroup": strings.EqualFold(name, "default")}))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "runnerscalesets"):
			if !present {
				fakeactions.WriteJSON(t, w, fakeactions.ListJSON())

				return
			}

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
		err = Teardown(t.Context(), processEnv(), append([]string{"--config", cfgPath, "--yes"}, args...))
	})
	if err != nil {
		t.Fatalf("teardown %v: %v\n%s", args, err, out)
	}

	db, err := state.Open(t.Context(), ledgerDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() { _ = db.Close() }()

	left := map[string]int{}

	for _, tier := range []string{"billet-4vcpu", "another-tier"} {
		rows, err := state.ReadQueries(db.Reader()).ListKeptAssignments(t.Context(), tier)
		if err != nil {
			t.Fatalf("list %s's kept assignments: %v", tier, err)
		}

		left[tier] = len(rows)
	}

	return out, left
}

// A SCALE SET GITHUB DELETED TAKES ITS TIER'S KEPT ASSIGNMENTS WITH IT (#950): GitHub
// sends no cancellation for them and assigns each job again where a scale set has its
// label at its deadline (assignment-protocol.md U9), so the teardown that deleted it is
// the only thing that can end them. Another tier's are left alone.
func TestATeardownForgetsTheDeletedTiersKeptAssignments(t *testing.T) {
	out, left := keptTeardown(t, true, "--all")

	if !strings.Contains(out, "billet-4vcpu: forgot 2 assignment(s) it kept") {
		t.Errorf("the report does not say the deleted tier's two kept assignments were forgotten:\n%s", out)
	}

	if left["billet-4vcpu"] != 0 || left["another-tier"] != 1 {
		t.Errorf("after the teardown the tiers keep %v; want billet-4vcpu none and another-tier one", left)
	}
}

// A SET THE CONFIG DOES NOT DECLARE OWES NOTHING ANY TIER KEPT, and neither does one
// absent from its tier's group: a set left in another group, which an undeclared name
// reaches, shares its name with a live tier whose kept assignments are its own set's,
// and a set absent from its tier's group may still stand in the group it had (Codex
// review, 2026-12-02).
func TestATeardownForgetsNothingButADeclaredTiersDeletedSet(t *testing.T) {
	for _, c := range []struct {
		name    string
		present bool
		args    []string
	}{
		{"a set of the declared name in another group", true, []string{"--tier", "billet-4vcpu", "--runner-group",
			"retired"}},
		{"the declared set, not there", false, []string{"--tier", "billet-4vcpu"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, left := keptTeardown(t, c.present, c.args...)

			if left["billet-4vcpu"] != 2 || left["another-tier"] != 1 {
				t.Errorf("the teardown left %v; want every kept assignment kept\n%s", left, out)
			}
		})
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
