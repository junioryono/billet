package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

const (
	kmsDeployment = "0123456789abcdef0123456789abcdef"
	kmsKeyARN     = "arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"
)

// fakeKMS is a key-management service that, like KMS, opens a wrapping only under the
// key and for exactly the binding it was made for, and refuses a key marked unusable.
type fakeKMS struct {
	mu       sync.Mutex
	wrapped  map[string]kmsWrapping
	unusable map[string]bool
	calls    int
}

type kmsWrapping struct {
	ref     string
	dek     sealing.Key
	binding map[string]string
}

func (f *fakeKMS) refused(ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++

	if f.unusable[ref] {
		return fmt.Errorf("%w: KMSInvalidStateException", sealing.ErrKeyUnusable)
	}

	return nil
}

func (f *fakeKMS) store(ref string, dek sealing.Key, binding map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	token := "kms-" + strconv.Itoa(len(f.wrapped))
	f.wrapped[token] = kmsWrapping{ref: ref, dek: dek, binding: maps.Clone(binding)}

	return token
}

func (f *fakeKMS) NewDataKey(_ context.Context, ref string, binding map[string]string) (sealing.Key, string, error) {
	if err := f.refused(ref); err != nil {
		return sealing.Key{}, "", err
	}

	dek, err := sealing.NewKey()
	if err != nil {
		return sealing.Key{}, "", err
	}

	return dek, f.store(ref, dek, binding), nil
}

func (f *fakeKMS) Wrap(_ context.Context, ref string, dek sealing.Key, binding map[string]string) (string, error) {
	if err := f.refused(ref); err != nil {
		return "", err
	}

	return f.store(ref, dek, binding), nil
}

func (f *fakeKMS) Unwrap(_ context.Context, ref, wrapped string, binding map[string]string) (sealing.Key, error) {
	if err := f.refused(ref); err != nil {
		return sealing.Key{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	w, ok := f.wrapped[wrapped]
	if !ok || w.ref != ref || !maps.Equal(w.binding, binding) {
		return sealing.Key{}, sealing.ErrWrongKey
	}

	return w.dek, nil
}

func (f *fakeKMS) refuse(ref string) {
	f.mu.Lock()
	f.unusable[ref] = true
	f.mu.Unlock()
}

// withFakeKMS stands a fake in for AWS KMS for one test, which is therefore never
// parallel.
func withFakeKMS(t *testing.T) *fakeKMS {
	t.Helper()

	f := &fakeKMS{wrapped: map[string]kmsWrapping{}, unusable: map[string]bool{}}
	old := kmsKeyService
	kmsKeyService = func() sealing.KeyService { return f }

	t.Cleanup(func() { kmsKeyService = old })

	return f
}

// sealingLedger is a ledger, its allocator and a control plane's config over a fresh
// identity directory.
func sealingLedger(t *testing.T) (*alloc.Allocator, *config.Config) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return a, &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
}

var kmsPlace = sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: "repository:7777",
	Fields: []sealing.Field{{Name: "name", Value: "API_KEY"}}}

// sealThrough seals value for the owner through the deployment's ring and answers what
// opens it again through the ring asked then.
func sealThrough(t *testing.T, a *alloc.Allocator, cfg *config.Config, value string) func(sealing.Ring) (string,
	error,
) {
	t.Helper()

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	dk, err := DataKeyFor(t.Context(), a, ring, kmsPlace.Domain, kmsPlace.Owner)
	if err != nil {
		t.Fatalf("DataKeyFor: %v", err)
	}

	p := kmsPlace
	p.DataKeyID = dk.ID

	sealed, err := ring.SealValue(t.Context(), dataKeyPlace(dk), dk.Wrapped, p, sealing.NewValue([]byte(value)))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	return func(r sealing.Ring) (string, error) {
		now, err := a.ExistingDataKey(t.Context(), string(kmsPlace.Domain), kmsPlace.Owner)
		if err != nil {
			return "", err
		}

		v, err := r.OpenValue(t.Context(), dataKeyPlace(now), now.Wrapped, p, sealed)

		return string(v.Reveal()), err
	}
}

// A KEY HELD IN KMS IS NAMED ONLY ONCE IT ANSWERS, and then seals and opens through
// KMS, binding each data key's place.
func TestAKeyHeldInKMSIsNamedOnlyOnceItAnswers(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	kms.refuse(kmsKeyARN)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"operator test"); !errors.Is(err, sealing.ErrKeyUnusable) {
		t.Fatalf("a KMS key that refuses: %v, want ErrKeyUnusable", err)
	}

	if keys, err := a.SealingKeys(t.Context()); err != nil || len(keys) != 0 {
		t.Fatalf("a refused KMS key was named: %+v, %v", keys, err)
	}

	delete(kms.unusable, kmsKeyARN)

	id, minted, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"operator test")
	if err != nil || !minted {
		t.Fatalf("MintKMSSealingKey = %s, %v, %v", id, minted, err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].Provider != alloc.SealingAWSKMS || keys[0].Ref != kmsKeyARN {
		t.Fatalf("the registry holds %+v, %v", keys, err)
	}

	open := sealThrough(t, a, cfg, "v")

	if got, err := open(SealingRing(t.Context(), cfg, kmsDeployment, a)); err != nil || got != "v" {
		t.Errorf("a value sealed under a key in KMS opened as %q, %v", got, err)
	}

	// THE FIRST KEY IS NOT MADE AGAIN: a second init answers the current one.
	if again, minted, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"operator test"); err != nil || minted || again != id {
		t.Errorf("a second init: %s, %v, %v; want %s, not minted", again, minted, err, id)
	}
}

// A VALUE SEALED UNDER A KEY IN KMS OPENS NOTHING ONCE KMS REFUSES THE KEY, in the
// same process at once: no data key is kept from an earlier open.
func TestAKeyInKMSOpensNothingOnceKMSRefusesIt(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"test"); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	open := sealThrough(t, a, cfg, "v")
	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	if got, err := open(ring); err != nil || got != "v" {
		t.Fatalf("before KMS refused the key: %q, %v", got, err)
	}

	kms.refuse(kmsKeyARN)

	if got, err := open(ring); !errors.Is(err, sealing.ErrKeyUnusable) {
		t.Errorf("after KMS refused the key, the same ring opened %q, %v; want ErrKeyUnusable", got, err)
	}
}

// A ROTATION MOVES EVERY DATA KEY FROM A FILE INTO KMS AND BACK OUT, and the values
// sealed before open after each; a key in KMS retired moves no file.
func TestARotationMovesDataKeysIntoAndOutOfKMS(t *testing.T) {
	withFakeKMS(t)
	a, cfg := sealingLedger(t)

	first, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test")
	if err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	open := sealThrough(t, a, cfg, "kept")

	inKMS, n, err := RotateToKMSSealingKey(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		cfg.Server.IdentityDir, kmsKeyARN, "test")
	if err != nil || n != 1 {
		t.Fatalf("RotateToKMSSealingKey = %s, %d, %v", inKMS, n, err)
	}

	if got, err := open(SealingRing(t.Context(), cfg, kmsDeployment, a)); err != nil || got != "kept" {
		t.Errorf("after the rotation into KMS: %q, %v", got, err)
	}

	// THE KEY FILE IT REPLACED WRAPS NOTHING NOW, and retires aside as before.
	if moved, err := RetireSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, first,
		"test"); err != nil || !moved {
		t.Errorf("retiring the replaced key file: moved %v, %v", moved, err)
	}

	back, _, _, err := RotateSealingKey(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		cfg.Server.IdentityDir, "test")
	if err != nil {
		t.Fatalf("RotateSealingKey out of KMS: %v", err)
	}

	if got, err := open(SealingRing(t.Context(), cfg, kmsDeployment, a)); err != nil || got != "kept" {
		t.Errorf("after the rotation out of KMS to %s: %q, %v", back, got, err)
	}

	// A KEY IN KMS RETIRED IS THE LEDGER'S PROOF ALONE: no file moves.
	if moved, err := RetireSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, inKMS,
		"test"); err != nil || moved {
		t.Errorf("retiring the key in KMS: moved %v, %v; want retired and nothing moved", moved, err)
	}
}

// A KEY IN KMS IS REPORTED BY A PROBE, never as a missing file, and archived nowhere.
func TestAKeyInKMSIsReportedByAProbeAndArchivedNowhere(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"test"); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	report, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment)
	if err != nil || len(report.Keys) != 1 || !report.Keys[0].Remote || len(report.Missing()) != 0 {
		t.Fatalf("an unprobed report: %+v, %v; want the key remote and nothing missing", report, err)
	}

	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	if report.Keys[0].Held != nil {
		t.Errorf("a key KMS answers for was probed as %v", report.Keys[0].Held)
	}

	kms.refuse(kmsKeyARN)
	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	if blocking := report.Blocking(); len(blocking) != 1 || !errors.Is(blocking[0].Held, sealing.ErrKeyUnusable) {
		t.Errorf("a key KMS refuses: blocking %+v; want it, unusable", blocking)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	if path, wrote, _, err := ArchiveSealingKeys(keys, cfg.Server.IdentityDir, kmsDeployment, t.TempDir(),
		time.Now()); err != nil || path != "" || wrote {
		t.Errorf("a registry of keys in KMS archived %q (%v), %v; want nothing", path, wrote, err)
	}
}

// UNDER THE STORE IDENTITY BACKEND A KEY IN KMS STILL SEALS AND OPENS: only key files
// are refused there.
func TestAKeyInKMSServesUnderTheStoreIdentityBackend(t *testing.T) {
	withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"test"); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	open := sealThrough(t, a, cfg, "v")

	stored := *cfg
	server := *cfg.Server
	server.Identity = &config.IdentityConfig{Backend: config.IdentitySSM}
	stored.Server = &server

	if got, err := open(SealingRing(t.Context(), &stored, kmsDeployment, a)); err != nil || got != "v" {
		t.Errorf("a key in KMS under the store identity backend opened %q, %v", got, err)
	}
}
