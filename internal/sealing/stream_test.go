package sealing_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
)

var streamPlace = sealing.ValuePlace{
	Domain: sealing.DomainBrowserContexts, Owner: "cccccccccccccccccccccccccccccccc",
	DataKeyID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	Fields:    []sealing.Field{{Name: "version", Value: "dddddddddddddddddddddddddddddddd"}},
}

func sealedStream(t *testing.T, dek sealing.Key, p sealing.ValuePlace, plain []byte) []byte {
	t.Helper()

	var out bytes.Buffer

	w, err := sealing.SealStream(dek, deployment, p, &out)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	// IN UNEVEN WRITES, so a segment is filled across several.
	for rest := plain; len(rest) > 0; {
		n := min(len(rest), 7919)
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatalf("write: %v", err)
		}

		rest = rest[n:]
	}

	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	return out.Bytes()
}

func openedStream(dek sealing.Key, p sealing.ValuePlace, sealed []byte) ([]byte, error) {
	r, err := sealing.OpenStream(dek, deployment, p, bytes.NewReader(sealed))
	if err != nil {
		return nil, err
	}

	return io.ReadAll(r)
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("draw: %v", err)
	}

	return b
}

func TestASealedStreamOpensWholeAtEverySize(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)

	for _, n := range []int{1, 100, sealing.StreamSegment - 1, sealing.StreamSegment, sealing.StreamSegment + 1,
		3 * sealing.StreamSegment, 3*sealing.StreamSegment + 17} {
		plain := randomBytes(t, n)
		sealed := sealedStream(t, dek, streamPlace, plain)

		if got, want := int64(len(sealed)), int64(n)+sealing.StreamOverhead(int64(n)); got != want {
			t.Errorf("%d bytes sealed to %d, want %d", n, got, want)
		}

		opened, err := openedStream(dek, streamPlace, sealed)
		if err != nil {
			t.Fatalf("%d bytes: open: %v", n, err)
		}

		if !bytes.Equal(opened, plain) {
			t.Errorf("%d bytes: the stream did not open to what was sealed", n)
		}
	}
}

// cutReader is a sealed stream whose source fails where it is cut, as an HTTP body cut
// before its length does, with its own io.ErrUnexpectedEOF.
type cutReader struct {
	r   *bytes.Reader
	err error
}

func (c *cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, c.err
	}

	return n, err
}

// withLastBytes answers all of b in one read and err with it, as a reader cut mid-body may.
type withLastBytes struct {
	b    []byte
	err  error
	done bool
}

func (w *withLastBytes) Read(p []byte) (int, error) {
	if w.done {
		return 0, io.EOF
	}

	if len(p) < len(w.b) {
		n := copy(p, w.b)
		w.b = w.b[n:]

		return n, nil
	}

	w.done = true

	return copy(p, w.b), w.err
}

// A SOURCE'S OWN FAILURE IS NEVER THE STREAM'S END: a body cut exactly where a segment
// ends, failing with io.ErrUnexpectedEOF, is that failure, never a whole stream; and what
// a reader hands out before any failure is whole authenticated segments, never a byte of
// one that did not authenticate.
func TestASourcesFailureIsNeverTheStreamsEnd(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	plain := randomBytes(t, 2*sealing.StreamSegment+9)
	sealed := sealedStream(t, dek, streamPlace, plain)

	header := int(sealing.StreamOverhead(1)) - 16
	segment := sealing.StreamSegment + 16

	for _, cut := range []int{header + segment, header + 2*segment, len(sealed)} {
		r, err := sealing.OpenStream(dek, deployment, streamPlace,
			&cutReader{r: bytes.NewReader(sealed[:cut]), err: io.ErrUnexpectedEOF})
		if err != nil {
			t.Fatalf("open: %v", err)
		}

		got, err := io.ReadAll(r)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("a source cut at %d failing as cut: %v, want its own failure", cut, err)
		}

		// WHAT CAME BEFORE THE FAILURE is whole segments, each authenticated.
		if len(got)%sealing.StreamSegment != 0 || !bytes.Equal(got, plain[:len(got)]) {
			t.Errorf("a source cut at %d handed out %d bytes before failing, not whole authenticated segments", cut,
				len(got))
		}
	}

	// NOR IS IT A HEADER THAT IS NOT BILLET'S: a source failing inside the header, or before
	// it, is its own failure, never ErrStreamMalformed; only its own end is a short header.
	for _, cut := range []int{0, 7, header - 1} {
		_, err := sealing.OpenStream(dek, deployment, streamPlace,
			&cutReader{r: bytes.NewReader(sealed[:cut]), err: io.ErrUnexpectedEOF})
		if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, sealing.ErrStreamMalformed) {
			t.Errorf("a source failing at %d inside the header: %v, want its own failure", cut, err)
		}

		if _, err := sealing.OpenStream(dek, deployment, streamPlace, bytes.NewReader(sealed[:cut])); !errors.Is(err,
			sealing.ErrStreamMalformed) {
			t.Errorf("a stream ending at %d inside its header: %v, want ErrStreamMalformed", cut, err)
		}
	}

	// NOR WHEN THE FAILURE COMES IN THE SAME READ AS THE LAST BYTES before it: at the end of
	// the header, and at the end of a whole segment.
	for _, cut := range []int{header, header + segment} {
		r, err := sealing.OpenStream(dek, deployment, streamPlace,
			&withLastBytes{b: sealed[:cut], err: io.ErrUnexpectedEOF})
		if err == nil {
			_, err = io.ReadAll(r)
		}

		if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("a source failing with its last bytes at %d: %v, want its own failure", cut, err)
		}
	}

	// A FLIPPED BIT IN THE SECOND SEGMENT hands out the first and nothing of the second.
	flipped := bytes.Clone(sealed)
	flipped[header+segment+3] ^= 1

	got, err := openedStream(dek, streamPlace, flipped)
	if !errors.Is(err, sealing.ErrWrongKey) || !bytes.Equal(got, plain[:sealing.StreamSegment]) {
		t.Errorf("a damaged second segment handed out %d bytes (%v), want the first segment alone", len(got), err)
	}
}

func TestAnEmptyStreamIsRefused(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)

	w, err := sealing.SealStream(dek, deployment, streamPlace, io.Discard)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	if err := w.Close(); !errors.Is(err, sealing.ErrStreamEmpty) {
		t.Errorf("closing an empty stream: %v, want ErrStreamEmpty", err)
	}
}

func TestAStreamCutShortAnywhereNeverOpensWhole(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	plain := randomBytes(t, 2*sealing.StreamSegment+5)
	sealed := sealedStream(t, dek, streamPlace, plain)

	header := int(sealing.StreamOverhead(1)) - 16
	segment := sealing.StreamSegment + 16

	// EVERY CUT AT A SEGMENT'S BOUNDARY, where a stream that trusted its length would end
	// cleanly, and some within one.
	cuts := []int{header, header + 1, header + segment, header + segment + 1, header + 2*segment,
		header + 2*segment + 3, len(sealed) - 1}

	for _, cut := range cuts {
		_, err := openedStream(dek, streamPlace, sealed[:cut])
		if !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("a stream cut at %d of %d: %v, want ErrWrongKey", cut, len(sealed), err)
		}
	}

	// CUT INSIDE ITS HEADER, it is no stream of billet's at all.
	if _, err := openedStream(dek, streamPlace, sealed[:header-1]); !errors.Is(err, sealing.ErrStreamMalformed) {
		t.Errorf("a stream cut in its header: %v, want ErrStreamMalformed", err)
	}
}

func TestAStreamWithAnythingAfterItsLastSegmentIsRefused(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	sealed := sealedStream(t, dek, streamPlace, randomBytes(t, sealing.StreamSegment))

	for _, extra := range [][]byte{{0}, randomBytes(t, 16), randomBytes(t, sealing.StreamSegment+16)} {
		if _, err := openedStream(dek, streamPlace, append(bytes.Clone(sealed), extra...)); !errors.Is(err,
			sealing.ErrWrongKey) {
			t.Errorf("a stream with %d bytes after it: %v, want ErrWrongKey", len(extra), err)
		}
	}
}

func TestAStreamsSegmentsOpenOnlyInTheirOwnPlace(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	plain := randomBytes(t, 3*sealing.StreamSegment)
	sealed := sealedStream(t, dek, streamPlace, plain)

	header := int(sealing.StreamOverhead(1)) - 16
	segment := sealing.StreamSegment + 16
	first := sealed[header : header+segment]
	second := sealed[header+segment : header+2*segment]

	// THE FIRST TWO SEGMENTS SWAPPED, each whole and authentic where it was.
	swapped := append(append(append(bytes.Clone(sealed[:header]), second...), first...), sealed[header+2*segment:]...)
	if _, err := openedStream(dek, streamPlace, swapped); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("swapped segments: %v, want ErrWrongKey", err)
	}

	// A SEGMENT DROPPED, the stream's length a segment shorter.
	dropped := append(bytes.Clone(sealed[:header+segment]), sealed[header+2*segment:]...)
	if _, err := openedStream(dek, streamPlace, dropped); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("a dropped segment: %v, want ErrWrongKey", err)
	}

	// ANOTHER STREAM'S SEGMENT, sealed under the same data key for the same place.
	other := sealedStream(t, dek, streamPlace, plain)
	spliced := append(append(bytes.Clone(sealed[:header+segment]), other[header+segment:header+2*segment]...),
		sealed[header+2*segment:]...)

	if _, err := openedStream(dek, streamPlace, spliced); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("another stream's segment: %v, want ErrWrongKey", err)
	}

	// A FLIPPED BIT ANYWHERE in a segment or the header.
	for _, at := range []int{len("billet-sealed-stream/1"), header - 1, header, header + segment + 5, len(sealed) - 1} {
		flipped := bytes.Clone(sealed)
		flipped[at] ^= 0x01

		if _, err := openedStream(dek, streamPlace, flipped); !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("a bit flipped at %d: %v, want ErrWrongKey", at, err)
		}
	}
}

func TestAStreamOpensOnlyForThePlaceAndKeyItWasSealedFor(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	_, other := newKey(t)
	sealed := sealedStream(t, dek, streamPlace, []byte("a profile"))

	elsewhere := map[string]sealing.ValuePlace{}

	p := streamPlace
	p.Owner = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	elsewhere["another owner"] = p

	p = streamPlace
	p.Domain = sealing.DomainWorkspaceSecrets
	elsewhere["another domain"] = p

	p = streamPlace
	p.DataKeyID = "ffffffffffffffffffffffffffffffff"
	elsewhere["another data key"] = p

	p = streamPlace
	p.Fields = []sealing.Field{{Name: "version", Value: "00000000000000000000000000000000"}}
	elsewhere["another version"] = p

	for name, p := range elsewhere {
		if _, err := openedStream(dek, p, sealed); !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("%s: %v, want ErrWrongKey", name, err)
		}
	}

	if _, err := openedStream(other, streamPlace, sealed); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("another data key's bytes: %v, want ErrWrongKey", err)
	}

	r, err := sealing.OpenStream(dek, "fedcba9876543210fedcba9876543210", streamPlace, bytes.NewReader(sealed))
	if err == nil {
		_, err = io.ReadAll(r)
	}

	if !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("another deployment: %v, want ErrWrongKey", err)
	}
}

// AN OPENED STREAM IS WHOLE OR REFUSED: whatever bytes it is given, an open either
// refuses them or they open to exactly what was sealed. No change to a sealed stream opens
// to anything else. (Each fuzzing process seals afresh, under a salt of its own, so the
// property is what a stream opens to, never which bytes it was.)
func FuzzAnOpenedStreamIsWholeOrRefused(f *testing.F) {
	dek, err := sealing.KeyFromBytes(bytes.Repeat([]byte{7}, sealing.KeyLen))
	if err != nil {
		f.Fatal(err)
	}

	plain := bytes.Repeat([]byte("a saved profile;"), 5000)

	var sealed bytes.Buffer

	w, err := sealing.SealStream(dek, deployment, streamPlace, &sealed)
	if err != nil {
		f.Fatal(err)
	}

	if _, err := w.Write(plain); err != nil {
		f.Fatal(err)
	}

	if err := w.Close(); err != nil {
		f.Fatal(err)
	}

	f.Add(sealed.Bytes())
	f.Add(sealed.Bytes()[:len(sealed.Bytes())-1])
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, given []byte) {
		got, err := openedStream(dek, streamPlace, given)
		if err != nil {
			return
		}

		if !bytes.Equal(got, plain) {
			t.Fatalf("%d bytes opened to %d bytes that are not what was sealed", len(given), len(got))
		}
	})
}

func TestTwoStreamsOfTheSameBytesShareNoCiphertext(t *testing.T) {
	t.Parallel()

	_, dek := newKey(t)
	plain := bytes.Repeat([]byte{'x'}, 2*sealing.StreamSegment)

	a := sealedStream(t, dek, streamPlace, plain)
	b := sealedStream(t, dek, streamPlace, plain)

	header := int(sealing.StreamOverhead(1)) - 16
	if bytes.Equal(a[header:header+64], b[header:header+64]) {
		t.Error("two streams of the same bytes under one data key share their first segment's ciphertext")
	}
}

func TestTheRingSealsAndOpensAStreamUnderItsOwnersDataKey(t *testing.T) {
	t.Parallel()

	dir, keyID, kek := installed(t)

	var looked atomic.Int64

	fingerprints := recorded(map[string]sealing.Key{keyID: kek})
	ring := sealing.NewRing(filepath.Dir(dir), deployment, func(id string) (string, error) {
		looked.Add(1)

		return fingerprints(id)
	})

	dk := sealing.DataKeyPlace{Domain: streamPlace.Domain, Owner: streamPlace.Owner,
		DataKeyID: streamPlace.DataKeyID, KeyID: keyID}

	wrapped, err := ring.WrapNewDataKey(t.Context(), dk)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}

	var out bytes.Buffer

	w, err := ring.SealStream(t.Context(), dk, wrapped, streamPlace, &out)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	plain := randomBytes(t, sealing.StreamSegment+1)
	if _, err := w.Write(plain); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	r, err := ring.OpenStream(t.Context(), dk, wrapped, streamPlace, bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	opened, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(opened, plain) {
		t.Fatalf("the ring's stream did not open whole: %v", err)
	}

	// ANOTHER OWNER'S DATA KEY, a real one wrapped for that owner, seals nothing for this
	// place and opens nothing of it, refused before any key is looked up.
	foreign := dk
	foreign.Owner = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	foreignWrapped, err := ring.WrapNewDataKey(t.Context(), foreign)
	if err != nil {
		t.Fatalf("wrap the other owner's key: %v", err)
	}

	// A RING THAT HAS LOOKED UP NOTHING YET, so a key it holds from before is no answer.
	var freshLooked atomic.Int64

	fresh := sealing.NewRing(filepath.Dir(dir), deployment, func(id string) (string, error) {
		freshLooked.Add(1)

		return fingerprints(id)
	})

	if _, err := fresh.SealStream(t.Context(), foreign, foreignWrapped, streamPlace, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "only under its own owner's data key") {
		t.Errorf("a stream sealed under another owner's data key: %v, want the owner's refusal", err)
	}

	if _, err := fresh.OpenStream(t.Context(), foreign, foreignWrapped, streamPlace,
		bytes.NewReader(out.Bytes())); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("opened under another owner's data key: %v, want ErrWrongKey", err)
	}

	if n := freshLooked.Load(); n != 0 {
		t.Errorf("another owner's data key was looked up %d times, want refused before", n)
	}
}
