package setup

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awspolicy"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

const (
	sealingKeyA = "arn:aws:kms:us-west-2:123456789012:key/1111aaaa-11aa-11aa-11aa-111111111111"
	sealingKeyB = "arn:aws:kms:us-west-2:123456789012:key/2222bbbb-22bb-22bb-22bb-222222222222"
)

// controllerConfig writes a control plane's config over a SQLite ledger of its own, and
// answers its path.
func controllerConfig(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet.yaml")
	body := `github:
  org: acme
  app_id: 1
  installation_id: 2
  private_key_path: /tmp/key.pem
server:
  state_dir: ` + t.TempDir() + `
  max_vcpu: 4
  max_memory: 8GiB
  listen: 127.0.0.1:7717
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// withLedger runs fn on the config's ledger, opened as an operator's command opens it.
func withLedger(t *testing.T, path string, fn func(a *alloc.Allocator, db *state.DB)) {
	t.Helper()

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	fn(a, db)
}

// sealingGrant runs `billet init iam --control-plane-sealing` and answers what it printed.
func sealingGrant(t *testing.T, path string) (string, error) {
	t.Helper()

	var err error

	out := capture(t, func() {
		err = Init(t.Context(), processEnv(), []string{"iam", "--config", path, "--control-plane-sealing"})
	})

	return out, err
}

// wantGrant is the policy awspolicy.Sealing renders for exactly keys: what the command
// must print, byte for byte.
func wantGrant(t *testing.T, keys ...string) string {
	t.Helper()

	p, err := awspolicy.Inputs{Partition: "aws", NoCompute: true, Sealing: &awspolicy.Sealing{KMSKeyARNs: keys}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	body, err := p.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}

	return string(body) + "\n"
}

// --control-plane-sealing PRINTS THE GRANT FOR THE KEYS THE LEDGER HOLDS IN KMS (#1060):
// read from the registry, never typed again, and exactly awspolicy.Sealing's for the keys
// values wait on. A KMS key retired once it wraps nothing is left out, since its
// retirement told the operator it may be destroyed; a data key put back under it brings it
// back, since a value waits on it again.
func TestInitIAMPrintsTheControlPlanesSealingGrantFromItsLedger(t *testing.T) {
	path := controllerConfig(t)

	withLedger(t, path, func(*alloc.Allocator, *state.DB) {})

	if _, err := sealingGrant(t, path); err == nil || !strings.Contains(err.Error(), "names no sealing key held in AWS KMS") {
		t.Fatalf("a ledger with no key printed a grant: %v", err)
	}

	const idA, idB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RegisterKMSSealingKey(t.Context(), idA, sealingKeyA, "test"); err != nil {
			t.Fatalf("RegisterKMSSealingKey: %v", err)
		}
	})

	out, err := sealingGrant(t, path)
	if err != nil || out != wantGrant(t, sealingKeyA) {
		t.Fatalf("the grant for one key in KMS is %v:\n%s\nwant:\n%s", err, out, wantGrant(t, sealingKeyA))
	}

	// ROTATED TO A SECOND KEY IN KMS: both are granted until the first is retired, since
	// the first is not proved to wrap nothing until it is.
	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if _, err := a.RotateToKMSSealingKey(t.Context(), idA, idB, sealingKeyB, "test", nil, nil); err != nil {
			t.Fatalf("RotateToKMSSealingKey: %v", err)
		}
	})

	if out, err := sealingGrant(t, path); err != nil || out != wantGrant(t, sealingKeyA, sealingKeyB) {
		t.Fatalf("the grant after a rotation is %v:\n%s", err, out)
	}

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RetireSealingKey(t.Context(), idA, "test"); err != nil {
			t.Fatalf("RetireSealingKey: %v", err)
		}
	})

	if out, err := sealingGrant(t, path); err != nil || out != wantGrant(t, sealingKeyB) {
		t.Fatalf("the grant after the first key's retirement is %v:\n%s", err, out)
	}

	// A DATA KEY PUT BACK UNDER THE RETIRED KEY, as a ledger writer could: a value waits on
	// it again, so its grant comes back.
	withLedger(t, path, func(a *alloc.Allocator, db *state.DB) {
		if _, err := a.RecordDataKey(t.Context(), alloc.DataKey{ID: strings.Repeat("c", 32), Domain: "workspace-secrets",
			Owner: "repository:1", KeyID: idB, Wrapped: "wrapped"}); err != nil {
			t.Fatalf("RecordDataKey: %v", err)
		}

		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE sealing_data_keys SET key_id = ?`, idA)

			return err
		}); err != nil {
			t.Fatalf("put the data key back under the retired key: %v", err)
		}
	})

	if out, err := sealingGrant(t, path); err != nil || out != wantGrant(t, sealingKeyA, sealingKeyB) {
		t.Errorf("the grant with a data key under the retired key is %v:\n%s", err, out)
	}

	var doc struct {
		Statement []struct {
			Action []string `json:"Action"`
		} `json:"Statement"`
	}

	out, _ = sealingGrant(t, path)
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Statement) != 1 {
		t.Fatalf("the grant is not one statement: %v\n%s", err, out)
	}

	// AND IT TAKES NO OTHER FLAG.
	if err := Init(t.Context(), processEnv(), []string{"iam", "--config", path, "--control-plane-sealing",
		"--builder"}); err == nil || !strings.Contains(err.Error(), "takes no other flag") {
		t.Errorf("--control-plane-sealing beside --builder = %v, want a refusal", err)
	}
}

// A LEDGER WHOSE ONLY KEY IS A FILE NEEDS NO KMS GRANT, and the command says so rather
// than printing an empty one.
func TestInitIAMSealingGrantNeedsAKeyInKMS(t *testing.T) {
	path := controllerConfig(t)

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RegisterSealingKey(t.Context(), strings.Repeat("d", 32), strings.Repeat("e", 64),
			"test"); err != nil {
			t.Fatalf("RegisterSealingKey: %v", err)
		}
	})

	if out, err := sealingGrant(t, path); err == nil || !strings.Contains(err.Error(), "a key file under the identity "+
		"directory needs none") {
		t.Errorf("a ledger whose key is a file printed %v:\n%s", err, out)
	}
}
