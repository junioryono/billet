package guest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/user"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// maxPersistList bounds the list as the host writes it: MaxHomePersist entries of
// MaxHomePersistEntry bytes each, every byte escaped, and the array's own.
const maxPersistList = config.MaxHomePersist*(config.MaxHomePersistEntry*6+3) + 2

// homePersist is `billet guest home persist`, which the workspace's start runs as its
// account once the home is mounted and before the terminal or the agent (#1339): each
// directory the host names (home-persist, a JSON array) linked from ~ into the home. One
// line a directory says what became of it; a list or a home it refuses links nothing.
func homePersist(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest home persist", env.Stdout)
	entries := fs.String("entries", "", "the directories under ~ the home persists, as the host names them: a JSON "+
		"array of relative paths")
	home := fs.String("home", agentauth.HomeMount, "the directory the home is mounted at")
	accountHome := fs.String("account-home", "", "the account's own home directory (default: the account's, as "+
		"the system's account database says)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	list, err := parsePersistList(*entries)
	if err != nil {
		return err
	}

	if *accountHome == "" {
		u, err := user.Current()
		if err != nil {
			return fmt.Errorf("billet guest home persist: this account's home directory: %w", err)
		}

		*accountHome = u.HomeDir
	}

	// EACH LINE AS IT IS HAD: every entry reported before a run was ended is as it says, and
	// one never reported is unknown. A line that could not be written (a full /run) is a run
	// that failed, never one that said nothing because nothing happened; and nothing is
	// written after it, which would join what it left of a line.
	var unsaid error

	if _, err := persistHome(*home, *accountHome, list, func(o agentguest.PersistOutcome) {
		if unsaid != nil {
			return
		}

		var werr error
		if o.Persisted() {
			_, werr = fmt.Fprintf(env.Stdout, "persisted %s\n", o.Entry)
		} else {
			_, werr = fmt.Fprintf(env.Stdout, "not persisted %s: %s\n", o.Entry, o.Reason)
		}

		if werr != nil {
			unsaid = fmt.Errorf("billet guest home persist: what became of %s could not be said: %w", o.Entry, werr)
		}
	}); err != nil {
		return fmt.Errorf("billet guest home persist: %w", err)
	}

	return unsaid
}

// persistHome is agentguest.PersistHome; a variable so a test steers what it reports.
var persistHome = agentguest.PersistHome

// parsePersistList is the list the host wrote: one JSON array of strings, bounded, with
// nothing after it, held to config.CheckHomePersist. Its errors never quote it.
func parsePersistList(raw string) ([]string, error) {
	if len(raw) > maxPersistList {
		return nil, fmt.Errorf("billet guest home persist: the list is %d bytes, over %d", len(raw), maxPersistList)
	}

	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))

	var list []string
	if err := dec.Decode(&list); err != nil {
		return nil, errors.New("billet guest home persist: the list is not a JSON array of paths")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("billet guest home persist: the list carries more than one array")
	}

	if list == nil {
		return nil, errors.New("billet guest home persist: the list is not a JSON array of paths")
	}

	if err := config.CheckHomePersist(list); err != nil {
		return nil, fmt.Errorf("billet guest home persist: %w", err)
	}

	return list, nil
}
