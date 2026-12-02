package fleetops

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// keptTeardown runs a teardown with args against a scripted GitHub on whose word a scale
// set of every name asked for is present (or none, without present) and deleted, over a
// ledger holding two kept assignments of billet-4vcpu, the tier the config declares
// (with extra appended to its block), and one of another tier. It returns what the teardown printed and how many kept
// assignments each tier has left.
func keptTeardown(t *testing.T, present bool, extra string, args ...string) (string, map[string]int) {
	t.Helper()

	cfgPath := writeTargetConfig(t, "  org: acme", extra)
	ledgerDir := filepath.Join(filepath.Dir(cfgPath), "server")

	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatalf("state dir: %v", err)
	}

	ledgertest.Seed(t, ledgerDir)
	keptRows(t, ledgerDir, `INSERT INTO kept_assignments
		(target, scale_set_id, job_id, run_id, request_id, received_at) VALUES
		('acme', 7, 'job-a', 1, -1, '2026-12-02T02:05:00.000000000Z'),
		('acme', 7, 'job-b', 2, -2, '2026-12-02T02:06:00.000000000Z'),
		('acme', 9, 'job-c', 3, -3, '2026-12-02T02:07:00.000000000Z'),
		('someone/widgets', 7, 'job-d', 4, -4, '2026-12-02T02:08:00.000000000Z')`)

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

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(t.Context(),
			`SELECT target, scale_set_id, COUNT(*) FROM kept_assignments GROUP BY target, scale_set_id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				target string
				id, n  int
			)
			if err := rows.Scan(&target, &id, &n); err != nil {
				return err
			}

			left[target+"/"+strconv.Itoa(id)] = n
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("count the kept assignments left: %v", err)
	}

	return out, left
}

// A SCALE SET GITHUB DELETED TAKES ITS KEPT ASSIGNMENTS WITH IT (#950), by its id: GitHub
// sends no cancellation for them and assigns each job again where a scale set has its
// label at its deadline (assignment-protocol.md U9), so the teardown that deleted it is
// the only thing that can end them. Another set's, of this target or another, are left
// alone, whatever its name.
func TestATeardownForgetsTheDeletedTiersKeptAssignments(t *testing.T) {
	out, left := keptTeardown(t, true, "    runs_on: ci-4vcpu\n", "--all")

	if !strings.Contains(out, "ci-4vcpu: forgot 2 assignment(s) it kept") {
		t.Errorf("the report does not say the deleted tier's two kept assignments were forgotten:\n%s", out)
	}

	if left["acme/7"] != 0 || left["acme/9"] != 1 || left["someone/widgets/7"] != 1 {
		t.Errorf("after the teardown the sets keep %v; want acme's set 7 none and the others one each", left)
	}
}

// A SET NOT THERE IS NO SET GITHUB DELETED, and forgets nothing: one absent from the
// runner group asked about may still stand in another, its assignments still owed
// (Codex review, 2026-12-02).
func TestATeardownOfASetNotThereForgetsNothing(t *testing.T) {
	out, left := keptTeardown(t, false, "", "--tier", "billet-4vcpu")

	if left["acme/7"] != 2 || left["acme/9"] != 1 || left["someone/widgets/7"] != 1 {
		t.Errorf("the teardown left %v; want every kept assignment kept\n%s", left, out)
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
