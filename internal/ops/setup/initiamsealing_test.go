package setup

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awspolicy"
	"github.com/junioryono/billet/internal/cli"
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

	// ONE STATEMENT, ITS THREE ACTIONS, ON THE KEY ALONE, said here and not only through the
	// generator the command also calls.
	var doc struct {
		Statement []struct {
			Action   []string `json:"Action"`
			Resource []string `json:"Resource"`
		} `json:"Statement"`
	}

	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Statement) != 1 ||
		!slices.Equal(doc.Statement[0].Action, []string{"kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey"}) ||
		!slices.Equal(doc.Statement[0].Resource, []string{sealingKeyA}) {
		t.Fatalf("the grant is not one statement of the three actions on the key: %v\n%s", err, out)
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

// rawLedger runs one statement on the config's ledger, as a ledger writer could.
func rawLedger(t *testing.T, path, stmt string, args ...any) {
	t.Helper()

	withLedger(t, path, func(_ *alloc.Allocator, db *state.DB) {
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), stmt, args...)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	})
}

// A LEDGER THE COMMAND CANNOT READ WHOLLY PRINTS NO GRANT: a data key under a key the
// registry does not hold, and a key whose provider this billet does not know, are each
// refused with nothing on stdout, never answered with a grant that leaves a key out.
func TestInitIAMSealingGrantRefusesALedgerItCannotReadWholly(t *testing.T) {
	const idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	for name, tc := range map[string]struct {
		stmt string
		args []any
		want string
	}{
		"a dangling data key": {`UPDATE sealing_data_keys SET key_id = ?`, []any{strings.Repeat("f", 32)},
			"which its registry does not name"},
		"an unknown provider": {`UPDATE sealing_keys SET provider = ? WHERE id = ?`, []any{"vault", idA},
			"a provider this billet does not know"},
	} {
		t.Run(name, func(t *testing.T) {
			path := controllerConfig(t)

			withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
				if err := a.RegisterKMSSealingKey(t.Context(), idA, sealingKeyA, "test"); err != nil {
					t.Fatalf("RegisterKMSSealingKey: %v", err)
				}

				if _, err := a.RecordDataKey(t.Context(), alloc.DataKey{ID: strings.Repeat("c", 32),
					Domain: "workspace-secrets", Owner: "repository:1", KeyID: idA, Wrapped: "wrapped"}); err != nil {
					t.Fatalf("RecordDataKey: %v", err)
				}
			})

			rawLedger(t, path, tc.stmt, tc.args...)

			out, err := sealingGrant(t, path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the grant = %v, want a refusal saying %q", err, tc.want)
			}

			if out != "" {
				t.Errorf("a refused grant printed:\n%s", out)
			}
		})
	}
}

// THE GRANT'S PARTITION IS ITS KEYS': keys in two regions of one partition are granted
// together, and keys in two partitions, which no one role can hold, are refused.
func TestInitIAMSealingGrantHoldsItsKeysToOnePartition(t *testing.T) {
	const idA, idB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	other := map[string]string{
		"another region": strings.Replace(sealingKeyB, "us-west-2", "eu-west-1", 1),
		"another partition": strings.Replace(strings.Replace(sealingKeyB, "arn:aws:", "arn:aws-cn:", 1), "us-west-2",
			"cn-north-1", 1),
	}

	for name, key := range other {
		t.Run(name, func(t *testing.T) {
			path := controllerConfig(t)

			withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
				if err := a.RegisterKMSSealingKey(t.Context(), idA, sealingKeyA, "test"); err != nil {
					t.Fatalf("RegisterKMSSealingKey: %v", err)
				}

				if _, err := a.RotateToKMSSealingKey(t.Context(), idA, idB, key, "test", nil, nil); err != nil {
					t.Fatalf("RotateToKMSSealingKey: %v", err)
				}
			})

			out, err := sealingGrant(t, path)

			if name == "another region" {
				if err != nil || !strings.Contains(out, key) || !strings.Contains(out, sealingKeyA) {
					t.Errorf("keys in two regions of one partition: %v\n%s", err, out)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), "is in partition") || out != "" {
				t.Errorf("keys in two partitions = %v, want refused as in another partition, with nothing printed:\n%s",
					err, out)
			}
		})
	}
}

// A GRANT THAT COULD NOT BE WRITTEN IS A FAILURE: an automation reading a policy cut
// short must be told.
func TestInitIAMSealingGrantThatCouldNotBeWrittenFails(t *testing.T) {
	path := controllerConfig(t)

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RegisterKMSSealingKey(t.Context(), strings.Repeat("a", 32), sealingKeyA, "test"); err != nil {
			t.Fatalf("RegisterKMSSealingKey: %v", err)
		}
	})

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if err := printControlPlaneSealingIAM(t.Context(), cli.Env{Stdout: failingWriter{}, Stderr: failingWriter{}},
		cfg); err == nil || !strings.Contains(err.Error(), "write the policy") {
		t.Errorf("a grant written to a failing stdout = %v, want the write's failure", err)
	}
}

// A LEDGER WHOSE KEYS ARE ALL IN ANOTHER PARTITION is granted in that partition: the
// grant's partition is its keys', never the commercial one's by default.
func TestInitIAMSealingGrantIsInItsKeysPartition(t *testing.T) {
	path := controllerConfig(t)

	key := "arn:aws-cn:kms:cn-north-1:123456789012:key/3333cccc-33cc-33cc-33cc-333333333333"

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RegisterKMSSealingKey(t.Context(), strings.Repeat("a", 32), key, "test"); err != nil {
			t.Fatalf("RegisterKMSSealingKey: %v", err)
		}
	})

	want, err := awspolicy.Inputs{Partition: "aws-cn", NoCompute: true,
		Sealing: &awspolicy.Sealing{KMSKeyARNs: []string{key}}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	body, err := want.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}

	if out, err := sealingGrant(t, path); err != nil || out != string(body)+"\n" {
		t.Errorf("the grant for a key in aws-cn = %v:\n%s\nwant:\n%s", err, out, body)
	}
}

// --control-plane-sealing TAKES NO OTHER FLAG, each of them refused by name: a flag beside
// it that changed what it printed would print a grant the ledger did not decide.
func TestInitIAMSealingGrantTakesNoOtherFlag(t *testing.T) {
	path := controllerConfig(t)

	for _, extra := range [][]string{
		{"--control-plane-homes"}, {"--homes-client"}, {"--without-homes"}, {"--pool"}, {"--builder"},
		{"--payload-bucket", "b"}, {"--builder-subnet", "subnet-1"}, {"--builder-security-group", "sg-1"},
		{"--role-arn", "arn:aws:iam::123456789012:role/r"}, {"--kms-key-arn", sealingKeyA},
		{"--deployment", testDeployID}, {"--account-wide"}, {"--account", "123456789012"}, {"--build-role"},
		{"--controller-sweep"},
	} {
		args := append([]string{"iam", "--config", path, "--control-plane-sealing"}, extra...)
		if err := Init(t.Context(), processEnv(), args); err == nil || !strings.Contains(err.Error(),
			"takes no other flag") {
			t.Errorf("--control-plane-sealing beside %s = %v, want a refusal", extra[0], err)
		}
	}
}

// MORE KEYS THAN THE TERRAFORM MODULE TAKES are still granted whole, and the command says
// the module will refuse them and how to come back within it; at the module's bound it
// says nothing.
func TestInitIAMSaysWhenTheSealingGrantOutgrowsTheModule(t *testing.T) {
	path := controllerConfig(t)

	arn := func(i int) string {
		return fmt.Sprintf("arn:aws:kms:us-west-2:123456789012:key/%08d-11aa-11aa-11aa-111111111111", i)
	}

	id := func(i int) string { return fmt.Sprintf("%032x", i+1) }

	grant := func() (string, string, error) {
		var stdout, stderr strings.Builder

		env := processEnv()
		env.Stdout, env.Stderr = &stdout, &stderr

		err := Init(t.Context(), env, []string{"iam", "--config", path, "--control-plane-sealing"})

		return stdout.String(), stderr.String(), err
	}

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		if err := a.RegisterKMSSealingKey(t.Context(), id(0), arn(0), "test"); err != nil {
			t.Fatalf("RegisterKMSSealingKey: %v", err)
		}

		// ROTATED FIFTEEN TIMES and never retired: sixteen keys values wait on.
		for i := 1; i < maxModuleSealingKeys; i++ {
			if _, err := a.RotateToKMSSealingKey(t.Context(), id(i-1), id(i), arn(i), "test", nil, nil); err != nil {
				t.Fatalf("RotateToKMSSealingKey: %v", err)
			}
		}
	})

	if out, said, err := grant(); err != nil || said != "" || strings.Count(out, ":key/") != maxModuleSealingKeys {
		t.Fatalf("a grant of the module's %d keys said %q (%v):\n%s", maxModuleSealingKeys, said, err, out)
	}

	withLedger(t, path, func(a *alloc.Allocator, _ *state.DB) {
		last := maxModuleSealingKeys - 1
		if _, err := a.RotateToKMSSealingKey(t.Context(), id(last), id(last+1), arn(last+1), "test", nil,
			nil); err != nil {
			t.Fatalf("RotateToKMSSealingKey: %v", err)
		}
	})

	out, said, err := grant()
	if err != nil || strings.Count(out, ":key/") != maxModuleSealingKeys+1 ||
		!strings.Contains(said, "17 sealing keys in KMS are granted, and the Terraform module's sealing_kms_key_arns "+
			"takes at most 16") {
		t.Fatalf("a grant of 17 keys said %q (%v):\n%s", said, err, out)
	}
}

// THE BOUND THE COMMAND WARNS AT IS THE MODULES' OWN: each variables.tf that takes
// sealing_kms_key_arns refuses more than maxModuleSealingKeys, and says so.
func TestTheSealingGrantsBoundIsTheTerraformModules(t *testing.T) {
	bound := regexp.MustCompile(`length\(var\.sealing_kms_key_arns\) <= ([0-9]+)`)

	for _, module := range []string{"", "modules/control-plane-ec2-sqlite/", "modules/control-plane-postgres/"} {
		path := filepath.Join("..", "..", "..", "terraform", "modules", "billet", module+"variables.tf")

		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}

		found := bound.FindAllSubmatch(body, -1)
		if len(found) != 1 || string(found[0][1]) != strconv.Itoa(maxModuleSealingKeys) ||
			!strings.Contains(string(body), fmt.Sprintf("names at most %d keys", maxModuleSealingKeys)) {
			t.Errorf("%s bounds sealing_kms_key_arns as %q, not at the command's %d", path, found,
				maxModuleSealingKeys)
		}
	}
}
