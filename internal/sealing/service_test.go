package sealing_test

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
)

// fakeService is a key-management service that, like KMS, opens a wrapping only under
// the key and for exactly the binding it was made for, and records every binding it is
// handed.
type fakeService struct {
	mu       sync.Mutex
	wrapped  map[string]serviceWrapping
	bindings []map[string]string
	refuse   error
}

type serviceWrapping struct {
	ref     string
	dek     sealing.Key
	binding map[string]string
}

func newService() *fakeService { return &fakeService{wrapped: map[string]serviceWrapping{}} }

func (f *fakeService) store(ref string, dek sealing.Key, binding map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.bindings = append(f.bindings, maps.Clone(binding))
	token := "wrapped-" + strconv.Itoa(len(f.wrapped))
	f.wrapped[token] = serviceWrapping{ref: ref, dek: dek, binding: maps.Clone(binding)}

	return token
}

func (f *fakeService) NewDataKey(_ context.Context, ref string, binding map[string]string) (sealing.Key, string,
	error,
) {
	if f.refuse != nil {
		return sealing.Key{}, "", f.refuse
	}

	dek, err := sealing.NewKey()
	if err != nil {
		return sealing.Key{}, "", err
	}

	return dek, f.store(ref, dek, binding), nil
}

func (f *fakeService) Wrap(_ context.Context, ref string, dek sealing.Key, binding map[string]string) (string,
	error,
) {
	if f.refuse != nil {
		return "", f.refuse
	}

	return f.store(ref, dek, binding), nil
}

func (f *fakeService) Unwrap(_ context.Context, ref, wrapped string, binding map[string]string) (sealing.Key, error) {
	if f.refuse != nil {
		return sealing.Key{}, f.refuse
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.bindings = append(f.bindings, maps.Clone(binding))

	w, ok := f.wrapped[wrapped]
	if !ok || w.ref != ref || !maps.Equal(w.binding, binding) {
		return sealing.Key{}, sealing.ErrWrongKey
	}

	return w.dek, nil
}

const remoteRef = "arn:aws:kms:us-west-2:000000000000:key/remote"

// remoteRing is a ring over dir whose key remoteID is held in service, and every other
// key in a file the ledger fingerprinted, with how many times its locator was asked.
func remoteRing(dir, remoteID string, local map[string]sealing.Key, service sealing.KeyService) (sealing.Ring,
	*int,
) {
	asked := 0
	ring := sealing.NewRing(filepath.Dir(dir), deployment, recorded(local)).WithService(service,
		func(id string) (string, bool, error) {
			asked++

			if id == remoteID {
				return remoteRef, true, nil
			}

			return "", false, nil
		})

	return ring, &asked
}

// A KEY HELD IN A SERVICE WRAPS, SEALS AND OPENS THROUGH IT, binding the data key's
// whole place, and a value moved to another place does not open.
func TestAKeyHeldInAServiceSealsThroughIt(t *testing.T) {
	t.Parallel()

	service := newService()
	remoteID := "cccccccccccccccccccccccccccccccc"
	ring, asked := remoteRing(sealing.Dir(t.TempDir()), remoteID, nil, service)
	dk := dataKeyOf(remoteID)

	wrapped, err := ring.WrapNewDataKey(t.Context(), dk)
	if err != nil {
		t.Fatalf("WrapNewDataKey: %v", err)
	}

	want := map[string]string{
		"billet": "sealed-dek/1", "deployment": deployment, "domain": string(dk.Domain), "owner": dk.Owner,
		"data_key": dk.DataKeyID, "key": remoteID,
	}

	if !maps.Equal(service.bindings[0], want) {
		t.Errorf("the service was handed %v, want %v", service.bindings[0], want)
	}

	sealed, err := ring.SealValue(t.Context(), dk, wrapped, place, sealing.NewValue([]byte("v")))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	if got, err := ring.OpenValue(t.Context(), dk, wrapped, place, sealed); err != nil || string(got.Reveal()) != "v" {
		t.Fatalf("OpenValue = %q, %v", got.Reveal(), err)
	}

	// EVERY FIELD OF THE PLACE IS BOUND BY THE SERVICE: a data key re-wrapped as though
	// it were another owner's, domain's or id's is refused by the service itself, which
	// a re-wrap asks with no value's binding in the way.
	for name, moved := range map[string]func(sealing.DataKeyPlace) sealing.DataKeyPlace{
		"another owner":  func(p sealing.DataKeyPlace) sealing.DataKeyPlace { p.Owner = "repository:43"; return p },
		"another domain": func(p sealing.DataKeyPlace) sealing.DataKeyPlace { p.Domain = sealing.DomainBrowserContexts; return p },
		"another id": func(p sealing.DataKeyPlace) sealing.DataKeyPlace {
			p.DataKeyID = "dddddddddddddddddddddddddddddddd"
			return p
		},
	} {
		if _, err := ring.RewrapDataKey(t.Context(), moved(dk), wrapped, remoteID); !errors.Is(err,
			sealing.ErrWrongKey) {
			t.Errorf("%s: %v, want the service's ErrWrongKey", name, err)
		}
	}

	// WHERE A KEY IS HELD IS ASKED ONCE: it never changes.
	if *asked != 1 {
		t.Errorf("the locator was asked %d times for one key, want once", *asked)
	}
}

// A ROTATION MOVES A DATA KEY BETWEEN A FILE AND A SERVICE, either way, and what was
// sealed opens after it.
func TestARotationMovesADataKeyBetweenAFileAndAService(t *testing.T) {
	t.Parallel()

	dir, localID, k := installed(t)
	service := newService()
	remoteID := "cccccccccccccccccccccccccccccccc"
	ring, _ := remoteRing(dir, remoteID, map[string]sealing.Key{localID: k}, service)

	wrapped, err := ring.WrapNewDataKey(t.Context(), dataKeyOf(localID))
	if err != nil {
		t.Fatalf("WrapNewDataKey: %v", err)
	}

	sealed, err := ring.SealValue(t.Context(), dataKeyOf(localID), wrapped, place, sealing.NewValue([]byte("kept")))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	toRemote, err := ring.RewrapDataKey(t.Context(), dataKeyOf(localID), wrapped, remoteID)
	if err != nil {
		t.Fatalf("re-wrap into the service: %v", err)
	}

	if got, err := ring.OpenValue(t.Context(), dataKeyOf(remoteID), toRemote, place, sealed); err != nil ||
		string(got.Reveal()) != "kept" {
		t.Errorf("after the rotation into the service: %q, %v", got.Reveal(), err)
	}

	back, err := ring.RewrapDataKey(t.Context(), dataKeyOf(remoteID), toRemote, localID)
	if err != nil {
		t.Fatalf("re-wrap out of the service: %v", err)
	}

	if got, err := ring.OpenValue(t.Context(), dataKeyOf(localID), back, place, sealed); err != nil ||
		string(got.Reveal()) != "kept" {
		t.Errorf("after the rotation out of the service: %q, %v", got.Reveal(), err)
	}
}

// A SERVICE'S REFUSAL IS ITS OWN, never read as a key file's: a ring that refuses
// local keys (the store identity backend) still opens through its service, and a key
// the locator says is remote, with no service, is refused rather than read from a file.
func TestAServiceIsAskedForItsKeysAndOnlyThose(t *testing.T) {
	t.Parallel()

	remoteID := "cccccccccccccccccccccccccccccccc"
	service := newService()
	why := errors.New("local keys are refused here")

	refused := sealing.NewRefusedRing(t.TempDir(), deployment, why).WithService(service,
		func(id string) (string, bool, error) { return remoteRef, id == remoteID, nil })

	if _, err := refused.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); err != nil {
		t.Errorf("a remote key on a ring that refuses local ones: %v", err)
	}

	if _, err := refused.WrapNewDataKey(t.Context(), dataKeyOf("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")); !errors.Is(err,
		why) {
		t.Errorf("a local key on a ring that refuses them: %v, want the refusal", err)
	}

	unserved := sealing.NewRing(t.TempDir(), deployment, nil).WithService(nil,
		func(string) (string, bool, error) { return remoteRef, true, nil })

	if _, err := unserved.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err, sealing.ErrKeyAbsent) ||
		!strings.Contains(err.Error(), "this ring was not given") {
		t.Errorf("a remote key with no service: %v, want it refused for the service it lacks", err)
	}

	// A KEY STATED REMOTE, ON A RING WITH NO SERVICE, IS REFUSED THE SAME WAY, never
	// handed to a service that is not there.
	stated := sealing.NewRing(t.TempDir(), deployment, nil)
	stated.ExpectRemote(remoteID, remoteRef)

	if _, err := stated.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err, sealing.ErrKeyAbsent) ||
		!strings.Contains(err.Error(), "this ring was not given") {
		t.Errorf("a key stated remote on a ring with no service: %v, want it refused", err)
	}

	// A TYPED NIL IS NO SERVICE, and is refused as none rather than called.
	var none *fakeService

	typedNil := sealing.NewRing(t.TempDir(), deployment, nil).WithService(none,
		func(string) (string, bool, error) { return remoteRef, true, nil })

	if _, err := typedNil.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a remote key on a ring given a typed nil service: %v, want ErrKeyAbsent", err)
	}

	var nilFunc funcService

	nilFuncRing := sealing.NewRing(t.TempDir(), deployment, nil).WithService(nilFunc,
		func(string) (string, bool, error) { return remoteRef, true, nil })

	if _, err := nilFuncRing.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err,
		sealing.ErrKeyAbsent) {
		t.Errorf("a remote key on a ring given a nil function as its service: %v, want ErrKeyAbsent", err)
	}

	// A KEY STATED REMOTE WITH NO REFERENCE is refused as one located with none is.
	noRef := sealing.NewRing(t.TempDir(), deployment, nil).WithService(service, nil)
	noRef.ExpectRemote(remoteID, "")

	if _, err := noRef.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a key stated remote with no reference: %v, want ErrKeyAbsent", err)
	}

	cannotTell := errors.New("the service cannot tell")
	service.refuse = cannotTell

	if _, err := refused.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); !errors.Is(err, cannotTell) ||
		errors.Is(err, sealing.ErrKeyAbsent) || errors.Is(err, why) {
		t.Errorf("a service that cannot tell: %v, want its own error, never absence or the file refusal", err)
	}
}

// funcService is a key service that is a function, which a nil one panics calling.
type funcService func() sealing.Key

func (f funcService) NewDataKey(context.Context, string, map[string]string) (sealing.Key, string, error) {
	return f(), "", nil
}

func (f funcService) Wrap(context.Context, string, sealing.Key, map[string]string) (string, error) {
	f()

	return "", nil
}

func (f funcService) Unwrap(context.Context, string, string, map[string]string) (sealing.Key, error) {
	return f(), nil
}

// A KEY FILE NAMING ANOTHER KEY IS PROVED ANOTHER KEY'S, never read as unreadable.
func TestAKeyFileNamingAnotherKeyIsAMismatch(t *testing.T) {
	t.Parallel()

	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	body, err := sealing.Encode(deployment, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", k)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	if _, err := sealing.Decode(body, deployment, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); !errors.Is(err,
		sealing.ErrKeyMismatch) || !strings.Contains(err.Error(), "holds another key than its name says") {
		t.Errorf("a file naming another key: %v, want ErrKeyMismatch by the id rule", err)
	}
}

// THE RING ASKS THE SERVICE IT CHECKED, never its service read again afterwards: one
// taken away while a key was being located is not the one asked, and nothing panics.
func TestTheRingAsksTheServiceItChecked(t *testing.T) {
	t.Parallel()

	remoteID := "cccccccccccccccccccccccccccccccc"
	service := newService()

	var ring sealing.Ring

	ring = sealing.NewRing(t.TempDir(), deployment, nil).WithService(service, func(id string) (string, bool, error) {
		// THE SERVICE IS TAKEN AWAY while the key is located, after the ring read it.
		ring.WithService(nil, nil)

		return remoteRef, id == remoteID, nil
	})

	if _, err := ring.WrapNewDataKey(t.Context(), dataKeyOf(remoteID)); err != nil {
		t.Errorf("a key located while its service was taken away: %v, want the checked service asked", err)
	}

	if len(service.bindings) != 1 {
		t.Errorf("the checked service was asked %d times, want once", len(service.bindings))
	}
}

// MANY VALUES UNDER ONE KEY ASK ITS SERVICE ONCE, each opening for its own place and
// none for another's; a second call asks again, since nothing of the key is kept.
func TestValuesUnderOneKeyAskItsServiceOnce(t *testing.T) {
	t.Parallel()

	service := newService()
	remoteID := "cccccccccccccccccccccccccccccccc"
	ring, _ := remoteRing(sealing.Dir(t.TempDir()), remoteID, nil, service)
	dk := dataKeyOf(remoteID)

	wrapped, err := ring.WrapNewDataKey(t.Context(), dk)
	if err != nil {
		t.Fatalf("WrapNewDataKey: %v", err)
	}

	places := make([]sealing.ValuePlace, 0, 8)
	sealed := make([]string, 0, 8)

	for i := range 8 {
		p := withField(2, "name-"+strconv.Itoa(i))

		v, err := ring.SealValue(t.Context(), dk, wrapped, p, sealing.NewValue([]byte("v"+strconv.Itoa(i))))
		if err != nil {
			t.Fatalf("SealValue: %v", err)
		}

		places, sealed = append(places, p), append(sealed, v)
	}

	// THE LAST ONE MOVED to another's place opens for none.
	places[7] = withField(2, "another")

	before := len(service.bindings)

	values, errs, err := ring.OpenValues(t.Context(), dk, wrapped, places, sealed)
	if err != nil {
		t.Fatalf("OpenValues: %v", err)
	}

	if asked := len(service.bindings) - before; asked != 1 {
		t.Errorf("eight values under one key asked the service %d times, want once", asked)
	}

	for i := range 7 {
		if errs[i] != nil || string(values[i].Reveal()) != "v"+strconv.Itoa(i) {
			t.Errorf("value %d opened as %q, %v", i, values[i].Reveal(), errs[i])
		}
	}

	if errs[7] == nil {
		t.Error("a value moved to another's place opened")
	}

	if _, _, err := ring.OpenValues(t.Context(), dk, wrapped, places[:1], sealed[:1]); err != nil ||
		len(service.bindings)-before != 2 {
		t.Errorf("a second call asked the service %d times in all, %v; want twice: no key is kept",
			len(service.bindings)-before, err)
	}
}
