package guestreport

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// DecodeHead reads a Report's head: every field the encoder writes before the
// process samples (the agent, the account of the batches, the stride, what was
// dropped) and the samples, and none of what follows. Its Processes, Steps and
// Tests are always empty.
//
// IT READS ONLY AS FAR AS IT NEEDS, which is why it exists. The encoder writes a
// Report's fields in their declared order, so the samples come before the process
// rows, and DecodeHead inflates the stream only as far as the end of them. On the
// reference deployment's three days of reports (2026-12-01, 7,780 of them) the
// whole JSON came to 3.35 GB, a median report 227 KB, most of it process rows, and
// reading each whole through Decode is what kept `billet jobs rightsize` from
// finishing (#1016). The samples are most of what is left, so they are read by
// hand, in one pass over the stream, rather than through encoding/json.
//
// WHAT IT READS IT HOLDS TO DECODE'S RULES: the same bounds compressed and
// inflated, UTF-8 in every byte it inflates, the head before the samples exactly as
// the encoder writes it (compared byte for byte with the encoding of what it read),
// every sample exactly as the encoder spells it, and the whole of validateReport
// over the head. A report it cannot read that way it hands to Decode, and answers
// with Decode's refusal, or with the head of what Decode read. So a report Decode
// accepts, DecodeHead accepts and reads the same head from, and a report DecodeHead
// refuses is refused for Decode's reason (FuzzDecodeHeadAgreesWithDecode). What it
// admits that Decode refuses is a fault after the samples, which it does not read:
// that is the cost of not reading it, and a reader of the samples reads values the
// guest chose either way.
func DecodeHead(data []byte) (Report, error) {
	r, err := readHead(data)
	if err == nil {
		return r, nil
	}

	whole, err := Decode(data)
	if err != nil {
		return Report{}, err
	}

	whole.Processes, whole.Steps, whole.Tests = nil, nil, nil

	return whole, nil
}

// readHead is DecodeHead without the fallback: any refusal says only that the head
// could not be read this way.
func readHead(data []byte) (Report, error) {
	if len(data) > MaxReportBytes {
		return Report{}, refuse(ErrTooLarge, "")
	}

	in := &checkedInflate{r: flate.NewReader(bytes.NewReader(data)), limit: MaxReportInflatedBytes, record: true}

	var r Report
	if err := decodeHead(in, &r); err != nil {
		return Report{}, err
	}

	if err := validateReport(&r); err != nil {
		return Report{}, err
	}

	return r, nil
}

// maxHeadPrefix is how much of the stream the head's reader reads before the
// samples: more than the encoder writes for the head (MaxReportGaps gaps and the
// longest agent version come to under 5 KiB) and the decoder's read-ahead past it.
// No more than this of a head is buffered or decoded; a head that runs past it is
// refused, and handed to Decode.
const maxHeadPrefix = 64 << 10

// headField is one field of a Report's head: its JSON name and its index.
type headField struct {
	name  string
	index int
}

// headFields is a Report's head, in the order the encoder writes it, and
// reportNames every JSON name a Report has; both read from the type, so a field
// added to Report is read in its place without a list to keep.
var headFields, reportNames = func() ([]headField, []string) {
	t := reflect.TypeFor[Report]()

	var (
		head  []headField
		names = make([]string, 0, t.NumField())
		after bool
	)

	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		names = append(names, name)

		if !after {
			head = append(head, headField{name: name, index: i})
		}

		after = after || name == "samples"
	}

	return head, names
}()

// sampleKey is one of Sample's fields: its JSON name and its index.
type sampleKey struct {
	name  string
	index int
}

// sampleKeys is Sample's fields in the order the encoder writes them, and
// sampleNames their names, read from the type. Every one is a number the encoder
// always writes, which is all readSample reads
// (TestEverySampleFieldIsANumberTheHeadReads).
var sampleKeys, sampleNames = func() ([]sampleKey, []string) {
	t := reflect.TypeFor[Sample]()
	keys, names := make([]sampleKey, 0, t.NumField()), make([]string, 0, t.NumField())

	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		keys = append(keys, sampleKey{name: name, index: i})
		names = append(names, name)
	}

	return keys, names
}()

// headDecoder is the decoder a head is read with, refusing a field the schema does
// not have in every object it decodes.
func headDecoder(in io.Reader) *json.Decoder {
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()

	return dec
}

func decodeHead(in *checkedInflate, r *Report) error {
	dec := headDecoder(in)
	if tok, err := dec.Token(); err != nil {
		return err
	} else if tok != json.Delim('{') {
		return refuse(ErrMalformed, "")
	}

	v := reflect.ValueOf(r).Elem()
	next := 0 // the first of headFields a key may still name

	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}

		// A report with nothing after its head ends here.
		if tok == json.Delim('}') {
			return canonicalHead(in, dec, r, "")
		}

		key, ok := tok.(string)
		if !ok {
			return refuse(ErrMalformed, "")
		}

		i := indexOfHead(key)

		switch {
		case i < 0 && slices.Contains(reportNames, key):
			// A FIELD AFTER THE HEAD BEFORE ANY SAMPLES may be written out of order
			// with samples after it, which this reader would miss; a report with no
			// samples is rare enough to be read whole.
			return refuse(ErrNotCanonical, "")
		case i < 0 && foldsTo(key, reportNames):
			return refuse(ErrNotCanonical, "")
		case i < 0:
			return refuse(ErrUnknownField, "")
		case i < next:
			// Repeated, or written out of the encoder's order.
			return refuse(ErrNotCanonical, "")
		}

		next = i + 1

		// THE SAMPLES ARE THE LAST OF THE HEAD AND MOST OF IT, so they are read by
		// hand from where the decoder stopped, and nothing after them is read.
		if key == "samples" {
			if err := canonicalHead(in, dec, r, key); err != nil {
				return err
			}

			return readSamples(&byteSource{r: io.MultiReader(dec.Buffered(), in), buf: make([]byte, 0, 32<<10)},
				&r.Samples)
		}

		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}

		// The encoder writes no null: a list it leaves out, a number it writes.
		if bytes.Equal(raw, []byte("null")) {
			return refuse(ErrNotCanonical, "")
		}

		field := json.NewDecoder(bytes.NewReader(raw))
		field.DisallowUnknownFields()

		if err := field.Decode(v.Field(headFields[i].index).Addr().Interface()); err != nil {
			return err
		}
	}
}

// canonicalHead holds what the stream held before the samples (or before the field
// the head ended at, or the report's end) to exactly what the encoder writes for
// the head read from it: every field the encoder always writes present, each key
// and value spelled its way, and no space. The bytes are what in recorded, up to
// where the decoder stopped; nothing is recorded after.
func canonicalHead(in *checkedInflate, dec *json.Decoder, r *Report, next string) error {
	end := dec.InputOffset()
	if !in.record || end > int64(len(in.seen)) {
		return refuse(ErrMalformed, "")
	}

	read := in.seen[:end]
	in.record, in.seen = false, nil

	head := *r
	head.Samples, head.Processes, head.Steps, head.Tests = nil, nil, nil, nil

	want, err := json.Marshal(head)
	if err != nil {
		return refuse(ErrMalformed, "")
	}

	if next != "" {
		want = append(append(want[:len(want)-1], `,"`...), next...)
		want = append(want, '"')
	}

	if !bytes.Equal(read, want) {
		return refuse(ErrNotCanonical, "")
	}

	return nil
}

// readSamples reads the samples list from just after its key, exactly as the
// encoder spells it and in nothing else: no space, every field of a sample in its
// order, every number as strconv writes it. A report Decode accepts is spelled that
// way, so nothing it accepts is refused here, and what is spelled otherwise is
// refused for the reason Decode gives. One past the bound is refused before it is
// read.
func readSamples(r *byteSource, out *[]Sample) error {
	if err := expect(r, ':'); err != nil {
		return err
	}

	switch c, err := readByte(r); {
	case err != nil:
		return err
	case c == 'n':
		return refuse(ErrNotCanonical, "")
	case c != '[':
		return refuse(ErrMalformed, "")
	}

	for n := 0; ; n++ {
		c, err := readByte(r)
		if err != nil {
			return err
		}

		switch {
		case c == ']' && n == 0:
			// An empty list, which the encoder leaves out.
			return refuse(ErrNotCanonical, "")
		case c == ']':
			// The head ends with its samples, and what follows them is not read.
			return nil
		case n > 0 && c != ',':
			return refuse(ErrMalformed, "")
		case n > 0:
			if c, err = readByte(r); err != nil {
				return err
			}
		}

		switch {
		case c == 'n':
			return refuse(ErrNotCanonical, "")
		case c != '{':
			return refuse(ErrMalformed, "")
		case n == MaxReportSamples:
			return refuse(ErrTooMany, "samples")
		}

		s, err := readSample(r)
		if err != nil {
			return err
		}

		*out = append(*out, s)
	}
}

// readSample reads one sample from just after its opening brace.
func readSample(r *byteSource) (Sample, error) {
	var s Sample

	v := reflect.ValueOf(&s).Elem()

	for i, k := range sampleKeys {
		if i > 0 {
			c, err := readByte(r)

			switch {
			case err != nil:
				return Sample{}, err
			case c == '}':
				// A field missing.
				return Sample{}, refuse(ErrNotCanonical, "")
			case c != ',':
				return Sample{}, refuse(ErrMalformed, "")
			}
		}

		key, err := readKey(r)
		if err != nil {
			return Sample{}, err
		}

		if string(key) != k.name {
			return Sample{}, misplacedKey(string(key))
		}

		if err := expect(r, ':'); err != nil {
			return Sample{}, err
		}

		n, err := readInt(r)
		if err != nil {
			return Sample{}, err
		}

		v.Field(k.index).SetInt(n)
	}

	switch c, err := readByte(r); {
	case err != nil:
		return Sample{}, err
	case c == ',':
		// A field after the last: one the schema does not have, or one again.
		key, err := readKey(r)
		if err != nil {
			return Sample{}, err
		}

		return Sample{}, misplacedKey(string(key))
	case c != '}':
		return Sample{}, refuse(ErrMalformed, "")
	}

	return s, nil
}

// misplacedKey is the refusal of a sample key that is not the one due: one of the
// sample's own out of its place, or in another case, is not what the encoder
// writes; any other is a field the schema does not have.
func misplacedKey(key string) error {
	if foldsTo(key, sampleNames) {
		return refuse(ErrNotCanonical, "")
	}

	return refuse(ErrUnknownField, "")
}

// maxSampleKey is longer than any key a sample has.
const maxSampleKey = 64

// readKey reads a quoted key into r's own buffer, valid until the next. One holding
// an escape is not what the encoder writes for any key of a sample, which are plain
// lower-case words, and one longer than any of them is a field the schema does not
// have.
func readKey(r *byteSource) ([]byte, error) {
	if err := expect(r, '"'); err != nil {
		return nil, err
	}

	key := r.key[:0]

	for {
		c, err := r.next()

		switch {
		case err != nil:
			return nil, err
		case c == '"':
			return key, nil
		case c == '\\':
			return nil, refuse(ErrNotCanonical, "")
		case c < ' ':
			return nil, refuse(ErrMalformed, "")
		case len(key) == maxSampleKey:
			return nil, refuse(ErrUnknownField, "")
		}

		key = append(key, c)
	}
}

// readInt reads an integer as strconv writes it: an optional minus and digits with
// no leading zero, within an int64. A fraction, an exponent or a number past int64
// is one Decode cannot hold; a null or a minus zero is not what the encoder writes.
func readInt(r *byteSource) (int64, error) {
	c, err := readByte(r)
	if err != nil {
		return 0, err
	}

	negative := c == '-'
	if negative {
		if c, err = r.next(); err != nil {
			return 0, err
		}
	}

	switch {
	case c == 'n' && !negative:
		return 0, refuse(ErrNotCanonical, "")
	case c < '0' || c > '9':
		return 0, refuse(ErrMalformed, "")
	}

	var n uint64

	first, digits := c, 0
	for '0' <= c && c <= '9' {
		digits++
		if digits > 1 && first == '0' {
			// JSON spells no number with a leading zero.
			return 0, refuse(ErrMalformed, "")
		}

		d := uint64(c - '0')
		if n > (math.MaxUint64-d)/10 {
			return 0, refuse(ErrMalformed, "")
		}

		n = n*10 + d

		if c, err = r.next(); err != nil {
			return 0, err
		}
	}

	if c == '.' || c == 'e' || c == 'E' {
		return 0, refuse(ErrMalformed, "")
	}

	r.unread()

	switch {
	case negative && n == 0:
		return 0, refuse(ErrNotCanonical, "")
	case negative && n > 1<<63:
		return 0, refuse(ErrMalformed, "")
	case negative:
		return -int64(n-1) - 1, nil
	case n > math.MaxInt64:
		return 0, refuse(ErrMalformed, "")
	}

	return int64(n), nil
}

// readByte reads the byte where the encoder writes punctuation, a key or a value:
// space there is JSON, and not what the encoder writes.
func readByte(r *byteSource) (byte, error) {
	c, err := r.next()
	if err == nil && (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
		return 0, refuse(ErrNotCanonical, "")
	}

	return c, err
}

// byteSource is the inflated stream as the samples are read from it: a byte at a
// time from a buffer, which is what makes reading them by hand cheaper than
// encoding/json's scan of them.
type byteSource struct {
	r   io.Reader
	buf []byte
	pos int
	// key is where readKey reads a key, which is compared and dropped.
	key [maxSampleKey]byte
}

func (s *byteSource) next() (byte, error) {
	if s.pos == len(s.buf) {
		if err := s.fill(); err != nil {
			return 0, err
		}
	}

	c := s.buf[s.pos]
	s.pos++

	return c, nil
}

// unread gives back the byte next returned last.
func (s *byteSource) unread() { s.pos-- }

// fill reads more of the stream into the buffer, keeping the byte before pos for
// unread. A stream that ends is a value that does not.
func (s *byteSource) fill() error {
	if s.pos > 1 {
		n := copy(s.buf, s.buf[s.pos-1:])
		s.buf, s.pos = s.buf[:n], 1
	}

	for {
		n, err := s.r.Read(s.buf[len(s.buf):cap(s.buf)])
		s.buf = s.buf[:len(s.buf)+n]

		switch {
		case n > 0:
			return nil
		case errors.Is(err, io.EOF):
			return io.ErrUnexpectedEOF
		case err != nil:
			return err
		}
	}
}

// expect reads one byte, which must be want.
func expect(r *byteSource, want byte) error {
	c, err := readByte(r)
	if err != nil {
		return err
	}

	if c != want {
		return refuse(ErrMalformed, "")
	}

	return nil
}

func indexOfHead(key string) int {
	for i, f := range headFields {
		if f.name == key {
			return i
		}
	}

	return -1
}

// foldsTo says key is one of names in another case, which encoding/json would fill
// a field from and the encoder never writes.
func foldsTo(key string, names []string) bool {
	for _, name := range names {
		if strings.EqualFold(key, name) {
			return true
		}
	}

	return false
}

// checkedInflate is the inflated stream as far as it is read: refused past limit,
// and refused where it stops being UTF-8, as Decode refuses the whole. The start
// of a rune a read leaves unfinished is handed over and judged with the next read,
// so the bytes handed over before a fault may end in up to three of one.
type checkedInflate struct {
	r     io.Reader
	limit int
	read  int
	// tail is the start of a rune the next read completes.
	tail []byte
	// seen is every byte read while record is set, which canonicalHead compares; and
	// while it is set no more than maxHeadPrefix is read.
	record bool
	seen   []byte
	// err is the fault the next read raises, found past the bytes handed over.
	err error
}

func (c *checkedInflate) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}

	// THE HEAD'S BUDGET IS ASKED OF THE INFLATER, not cut from what it handed over:
	// a read that ran past it would lose bytes a reader done with the head still
	// wants.
	if c.record {
		room := maxHeadPrefix - c.read
		if room <= 0 {
			c.err = refuse(ErrTooLarge, "")

			return 0, c.err
		}

		if len(p) > room {
			p = p[:room]
		}
	}

	n, err := c.r.Read(p)

	// A FAULT IS RAISED AT ITS BYTE, NOT AT THE READ THAT HOLDS IT: the bytes before
	// it are handed over and the fault comes with the next read, so a reader that
	// stops short of it, as the head's reader stops at the end of the samples, never
	// meets it. Nothing past a fault is handed over but the start of a rune it
	// leaves unfinished, which no reader here takes for JSON's punctuation.
	good := n

	var fault error

	limit := c.limit
	if c.record {
		limit = min(limit, maxHeadPrefix)
	}

	if over := c.read + n - limit; over > 0 {
		good, fault = n-over, refuse(ErrTooLarge, "")
	}

	data := p[:good]
	carried := len(c.tail)

	if carried > 0 {
		data = append(c.tail, data...)
		c.tail = nil
	}

	// The last few bytes may begin a rune the next read ends.
	cut := len(data)
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				cut = i
			}

			break
		}
	}

	switch bad := firstInvalidUTF8(data[:cut]); {
	case bad >= 0:
		good, fault = max(bad-carried, 0), refuse(ErrInvalidUTF8, "")
	case fault == nil && errors.Is(err, io.EOF) && cut < len(data):
		// The stream ends inside a rune.
		good, fault = max(cut-carried, 0), refuse(ErrInvalidUTF8, "")
	default:
		c.tail = append([]byte(nil), data[cut:]...)
	}

	c.read += good

	if c.record {
		c.seen = append(c.seen, p[:good]...)
	}

	if fault != nil {
		c.err = fault
		if good == 0 {
			return 0, fault
		}

		return good, nil
	}

	return good, err
}

// firstInvalidUTF8 is where b stops being UTF-8, or -1 where it does not.
func firstInvalidUTF8(b []byte) int {
	for i := 0; i < len(b); {
		if b[i] < utf8.RuneSelf {
			i++

			continue
		}

		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			return i
		}

		i += size
	}

	return -1
}
