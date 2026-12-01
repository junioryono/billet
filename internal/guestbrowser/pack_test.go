package guestbrowser

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// profileFiles is a profile as Chrome 158 left one after a sign-in (measured
// 2026-12-01), cut to one file of each kind, with what the pack must keep marked.
var profileFiles = map[string]bool{
	"Default/Cookies":                          true,
	"Default/Cookies-journal":                  false,
	"Default/Network Persistent State":         true,
	"Default/Preferences":                      true,
	"Default/Secure Preferences":               false,
	"Default/TransportSecurity":                true,
	"Default/Login Data":                       false,
	"Default/Login Data For Account":           false,
	"Default/Web Data":                         false,
	"Default/Account Web Data":                 false,
	"Default/History":                          false,
	"Default/Favicons":                         false,
	"Default/Local Storage/leveldb/000003.log": true,
	"Default/Local Storage/leveldb/CURRENT":    true,
	"Default/Local Storage/leveldb/LOCK":       false,
	"Default/Local Storage/leveldb/LOG":        false,
	"Default/Session Storage/000003.log":       true,
	"Default/IndexedDB/http_127.0.0.1_18080.indexeddb.leveldb/MANIFEST-000001": true,
	"Default/Service Worker/Database/000003.log":                               true,
	"Default/Service Worker/ScriptCache/2cc80dabc69f58b6_0":                    true,
	"Default/Service Worker/CacheStorage/c02a/index":                           false,
	"Default/Cache/Cache_Data/index":                                           false,
	"Default/Code Cache/js/index":                                              false,
	"Default/GPUCache/index":                                                   false,
	"Default/Extensions/abc/1.0/manifest.json":                                 false,
	"Default/Sessions/Session_1":                                               false,
	"Local State":                                                              false,
	"DevToolsActivePort":                                                       false,
	"Default/SomethingAFutureChromeAdds":                                       false,
}

// makeProfile writes profileFiles under a new directory, each holding its own name.
func makeProfile(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	for name := range profileFiles {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte("contents of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = root.Close() })

	return root
}

func packOf(t *testing.T, dir string) []byte {
	t.Helper()

	var buf bytes.Buffer
	if err := Pack(openRoot(t, dir), &buf); err != nil {
		t.Fatalf("Pack: %v", err)
	}

	return buf.Bytes()
}

// listing is a pack's entries: a directory's name ends in a slash.
func listing(t *testing.T, pack []byte) []string {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(pack))
	if err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(zr)

	var names []string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			t.Fatal(err)
		}

		names = append(names, hdr.Name)
	}

	return names
}

// A PACK CONTAINS ONLY WHAT IS LISTED, checked by listing it: no Login Data, no Web Data,
// no history, no cache, no lock and nothing a later Chrome adds.
func TestAPackHoldsOnlyTheAllowlistedFiles(t *testing.T) {
	t.Parallel()

	var files []string

	for _, name := range listing(t, packOf(t, makeProfile(t))) {
		if !strings.HasSuffix(name, "/") {
			files = append(files, name)
		}
	}

	var want []string

	for name, kept := range profileFiles {
		if kept {
			want = append(want, name)
		}
	}

	sort.Strings(files)
	sort.Strings(want)

	if !slices.Equal(files, want) {
		t.Errorf("the pack holds\n%q\nwant\n%q", files, want)
	}
}

func TestAPackRestoresWhatItHolds(t *testing.T) {
	t.Parallel()

	pack := packOf(t, makeProfile(t))
	into := t.TempDir()

	if err := Unpack(bytes.NewReader(pack), openRoot(t, into), -1, -1); err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	for name, kept := range profileFiles {
		data, err := os.ReadFile(filepath.Join(into, filepath.FromSlash(name)))

		switch {
		case kept && (err != nil || string(data) != "contents of "+name):
			t.Errorf("%s restored as %q, %v", name, data, err)
		case !kept && !errors.Is(err, fs.ErrNotExist):
			t.Errorf("%s was restored, and is not saved", name)
		}
	}
}

// A LINK IN A SAVED TREE REFUSES THE PACK, since what it stands for would be missing; a
// link anywhere else is not saved and refuses nothing.
func TestALinkInASavedTreeRefusesThePack(t *testing.T) {
	t.Parallel()

	dir := makeProfile(t)
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "Default", "Session Storage", "000004.log")); err != nil {
		t.Fatal(err)
	}

	if err := Pack(openRoot(t, dir), io.Discard); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("Pack = %v, want ErrPackInvalid", err)
	}

	other := makeProfile(t)
	if err := os.Symlink("/etc/passwd", filepath.Join(other, "Default", "Elsewhere")); err != nil {
		t.Fatal(err)
	}

	if err := Pack(openRoot(t, other), io.Discard); err != nil {
		t.Errorf("a link outside what is saved refused the pack: %v", err)
	}
}

// tarEntry is one entry of a hand-made pack.
type tarEntry struct {
	name     string
	typeflag byte
	body     string
	size     int64
	link     string
}

// handPack is a gzip tar of entries, written as a hostile pack would be.
func handPack(t *testing.T, entries []tarEntry) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	for _, e := range entries {
		size := int64(len(e.body))
		if e.size != 0 {
			size = e.size
		}

		if e.typeflag != tar.TypeReg {
			size = 0
		}

		// AS PACK WRITES IT: a file's mode 0600, a directory's 0700, no format named.
		mode := int64(0o600)
		if e.typeflag == tar.TypeDir {
			mode = 0o700
		}

		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: mode, Size: size, Linkname: e.link}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}

		if e.typeflag == tar.TypeReg && e.size == 0 {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := tw.Close(); err != nil && !strings.Contains(err.Error(), "missed writing") {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

var dirs = []tarEntry{
	{name: "Default/", typeflag: tar.TypeDir},
	{name: "Default/Session Storage/", typeflag: tar.TypeDir},
}

// AN UNPACK REFUSES ANYTHING A PACK WOULD NOT HAVE WRITTEN.
func TestUnpackRefusesWhatAPackWouldNotHold(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		entries []tarEntry
		want    error
	}{
		"an absolute name":      {[]tarEntry{{name: "/etc/cron.d/x", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"a climb out":           {[]tarEntry{{name: "../x", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"a climb in the middle": {[]tarEntry{{name: "Default/../../x", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"a name that is not clean": {
			[]tarEntry{{name: "Default//Cookies", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid,
		},
		"a backslash":              {[]tarEntry{{name: `Default\Cookies`, typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"Login Data":               {[]tarEntry{dirs[0], {name: "Default/Login Data", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"Web Data":                 {[]tarEntry{dirs[0], {name: "Default/Web Data", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"a directory off the list": {[]tarEntry{dirs[0], {name: "Default/Cache/", typeflag: tar.TypeDir}}, ErrPackInvalid},
		"a name only cleaning reveals": {
			[]tarEntry{dirs[0], dirs[1], {name: "Default/Session Storage/../Login Data", typeflag: tar.TypeReg, body: "x"}},
			ErrPackInvalid,
		},
		"a directory twice": {[]tarEntry{dirs[0], dirs[0]}, ErrPackInvalid},
		"a directory where a listed file is": {
			[]tarEntry{dirs[0], {name: "Default/Cookies/", typeflag: tar.TypeDir}}, ErrPackInvalid,
		},
		"a file where a tree is": {
			[]tarEntry{dirs[0], {name: "Default/IndexedDB", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid,
		},
		"a file before its directory": {
			[]tarEntry{{name: "Default/Cookies", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid,
		},
		"a directory without its slash": {[]tarEntry{{name: "Default", typeflag: tar.TypeDir}}, ErrPackInvalid},
		"a symlink": {
			[]tarEntry{dirs[0], {name: "Default/Cookies", typeflag: tar.TypeSymlink, link: "/etc/shadow"}}, ErrPackInvalid,
		},
		"a hard link": {
			[]tarEntry{dirs[0], {name: "Default/Cookies", typeflag: tar.TypeLink, link: "/etc/shadow"}}, ErrPackInvalid,
		},
		"a device": {[]tarEntry{dirs[0], {name: "Default/Cookies", typeflag: tar.TypeChar}}, ErrPackInvalid},
		"a FIFO":   {[]tarEntry{dirs[0], {name: "Default/Cookies", typeflag: tar.TypeFifo}}, ErrPackInvalid},
		"a file twice": {
			[]tarEntry{dirs[0], {name: "Default/Cookies", typeflag: tar.TypeReg, body: "a"},
				{name: "Default/Cookies", typeflag: tar.TypeReg, body: "b"}}, ErrPackInvalid,
		},
		"a file where its directory is": {
			[]tarEntry{{name: "Default", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid,
		},
		"a file larger than a profile may be": {
			[]tarEntry{dirs[0], dirs[1], {name: "Default/Session Storage/x", typeflag: tar.TypeReg, size: maxProfile + 1}},
			ErrPackTooLarge,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			into := intoWithCanary(t)

			err := Unpack(bytes.NewReader(handPack(t, c.entries)), openRoot(t, into), -1, -1)
			if !errors.Is(err, c.want) {
				t.Errorf("Unpack = %v, want %v", err, c.want)
			}

			assertNothingOutside(t, into)
		})
	}
}

// intoWithCanary is an empty profile directory inside a directory that holds nothing
// else but a canary, so a write beside the profile is seen.
func intoWithCanary(t *testing.T) string {
	t.Helper()

	parent := t.TempDir()
	into := filepath.Join(parent, "profile")

	if err := os.Mkdir(into, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(parent, "canary"), []byte("canary"), 0o600); err != nil {
		t.Fatal(err)
	}

	return into
}

// assertNothingOutside fails if anything under dir is off the allowlist or a link, or if
// dir's parent holds anything but dir and its canary.
func assertNothingOutside(t *testing.T, dir string) {
	t.Helper()

	// BESIDE THE PROFILE, ITS CANARY AND NOTHING ELSE, always: a canary gone is a write
	// beside the profile too, and a read that failed is a failure, never a pass.
	siblings, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatalf("could not read beside the profile: %v", err)
	}

	var names []string
	for _, e := range siblings {
		names = append(names, e.Name())
	}

	if want := []string{"canary", filepath.Base(dir)}; !slices.Equal(names, want) {
		t.Errorf("beside the profile are %q, want %q", names, want)
	}

	if data, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "canary")); err != nil || string(data) != "canary" {
		t.Errorf("the canary beside the profile is %q, %v", data, err)
	}

	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if path == dir {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		rel = filepath.ToSlash(rel)

		if d.Type()&fs.ModeSymlink != 0 || (!packAllowed(rel) && !packAncestor(rel)) {
			t.Errorf("the unpack left %s", rel)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("could not read what the unpack left: %v", err)
	}
}

func TestUnpackRefusesBytesAfterThePack(t *testing.T) {
	t.Parallel()

	pack := packOf(t, makeProfile(t))

	// JUNK AFTER THE TAR'S END, inside the same gzip member.
	var inner bytes.Buffer

	zw := gzip.NewWriter(&inner)
	tw := tar.NewWriter(zw)

	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "Default/", Mode: 0o700}); err != nil {
		t.Fatal(err)
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := zw.Write([]byte("junk inside the member")); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	cases := map[string][]byte{
		"junk inside the gzip member": inner.Bytes(),
		"a second gzip stream":        append(append([]byte{}, pack...), handPack(t, dirs)...),
		"a trailing byte":             append(append([]byte{}, pack...), 0),
		"half of it":                  pack[:len(pack)/2],
		"not gzip":                    []byte("Default/Cookies"),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if err := Unpack(bytes.NewReader(data), openRoot(t, t.TempDir()), -1, -1); !errors.Is(err, ErrPackInvalid) {
				t.Errorf("Unpack = %v, want ErrPackInvalid", err)
			}
		})
	}
}

// A STREAM PAST ITS BOUND IS REFUSED AS IT ARRIVES, and so is one that unpacks past
// what a profile may be, however well it compresses.
func TestUnpackRefusesAStreamPastItsBounds(t *testing.T) {
	t.Parallel()

	noise := make([]byte, 64<<10)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}

	big := handPack(t, append(slices.Clone(dirs),
		tarEntry{name: "Default/Session Storage/000003.log", typeflag: tar.TypeReg, body: string(noise)}))

	err := unpack(bytes.NewReader(big), openRoot(t, t.TempDir()), -1, -1, int64(len(big))/2, maxProfile, maxProfile)
	if !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a stream past its bound: %v, want ErrPackTooLarge", err)
	}

	small := handPack(t, append(slices.Clone(dirs),
		tarEntry{name: "Default/Session Storage/000003.log", typeflag: tar.TypeReg, body: strings.Repeat("a", 64<<10)}))

	err = unpack(bytes.NewReader(small), openRoot(t, t.TempDir()), -1, -1, MaxPack, 32<<10, maxProfile)
	if !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a pack that unpacks past a profile's bound: %v, want ErrPackTooLarge", err)
	}

	if err := unpack(bytes.NewReader(small), openRoot(t, t.TempDir()), -1, -1, MaxPack, 64<<10, maxProfile); err != nil {
		t.Errorf("a pack exactly at the bound was refused: %v", err)
	}

	// HEADERS COUNT TOO: a pack of tiny files whose extended headers make it far larger
	// unpacked than its files are refused as it is read.
	var headers []tarEntry

	headers = append(headers, slices.Clone(dirs)...)

	for i := range 64 {
		headers = append(headers, tarEntry{name: fmt.Sprintf("Default/Session Storage/%s%d", strings.Repeat("n", 200), i),
			typeflag: tar.TypeReg, body: "x"})
	}

	packed := handPack(t, headers)

	err = unpack(bytes.NewReader(packed), openRoot(t, t.TempDir()), -1, -1, MaxPack, maxProfile, 16<<10)
	if !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a pack whose headers unpack past the bound: %v, want ErrPackTooLarge", err)
	}

	if err := unpack(bytes.NewReader(packed), openRoot(t, t.TempDir()), -1, -1, MaxPack, maxProfile, 1<<20); err != nil {
		t.Errorf("the same pack within its bound was refused: %v", err)
	}
}

// A PACK OF WHAT PACK WOULD NOT WRITE IS REFUSED AT THE SOURCE: a file with another
// name, a link in place of a directory on the way, a name restore would refuse.
func TestPackRefusesAProfileItCouldNotRestore(t *testing.T) {
	t.Parallel()

	cases := map[string]func(t *testing.T, dir string){
		"a file with a second name": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Link(filepath.Join(dir, "Default", "History"),
				filepath.Join(dir, "Default", "Session Storage", "000099.log")); err != nil {
				t.Fatal(err)
			}
		},
		"a link where a directory on the way is": func(t *testing.T, dir string) {
			t.Helper()

			other := t.TempDir()
			if err := os.Rename(filepath.Join(dir, "Default"), filepath.Join(other, "Default")); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(filepath.Join(other, "Default"), filepath.Join(dir, "Default")); err != nil {
				t.Fatal(err)
			}
		},
		"a name restore refuses": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(dir, "Default", "Session Storage")+`/a\b`, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a directory where a listed file is": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Remove(filepath.Join(dir, "Default", "Cookies")); err != nil {
				t.Fatal(err)
			}

			if err := os.Mkdir(filepath.Join(dir, "Default", "Cookies"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}

	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := makeProfile(t)
			spoil(t, dir)

			if err := Pack(openRoot(t, dir), io.Discard); !errors.Is(err, ErrPackInvalid) {
				t.Errorf("Pack = %v, want ErrPackInvalid", err)
			}
		})
	}
}

// EVERY PACK RESTORES: what Pack writes, Unpack takes whole.
func TestEveryPackRoundTrips(t *testing.T) {
	t.Parallel()

	if err := Unpack(bytes.NewReader(packOf(t, makeProfile(t))), openRoot(t, t.TempDir()), -1, -1); err != nil {
		t.Errorf("a pack did not restore: %v", err)
	}
}

// A WRITE PAST MaxPack IS REFUSED AS IT IS MADE.
func TestALimitWriterRefusesPastItsBound(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	w := &limitWriter{w: &buf, n: 4}

	if n, err := w.Write([]byte("four")); err != nil || n != 4 {
		t.Fatalf("a write to the bound: %d, %v", n, err)
	}

	if _, err := w.Write([]byte("x")); !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a write past the bound: %v, want ErrPackTooLarge", err)
	}
}

// FuzzUnpack holds Unpack to its one property: whatever it is given, nothing it leaves
// is a link or off the allowlist.
func FuzzUnpack(f *testing.F) {
	dir := f.TempDir()

	for name := range profileFiles {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			f.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			f.Fatal(err)
		}
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		f.Fatal(err)
	}

	var buf bytes.Buffer
	if err := Pack(root, &buf); err != nil {
		f.Fatal(err)
	}

	_ = root.Close()

	f.Add(buf.Bytes())
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		into := intoWithCanary(t)

		r, err := os.OpenRoot(into)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		// WHATEVER IT ANSWERS, the property is about what it left.
		_ = Unpack(bytes.NewReader(data), r, -1, -1) //nolint:errcheck // the property is what it left
		assertNothingOutside(t, into)
	})
}

// A PACK IS HELD AS IT IS MADE TO THE BOUND ITS RESTORE HOLDS IT TO, HEADERS AND ALL, so
// no save answers a pack its restore would refuse; and one within it restores within it.
func TestAPackIsHeldToTheBoundItsRestoreHolds(t *testing.T) {
	t.Parallel()

	dir := makeProfile(t)

	var whole bytes.Buffer
	if err := pack(openRoot(t, dir), &whole, maxProfile+tarOverhead); err != nil {
		t.Fatal(err)
	}

	zr, err := gzip.NewReader(bytes.NewReader(whole.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	expanded, err := io.Copy(io.Discard, zr)
	if err != nil {
		t.Fatal(err)
	}

	if err := pack(openRoot(t, dir), io.Discard, expanded-1); !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a pack one byte past its bound: %v, want ErrPackTooLarge", err)
	}

	var exact bytes.Buffer
	if err := pack(openRoot(t, dir), &exact, expanded); err != nil {
		t.Fatalf("a pack exactly at its bound: %v", err)
	}

	if err := unpack(bytes.NewReader(exact.Bytes()), openRoot(t, t.TempDir()), -1, -1, MaxPack, maxProfile,
		expanded); err != nil {
		t.Errorf("a pack made within a bound was refused under the same bound: %v", err)
	}
}

// overflowing hands back more than it is asked for: what a bounded reader must never
// pass on.
type overflowing struct{}

func (overflowing) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}

	return len(p), nil
}

// A BOUNDED STREAM HANDS ON NO BYTE PAST ITS BOUND, AND REFUSES EVERY READ AFTER IT,
// so a reader that forgives an error on a full read meets one on its next.
func TestABoundedStreamHandsOnNothingPastItsBound(t *testing.T) {
	t.Parallel()

	c := &countingReader{r: overflowing{}, limit: 10}

	buf := make([]byte, 64)

	n, err := c.Read(buf)
	if n > 10 || !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("the read past the bound: %d bytes, %v; want at most 10 and ErrPackTooLarge", n, err)
	}

	if n, err := c.Read(buf); n != 0 || !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("the read after: %d bytes, %v; want none and ErrPackTooLarge", n, err)
	}

	// A STREAM ONE BYTE PAST ITS BOUND, THEN AT ITS END: the read that crossed the bound
	// filled its buffer, which a tar reader forgives, so the read after must refuse too,
	// not answer the end.
	past := &countingReader{r: strings.NewReader("01234567890"), limit: 10}

	if n, err := past.Read(make([]byte, 10)); n != 10 || err != nil {
		t.Errorf("a full read to the bound: %d bytes, %v", n, err)
	}

	if n, err := past.Read(buf); n != 0 || !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("the read that went past the bound: %d bytes, %v; want ErrPackTooLarge", n, err)
	}

	if n, err := past.Read(buf); n != 0 || !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("the read after a stream went past its bound and ended: %d bytes, %v; want ErrPackTooLarge", n, err)
	}

	exact := &countingReader{r: strings.NewReader("0123456789"), limit: 10}
	if got, err := io.ReadAll(exact); err != nil || string(got) != "0123456789" {
		t.Errorf("a stream exactly at its bound: %q, %v", got, err)
	}
}

// A PACK WHOSE NAMES CANNOT BE WHAT THEY SAY IS A BAD PACK, NOT A BAD DISK: a file
// named as a directory's parent, a name too long for any filesystem.
func TestAPacksImpossibleNamesAreNotTheGuestsFault(t *testing.T) {
	t.Parallel()

	for name, entries := range map[string][]tarEntry{
		"a file under a file": {dirs[0], dirs[1], {name: "Default/Session Storage/a", typeflag: tar.TypeReg, body: "x"},
			{name: "Default/Session Storage/a/b", typeflag: tar.TypeReg, body: "x"}},
		"a name too long": {dirs[0], dirs[1],
			{name: "Default/Session Storage/" + strings.Repeat("n", 300), typeflag: tar.TypeReg, body: "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := Unpack(bytes.NewReader(handPack(t, entries)), openRoot(t, t.TempDir()), -1, -1)
			if !errors.Is(err, ErrPackInvalid) {
				t.Errorf("Unpack = %v, want ErrPackInvalid", err)
			}
		})
	}
}

// A NAME A LATER PACK COULD NOT WALK IS REFUSED: what restores must save again.
func TestUnpackRefusesANameAPackCouldNotWalk(t *testing.T) {
	t.Parallel()

	entries := []tarEntry{dirs[0], dirs[1], {name: "Default/Session Storage/\xff/", typeflag: tar.TypeDir}}

	into := intoWithCanary(t)

	if err := Unpack(bytes.NewReader(handPack(t, entries)), openRoot(t, into), -1, -1); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("Unpack = %v, want ErrPackInvalid", err)
	}

	assertNothingOutside(t, into)
}

// A DIRECTORY HEADER DECLARING A SIZE IS NOT ONE PACK WRITES.
func TestUnpackRefusesADirectoryWithASize(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "Default/", Mode: 0o700, Size: 0}); err != nil {
		t.Fatal(err)
	}

	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	// THE SIZE FIELD WRITTEN BY HAND into the gzip's tar, since the writer refuses one.
	raw := gunzip(t, buf.Bytes())
	copy(raw[124:136], fmt.Sprintf("%011o\x00", 512))
	fixChecksum(raw[:512])

	into := intoWithCanary(t)

	if err := Unpack(bytes.NewReader(gzipped(t, raw)), openRoot(t, into), -1, -1); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("Unpack = %v, want ErrPackInvalid", err)
	}
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// fixChecksum writes a tar header block's checksum for what it now holds.
func fixChecksum(block []byte) {
	copy(block[148:156], "        ")

	sum := 0
	for _, c := range block {
		sum += int(c)
	}

	copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
}

// AN EXTENDED RECORD PACK'S WRITER NEVER GIVES IS REFUSED: a sparse member is one.
func TestUnpackRefusesAnExtendedRecordPackNeverWrites(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	for _, hdr := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "Default/", Mode: 0o700},
		{Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o600, Size: 1, Format: tar.FormatPAX,
			PAXRecords: map[string]string{"SCHILY.xattr.user.x": "y"}},
	} {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}

		if hdr.Size > 0 {
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	into := intoWithCanary(t)

	if err := Unpack(bytes.NewReader(buf.Bytes()), openRoot(t, into), -1, -1); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("Unpack = %v, want ErrPackInvalid", err)
	}
}

// A HEADER PACK NEVER WRITES IS REFUSED, whatever it holds: a link name on a file, an
// owner, a mode Pack does not give, a format it does not write.
func TestUnpackRefusesAHeaderPackNeverWrites(t *testing.T) {
	t.Parallel()

	for name, hdr := range map[string]tar.Header{
		"a file naming a link":        {Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o600, Linkname: "/etc/shadow"},
		"a file with an owner":        {Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o600, Uid: 1000},
		"a file of another mode":      {Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o755},
		"a file of GNU's format":      {Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o600, Format: tar.FormatGNU},
		"a file with a device number": {Typeflag: tar.TypeReg, Name: "Default/Cookies", Mode: 0o600, Devmajor: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer

			zw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(zw)

			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "Default/", Mode: 0o700}); err != nil {
				t.Fatal(err)
			}

			if err := tw.WriteHeader(&hdr); err != nil {
				t.Fatal(err)
			}

			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}

			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}

			into := intoWithCanary(t)

			if err := Unpack(bytes.NewReader(buf.Bytes()), openRoot(t, into), -1, -1); !errors.Is(err, ErrPackInvalid) {
				t.Errorf("Unpack = %v, want ErrPackInvalid", err)
			}
		})
	}
}
