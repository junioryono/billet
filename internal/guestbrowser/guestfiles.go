package guestbrowser

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// THE BARRIER'S PROOF. proveUnique answers whether the marker at path is a regular file
// owner owns, opened without following a link and without waiting on a FIFO, in a
// directory every directory to which owner or root owns and no other account may write,
// so no one but the barrier could have put it there. Absent, anything else or another
// owner's: ErrNotUnique, since a guest that cannot show it passed the barrier may be a
// golden, or a fork not yet made unique. A read that failed is could-not-tell, ErrInternal,
// and refuses the start as surely, but is never answered as a fork that will not be made
// unique, which its node would end.
func proveUnique(path string, owner uint32) error {
	switch err := trusted(filepath.Dir(path), owner); {
	case errors.Is(err, errUntrustedDir), errors.Is(err, fs.ErrNotExist):
		return ErrNotUnique
	case err != nil:
		return ErrInternal
	}

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case shownNoProof(err):
		return ErrNotUnique
	case err != nil:
		return ErrInternal
	}

	_ = f.Close()

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != owner {
		return ErrNotUnique
	}

	return nil
}

// trusted answers whether dir is an absolute path whose every directory from / down,
// links refused, root or owner owns (owner is root but in tests) and no other account
// may write: a directory another account could write is one whose names the engine, as
// root, would believe, remove or give away on its say. A world-writable directory with
// its sticky bit set, as /tmp, may be on the way, since no one may replace another's
// names in it, but never dir itself.
// shownNoProof is whether a proof's open failed on what the name is, not on reading it:
// nothing there, not a regular file, a link, or a pseudo-filesystem's.
func shownNoProof(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, regularfile.ErrNotRegular) ||
		errors.Is(err, syscall.ELOOP) || errors.Is(err, regularfile.ErrUnsupportedFilesystem)
}

// errUntrustedDir is trusted's refusal of what it read, apart from a read that failed.
var errUntrustedDir = errors.New("not a directory the engine trusts")

func trusted(dir string, owner uint32) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return errors.New("guestbrowser: the state directory is not a clean absolute path")
	}

	for p := dir; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}

		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() || (st.Uid != owner && st.Uid != 0) {
			return fmt.Errorf("guestbrowser: %s is not a directory root or the engine's owner owns: %w", p,
				errUntrustedDir)
		}

		if info.Mode().Perm()&0o022 != 0 && (p == dir || info.Mode()&fs.ModeSticky == 0) {
			return fmt.Errorf("guestbrowser: %s may be written by another account: %w", p, errUntrustedDir)
		}

		if p == "/" {
			return nil
		}
	}
}

// pathStep is one name a path is resolved through: a directory, a link or what it ends at.
type pathStep struct {
	path string
	info fs.FileInfo
}

// maxPathLinks is how many links a path may pass through, as the kernel's own bound.
const maxPathLinks = 40

// walkPath resolves path one name at a time, as the kernel does, answering where it leads
// and every directory and link it passed on the way, / first and what it leads to last:
// what decides whether another account could change what it leads to, and whether an
// account may reach it. A name that is absent is fs.ErrNotExist.
func walkPath(path string) (string, []pathStep, error) {
	if !filepath.IsAbs(path) {
		return "", nil, errors.New("guestbrowser: " + path + " is not an absolute path")
	}

	info, err := os.Lstat("/")
	if err != nil {
		return "", nil, err
	}

	steps := []pathStep{{"/", info}}
	resolved, links, dir := "/", 0, true
	rest := strings.Split(path, "/")

	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]

		// ONLY A DIRECTORY IS FOLLOWED BY A NAME, a ".", a ".." or a trailing "/", as the
		// kernel holds it: a program named "chrome/" is no program.
		if !dir {
			return "", nil, syscall.ENOTDIR
		}

		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)

			continue
		}

		next := filepath.Join(resolved, name)

		info, err := os.Lstat(next)
		if err != nil {
			return "", nil, err
		}

		steps = append(steps, pathStep{next, info})

		if info.Mode()&fs.ModeSymlink == 0 {
			resolved, dir = next, info.IsDir()

			continue
		}

		links++
		if links > maxPathLinks {
			return "", nil, errors.New("guestbrowser: " + path + " passes through too many links")
		}

		target, err := os.Readlink(next)
		if err != nil {
			return "", nil, err
		}

		if filepath.IsAbs(target) {
			resolved = "/"
		}

		rest = append(strings.Split(target, "/"), rest...)
	}

	return resolved, steps, nil
}

// provedDir proves dir trusted, making it with mode if it is absent: the nearest of it
// and its ancestors that exists is proved before anything is made under it.
func provedDir(dir string, owner uint32, mode os.FileMode) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return errors.New("guestbrowser: " + dir + " is not a clean absolute path")
	}

	existing := dir

	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}

		if !errors.Is(err, fs.ErrNotExist) || existing == "/" {
			return err
		}

		existing = filepath.Dir(existing)
	}

	if err := trusted(existing, owner); err != nil {
		return err
	}

	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}

	return trusted(dir, owner)
}

// THE POLICY THE ENGINE INSTALLS BEFORE EVERY LAUNCH, where Chrome on Linux reads its
// mandatory policy (chromeenterprise.google, read 2026-12-01). Saving passwords and
// autofill addresses and cards are off, so nothing is stored to begin with: without
// them, one form submitted put eight typed values in Web Data's autofill table, and with
// them none (measured 2026-12-01). RestoreOnStartup is "continue where you left off",
// which keeps a session cookie across a restored profile as a person's Chrome keeps it
// across a restart: without it, a sign-in held by a cookie with no expiry did not
// survive a pack (measured).

// PolicyDir is where Google Chrome on Linux reads mandatory policy.
const PolicyDir = "/etc/opt/chrome/policies/managed"

// policyFile is the engine's file there.
const policyFile = "billet-browser.json"

// policyBytes is the policy, exactly as it is written and read back.
var policyBytes = []byte(`{"AutofillAddressEnabled":false,"AutofillCreditCardEnabled":false,` +
	`"PasswordManagerEnabled":false,"RestoreOnStartup":1}` + "\n")

// policyKeys are the policies the engine sets, by the value each must have.
var policyKeys = map[string]string{"AutofillAddressEnabled": "false", "AutofillCreditCardEnabled": "false",
	"PasswordManagerEnabled": "false", "RestoreOnStartup": "1"}

// The bounds of reading the other files in the policy directory.
const (
	maxPolicyFiles = 64
	maxPolicyFile  = 1 << 20
)

// installPolicy writes the policy into dir durably, then reads it back and refuses
// unless it is what was written, or if another file there sets one of its policies
// otherwise, or might: Chrome merges every file in the directory, and which of two
// conflicting files wins is not the engine's to know.
//
// THE DIRECTORY IS PROVED FIRST, as the state directory is: Chrome watches it and reads
// whatever is there, so one another account could write is one whose policy anyone
// could replace. owner is root but in tests.
//
// uid and gid are the browser account's: a file it cannot read is one Chrome, running as
// it, cannot apply, as an install of the engine's own that did not finish is not, and is
// left where it is.
func installPolicy(dir string, owner, uid, gid uint32) error {
	if err := provedDir(dir, owner, 0o755); err != nil {
		return fmt.Errorf("guestbrowser: the policy directory: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(dir, policyFile, 0o644, func(w io.Writer) error {
		_, err := w.Write(policyBytes)

		return err
	}); err != nil {
		return fmt.Errorf("guestbrowser: install the policy: %w", err)
	}

	got, err := regularfile.ReadFile(filepath.Join(dir, policyFile), 64<<10, regularfile.Options{NoFollow: true})
	if err != nil {
		return fmt.Errorf("guestbrowser: read the policy back: %w", err)
	}

	if !bytes.Equal(got, policyBytes) {
		return errors.New("guestbrowser: the policy read back is not the one written")
	}

	return noConflictingPolicy(dir, owner, uid, gid)
}

// permits says the account uid:gid may do bit (0o4 read, 0o1 search) to info, judged by
// the class the kernel judges it by, owner, group or other, never a laxer class's.
func permits(info fs.FileInfo, uid, gid uint32, bit fs.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !ok:
		return false
	case st.Uid == uid:
		return info.Mode().Perm()&(bit<<6) != 0
	case st.Gid == gid:
		return info.Mode().Perm()&(bit<<3) != 0
	default:
		return info.Mode().Perm()&bit != 0
	}
}

// noConflictingPolicy refuses a policy directory holding another file that sets one of
// the engine's policies to another value, and one it cannot tell of: anything but a
// regular file, one it could not read, or one it cannot read as a JSON object. Chrome
// reads every file there, whatever its name, and is laxer than Go's JSON (a trailing
// comma, a byte-order mark), so what Go cannot read may be a policy Chrome applies.
func noConflictingPolicy(dir string, owner, uid, gid uint32) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("guestbrowser: list the policy directory: %w", err)
	}

	if len(entries) > maxPolicyFiles {
		return errors.New("guestbrowser: more policy files than the engine reads")
	}

	for _, entry := range entries {
		if entry.Name() == policyFile {
			continue
		}

		f, info, err := regularfile.Open(filepath.Join(dir, entry.Name()), regularfile.Options{NoFollow: true})
		if err != nil {
			return fmt.Errorf("guestbrowser: read another policy file: %w", err)
		}

		// ONE THAT ANOTHER ACCOUNT COULD CHANGE is no policy to rely on, read or not: its
		// owner could make it one Chrome reads.
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && st.Uid != owner) || info.Mode().Perm()&0o022 != 0 || info.Size() > maxPolicyFile {
			_ = f.Close()

			return errors.New("guestbrowser: another policy file may be written by another account")
		}

		// ONE CHROME'S ACCOUNT CANNOT READ, CHROME CANNOT APPLY; but an access list may
		// grant it what the bits deny, so a file that carries one, or that cannot be
		// told not to, is read as Chrome might.
		extended, err := extendedAccess(f)
		if err != nil {
			_ = f.Close()

			return fmt.Errorf("guestbrowser: read another policy file's access list: %w", err)
		}

		if !extended && !permits(info, uid, gid, 0o004) {
			_ = f.Close()

			continue
		}

		data, err := io.ReadAll(io.LimitReader(f, maxPolicyFile+1))
		_ = f.Close()

		if err != nil {
			return fmt.Errorf("guestbrowser: read another policy file: %w", err)
		}

		var other map[string]json.RawMessage

		if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &other) != nil || other == nil {
			return errors.New("guestbrowser: another file in the policy directory could not be read as a policy")
		}

		for key, want := range policyKeys {
			if v, ok := other[key]; ok && string(bytes.TrimSpace(v)) != want {
				return errors.New("guestbrowser: another policy file sets " + key + " otherwise")
			}
		}
	}

	return nil
}

// FontDirs are where a guest's fonts and fontconfig's configuration are: the links in
// /etc/fonts/conf.d lead into /usr/share/fontconfig, so it is read too. A launch's home
// is its own and starts empty, so no font of a user's own is there to read.
var FontDirs = []string{"/etc/fonts", "/usr/local/share/fonts", "/usr/share/fontconfig", "/usr/share/fonts"}

// The digest's bounds.
const (
	maxFontEntries = 50_000
	maxFontFile    = 256 << 20
)

// FontDigest is the digest of the fonts under dirs: every directory, every link by its
// target, unfollowed, and every regular file by its contents, sorted by path. An absent
// directory is part of the answer; one that cannot be read is no answer.
func FontDigest(dirs []string) (string, error) {
	h := sha256.New()
	entries := 0

	for _, dir := range dirs {
		if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(h, "absent %q\n", dir)

			continue
		}

		// AND HOW EACH ROOT IS REACHED: a directory above it closed to the account hides
		// every font under it, which the walk alone does not read.
		route, err := reach(dir)

		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			// A ROOT THAT LEADS TO NOTHING, or through a file, holds no fonts; the walk
			// records the link.
			fmt.Fprintf(h, "root %q unreachable\n", dir)
		case err != nil:
			return "", err
		default:
			fmt.Fprintf(h, "root %q%s\n", dir, route)
		}

		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			entries++
			if entries > maxFontEntries {
				return errors.New("guestbrowser: more fonts than the digest reads")
			}

			// WHO MAY READ IT IS PART OF IT: a font whose bytes are the same but that the
			// browser's account can no longer read, or reach, is another set of fonts.
			info, err := d.Info()
			if err != nil {
				return err
			}

			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				acl, err := accessList(path, info)
				if err != nil {
					return err
				}

				fmt.Fprintf(h, "mode %q %o %d %d %x\n", path, info.Mode(), st.Uid, st.Gid, acl)
			}

			switch {
			case d.IsDir():
				fmt.Fprintf(h, "dir %q\n", path)
			case d.Type()&fs.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}

				// A LINK IS WHAT IT LEADS TO, a file by its contents wherever it is, so a
				// font changed behind an unchanged link changes the digest.
				sum, err := linkDigest(path, dirs)
				if err != nil {
					return err
				}

				fmt.Fprintf(h, "link %q %q %s\n", path, target, sum)
			case d.Type().IsRegular():
				sum, err := fileDigest(path)
				if err != nil {
					return err
				}

				fmt.Fprintf(h, "file %q %s\n", path, sum)
			default:
				fmt.Fprintf(h, "other %q\n", path)
			}

			return nil
		})
		if err != nil {
			return "", fmt.Errorf("guestbrowser: read the fonts: %w", err)
		}
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// linkDigest is what the link at path leads to: a regular file's contents, "dangling"
// for nothing, and "dir" for a directory under dirs, which the digest reads anyway. A
// directory anywhere else, or anything else, is no answer: fontconfig would read what
// the digest does not.
func linkDigest(path string, dirs []string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "dangling", nil
	}

	if err != nil {
		return "", err
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}

	switch {
	case info.Mode().IsRegular():
		sum, err := fileDigest(resolved)
		if err != nil {
			return "", err
		}

		// AND WHO MAY REACH AND READ IT: every directory and link it is reached through,
		// as the link is resolved, and the target itself, each with its access list.
		path, err := reach(path)
		if err != nil {
			return "", err
		}

		return sum + path, nil
	case info.IsDir() && slices.ContainsFunc(dirs, func(d string) bool {
		rel, err := filepath.Rel(d, resolved)

		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}):
		// WHAT IT LEADS TO IS READ BY THE WALK; HOW IT IS REACHED, here.
		path, err := reach(path)
		if err != nil {
			return "", err
		}

		return fmt.Sprintf("dir %q%s", resolved, path), nil
	default:
		return "", errors.New("guestbrowser: a font link leads where the digest does not read")
	}
}

// reach is the mode, owner, group and access list of every name path is resolved
// through, / first and what it leads to last, which decide whether Chrome's account may
// reach and read it.
func reach(path string) (string, error) {
	_, steps, err := walkPath(path)
	if err != nil {
		return "", err
	}

	var b strings.Builder

	for _, step := range steps {
		st, ok := step.info.Sys().(*syscall.Stat_t)
		if !ok {
			return "", errors.New("guestbrowser: a font's path has a name with no owner")
		}

		acl, err := accessList(step.path, step.info)
		if err != nil {
			return "", err
		}

		fmt.Fprintf(&b, " %o:%d:%d:%x", step.info.Mode(), st.Uid, st.Gid, acl)
	}

	return b.String(), nil
}

func fileDigest(path string) (string, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return "", err
	}
	defer f.Close()

	if info.Size() > maxFontFile {
		return "", errors.New("guestbrowser: a font larger than the digest reads")
	}

	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxFontFile+1)); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// THE DISPLAY'S COOKIE. Xvfb listens on an abstract socket when it cannot make
// /tmp/.X11-unix, and any process in the guest can reach an abstract socket (measured
// 2026-12-01), so the display admits only the holder of a cookie in a file the browser
// account alone can read.

// xauthority is an Xauthority file holding one MIT-MAGIC-COOKIE-1 for every display
// (family FamilyWild, no address, no number), with a fresh random cookie.
func xauthority() ([]byte, error) {
	cookie := make([]byte, 16)
	if _, err := rand.Read(cookie); err != nil {
		return nil, err
	}

	var b bytes.Buffer

	field := func(data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint16(len(data))) //nolint:errcheck // a few bytes into a buffer
		b.Write(data)
	}

	_ = binary.Write(&b, binary.BigEndian, uint16(0xffff)) //nolint:errcheck // into a buffer
	field(nil)
	field(nil)
	field([]byte("MIT-MAGIC-COOKIE-1"))
	field(cookie)

	return b.Bytes(), nil
}
