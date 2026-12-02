package sealing

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// A SEALED STREAM is a value too large to hold whole (a browser context's saved
// profile, #1023, up to hundreds of MiB), sealed in segments so neither end holds it
// in memory. It is the same envelope as a value: sealed under its owner's data key,
// bound to the deployment, its domain and owner, its data key and the caller's fields.
//
// THE CONSTRUCTION, billet's own, after the STREAM construction (Hoang, Reyhanitabar,
// Rogaway and Vizár, "Online Authenticated-Encryption and its Nonce-Reuse
// Misuse-Resistance", CRYPTO 2015) as Tink's AES-GCM-HKDF streaming AEAD applies it:
//
//	header   streamMagic, a 32-byte random salt, a 7-byte random nonce prefix
//	subkey   HKDF-SHA256(data key, salt, streamInfo + the value's place), 32 bytes
//	segment  AES-256-GCM under the subkey of at most StreamSegment bytes, its nonce the
//	         prefix, its index (4 bytes, big-endian) and a last flag (1 byte), its
//	         associated data the header
//
// A FRESH SUBKEY PER STREAM, so the nonces of one stream never meet another's under
// the same key however many streams a data key seals. The index and the last flag in
// every nonce make a segment open only at its own place: a segment moved, dropped or
// repeated, a stream cut after any segment, and anything after the last one, each fail
// to authenticate. The place in the subkey's derivation makes a stream sealed for one
// row open as no other.

// StreamSegment is the most plaintext one segment of a sealed stream carries.
const StreamSegment = 64 << 10

// The layout of a sealed stream.
const (
	streamMagic  = "billet-sealed-stream/1"
	streamSalt   = 32
	streamPrefix = 7
	streamHeader = len(streamMagic) + streamSalt + streamPrefix
	// streamSegments bounds a stream's segments, so an index never wraps.
	streamSegments = 1<<32 - 1
	streamInfo     = "billet-sealed-stream/1 subkey"
)

// StreamOverhead is what sealing adds to n bytes of plaintext: the header, and a tag
// for each segment.
func StreamOverhead(n int64) int64 {
	segments := max((n+StreamSegment-1)/StreamSegment, 1)

	return int64(streamHeader) + segments*16
}

// ErrStreamMalformed is a sealed stream whose header is not one billet writes, or that
// ends before its header does: neither a wrong key nor an absent one.
var ErrStreamMalformed = errors.New("sealing: not a sealed stream billet wrote")

// ErrStreamEmpty is a stream closed with nothing written: a sealed stream holds at
// least one byte, so an empty one is never taken for a value.
var ErrStreamEmpty = errors.New("sealing: a sealed stream holds at least one byte")

// streamAEAD is the AEAD of one stream: its subkey, derived from the data key, the
// header's salt and the place.
func streamAEAD(dek Key, deployment string, place ValuePlace, salt []byte) (cipher.AEAD, error) {
	if dek.zero() {
		return nil, errors.New("sealing: a zero key seals nothing")
	}

	sub, err := hkdf.Key(sha256.New, dek.bytes(), salt, streamInfo+string(valueAD(deployment, place)), KeyLen)
	if err != nil {
		return nil, fmt.Errorf("sealing: derive a stream's key: %w", err)
	}

	block, err := aes.NewCipher(sub)
	clear(sub)

	if err != nil {
		return nil, fmt.Errorf("sealing: %w", err)
	}

	return cipher.NewGCM(block)
}

// segmentNonce is segment index's nonce: the stream's prefix, the index, and whether it
// is the last.
func segmentNonce(prefix []byte, index uint32, last bool) []byte {
	nonce := make([]byte, 0, streamPrefix+5)
	nonce = append(nonce, prefix...)
	nonce = binary.BigEndian.AppendUint32(nonce, index)

	if last {
		return append(nonce, 1)
	}

	return append(nonce, 0)
}

// SealStream seals what is written to the answer into dst under a data key, for the
// deployment and the place it names. Close seals the last segment and must be called:
// a stream not closed is one no open accepts. Close does not close dst.
func SealStream(dek Key, deployment string, place ValuePlace, dst io.Writer) (io.WriteCloser, error) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return nil, err
	}

	header := make([]byte, streamHeader)
	copy(header, streamMagic)

	if _, err := rand.Read(header[len(streamMagic):]); err != nil {
		return nil, fmt.Errorf("sealing: draw a stream's salt: %w", err)
	}

	salt := header[len(streamMagic) : len(streamMagic)+streamSalt]

	a, err := streamAEAD(dek, deployment, place, salt)
	if err != nil {
		return nil, err
	}

	if _, err := dst.Write(header); err != nil {
		return nil, err
	}

	return &streamSealer{dst: dst, aead: a, header: header, prefix: header[len(streamMagic)+streamSalt:],
		buf: make([]byte, 0, StreamSegment)}, nil
}

type streamSealer struct {
	dst            io.Writer
	aead           cipher.AEAD
	header, prefix []byte
	buf            []byte
	index          uint32
	wrote          bool
	err            error
	closed         bool
}

func (s *streamSealer) Write(p []byte) (int, error) {
	if s.closed {
		return 0, errors.New("sealing: write to a closed stream")
	}

	if s.err != nil {
		return 0, s.err
	}

	n := 0

	for len(p) > 0 {
		// A FULL SEGMENT IS SEALED ONLY ONCE MORE FOLLOWS, since only then is it known not
		// to be the last.
		if len(s.buf) == StreamSegment {
			if err := s.segment(false); err != nil {
				return n, err
			}
		}

		take := min(StreamSegment-len(s.buf), len(p))
		s.buf = append(s.buf, p[:take]...)
		p = p[take:]
		n += take
	}

	return n, nil
}

func (s *streamSealer) segment(last bool) error {
	if s.index == streamSegments {
		s.err = errors.New("sealing: a stream holds at most 2^32-1 segments")

		return s.err
	}

	sealed := s.aead.Seal(nil, segmentNonce(s.prefix, s.index, last), s.buf, s.header)
	if _, err := s.dst.Write(sealed); err != nil {
		s.err = err

		return err
	}

	s.index++
	s.wrote = true
	s.buf = s.buf[:0]

	return nil
}

// Close seals the last segment.
func (s *streamSealer) Close() error {
	if s.closed {
		return s.err
	}

	s.closed = true

	if s.err != nil {
		return s.err
	}

	if !s.wrote && len(s.buf) == 0 {
		s.err = ErrStreamEmpty

		return s.err
	}

	return s.segment(true)
}

// OpenStream opens a stream SealStream sealed under a data key for the deployment and
// the place it names. A segment's plaintext is answered only once it authenticates,
// and the stream is whole only once a read answers io.EOF: bytes read before any other
// error are no value, and the caller discards them. A stream that does not
// authenticate, is cut short or carries anything after its last segment is
// ErrWrongKey; one whose header is not billet's is ErrStreamMalformed.
func OpenStream(dek Key, deployment string, place ValuePlace, src io.Reader) (io.Reader, error) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return nil, err
	}

	header, err := readHeader(src)
	if err != nil {
		return nil, err
	}

	if string(header[:len(streamMagic)]) != streamMagic {
		return nil, ErrStreamMalformed
	}

	a, err := streamAEAD(dek, deployment, place, header[len(streamMagic):len(streamMagic)+streamSalt])
	if err != nil {
		return nil, err
	}

	return &streamOpener{src: src, aead: a, header: header, prefix: header[len(streamMagic)+streamSalt:],
		seg: make([]byte, StreamSegment+a.Overhead()+1)}, nil
}

type streamOpener struct {
	src            io.Reader
	aead           cipher.AEAD
	header, prefix []byte
	// seg holds one sealed segment and the byte after it, which says whether it is the
	// last; held is how much of seg is read and not yet opened.
	seg   []byte
	held  int
	plain []byte
	index uint32
	done  bool
	err   error
}

func (o *streamOpener) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.err != nil {
			return 0, o.err
		}

		if o.done {
			return 0, io.EOF
		}

		o.err = o.next()
	}

	n := copy(p, o.plain)
	o.plain = o.plain[n:]

	return n, nil
}

// next reads and opens the next segment.
func (o *streamOpener) next() error {
	full := StreamSegment + o.aead.Overhead()

	// ONE BYTE PAST A FULL SEGMENT says whether another follows: a stream ends exactly
	// where its last segment does, so a full segment with nothing after it is the last.
	if err := o.fill(); err != nil {
		return err
	}

	last := o.held <= full
	size := min(o.held, full)

	// A SEGMENT CARRIES AT LEAST ONE BYTE, as the sealer writes every one.
	if size <= o.aead.Overhead() || o.index == streamSegments {
		return ErrWrongKey
	}

	plain, err := o.aead.Open(nil, segmentNonce(o.prefix, o.index, last), o.seg[:size], o.header)
	if err != nil {
		return ErrWrongKey
	}

	o.index++
	o.plain = plain

	// THE BYTE READ PAST THIS SEGMENT is the next one's first.
	o.held = copy(o.seg, o.seg[size:o.held])

	if last {
		o.done = true
	}

	return nil
}

// fill reads until the segment buffer is full or its source ends. ONLY io.EOF IS AN END:
// any other error, a source's own io.ErrUnexpectedEOF included (a body cut before its
// length), is the source's failure and never the stream's end, so a stream cut where a
// segment happens to end is never taken for a whole one.
func (o *streamOpener) fill() error {
	for o.held < len(o.seg) {
		n, err := o.src.Read(o.seg[o.held:])
		o.held += n

		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
	}

	return nil
}

// SealStream seals what is written to the answer into dst under the data key wrapped
// for dataKey, for the place, as SealValue seals a value: a local key's file read
// again, and a key in a service asked.
func (r Ring) SealStream(ctx context.Context, dataKey DataKeyPlace, wrapped string, place ValuePlace,
	dst io.Writer,
) (io.WriteCloser, error) {
	if !sameOwner(place, dataKey) {
		return nil, errors.New("sealing: a value is sealed only under its own owner's data key")
	}

	dek, err := r.sealingKey(ctx, dataKey, wrapped)
	if err != nil {
		return nil, err
	}

	return SealStream(dek, r.deployment, place, dst)
}

// readHeader reads a stream's header whole. ONLY THE SOURCE'S OWN END IS A SHORT HEADER
// (ErrStreamMalformed): a source that fails, even with io.ErrUnexpectedEOF, as a body cut
// in transit does, says nothing of the stream, and its error is answered as it is.
func readHeader(src io.Reader) ([]byte, error) {
	header := make([]byte, streamHeader)

	for n := 0; n < len(header); {
		m, err := src.Read(header[n:])
		n += m

		// A SOURCE'S FAILURE COUNTS EVEN WHEN IT CAME WITH THE HEADER'S LAST BYTES: a reader may
		// answer both in one read, and the bytes after it were never read.
		switch {
		case err != nil && !errors.Is(err, io.EOF):
			return nil, err
		case n == len(header):
			return header, nil
		case err != nil:
			return nil, ErrStreamMalformed
		}
	}

	return header, nil
}

// ErrDataKeyUnopened is a data key the ring could not unwrap, which says nothing of what
// was sealed under it: a caller judging a sealed object tells it from one that does not
// authenticate. It wraps the unwrap's own error, which is ErrWrongKey only when the
// wrapping itself did not authenticate.
var ErrDataKeyUnopened = errors.New("sealing: the data key could not be unwrapped")

// OpenStream opens a stream sealed under the data key wrapped for dataKey, for the
// place, as OpenValue opens a value.
func (r Ring) OpenStream(ctx context.Context, dataKey DataKeyPlace, wrapped string, place ValuePlace,
	src io.Reader,
) (io.Reader, error) {
	if !sameOwner(place, dataKey) {
		return nil, ErrWrongKey
	}

	dek, err := r.dataKey(ctx, dataKey, wrapped)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDataKeyUnopened, err)
	}

	return OpenStream(dek, r.deployment, place, src)
}
