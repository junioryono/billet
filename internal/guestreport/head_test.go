package guestreport

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// headOf is what DecodeHead should read of r: r without what follows its samples.
func headOf(r Report) Report {
	r.Processes, r.Steps, r.Tests = nil, nil, nil

	return r
}

// reportsForHead is reports of each shape the head has: an account with gaps and
// refusals, many samples among busy process rows, and samples alone.
func reportsForHead(tb testing.TB) map[string]Report {
	tb.Helper()

	merge := func(batches []Batch) Report {
		r, err := Merge(batches)
		if err != nil {
			tb.Fatal(err)
		}

		return r
	}

	noSamples := merge(batchesThrough(3))
	noSamples.Samples = nil

	samplesOnly := merge(batchesThrough(3))
	samplesOnly.Processes, samplesOnly.Steps, samplesOnly.Tests = nil, nil, nil

	headOnly := merge(batchesThrough(3))
	headOnly.Samples, headOnly.Processes, headOnly.Steps, headOnly.Tests = nil, nil, nil, nil

	// AN AGENT VERSION THE ENCODER ESCAPES, so the head is compared with what
	// json.Marshal writes for it, HTML escapes and line separators included.
	escaped := merge(batchesThrough(3))
	escaped.AgentVersion = "v<0>&  é"

	// A HEAD OF EVERY GAP A REPORT KEEPS AND THE LONGEST AGENT VERSION, escaped to
	// six bytes a character. With every number of it at 2^53 as well, the largest
	// head the encoder can write comes to about 4.5 KB, well inside maxHeadPrefix.
	var gapped []Batch
	for seq := uint64(1); seq <= 2*MaxReportGaps+1; seq += 2 {
		b := batchAt(seq)
		b.AgentVersion = strings.Repeat("<", MaxNameBytes)
		gapped = append(gapped, b)
	}

	return map[string]Report{
		"gaps":          merge(append(batchesThrough(4), batchAt(7), batchAt(9))),
		"busy":          merge(busyBatches(30)),
		"samples only":  samplesOnly,
		"no samples":    noSamples,
		"head only":     headOnly,
		"escaped agent": escaped,
		"every gap":     merge(gapped),
	}
}

// DECODEHEAD READS THE HEAD DECODE READS, field for field, from every report Decode
// accepts.
func TestDecodeHeadReadsTheHeadDecodeReads(t *testing.T) {
	t.Parallel()

	for name, r := range reportsForHead(t) {
		data, err := Encode(r)
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}

		whole, err := Decode(data)
		if err != nil {
			t.Fatalf("%s: Decode: %v", name, err)
		}

		head, err := DecodeHead(data)
		if err != nil {
			t.Fatalf("%s: DecodeHead: %v", name, err)
		}

		// READ BY THE HEAD'S OWN READER, not by the fallback to Decode, which would
		// read the same head at the cost this exists to avoid; a report with no
		// samples is the one it hands to Decode.
		fast, err := readHead(data)
		switch {
		case name == "no samples" && err == nil:
			t.Errorf("%s: the head's reader read a report with process rows and no samples itself", name)
		case name != "no samples" && (err != nil || !reflect.DeepEqual(fast, head)):
			t.Errorf("%s: the head's reader read %+v (%v), want the head without a fallback", name, fast, err)
		}

		if !reflect.DeepEqual(head, headOf(whole)) {
			t.Errorf("%s: DecodeHead read\n%+v\nwant Decode's head\n%+v", name, head, headOf(whole))
		}

		if (len(head.Samples) == 0) != (name == "no samples" || name == "head only") || head.Batches == 0 {
			t.Errorf("%s: the head read no samples or no account: %+v", name, head)
		}
	}
}

// DECODEHEAD STOPS AT THE FIRST FIELD AFTER THE SAMPLES: it inflates no further, so
// a report whose DEFLATE stream breaks after them is read for its head, through the
// public call, while Decode refuses it. A head that read on would meet the break,
// fall back to Decode, and be refused.
func TestDecodeHeadInflatesOnlyTheHead(t *testing.T) {
	t.Parallel()

	r := mustMerge(t, busyBatches(30))
	raw := marshal(t, r)
	at := bytes.Index(raw, []byte(`,"processes":`))
	if at < 0 || len(raw)-at < len(raw)/2 {
		t.Fatalf("the report's process rows are not most of it (%d of %d bytes from them)", len(raw)-at, len(raw))
	}

	// The readers read ahead by their buffers, so the stream stays whole a little
	// past the samples, and then breaks.
	whole := at + 64<<10
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw[:whole]); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	broken := append(out.Bytes(), bytes.Repeat([]byte{0xff}, 64)...)

	if _, err := Decode(broken); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Decode = %v, want the broken stream refused", err)
	}

	head, err := DecodeHead(broken)
	if err != nil {
		t.Fatalf("DecodeHead read past the samples into the break: %v", err)
	}
	if !reflect.DeepEqual(head, headOf(r)) {
		t.Errorf("DecodeHead read %+v, want %+v", head, headOf(r))
	}
}

// firstSample is the first sample batchAt writes, as the encoder spells it.
const firstSample = `{"at_ms":1760061861000,"cpu_busy_ticks":37,"cpu_total_ticks":800,"mem_used_bytes":2147487744,` +
	`"mem_available_bytes":32212254720,"mem_cached_bytes":1073741825,"disk_read_bytes":65536,` +
	`"disk_write_bytes":4096,"net_rx_bytes":1500,"net_tx_bytes":900}`

// EVERY REFUSAL THAT GUARDS A READER OF THE HEAD IS DECODE'S, with Decode's reason
// and nothing the guest wrote; and a fault after the samples is not read, which is
// the one way DecodeHead admits what Decode refuses.
func TestDecodeHeadRefusesWhatDecodeRefusesInTheHead(t *testing.T) {
	t.Parallel()

	r := mustMerge(t, append(batchesThrough(4), batchAt(7)))
	r.AgentVersion = "v0.14.0-" + marker

	for _, c := range []struct {
		name     string
		from, to string
		json     func(raw []byte) []byte
		data     func(raw, compressed []byte) []byte
		err      error
		where    string
		// afterHead is a fault Decode refuses and DecodeHead never reads.
		afterHead bool
	}{
		{name: "over the encoded bound", data: func(_, _ []byte) []byte { return make([]byte, MaxReportBytes+1) },
			err: ErrTooLarge},
		{name: "over the inflated bound before the samples", from: `"samples":`,
			to: strings.Repeat(" ", MaxReportInflatedBytes) + `"samples":`, err: ErrTooLarge},
		{name: "not DEFLATE", data: func(raw, _ []byte) []byte { return raw }, err: ErrMalformed},
		{name: "a stream cut inside the head", data: func(_, d []byte) []byte { return d[:16] }, err: ErrMalformed},
		{name: "not JSON", json: func([]byte) []byte { return []byte(marker) }, err: ErrMalformed},
		{name: "not an object", json: func(raw []byte) []byte { return append([]byte("["), raw...) }, err: ErrMalformed},
		{name: "invalid UTF-8", from: marker, to: "\xff\xfe" + marker, err: ErrInvalidUTF8},
		{name: "an unknown field", from: `"agent_version"`, to: `"` + marker + `":1,"agent_version"`, err: ErrUnknownField},
		{name: "an unknown field in a sample", from: `"cpu_busy_ticks"`, to: `"` + marker + `":1,"cpu_busy_ticks"`,
			err: ErrUnknownField},
		{name: "an unknown field in what was dropped", from: `"dropped":{`, to: `"dropped":{"` + marker + `":1,`,
			err: ErrUnknownField},
		{name: "a key in another case", from: `"batches"`, to: `"BATCHES"`, err: ErrNotCanonical},
		{name: "a repeated key", from: `"refused":0,`, to: `"refused":0,"refused":0,`, err: ErrNotCanonical},
		{name: "a key out of order", from: `"agent_version":"v0.14.0-` + marker + `",`, to: ``,
			json: func(raw []byte) []byte {
				return bytes.Replace(raw, []byte(`"stride":`), []byte(`"agent_version":"v0.14.0","stride":`), 1)
			}, err: ErrNotCanonical},
		{name: "a null object", from: `"dropped":{"steps":0,"suites":0,"failed_names":0}`, to: `"dropped":null`,
			err: ErrNotCanonical},
		{name: "null samples", from: `"samples":[`, to: `"samples":null,"x":[`, err: ErrNotCanonical},
		{name: "a head field left out", from: `"refused":0,`, to: ``, err: ErrNotCanonical},
		{name: "an escaped head key", from: `"stride":1`, to: `"str` + "\\" + `u0069de":1`, err: ErrNotCanonical},
		{name: "space before the samples key", from: `,"samples":`, to: `, "samples":`, err: ErrNotCanonical},
		{name: "a gap list past its bound", from: `"gaps":[`, to: `"gaps":[` + strings.Repeat(`{},`, 100_000),
			err: ErrTooMany, where: "gaps"},
		{name: "a fraction", from: `"stride":1`, to: `"stride":1.5`, err: ErrMalformed},
		{name: "a string for a number", from: `"stride":1`, to: `"stride":"` + marker + `"`, err: ErrMalformed},
		{name: "too many samples", json: func(raw []byte) []byte {
			at := bytes.Index(raw, []byte(`"samples":[`)) + len(`"samples":[`)
			extra := strings.Repeat(string(marshal(t, Sample{AtMillis: 1}))+",", MaxReportSamples)
			return append(append(append([]byte{}, raw[:at]...), extra...), raw[at:]...)
		}, err: ErrTooMany, where: "samples"},
		{name: "no batch kept", from: `"batches":5`, to: `"batches":0`, err: ErrEmpty, where: "batches"},
		{name: "an account that does not add up", from: `"missing":2`, to: `"missing":3`, err: ErrInconsistent,
			where: "missing"},
		{name: "a sample at time zero", json: func(raw []byte) []byte {
			at := bytes.Index(raw, []byte(`"samples":[{"at_ms":`)) + len(`"samples":[{"at_ms":`)
			end := at + bytes.IndexByte(raw[at:], ',')
			return append(append(append([]byte{}, raw[:at]...), '0'), raw[end:]...)
		}, err: ErrEmpty, where: "samples[0].at_ms"},
		// A SAMPLE SPELLED AS THE ENCODER WOULD NOT SPELL IT, each refused for
		// Decode's own reason.
		{name: "space in a sample", from: firstSample, to: strings.Replace(firstSample, `,`, `, `, 1),
			err: ErrNotCanonical},
		{name: "space before a sample", from: `"samples":[{`, to: `"samples":[ {`, err: ErrNotCanonical},
		{name: "a sample's fields out of order", from: `"mem_used_bytes":2147487744,"mem_available_bytes":32212254720`,
			to: `"mem_available_bytes":32212254720,"mem_used_bytes":2147487744`, err: ErrNotCanonical},
		{name: "a sample's field missing", from: `,"net_tx_bytes":900}`, to: `}`, err: ErrNotCanonical},
		{name: "a sample's field twice", from: `"net_tx_bytes":900}`, to: `"net_tx_bytes":900,"net_tx_bytes":900}`,
			err: ErrNotCanonical},
		{name: "a sample's key in another case", from: `{"at_ms":1760061861000`, to: `{"AT_MS":1760061861000`,
			err: ErrNotCanonical},
		{name: "an escaped sample key", from: `{"at_ms":1760061861000`, to: `{"at` + "\\" + `u005fms":1760061861000`,
			err: ErrNotCanonical},
		{name: "an unknown field after a sample's last", from: `"net_tx_bytes":900}`,
			to: `"net_tx_bytes":900,"` + marker + `":1}`, err: ErrUnknownField},
		{name: "a null in a sample", from: `"mem_cached_bytes":1073741825`, to: `"mem_cached_bytes":null`,
			err: ErrNotCanonical},
		{name: "a minus zero", from: `"mem_cached_bytes":1073741825`, to: `"mem_cached_bytes":-0`, err: ErrNotCanonical},
		{name: "a leading zero", from: `"cpu_busy_ticks":37,`, to: `"cpu_busy_ticks":037,`, err: ErrMalformed},
		{name: "an exponent", from: `"cpu_busy_ticks":37,`, to: `"cpu_busy_ticks":37e0,`, err: ErrMalformed},
		{name: "a fraction in a sample", from: `"cpu_busy_ticks":37,`, to: `"cpu_busy_ticks":37.0,`, err: ErrMalformed},
		{name: "a number past int64", from: `"mem_cached_bytes":1073741825`,
			to: `"mem_cached_bytes":99999999999999999999`, err: ErrMalformed},
		{name: "a string for a sample's number", from: `"mem_cached_bytes":1073741825`,
			to: `"mem_cached_bytes":"1073741825"`, err: ErrMalformed},
		{name: "a negative level", from: `"mem_used_bytes":2147487744`, to: `"mem_used_bytes":-5`, err: ErrOutOfRange,
			where: "samples[0].mem_used_bytes"},
		{name: "a null sample", from: `"samples":[{`, to: `"samples":[null,{`, err: ErrNotCanonical},
		{name: "an empty list of samples", json: func(raw []byte) []byte {
			at := bytes.Index(raw, []byte(`"samples":[`))
			end := at + bytes.Index(raw[at:], []byte(`],"processes"`))
			return append(append(append([]byte{}, raw[:at]...), `"samples":[]`...), raw[end+1:]...)
		}, err: ErrNotCanonical},

		{name: "an agent version too long", from: `"v0.14.0-` + marker + `"`,
			to: `"` + strings.Repeat("v", MaxNameBytes+1) + `"`, err: ErrNameTooLong, where: "agent_version"},

		{name: "an unknown field in a process row", from: `"procs"`, to: `"` + marker + `":1,"procs"`,
			err: ErrUnknownField, afterHead: true},
		{name: "bytes after the stream", data: func(_, d []byte) []byte { return append(d, 0) }, err: ErrMalformed,
			afterHead: true},
		{name: "a second value", json: func(raw []byte) []byte { return append(raw, "{}"...) }, err: ErrMalformed,
			afterHead: true},
		{name: "a space after the samples", from: `],"processes":`, to: `] ,"processes":`, err: ErrNotCanonical,
			afterHead: true},
		{name: "invalid UTF-8 in the process row after the samples", from: `"processes":[{"at_ms":`,
			to: `"processes":[{"` + "\xff" + `":0,"at_ms":`, err: ErrInvalidUTF8, afterHead: true},
		{name: "the process samples before the samples", json: func(raw []byte) []byte {
			samples := bytes.Index(raw, []byte(`,"samples":[`))
			processes := bytes.Index(raw, []byte(`,"processes":[`))
			steps := bytes.Index(raw, []byte(`,"steps":[`))
			out := append([]byte{}, raw[:samples]...)
			out = append(out, raw[processes:steps]...)
			out = append(out, raw[samples:processes]...)
			return append(out, raw[steps:]...)
		}, err: ErrNotCanonical},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			raw := marshal(t, r)
			if c.from != "" || c.to != "" {
				raw = replaced(t, raw, []byte(c.from), []byte(c.to))
			}

			if c.json != nil {
				raw = c.json(raw)
			}

			data := deflated(t, raw)
			if c.data != nil {
				data = c.data(raw, data)
			}

			_, whole := Decode(data)
			if !errors.Is(whole, c.err) {
				t.Fatalf("Decode = %v, want %v: the case is not the fault it names", whole, c.err)
			}

			head, err := DecodeHead(data)
			if c.afterHead {
				if err != nil {
					t.Fatalf("DecodeHead refused a fault after the head: %v", err)
				}

				if !reflect.DeepEqual(head, headOf(r)) {
					t.Errorf("DecodeHead read %+v past a fault after the head, want %+v", head, headOf(r))
				}

				return
			}

			check(t, err, c.err, c.where)

			if err != nil && strings.Contains(err.Error(), marker) {
				t.Errorf("the refusal quotes the guest: %v", err)
			}
		})
	}
}

// A RUNE SPLIT ACROSS TWO READS IS ONE RUNE, and a stream that ends inside one, or
// holds a byte that begins none, is not UTF-8; what is handed over before the fault
// is the stream up to it, however the reads fall.
func TestTheHeadsInflatedStreamIsUTF8AcrossReads(t *testing.T) {
	t.Parallel()

	// least and most bound what a reader hands over before the fault: every whole
	// rune before it, and at most the start of a rune only a later read shows
	// unfinished.
	for _, c := range []struct {
		in          string
		least, most int
	}{
		{"h\xc3\xa9llo \xe2\x98\x83 \xf0\x9f\x98\x80", -1, -1},
		{"h\xffllo", 1, 1},
		{"\xe2\x98\x83\xffxx", 3, 3},
		{"\xe2\x98\x83\xe2\x98x\xff", 3, 5},
		{"\xf0\x9f\x98\x80\xc3", 4, 5},
		{"ends inside a rune \xe2\x98", len("ends inside a rune "), len("ends inside a rune \xe2\x98")},
	} {
		for _, size := range []int{1, 2, 3, 7} {
			for _, eofWithData := range []bool{false, true} {
				var r io.Reader = chunked{strings.NewReader(c.in), size}
				if eofWithData {
					r = iotest.DataErrReader(r)
				}
				in := &checkedInflate{r: r, limit: 1 << 10}

				got, err := io.ReadAll(in)
				where := fmt.Sprintf("%q in reads of %d (EOF with data %t)", c.in, size, eofWithData)
				switch {
				case c.most < 0 && (err != nil || string(got) != c.in):
					t.Errorf("%s read back %q, %v", where, got, err)
				case c.most >= 0 && !errors.Is(err, ErrInvalidUTF8):
					t.Errorf("%s read with %v, want ErrInvalidUTF8", where, err)
				case c.most >= 0 && (!strings.HasPrefix(c.in, string(got)) || len(got) < c.least || len(got) > c.most):
					t.Errorf("%s handed over %q, want a prefix of %d to %d bytes", where, got, c.least, c.most)
				case in.read != len(got):
					t.Errorf("%s counted %d bytes read and handed over %d", where, in.read, len(got))
				}
			}
		}
	}

	in := &checkedInflate{r: strings.NewReader(strings.Repeat("x", 11)), limit: 10}
	if got, err := io.ReadAll(in); !errors.Is(err, ErrTooLarge) || len(got) != 10 {
		t.Errorf("a stream past its limit handed over %d bytes and read with %v, want 10 and ErrTooLarge", len(got),
			err)
	}
}

// chunked hands its reader's bytes over at most size at a time.
type chunked struct {
	r    io.Reader
	size int
}

func (c chunked) Read(p []byte) (int, error) { return c.r.Read(p[:min(len(p), c.size)]) }

// FuzzDecodeHeadAgreesWithDecode holds DecodeHead to Decode: what Decode accepts,
// DecodeHead accepts and reads the same head from, and what DecodeHead refuses
// Decode refuses with the same error, typed and quoting nothing. The head's own
// reader (readHead), which DecodeHead tries first, is held to the same: what Decode
// accepts it reads without falling back, and what it reads is Decode's head
// wherever Decode accepts.
func FuzzDecodeHeadAgreesWithDecode(f *testing.F) {
	reports := reportsForHead(f)
	for name := range reports {
		// A seed this size is one the search can mutate quickly.
		if name == "busy" {
			continue
		}

		r := reports[name]
		data, err := Encode(r)
		if err != nil {
			f.Fatal(err)
		}

		f.Add(fuzzReport, data)
		f.Add(fuzzReport|fuzzJSON, marshal(f, r))
	}

	f.Fuzz(func(t *testing.T, kind uint8, data []byte) {
		if kind&fuzzJSON != 0 {
			data = deflated(t, data)
		}

		head, err := DecodeHead(data)
		if err != nil {
			refusedAsDesigned(t, err)
		}

		fast, fastErr := readHead(data)

		whole, wholeErr := Decode(data)
		if wholeErr != nil {
			if err != nil && err.Error() != wholeErr.Error() {
				t.Fatalf("DecodeHead refused with %q, Decode with %q", err, wholeErr)
			}

			return
		}

		if err != nil {
			t.Fatalf("DecodeHead refused a report Decode accepts: %v", err)
		}

		if !reflect.DeepEqual(head, headOf(whole)) {
			t.Fatalf("DecodeHead read %+v, Decode's head is %+v", head, headOf(whole))
		}

		// A report with no samples may be one the head's reader hands to Decode.
		if len(whole.Samples) == 0 {
			return
		}

		if fastErr != nil {
			t.Fatalf("the head's reader refused a report Decode accepts: %v", fastErr)
		}

		if !reflect.DeepEqual(fast, headOf(whole)) {
			t.Fatalf("the head's reader read %+v, Decode's head is %+v", fast, headOf(whole))
		}
	})
}

// THE HEAD'S BUDGET LOSES NO BYTE: a reader that reads exactly maxHeadPrefix while
// recording, and then stops recording, reads on from the next byte.
func TestTheHeadsBudgetLosesNoByte(t *testing.T) {
	t.Parallel()

	stream := append(bytes.Repeat([]byte("a"), maxHeadPrefix), "rest"...)
	in := &checkedInflate{r: bytes.NewReader(stream), limit: MaxReportInflatedBytes, record: true}

	// One byte first, so the budget is crossed from part way through it.
	head := make([]byte, 0, maxHeadPrefix)
	buf := make([]byte, 2*maxHeadPrefix)
	if n, err := in.Read(buf[:1]); n != 1 || err != nil {
		t.Fatalf("the first byte read %d, %v", n, err)
	}
	head = append(head, buf[0])
	for len(head) < maxHeadPrefix {
		n, err := in.Read(buf)
		if err != nil {
			t.Fatalf("reading the head: %v after %d bytes", err, len(head))
		}
		head = append(head, buf[:n]...)
	}

	in.record = false
	rest, err := io.ReadAll(in)
	if err != nil || string(rest) != "rest" || len(head) != maxHeadPrefix {
		t.Errorf("after a head of %d bytes the rest read %q (%v), want \"rest\"", len(head), rest, err)
	}
}

// THE HEAD'S READER READS NO MORE THAN maxHeadPrefix BEFORE THE SAMPLES, so a head
// padded past it is refused before any field of it is decoded, and DecodeHead
// answers with Decode's refusal.
func TestTheHeadsReaderReadsABoundedPrefix(t *testing.T) {
	t.Parallel()

	raw := marshal(t, mustMerge(t, batchesThrough(3)))
	raw = replaced(t, raw, []byte(`,"samples":`), []byte(","+strings.Repeat(" ", maxHeadPrefix)+`"samples":`))
	data := deflated(t, raw)

	if _, err := readHead(data); !errors.Is(err, ErrTooLarge) {
		t.Errorf("readHead = %v, want a head past its prefix refused as too large", err)
	}

	_, whole := Decode(data)
	if _, err := DecodeHead(data); err == nil || whole == nil || err.Error() != whole.Error() {
		t.Errorf("DecodeHead = %v, want Decode's %v", err, whole)
	}
}

// EVERY SAMPLE FIELD IS A NUMBER THE ENCODER ALWAYS WRITES, which is all the head's
// reader of samples reads: a field of another kind, or one the encoder may leave out,
// would be refused from every report that holds it.
func TestEverySampleFieldIsANumberTheHeadReads(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeFor[Sample]()
	if len(sampleKeys) != typ.NumField() {
		t.Fatalf("the head reads %d sample fields of %d", len(sampleKeys), typ.NumField())
	}

	for i, k := range sampleKeys {
		f := typ.Field(k.index)
		if k.index != i || f.Type.Kind() != reflect.Int64 || f.Tag.Get("json") != k.name {
			t.Errorf("sample field %s (%s, tag %q) is not a number the head reads as %q", f.Name, f.Type,
				f.Tag.Get("json"), k.name)
		}
	}
}
