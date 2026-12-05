package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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

// The bounds a home's persisted list is held to: entries, an entry's bytes, and a
// component's, which no filesystem holds a name past.
const (
	MaxHomePersist      = 16
	MaxHomePersistEntry = 256
	maxPersistComponent = 255
)

// persistComponentRe is a component of an entry: the characters a tool's directory under ~
// is named with, and nothing a shell, JSON or a terminal would escape or read as anything
// else, so the list is the same bytes in the config, on the wire, in the guest's metadata
// and in its log.
var persistComponentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// homePersistReserved are the paths under ~ billet sets itself, or the agents' own
// configuration keeps: an entry at, beneath or above one would hand a tool's directory
// billet's, or billet's to every workspace of the owner. Git's own configuration is one
// either way it is kept (.gitconfig, or .config/git where XDG puts it): a helper set in one
// workspace would be handed every repository token of every other.
var homePersistReserved = []string{".claude", ".codex", ".ssh", ".gitconfig", ".git-credentials", ".billet",
	".config/git"}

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
// under ~ as written: no leading or trailing slash, no empty, `.` or `..` component, each
// component of letters, digits, `.`, `_` and `-` alone and at most 255 bytes, the whole at
// most MaxHomePersistEntry bytes, and nothing at, beneath or above a path billet sets
// itself or the AWS CLI's keys and configuration (.aws/credentials, .aws/config). A path
// is an identity, so nothing is cleaned or trimmed: one that is not already clean is
// refused.
//
// THE RULE IS THE WIRE'S: a node holds a start's list to it (nodeapi.HomeDelivery.Check),
// and a guest to it again, so a change to what it admits is a change of the wire's
// meaning, made with a new nodeapi version and a new guest barrier revision.
func CheckHomePersistEntry(e string) error {
	switch {
	case e == "":
		return errors.New("an entry is empty")
	case len(e) > MaxHomePersistEntry:
		return fmt.Errorf("an entry is %d bytes, over %d", len(e), MaxHomePersistEntry)
	case strings.HasPrefix(e, "/"):
		return fmt.Errorf("an entry is absolute (%s), and an entry is a path under ~", quoted(e))
	case strings.HasPrefix(e, "~"):
		return fmt.Errorf("an entry names ~ itself (%s), and an entry is written relative to it", quoted(e))
	}

	for _, part := range strings.Split(e, "/") {
		switch {
		case part == "":
			return fmt.Errorf("%s has an empty component", quoted(e))
		case part == "." || part == "..":
			return fmt.Errorf("%s has a %q component, and an entry is a clean path under ~", quoted(e), part)
		case len(part) > maxPersistComponent:
			return fmt.Errorf("%s has a component of %d bytes, over %d", quoted(e), len(part), maxPersistComponent)
		case !persistComponentRe.MatchString(part):
			return fmt.Errorf("%s has a component of other characters than letters, digits, '.', '_' and '-'",
				quoted(e))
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

// quoted is an entry as a refusal names it: quoted, and only its first 64 bytes, since a
// refused one may hold anything.
func quoted(e string) string {
	if len(e) > 64 {
		return fmt.Sprintf("%q...", e[:64])
	}

	return fmt.Sprintf("%q", e)
}

// within reports whether path is strictly beneath dir, both clean relative paths.
func within(path, dir string) bool { return strings.HasPrefix(path, dir+"/") }
