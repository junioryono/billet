package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsjson"
	"github.com/junioryono/billet/internal/awskms"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/ops/sealingops"
	"github.com/junioryono/billet/internal/sealing"
)

// TestLiveSealingKeyInKMS drives a sealing key held in AWS KMS through billet's own
// commands, against a real KMS key, under a role granted only what billet needs
// (#1024). It runs in two phases, because the second needs the key pending deletion,
// which the role may not do:
//
//	BILLET_LIVE_KMS_KEY_ARN    the symmetric key's ARN (required)
//	BILLET_LIVE_KMS_STATE_DIR  where phase one leaves what phase two needs (required)
//	BILLET_LIVE_KMS_PHASE      "use" (default) or "pending"
//	BILLET_LIVE_REPORT_DIR     where the findings are written (a temporary directory otherwise)
//
// The AWS credentials are the process's (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY,
// AWS_SESSION_TOKEN): the role's, assumed for the run. No profile is named.
//
// Phase "use": `key init --kms` names the key once it answers a probe; a value sealed
// under it opens; `key status` says it answers; a fourth KMS action (DescribeKey) is
// denied, and the code is recorded; the largest encryption context KMS accepts is
// measured against a 512-byte owner; a rotation moves every data key out of KMS to a
// key file and back in, and the value opens after each; a backup is taken, and then
// the owner's data key is shredded.
//
// Phase "pending", run once the key's deletion is scheduled: the backup taken before
// the shred, restored onto a fresh host, opens nothing, refused by KMS's code for a key
// pending deletion. A key pending deletion can still be cancelled until its waiting
// period ends, so what this proves is refusal while pending, not destruction.
func TestLiveSealingKeyInKMS(t *testing.T) {
	keyARN := os.Getenv("BILLET_LIVE_KMS_KEY_ARN")
	stateDir := os.Getenv("BILLET_LIVE_KMS_STATE_DIR")

	if keyARN == "" || stateDir == "" {
		t.Skip("BILLET_LIVE_KMS_KEY_ARN and BILLET_LIVE_KMS_STATE_DIR are not set")
	}

	region, err := awskms.RegionOf(keyARN)
	if err != nil {
		t.Fatalf("BILLET_LIVE_KMS_KEY_ARN: %v", err)
	}

	stubLifecycleLock(t)

	report := map[string]any{
		"date": time.Now().UTC().Format(time.DateOnly), "region": region,
		"key_id": keyARN[strings.LastIndex(keyARN, "/")+1:],
	}

	switch phase := os.Getenv("BILLET_LIVE_KMS_PHASE"); phase {
	case "", "use":
		liveKMSUse(t, keyARN, region, stateDir, report)
	case "pending":
		liveKMSPending(t, stateDir, report)
	default:
		t.Fatalf("BILLET_LIVE_KMS_PHASE %q is neither use nor pending", phase)
	}

	writeLiveKMSReport(t, report)
}

// liveSealed is what phase one leaves for phase two: the sealed value, its owner and
// the deployment it was sealed for, none of them secret.
type liveSealed struct {
	Deployment string `json:"deployment"`
	Owner      string `json:"owner"`
	Sealed     string `json:"sealed"`
}

func runSealingKey(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := sealingops.Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, append([]string{"key"}, args...))

	return out.String(), err
}

func liveKMSUse(t *testing.T, keyARN, region, stateDir string, report map[string]any) {
	t.Helper()

	f := newBackupFixture(t, true)

	if out, err := runSealingKey(t, "init", "--config", f.configPath, "--kms", keyARN, "--by", "live test"); err != nil ||
		!strings.Contains(out, "held in AWS KMS") {
		t.Fatalf("key init --kms: %v\n%s", err, out)
	}

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	const owner = "repository:7777"

	var v sealedValue

	withOperator(t, cfg, func(a *alloc.Allocator) {
		ring := app.SealingRing(t.Context(), cfg, f.deployment, a)

		dk, err := app.DataKeyFor(t.Context(), a, ring, sealing.DomainWorkspaceSecrets, owner)
		if err != nil {
			t.Fatalf("DataKeyFor under the key in KMS: %v", err)
		}

		sealed, err := ring.SealValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped, sealedPlace(owner, dk.ID),
			sealing.NewValue([]byte("sealed under KMS")))
		if err != nil {
			t.Fatalf("SealValue: %v", err)
		}

		v = sealedValue{Owner: owner, Sealed: sealed}
	})

	opens := func(when string) {
		t.Helper()

		if got, err := openedOn(t, f.configPath, f.deployment, v); err != nil || got != "sealed under KMS" {
			t.Fatalf("%s the value opened as %q, %v", when, got, err)
		}
	}

	opens("under the key in KMS")

	if out, err := runSealingKey(t, "status", "--config", f.configPath); err != nil ||
		!strings.Contains(out, "answers from this host") {
		t.Errorf("key status: %v\n%s", err, out)
	}

	report["fourth_action"] = liveDeniedAction(t, keyARN, region)
	report["encryption_context"] = liveContextLimit(t, keyARN, region)

	// THE ONE KEY ALLOWS A ROTATION OUT TO A FILE AND BACK IN, never KMS to KMS.
	if out, err := runSealingKey(t, "rotate", "--config", f.configPath, "--by", "live test"); err != nil {
		t.Fatalf("key rotate out of KMS: %v\n%s", err, out)
	}

	opens("after the rotation out of KMS")

	if out, err := runSealingKey(t, "rotate", "--config", f.configPath, "--kms", keyARN, "--by",
		"live test"); err != nil {
		t.Fatalf("key rotate --kms back into KMS: %v\n%s", err, out)
	}

	opens("after the rotation back into KMS")

	// A BACKUP BEFORE THE SHRED, kept for phase two; a ledger whose current key is in
	// KMS still names the key file it rotated out to, so its keys travel apart.
	backup := filepath.Join(stateDir, "ledger", "backup")
	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", backup,
		"--no-upload", "--sealing-keys-to", filepath.Join(stateDir, "keys")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	body, err := json.Marshal(liveSealed{Deployment: f.deployment, Owner: v.Owner, Sealed: v.Sealed})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if err := os.WriteFile(filepath.Join(stateDir, "sealed.json"), body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	withOperator(t, cfg, func(a *alloc.Allocator) {
		if err := a.ShredDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), owner, "live test"); err != nil {
			t.Fatalf("ShredDataKey: %v", err)
		}

		if _, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), owner); !errors.Is(err,
			alloc.ErrNoDataKey) {
			t.Errorf("after the shred the data key is still found: %v", err)
		}
	})

	if !t.Failed() {
		report["phase_use"] = "passed"
	}
}

func liveKMSPending(t *testing.T, stateDir string, report map[string]any) {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(stateDir, "sealed.json"))
	if err != nil {
		t.Fatalf("phase one left nothing: %v", err)
	}

	var left liveSealed
	if err := json.Unmarshal(body, &left); err != nil {
		t.Fatalf("decode: %v", err)
	}

	backup := filepath.Join(stateDir, "ledger", "backup")

	archive, err := deployarchive.Open(t.Context(), backup)
	if err != nil || archive.Manifest.DeploymentID != left.Deployment {
		t.Fatalf("the backup phase one took: %v", err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	keys, err := os.ReadDir(filepath.Join(stateDir, "keys"))
	if err != nil || len(keys) != 1 {
		t.Fatalf("the key archive phase one took: %d, %v", len(keys), err)
	}

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", backup,
		"--old-controller-fenced", "--sealing-keys", filepath.Join(stateDir, "keys", keys[0].Name())}); err != nil {
		t.Fatalf("restore the backup taken before the shred: %v", err)
	}

	got, err := openedOn(t, tgt.configPath, left.Deployment, sealedValue{Owner: left.Owner, Sealed: left.Sealed})

	code, _ := awsjson.CodeOf(err)
	report["pending_deletion_code"] = code

	if !errors.Is(err, sealing.ErrKeyUnusable) || code != "KMSInvalidStateException" {
		t.Errorf("the backup from before the shred, with its key pending deletion, opened %q, %v; want "+
			"ErrKeyUnusable with KMSInvalidStateException", got, err)
	}

	if !t.Failed() {
		report["phase_pending"] = "passed"
	}
}

// liveDeniedAction asks KMS to describe the key, which the role is not granted, and
// answers the code KMS refused with.
func liveDeniedAction(t *testing.T, keyARN, region string) string {
	t.Helper()

	client := awsjson.New("live", region, awscreds.Default())

	var out map[string]any

	err := client.Invoke(t.Context(), awsjson.EndpointFor("kms", region), "kms", "TrentService.DescribeKey",
		"DescribeKey", map[string]any{"KeyId": keyARN}, &out, func(error) bool { return false })

	code, _ := awsjson.CodeOf(err)
	if err == nil || code != "AccessDeniedException" {
		t.Errorf("DescribeKey, which the role is not granted: %v (code %q), want AccessDeniedException", err, code)
	}

	return code
}

// liveContextLimit measures what encryption context KMS accepts: a data key bound to a
// 512-byte owner, billet's longest, and the first total length of context KMS refuses.
func liveContextLimit(t *testing.T, keyARN, region string) map[string]any {
	t.Helper()

	client := awskms.New(region, awscreds.Default())
	base := map[string]string{"billet": "sealed-dek/1", "deployment": strings.Repeat("d", 32),
		"domain": "workspace-secrets", "data_key": strings.Repeat("a", 32), "key": strings.Repeat("b", 32)}

	withOwner := func(n int) map[string]string {
		c := map[string]string{"owner": strings.Repeat("o", n)}
		for k, v := range base {
			c[k] = v
		}

		return c
	}

	found := map[string]any{}

	if _, _, err := client.GenerateDataKey(t.Context(), keyARN, withOwner(512)); err != nil {
		t.Errorf("a data key bound to a 512-byte owner: %v", err)
		found["owner_512"] = err.Error()
	} else {
		found["owner_512"] = "accepted"
	}

	for _, n := range []int{1024, 2048, 4096, 8192, 16384} {
		_, _, err := client.GenerateDataKey(t.Context(), keyARN, withOwner(n))
		if err == nil {
			found["largest_accepted_owner_bytes"] = n

			continue
		}

		// ONLY A REFUSAL OF THE SIZE IS A BOUNDARY: a denial, a throttle or a timeout
		// says nothing of it.
		code, _ := awsjson.CodeOf(err)
		if code != "ValidationException" {
			found["inconclusive_at_owner_bytes"] = n
			found["inconclusive_code"] = code

			break
		}

		found["first_refused_owner_bytes"] = n
		found["refused_code"] = code

		break
	}

	return found
}

func withOperator(t *testing.T, cfg *config.Config, do func(*alloc.Allocator)) {
	t.Helper()

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	do(a)
}

func writeLiveKMSReport(t *testing.T, report map[string]any) {
	t.Helper()

	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Errorf("render the report: %v", err)

		return
	}

	dir := os.Getenv("BILLET_LIVE_REPORT_DIR")
	if dir == "" {
		dir = t.TempDir()
	}

	path := filepath.Join(dir, "sealing-kms-"+time.Now().UTC().Format("20060102T150405")+".json")
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Errorf("write the report: %v", err)

		return
	}

	t.Logf("sealing KMS findings written to %s", path)
}
