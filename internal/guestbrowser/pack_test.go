package guestbrowser

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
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

		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o600, Size: size, Linkname: e.link,
			Format: tar.FormatPAX}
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
		"a backslash":                   {[]tarEntry{{name: `Default\Cookies`, typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"Login Data":                    {[]tarEntry{dirs[0], {name: "Default/Login Data", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"Web Data":                      {[]tarEntry{dirs[0], {name: "Default/Web Data", typeflag: tar.TypeReg, body: "x"}}, ErrPackInvalid},
		"a directory off the list":      {[]tarEntry{{name: "Default/Cache/", typeflag: tar.TypeDir}}, ErrPackInvalid},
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

			into := t.TempDir()

			err := Unpack(bytes.NewReader(handPack(t, c.entries)), openRoot(t, into), -1, -1)
			if !errors.Is(err, c.want) {
				t.Errorf("Unpack = %v, want %v", err, c.want)
			}

			assertNothingOutside(t, into)
		})
	}
}

// assertNothingOutside fails if anything under dir is off the allowlist or a link.
func assertNothingOutside(t *testing.T, dir string) {
	t.Helper()

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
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

	cases := map[string][]byte{
		"a second gzip stream": append(append([]byte{}, pack...), handPack(t, dirs)...),
		"a trailing byte":      append(append([]byte{}, pack...), 0),
		"half of it":           pack[:len(pack)/2],
		"not gzip":             []byte("Default/Cookies"),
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

	err := unpack(bytes.NewReader(big), openRoot(t, t.TempDir()), -1, -1, int64(len(big))/2, maxProfile)
	if !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a stream past its bound: %v, want ErrPackTooLarge", err)
	}

	small := handPack(t, append(slices.Clone(dirs),
		tarEntry{name: "Default/Session Storage/000003.log", typeflag: tar.TypeReg, body: strings.Repeat("a", 64<<10)}))

	err = unpack(bytes.NewReader(small), openRoot(t, t.TempDir()), -1, -1, MaxPack, 32<<10)
	if !errors.Is(err, ErrPackTooLarge) {
		t.Errorf("a pack that unpacks past a profile's bound: %v, want ErrPackTooLarge", err)
	}

	if err := unpack(bytes.NewReader(small), openRoot(t, t.TempDir()), -1, -1, MaxPack, 64<<10); err != nil {
		t.Errorf("a pack exactly at the bound was refused: %v", err)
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
		into := t.TempDir()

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
