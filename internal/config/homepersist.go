package config

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// A HOME'S PERSISTED DIRECTORIES (#1339): paths under its owner's ~ in a workspace, each
// kept in the owner's credential home and linked from ~ by the guest's start, so a tool's
// sign-in there (AWS CLI v2's SSO cache at ~/.aws/sso, whose path no setting moves)
// outlives the workspace as the agents' do. ONE RULE, held here because config is the
// leaf every side imports: the control plane's config, the node's wire check and the
// guest that links them each hold every entry to it.

// HomePersistDir is the directory in a home the persisted directories are kept under,
// each at its entry's own path: one parent, so no entry's name is ever the agents' own
// directories' or anything an agent keeps beside them at the home's root.
const HomePersistDir = "persist"

// The bounds a home's persisted list is held to.
const (
	MaxHomePersist      = 16
	MaxHomePersistEntry = 256
)

// homePersistReserved are the paths under ~ billet sets itself, or the agents' own
// configuration keeps: an entry at, beneath or above one would hand a tool's directory
// billet's, or billet's to every workspace of the owner.
var homePersistReserved = []string{".claude", ".codex", ".ssh", ".gitconfig", ".git-credentials", ".billet"}

// homePersistKept are the AWS CLI's long-lived keys and the configuration the owner chooses
// in each workspace: what persists of the CLI is its SSO cache, a sign-in that expires,
// never a key that does not, nor one workspace's profiles imposed on every other.
var homePersistKept = []string{".aws/credentials", ".aws/config"}

// CheckHomePersist refuses a list of persisted directories a guest could not link as
// written: each entry by CheckHomePersistEntry, at most MaxHomePersist, none twice, and
// none inside another, whose link would be made through the other's.
func CheckHomePersist(entries []string) error {
	if len(entries) > MaxHomePersist {
		return fmt.Errorf("it names %d directories, and a home persists at most %d", len(entries), MaxHomePersist)
	}

	for i, e := range entries {
		if err := CheckHomePersistEntry(e); err != nil {
			return err
		}

		for _, other := range entries[:i] {
			switch {
			case e == other:
				return fmt.Errorf("%q is named twice", e)
			case within(e, other) || within(other, e):
				return fmt.Errorf("%q and %q are one inside the other, and each is linked on its own", other, e)
			}
		}
	}

	return nil
}

// CheckHomePersistEntry refuses one persisted directory that is not a relative path
// under ~ as written: no leading or trailing slash, no empty, `.` or `..` component, no
// NUL, newline or other control character, valid UTF-8, at most MaxHomePersistEntry
// bytes, and nothing at, beneath or above a path billet sets itself or the AWS CLI's keys
// and configuration (.aws/credentials, .aws/config). A path is an
// identity, so nothing is cleaned: one that is not already clean is refused.
func CheckHomePersistEntry(e string) error {
	switch {
	case e == "":
		return errors.New("an entry is empty")
	case len(e) > MaxHomePersistEntry:
		return fmt.Errorf("an entry is %d bytes, over %d", len(e), MaxHomePersistEntry)
	case !utf8.ValidString(e):
		return errors.New("an entry is not UTF-8")
	case strings.IndexFunc(e, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0:
		return fmt.Errorf("%q holds a control character", e)
	case strings.HasPrefix(e, "/"):
		return fmt.Errorf("%q is absolute, and an entry is a path under ~", e)
	case strings.HasPrefix(e, "~"):
		return fmt.Errorf("%q names ~ itself, and an entry is written relative to it", e)
	}

	for _, part := range strings.Split(e, "/") {
		switch part {
		case "":
			return fmt.Errorf("%q has an empty component", e)
		case ".", "..":
			return fmt.Errorf("%q has a %q component, and an entry is a clean path under ~", e, part)
		}
	}

	for _, r := range homePersistReserved {
		if e == r || within(e, r) || within(r, e) {
			return fmt.Errorf("%q is at, beneath or above %s, which billet sets itself", e, r)
		}
	}

	for _, k := range homePersistKept {
		if e == k || within(e, k) || within(k, e) {
			return fmt.Errorf("%q is at, beneath or above %s, which stays each workspace's own: a home persists "+
				"a tool's sign-in, such as .aws/sso, never long-lived keys or one workspace's configuration", e, k)
		}
	}

	return nil
}

// within reports whether path is strictly beneath dir, both clean relative paths.
func within(path, dir string) bool { return strings.HasPrefix(path, dir+"/") }
