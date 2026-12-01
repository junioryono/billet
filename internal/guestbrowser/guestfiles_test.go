package guestbrowser

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// THE BARRIER'S PROOF IS A REGULAR FILE ITS OWNER OWNS, and everything else refuses.
func TestOnlyARegularMarkerOfItsOwnerProvesTheBarrier(t *testing.T) {
	t.Parallel()

	// BY ITS OWN PATH, not the link a temporary directory may be reached by (/var on
	// macOS): a directory on the way that is a link is refused.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	me := uint32(os.Getuid())

	marker := filepath.Join(dir, "unique")
	if err := os.WriteFile(marker, []byte("digests\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := proveUnique(marker, me); err != nil {
		t.Fatalf("a marker of its owner's refused: %v", err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(marker, link); err != nil {
		t.Fatal(err)
	}

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		path  string
		owner uint32
	}{
		"absent":           {filepath.Join(dir, "absent"), me},
		"a link to it":     {link, me},
		"a directory":      {dir, me},
		"a FIFO":           {fifo, me},
		"another's marker": {marker, me + 1},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			done := make(chan error, 1)

			go func() { done <- proveUnique(c.path, c.owner) }()

			select {
			case err := <-done:
				if !errors.Is(err, ErrNotUnique) {
					t.Errorf("proveUnique = %v, want ErrNotUnique", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("proveUnique waited on what it was given")
			}
		})
	}
}

func TestThePolicyIsInstalledAndReadBack(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	me := uint32(os.Getuid())
	dir := filepath.Join(base, "policies", "managed")

	// AN ACCOUNT OF ANOTHER ID, as any is to the engine.
	if err := installPolicy(dir, me, browserAccountID-1, browserAccountID-1); err != nil {
		t.Fatalf("installPolicy: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, policyFile))
	if err != nil {
		t.Fatal(err)
	}

	var policy map[string]any
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}

	for _, off := range []string{"PasswordManagerEnabled", "AutofillAddressEnabled", "AutofillCreditCardEnabled"} {
		if policy[off] != false {
			t.Errorf("%s is %v, want false", off, policy[off])
		}
	}

	if policy["RestoreOnStartup"] != float64(1) {
		t.Errorf("RestoreOnStartup is %v, want 1", policy["RestoreOnStartup"])
	}

	// INSTALLED AGAIN OVER ITSELF, as every launch does.
	if err := installPolicy(dir, me, browserAccountID, browserAccountID); err != nil {
		t.Errorf("a second install: %v", err)
	}

	// A DIRECTORY ANOTHER ACCOUNT COULD WRITE, OR A POLICY FILE IT COULD, IS NO PLACE FOR
	// THE POLICY.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := installPolicy(dir, me, browserAccountID, browserAccountID); err == nil {
		t.Error("the policy was installed in a directory another account may write")
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "other"), []byte(`{}`), 0o666); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(dir, "other"), 0o666); err != nil {
		t.Fatal(err)
	}

	if err := installPolicy(dir, me, browserAccountID, browserAccountID); err == nil {
		t.Error("the policy was relied on beside a policy file another account may write")
	}
}

// THE FONT DIGEST CHANGES WITH ANY FONT, LINK OR DIRECTORY, AND WITH NOTHING ELSE.
func TestTheFontDigestFollowsTheFonts(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fonts := filepath.Join(root, "fonts")
	conf := filepath.Join(root, "conf")

	for _, d := range []string{filepath.Join(fonts, "truetype"), conf} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	font := filepath.Join(fonts, "truetype", "a.ttf")
	if err := os.WriteFile(font, []byte("font bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../avail/10-x.conf", filepath.Join(conf, "10-x.conf")); err != nil {
		t.Fatal(err)
	}

	dirs := []string{conf, fonts, filepath.Join(root, "absent")}

	digest := func() string {
		t.Helper()

		d, err := FontDigest(dirs)
		if err != nil {
			t.Fatalf("FontDigest: %v", err)
		}

		return d
	}

	first := digest()
	if !fontsDigest.MatchString(first) || digest() != first {
		t.Fatalf("the digest %q is not a stable sha256", first)
	}

	if err := os.WriteFile(font, []byte("other bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	second := digest()
	if second == first {
		t.Error("a font's contents changed and the digest did not")
	}

	if err := os.Remove(filepath.Join(conf, "10-x.conf")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../avail/20-y.conf", filepath.Join(conf, "10-x.conf")); err != nil {
		t.Fatal(err)
	}

	third := digest()
	if third == second {
		t.Error("a configuration link changed and the digest did not")
	}

	if err := os.Mkdir(filepath.Join(root, "absent"), 0o755); err != nil {
		t.Fatal(err)
	}

	if digest() == third {
		t.Error("an absent directory and an empty one have one digest")
	}
}

// THE DISPLAY'S COOKIE FILE IS ONE FamilyWild ENTRY, which admits its holder on any
// display number Xvfb chooses.
func TestTheDisplayCookieIsOneWildEntry(t *testing.T) {
	t.Parallel()

	a, err := xauthority()
	if err != nil {
		t.Fatal(err)
	}

	b, err := xauthority()
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Equal(a, b) {
		t.Error("two cookies are the same")
	}

	r := bytes.NewReader(a)

	var family uint16
	if err := binary.Read(r, binary.BigEndian, &family); err != nil || family != 0xffff {
		t.Fatalf("family %#x, %v; want FamilyWild", family, err)
	}

	var fields [][]byte

	for range 4 {
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			t.Fatal(err)
		}

		f := make([]byte, n)
		if _, err := r.Read(f); err != nil && n > 0 {
			t.Fatal(err)
		}

		fields = append(fields, f)
	}

	if len(fields[0]) != 0 || len(fields[1]) != 0 || string(fields[2]) != "MIT-MAGIC-COOKIE-1" || len(fields[3]) != 16 {
		t.Errorf("the entry is %q", fields)
	}

	if r.Len() != 0 {
		t.Errorf("%d bytes after the entry", r.Len())
	}
}

// A FONT LINK IS WHAT IT LEADS TO: a font changed behind an unchanged link changes the
// digest, and a link to a directory the digest does not read is no digest.
func TestAFontLinkIsDigestedByWhatItLeadsTo(t *testing.T) {
	t.Parallel()

	fonts, elsewhere := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "font.ttf")

	if err := os.WriteFile(target, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(fonts, "font.ttf")); err != nil {
		t.Fatal(err)
	}

	before, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(target, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}

	after, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if before == after {
		t.Error("a font changed behind its link left the digest as it was")
	}

	// A DIRECTORY THE TARGET IS REACHED THROUGH, closed to the account, is a font Chrome
	// cannot load: the digest says so.
	if err := os.Chmod(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}

	closed, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if closed == after {
		t.Error("the directory a linked font is reached through was closed and the digest stayed as it was")
	}

	// AND A DIRECTORY HOLDING A LINK IT IS RESOLVED THROUGH, which the target's own
	// ancestors do not name.
	hop := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(hop, "to")); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(fonts, "font.ttf")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(hop, "to", "font.ttf"), filepath.Join(fonts, "font.ttf")); err != nil {
		t.Fatal(err)
	}

	through, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(hop, 0o700); err != nil {
		t.Fatal(err)
	}

	hidden, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if hidden == through {
		t.Error("the directory of a link a font is reached through was closed and the digest stayed as it was")
	}

	if err := os.Symlink(elsewhere, filepath.Join(fonts, "more")); err != nil {
		t.Fatal(err)
	}

	if _, err := FontDigest([]string{fonts}); err == nil {
		t.Error("a link to a directory the digest does not read was digested")
	}
}

// ANOTHER POLICY FILE SETTING ONE OF THE ENGINE'S POLICIES OTHERWISE REFUSES THE LAUNCH:
// which of two files Chrome believes is not the engine's to know. One that agrees, one
// that sets something else and one Chrome cannot parse change nothing.
func TestAnotherPolicyFileSettingAPolicyOtherwiseIsRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"agrees":                {`{"PasswordManagerEnabled": false}`, true},
		"agrees after a BOM":    {"\xef\xbb\xbf" + `{"PasswordManagerEnabled": false}`, true},
		"sets another":          {`{"HomepageLocation": "https://example.com"}`, true},
		"saves passwords":       {`{"PasswordManagerEnabled": true}`, false},
		"restores nothing":      {`{"RestoreOnStartup": 5}`, false},
		"cannot be read":        {`{`, false},
		"with a trailing comma": {`{"PasswordManagerEnabled": true,}`, false},
		"not an object":         {`[]`, false},
		"null":                  {`null`, false},
		"empty":                 {`{}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// NO .json: Chrome reads every file in the directory, whatever its name.
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(dir, "zz-local-policy"), []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := installPolicy(dir, uint32(os.Getuid()), browserAccountID, browserAccountID); (err == nil) != c.ok {
				t.Errorf("installPolicy = %v, want accepted %v", err, c.ok)
			}
		})
	}
}

// A FILE CHROME'S ACCOUNT CANNOT READ IS ONE CHROME CANNOT APPLY, and is left where it
// is: an install of the engine's own that did not finish, root's alone, among them.
func TestAPolicyFileTheAccountCannotReadIsLeftAlone(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	staged := filepath.Join(dir, ".durable-123")
	if err := os.WriteFile(staged, []byte(`{"PasswordManagerEnabled": tr`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := installPolicy(dir, uint32(os.Getuid()), browserAccountID, browserAccountID); err != nil {
		t.Fatalf("installPolicy beside a file the account cannot read: %v", err)
	}

	if _, err := os.Lstat(staged); err != nil {
		t.Errorf("a file that is not the engine's to remove was removed: %v", err)
	}

	// READABLE BY THE ACCOUNT, the same bytes are a policy Chrome would read, and refuse.
	if err := os.Chmod(staged, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installPolicy(dir, uint32(os.Getuid()), browserAccountID, browserAccountID); err == nil {
		t.Error("a file the account can read and the engine cannot was taken")
	}
}

// browserAccountID is the browser account's uid and gid as these tests name it: no
// account the test's files belong to.
const browserAccountID = 65534

// WHO MAY READ A FONT IS PART OF THE DIGEST: the same bytes the browser's account can no
// longer read are another set of fonts.
func TestTheFontDigestChangesWithWhoMayReadAFont(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	font := filepath.Join(dir, "font.ttf")

	if err := os.WriteFile(font, []byte("glyphs"), 0o644); err != nil {
		t.Fatal(err)
	}

	before, err := FontDigest([]string{dir})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(font, 0o600); err != nil {
		t.Fatal(err)
	}

	after, err := FontDigest([]string{dir})
	if err != nil {
		t.Fatal(err)
	}

	if before == after {
		t.Error("a font the account can no longer read left the digest as it was")
	}
}

// A PATH IS RESOLVED AS THE KERNEL RESOLVES IT: only a directory is followed by a name, a
// "." or a trailing "/", and every name passed through is a step, links among them.
func TestWalkPathResolvesAsTheKernelDoes(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("file", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	resolved, steps, err := walkPath(filepath.Join(dir, "link"))
	if err != nil || resolved != file {
		t.Fatalf("walkPath through a link = %q, %v; want %q", resolved, err, file)
	}

	if last := steps[len(steps)-1]; last.path != file || len(steps) < 3 ||
		steps[len(steps)-2].path != filepath.Join(dir, "link") {
		t.Errorf("the steps end %v; want the link, then the file", steps[len(steps)-2:])
	}

	for _, path := range []string{file + "/", file + "/.", file + "/x", filepath.Join(dir, "link") + "/"} {
		if _, _, err := walkPath(path); !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("walkPath(%q) = %v; want ENOTDIR", path, err)
		}
	}
}

// A DIRECTORY ABOVE A FONT ROOT IS PART OF THE DIGEST: closed to the account, it hides
// every font under the root, which the walk alone does not read.
func TestTheRouteToAFontRootIsPartOfTheDigest(t *testing.T) {
	t.Parallel()

	above := filepath.Join(t.TempDir(), "share")
	fonts := filepath.Join(above, "fonts")

	if err := os.MkdirAll(fonts, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(fonts, "font.ttf"), []byte("glyphs"), 0o644); err != nil {
		t.Fatal(err)
	}

	open, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(above, 0o700); err != nil {
		t.Fatal(err)
	}

	closed, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if open == closed {
		t.Error("the directory above a font root was closed and the digest stayed as it was")
	}
}

// WHERE A DIRECTORY LINK LEADS IS PART OF THE DIGEST: a hop outside the walk, turned from
// one walked directory to another just like it, changes which fonts are read.
func TestWhereADirectoryLinkLeadsIsPartOfTheDigest(t *testing.T) {
	t.Parallel()

	fonts, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	outside := t.TempDir()

	for _, d := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(fonts, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	hop := filepath.Join(outside, "hop")
	if err := os.Symlink(filepath.Join(fonts, "a"), hop); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(hop, filepath.Join(fonts, "conf")); err != nil {
		t.Fatal(err)
	}

	toA, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(hop); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(fonts, "b"), hop); err != nil {
		t.Fatal(err)
	}

	toB, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if toA == toB {
		t.Error("a directory link turned to another directory left the digest as it was")
	}
}

// A FONT ROOT THAT IS A LINK TO NOTHING HOLDS NO FONTS: it is digested, never an error that
// would refuse every launch.
func TestAFontRootThatLeadsNowhereIsDigested(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	root := filepath.Join(dir, "fonts")

	if err := os.Symlink(filepath.Join(dir, "gone"), root); err != nil {
		t.Fatal(err)
	}

	if _, err := FontDigest([]string{root}); err != nil {
		t.Errorf("a font root that leads nowhere: %v", err)
	}

	// NOR ONE THAT LEADS THROUGH A FILE, which the kernel stops at.
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	through := filepath.Join(dir, "through")
	if err := os.Symlink(filepath.Join(dir, "file", "fonts"), through); err != nil {
		t.Fatal(err)
	}

	if _, err := FontDigest([]string{through}); err != nil {
		t.Errorf("a font root that leads through a file: %v", err)
	}
}
