package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/awskms"
	"github.com/junioryono/billet/internal/awssig"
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

// refuse makes KMS refuse the test's key from now on.
func (f *fakeKMS) refuse() {
	f.mu.Lock()
	f.unusable[kmsKeyARN] = true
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

	kms.refuse()

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"operator test", nil); !errors.Is(err, sealing.ErrKeyUnusable) {
		t.Fatalf("a KMS key that refuses: %v, want ErrKeyUnusable", err)
	}

	if keys, err := a.SealingKeys(t.Context()); err != nil || len(keys) != 0 {
		t.Fatalf("a refused KMS key was named: %+v, %v", keys, err)
	}

	delete(kms.unusable, kmsKeyARN)

	id, minted, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"operator test", nil)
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
		"operator test", nil); err != nil || minted || again != id {
		t.Errorf("a second init: %s, %v, %v; want %s, not minted", again, minted, err, id)
	}
}

// A VALUE SEALED UNDER A KEY IN KMS OPENS NOTHING ONCE KMS REFUSES THE KEY, in the
// same process at once: no data key is kept from an earlier open.
func TestAKeyInKMSOpensNothingOnceKMSRefusesIt(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"test", nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	open := sealThrough(t, a, cfg, "v")
	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	if got, err := open(ring); err != nil || got != "v" {
		t.Fatalf("before KMS refused the key: %q, %v", got, err)
	}

	kms.refuse()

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
		cfg.Server.IdentityDir, kmsKeyARN, "test", nil)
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
		"test", nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	report, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, nil)
	if err != nil || len(report.Keys) != 1 || !report.Keys[0].Remote || len(report.Missing()) != 0 {
		t.Fatalf("an unprobed report: %+v, %v; want the key remote and nothing missing", report, err)
	}

	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	if report.Keys[0].Held != nil {
		t.Errorf("a key KMS answers for was probed as %v", report.Keys[0].Held)
	}

	kms.refuse()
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
		"test", nil); err != nil {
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

// fakeKMSAPI is billet's KMS client as a test answers it: one data key, the plaintext
// it wraps as its ciphertext's suffix, a refusal the test can turn on, and every key
// ARN and encryption context it was handed, recorded and never judged.
type fakeKMSAPI struct {
	mu       sync.Mutex
	decrypts int
	refuse   error
	handed   []kmsCall
}

type kmsCall struct {
	op, arn string
	context map[string]string
}

func (f *fakeKMSAPI) record(op, arn string, encryptionContext map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.handed = append(f.handed, kmsCall{op: op, arn: arn, context: maps.Clone(encryptionContext)})

	if op == "Decrypt" {
		f.decrypts++
	}

	return f.refuse
}

func (f *fakeKMSAPI) GenerateDataKey(_ context.Context, arn string, encryptionContext map[string]string) (
	awskms.Plaintext, []byte, error,
) {
	if err := f.record("GenerateDataKey", arn, encryptionContext); err != nil {
		return awskms.Plaintext{}, nil, err
	}

	dek := bytes.Repeat([]byte{0x5a}, awskms.DataKeyLen)

	return awskms.NewPlaintext(dek), append([]byte("blob:"), dek...), nil
}

func (f *fakeKMSAPI) Encrypt(_ context.Context, arn string, p awskms.Plaintext, encryptionContext map[string]string) (
	[]byte, error,
) {
	if err := f.record("Encrypt", arn, encryptionContext); err != nil {
		return nil, err
	}

	return append([]byte("blob:"), p.Reveal()...), nil
}

func (f *fakeKMSAPI) Decrypt(_ context.Context, arn string, blob []byte, encryptionContext map[string]string) (
	awskms.Plaintext, error,
) {
	if err := f.record("Decrypt", arn, encryptionContext); err != nil {
		return awskms.Plaintext{}, err
	}

	return awskms.NewPlaintext(bytes.TrimPrefix(blob, []byte("blob:"))), nil
}

// THE KMS SERVICE SAYS KMS'S ANSWERS IN SEALING'S WORDS, opens nothing it cannot
// decode, hands KMS the key's ARN and the whole binding on every call through the
// region's own client, and asks KMS for every unwrap: once KMS refuses, the next
// unwrap fails.
func TestTheKMSServiceAsksKMSEveryTimeAndSaysItsAnswers(t *testing.T) {
	t.Parallel()

	api := &fakeKMSAPI{}

	var regions []string

	service := &kmsService{clientFor: func(region string) kmsAPI {
		regions = append(regions, region)

		return api
	}, clients: &kmsClients{byRegion: map[string]kmsAPI{}}}
	binding := map[string]string{"billet": "sealed-dek/1", "owner": "repository:1"}

	dek, wrapped, err := service.NewDataKey(t.Context(), kmsKeyARN, binding)
	if err != nil {
		t.Fatalf("NewDataKey: %v", err)
	}

	if _, err := service.Wrap(t.Context(), kmsKeyARN, dek, binding); err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	for range 2 {
		got, err := service.Unwrap(t.Context(), kmsKeyARN, wrapped, binding)
		if err != nil || !bytes.Equal(got.Reveal(), dek.Reveal()) {
			t.Fatalf("Unwrap: %v", err)
		}
	}

	if api.decrypts != 2 {
		t.Errorf("two unwraps asked KMS %d times, want twice: no data key is kept", api.decrypts)
	}

	if !slices.Equal(regions, []string{"us-west-2"}) {
		t.Errorf("the service made clients for %v, want one, for the key's region", regions)
	}

	for _, c := range api.handed {
		if c.arn != kmsKeyARN || !maps.Equal(c.context, binding) {
			t.Errorf("%s was handed key %q and context %v, want %q and %v", c.op, c.arn, c.context, kmsKeyARN,
				binding)
		}
	}

	if _, err := service.Unwrap(t.Context(), kmsKeyARN, "not base64!", binding); !errors.Is(err,
		sealing.ErrWrongKey) || api.decrypts != 2 {
		t.Errorf("a wrapping that is not base64: %v (KMS asked %d times), want ErrWrongKey and no call", err,
			api.decrypts)
	}

	calls := map[string]func() error{
		"NewDataKey": func() error { _, _, err := service.NewDataKey(t.Context(), kmsKeyARN, binding); return err },
		"Wrap":       func() error { _, err := service.Wrap(t.Context(), kmsKeyARN, dek, binding); return err },
		"Unwrap":     func() error { _, err := service.Unwrap(t.Context(), kmsKeyARN, wrapped, binding); return err },
	}

	for cause, want := range map[error]error{
		fmt.Errorf("%w: InvalidCiphertextException", awskms.ErrWrongCiphertext): sealing.ErrWrongKey,
		fmt.Errorf("%w: KMSInvalidStateException", awskms.ErrKeyUnusable):       sealing.ErrKeyUnusable,
		errors.New("awskms: Decrypt: AccessDeniedException"):                    nil,
	} {
		api.refuse = cause

		for name, call := range calls {
			err := call()

			switch {
			case want != nil && !errors.Is(err, want):
				t.Errorf("%s, KMS answering %v: %v, want %v", name, cause, err, want)
			case want == nil && (err == nil || errors.Is(err, sealing.ErrWrongKey) ||
				errors.Is(err, sealing.ErrKeyUnusable)):
				t.Errorf("%s, KMS answering %v: %v, want neither a wrong key nor an unusable one", name, cause, err)
			}
		}
	}
}

// serviceKMS stands a sealing.KeyService in for KMS for one test.
func serviceKMS(t *testing.T, service sealing.KeyService) {
	t.Helper()

	old := kmsKeyService
	kmsKeyService = func() sealing.KeyService { return service }

	t.Cleanup(func() { kmsKeyService = old })
}

// swappingKMS answers a probe's data key with another one when it is opened again.
type swappingKMS struct{ *fakeKMS }

func (s swappingKMS) Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (sealing.Key, error) {
	return sealing.NewKey()
}

// A KEY IN KMS THAT OPENS ANOTHER DATA KEY THAN IT MADE IS NEVER NAMED, and a rotation
// to a key KMS refuses names nothing, even with no data key to re-wrap.
func TestAKMSKeyIsNamedOnlyWhenItOpensWhatItMade(t *testing.T) {
	a, cfg := sealingLedger(t)

	serviceKMS(t, swappingKMS{&fakeKMS{wrapped: map[string]kmsWrapping{}, unusable: map[string]bool{}}})

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN,
		"test", nil); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("a key that opens another data key: %v, want ErrWrongKey", err)
	}

	if keys, err := a.SealingKeys(t.Context()); err != nil || len(keys) != 0 {
		t.Fatalf("the refused key was named: %+v, %v", keys, err)
	}

	kms := withFakeKMS(t)

	// THE CURRENT KEY IS A FILE THIS RUN MADE, so the refusal below can only be the
	// destination's.
	if _, minted, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment,
		"test"); err != nil || !minted {
		t.Fatalf("MintSealingKey: minted %v, %v", minted, err)
	}

	kms.refuse()

	before, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	if _, _, err := RotateToKMSSealingKey(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		cfg.Server.IdentityDir, kmsKeyARN, "test", nil); !errors.Is(err, sealing.ErrKeyUnusable) ||
		errors.Is(err, ErrSealingKeyNotHeld) {
		t.Errorf("a rotation to a key KMS refuses: %v, want the destination's ErrKeyUnusable", err)
	}

	if after, err := a.SealingKeys(t.Context()); err != nil || len(after) != len(before) {
		t.Errorf("the refused rotation named a key: %+v, %v", after, err)
	}
}

// failingKMS is KMS answering every call with something that is neither refusal.
type failingKMS struct{ err error }

func (f failingKMS) NewDataKey(context.Context, string, map[string]string) (sealing.Key, string, error) {
	return sealing.Key{}, "", f.err
}

func (f failingKMS) Wrap(context.Context, string, sealing.Key, map[string]string) (string, error) {
	return "", f.err
}

func (f failingKMS) Unwrap(context.Context, string, string, map[string]string) (sealing.Key, error) {
	return sealing.Key{}, f.err
}

// A PROBE THAT COULD NOT TELL IS NEVER A KEY NOT HELD: a denied or throttled KMS says
// nothing of the key, and the current key's probe says so.
func TestAProbeThatCouldNotTellIsNotARefusal(t *testing.T) {
	withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	throttled := errors.New("ThrottlingException")
	serviceKMS(t, failingKMS{err: throttled})

	_, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test", nil)
	if !errors.Is(err, throttled) || errors.Is(err, ErrSealingKeyNotHeld) ||
		!strings.Contains(err.Error(), "could not tell whether key") {
		t.Errorf("a current key KMS could not be asked about: %v, want could not tell, never not held", err)
	}
}

// UNDER THE STORE IDENTITY BACKEND A KEY FILE IS NEVER READ: a mint or a rotation that
// would prove one is refused before anything is read or named, and a report says each
// refused without listing a key directory.
func TestAKeyFileIsNeverReadWhereKeyFilesAreRefused(t *testing.T) {
	withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	before, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		ErrSealingKeysNotHere); !errors.Is(err, ErrSealingKeysNotHere) || !errors.Is(err, ErrSealingKeyNotHeld) {
		t.Errorf("answering a current key file where key files are refused: %v", err)
	}

	if _, _, err := RotateToKMSSealingKey(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		cfg.Server.IdentityDir, kmsKeyARN, "test", ErrSealingKeysNotHere); !errors.Is(err, ErrSealingKeysNotHere) {
		t.Errorf("rotating away from a key file where key files are refused: %v", err)
	}

	if after, err := a.SealingKeys(t.Context()); err != nil || len(after) != len(before) ||
		after[0].State != alloc.SealingKeyCurrent {
		t.Errorf("a refused rotation changed the registry: %+v, %v", after, err)
	}

	// THE KEY DIRECTORY CANNOT EVEN BE LISTED: a report that read it would say so.
	dir := sealing.Dir(cfg.Server.IdentityDir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	report, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, ErrSealingKeysNotHere)
	if err != nil || len(report.Keys) != 1 || report.Keys[0].Held != ErrSealingKeysNotHere { //nolint:errorlint // the refusal itself, unwrapped, proves no file was read
		t.Errorf("a report where key files are refused: %+v, %v", report, err)
	}

	if _, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, nil); err == nil {
		t.Error("the same report where key files are kept listed nothing: the test proves nothing")
	}
}

// A REPORT SAYS WHETHER IT ASKED: a key in KMS not yet probed is neither usable nor
// missing until a probe answers.
func TestAReportSaysWhatItAsked(t *testing.T) {
	withFakeKMS(t)
	a, cfg := sealingLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	if _, _, err := RotateToKMSSealingKey(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		cfg.Server.IdentityDir, kmsKeyARN, "test", nil); err != nil {
		t.Fatalf("RotateToKMSSealingKey: %v", err)
	}

	report, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, nil)
	if err != nil || len(report.Keys) != 2 {
		t.Fatalf("ReadSealingKeys: %+v, %v", report, err)
	}

	if remote := report.Keys[1]; !remote.Remote || remote.Probed {
		t.Errorf("an unprobed key in KMS: %+v, want remote and not probed", remote)
	}

	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	if remote := report.Keys[1]; !remote.Probed || remote.Held != nil {
		t.Errorf("a probed key in KMS that answers: %+v", remote)
	}

	serviceKMS(t, failingKMS{err: errors.New("AccessDeniedException")})
	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	if remote := report.Keys[1]; remote.Held == nil || ProvedUnusable(remote.Held) {
		t.Errorf("a key KMS could not be asked about: %v, want could not tell, never proved unusable", remote.Held)
	}
}

// A KEY HELD WHERE BILLET HOLDS NONE IS REFUSED, never read as a file and never left out
// of a backup's keys.
func TestAKeyHeldWhereBilletHoldsNoneIsRefused(t *testing.T) {
	withFakeKMS(t)

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state,
			created_by, created_at, retired_at) VALUES ('cccccccccccccccccccccccccccccccc', 'vault', 'secret/x', '',
			'current', 'test', '2026-12-01T00:00:00Z', '')`)

		return err
	}); err != nil {
		t.Fatalf("seed a key held elsewhere: %v", err)
	}

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}

	if _, err := DataKeyFor(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a),
		sealing.DomainWorkspaceSecrets, "repository:1"); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("a data key under a key held elsewhere: %v, want ErrUnknownProvider", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment,
		"test"); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("minting past a current key held elsewhere: %v, want ErrUnknownProvider", err)
	}

	if _, _, _, err := ArchiveSealingKeys(keys, cfg.Server.IdentityDir, kmsDeployment, t.TempDir(),
		time.Now()); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("archiving the keys of a registry naming a key held elsewhere: %v, want ErrUnknownProvider", err)
	}

	if _, err := LocalSealingKeys(keys); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("the key files of a registry naming a key held elsewhere: %v, want ErrUnknownProvider", err)
	}

	if report, err := CompareSealingKeys(keys, cfg.Server.IdentityDir, kmsDeployment, nil); err != nil ||
		len(report.Keys) != 1 || !errors.Is(report.Keys[0].Held, ErrUnknownProvider) {
		t.Errorf("a report of a key held elsewhere: %+v, %v", report, err)
	}
}

// THE KMS SERVICE RENDERS AS ITS NAME, value and pointer alike, under every verb, and
// the client it made renders no credential either: it is built from a credential
// source that would print its secret.
func TestTheKMSServiceRendersNoCredential(t *testing.T) {
	t.Parallel()

	const secret, token = "kms-service-secret-marker", "kms-service-token-marker"

	service := newKMSService(plainCreds{secret: secret, token: token})

	made, err := service.client(kmsKeyARN)
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%t", "%d", "%q"} {
		for name, v := range map[string]any{"service": service, "value": *service} {
			if got := fmt.Sprintf(verb, v); got != kmsServiceName {
				t.Errorf("%s under %s renders %q, want %q", name, verb, got, kmsServiceName)
			}
		}

		if got := fmt.Sprintf(verb, made); strings.Contains(got, secret) || strings.Contains(got, token) {
			t.Errorf("the client the service made, under %s, renders the credential: %s", verb, got)
		}
	}

	if b, err := json.Marshal(service); err != nil || string(b) != `"`+kmsServiceName+`"` {
		t.Errorf("the service marshals to %s, %v", b, err)
	}
}

// plainCreds is a credential source with no redaction of its own.
type plainCreds struct{ secret, token string }

func (p plainCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: p.secret, SessionToken: p.token}, nil
}

// A RETIRED KEY A DATA KEY STILL NAMES IS WAITED ON: a backup requires its file and a
// report counts it blocking, while a previous key that wraps nothing blocks nothing.
func TestARetiredKeyADataKeyStillNamesIsWaitedOn(t *testing.T) {
	t.Parallel()

	const id = "cccccccccccccccccccccccccccccccc"

	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	retired := alloc.SealingKey{ID: id, Provider: alloc.SealingLocal,
		Fingerprint: sealing.Fingerprint(kmsDeployment, id, k), State: alloc.SealingKeyRetired, Wraps: 1,
		UseKnown: true}

	if _, _, missing, err := ArchiveSealingKeys([]alloc.SealingKey{retired}, t.TempDir(), kmsDeployment, t.TempDir(),
		time.Now()); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a key archive without a retired key a data key still names: missing %v, %v; want ErrKeyAbsent",
			missing, err)
	}

	unused := retired
	unused.Wraps = 0

	// NOTED, NEVER REQUIRED, and nothing left to archive is no failure.
	if path, _, missing, err := ArchiveSealingKeys([]alloc.SealingKey{unused}, t.TempDir(), kmsDeployment,
		t.TempDir(), time.Now()); err != nil || path != "" || !slices.Equal(missing, []string{id}) {
		t.Errorf("a retired key that wraps nothing and has no file: %q, missing %v, %v; want it noted", path,
			missing, err)
	}

	// A CURRENT KEY IS REQUIRED THOUGH IT WRAPS NOTHING YET: the next value is sealed
	// under it.
	fresh := unused
	fresh.State = alloc.SealingKeyCurrent

	if _, _, _, err := ArchiveSealingKeys([]alloc.SealingKey{fresh}, t.TempDir(), kmsDeployment, t.TempDir(),
		time.Now()); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a key archive without the current key, which wraps nothing yet: %v, want ErrKeyAbsent", err)
	}

	report := SealingKeysReport{Keys: []SealingKeyFile{
		{Key: retired, Held: sealing.ErrKeyAbsent},
		{Key: alloc.SealingKey{ID: "d", State: alloc.SealingKeyPrevious, UseKnown: true}, Held: sealing.ErrKeyAbsent},
	}}

	if blocking := report.Blocking(); len(blocking) != 1 || blocking[0].Key.ID != retired.ID {
		t.Errorf("blocking %+v, want only the retired key a data key names", blocking)
	}

	// A KEY WHOSE USE WAS NOT READ IS WAITED ON: its zero value refuses.
	unread := alloc.SealingKey{ID: id, State: alloc.SealingKeyRetired}
	if !WaitedOn(unread) {
		t.Error("a retired key whose use was not read is passed over")
	}

	if blocking := (SealingKeysReport{Keys: []SealingKeyFile{{Key: unread, Held: sealing.ErrKeyAbsent}}}).Blocking(); len(blocking) != 1 {
		t.Errorf("a missing retired key whose use was not read blocks nothing: %+v", blocking)
	}
}

// racingKMS names another first key in KMS while this run's probe is answered: the
// race a first key's registration can lose.
type racingKMS struct {
	*fakeKMS

	once func()
}

func (r racingKMS) NewDataKey(ctx context.Context, ref string, binding map[string]string) (sealing.Key, string,
	error,
) {
	if r.once != nil {
		r.once()
	}

	return r.fakeKMS.NewDataKey(ctx, ref, binding)
}

// A FIRST KEY IN KMS THAT LOSES ITS RACE ANSWERS THE WINNER, proved usable here, as
// a first key file's does.
func TestAFirstKMSKeyThatLosesItsRaceAnswersTheWinner(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	winner, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	var once sync.Once

	serviceKMS(t, racingKMS{fakeKMS: kms, once: func() {
		once.Do(func() {
			if err := a.RegisterKMSSealingKey(t.Context(), winner, kmsKeyARN, "another run"); err != nil {
				t.Errorf("stage the winner: %v", err)
			}
		})
	}})

	id, minted, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil)
	if err != nil || minted || id != winner {
		t.Errorf("a first key in KMS that lost its race: %s, minted %v, %v; want the winner %s", id, minted, err,
			winner)
	}
}

// A WINNER THIS HOST CANNOT USE IS SAID, never answered as made.
func TestAFirstKMSKeyThatLosesToAnUnusableWinnerSaysSo(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg := sealingLedger(t)

	winner, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	const winnersKey = "arn:aws:kms:us-west-2:000000000000:key/ffffffff-12ab-34cd-56ef-1234567890ab"

	kms.unusable[winnersKey] = true

	var once sync.Once

	serviceKMS(t, racingKMS{fakeKMS: kms, once: func() {
		once.Do(func() {
			if err := a.RegisterKMSSealingKey(t.Context(), winner, winnersKey, "another run"); err != nil {
				t.Errorf("stage the winner: %v", err)
			}
		})
	}})

	id, minted, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil)
	if id != winner || minted || !errors.Is(err, sealing.ErrKeyUnusable) || !errors.Is(err, ErrSealingKeyNotHeld) {
		t.Errorf("a race lost to a key KMS refuses: %s, minted %v, %v; want the winner and its refusal", id, minted,
			err)
	}
}

// A REPORT CARRIES THE IDS DATA KEYS NAME AND THE REGISTRY DOES NOT.
func TestAReportCarriesDanglingIDs(t *testing.T) {
	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped,
			created_at) VALUES ('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:9',
			'ffffffffffffffffffffffffffffffff', 'x', '2026-12-01T00:00:00Z')`)

		return err
	}); err != nil {
		t.Fatalf("stage a data key under an unregistered key: %v", err)
	}

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}

	report, err := ReadSealingKeys(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, nil)
	if err != nil || !slices.Equal(report.Dangling, []string{"ffffffffffffffffffffffffffffffff"}) {
		t.Errorf("ReadSealingKeys: dangling %v, %v", report.Dangling, err)
	}
}

// A KEY IN KMS NO VALUE WAITS ON IS NEVER ASKED (#1060): a key retired once it wraps
// nothing is left out of the control plane's grant, and its retirement told the operator
// it may be destroyed, so asking it would report a key nobody needs as could-not-tell, or
// as refused. Every key values wait on is asked: the current one though it wraps nothing
// yet, a retired one a data key still names, and one whose use was not read.
func TestAProbeAsksOnlyTheKeysInKMSValuesWaitOn(t *testing.T) {
	f := withFakeKMS(t)

	idle := strings.Replace(kmsKeyARN, "1234abcd", "dddddddd", 1)
	f.unusable[idle] = true

	keys := []alloc.SealingKey{
		{ID: strings.Repeat("a", 32), Provider: alloc.SealingAWSKMS, Ref: kmsKeyARN, State: alloc.SealingKeyCurrent,
			UseKnown: true},
		{ID: strings.Repeat("b", 32), Provider: alloc.SealingAWSKMS, Ref: idle, State: alloc.SealingKeyRetired,
			UseKnown: true},
		{ID: strings.Repeat("c", 32), Provider: alloc.SealingAWSKMS, Ref: kmsKeyARN, State: alloc.SealingKeyRetired,
			Wraps: 1, UseKnown: true},
		{ID: strings.Repeat("e", 32), Provider: alloc.SealingAWSKMS, Ref: kmsKeyARN, State: alloc.SealingKeyRetired},
	}

	report := SealingKeysReport{}
	for _, k := range keys {
		report.Keys = append(report.Keys, SealingKeyFile{Key: k, Remote: true})
	}

	ProbeRemoteSealingKeys(t.Context(), kmsDeployment, &report)

	for _, k := range report.Keys {
		waited := k.Key.ID != strings.Repeat("b", 32)

		switch {
		case waited && (!k.Probed || k.Held != nil):
			t.Errorf("key %s (%s, wraps %d, use read %v) values wait on: probed %v, %v", k.Key.ID, k.Key.State,
				k.Key.Wraps, k.Key.UseKnown, k.Probed, k.Held)
		case !waited && (k.Probed || k.Held != nil):
			t.Errorf("a retired key that wraps nothing was asked: probed %v, %v", k.Probed, k.Held)
		}
	}

	if missing := report.Missing(); len(missing) != 0 {
		t.Errorf("a key nobody needs is reported missing: %+v", missing)
	}
}
