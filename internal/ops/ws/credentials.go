package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/webauth"
)

// What `billet ws login` keeps, and where: one file, the person's own (0600), in
// their configuration directory. It holds billet's tokens for one control plane and
// how to reach it through Cloudflare Access, but never an Access secret, which is
// read from where the person keeps it at every use.

// credentialsFile is the file's name, under billet's directory of the person's
// configuration directory.
const credentialsFile = "ws.json"

// stored is the file as it is written: the tokens in the clear, which is why the
// file is the person's alone. Nothing renders it but save.
type stored struct {
	Server          string `json:"server"`
	LoginID         string `json:"login_id"`
	CAFile          string `json:"ca_file,omitempty"`
	AccessToken     string `json:"access_token"`
	AccessExpiresAt string `json:"access_expires_at"`
	RefreshToken    string `json:"refresh_token"`
	// Access is how to pass Cloudflare Access: "", "cloudflared" or "service-token";
	// AccessClientID and AccessSecretFile name a service token's id and where its
	// secret is read from.
	Access           string `json:"access,omitempty"`
	AccessClientID   string `json:"access_client_id,omitempty"`
	AccessSecretFile string `json:"access_secret_file,omitempty"`
}

// String, GoString and LogValue render nothing of the file's tokens: only save
// writes them.
func (stored) String() string       { return "[redacted]" }
func (stored) GoString() string     { return "[redacted]" }
func (stored) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// writeRedacted is every credential-holding type's rendering under fmt: a writer
// that fails has nothing more to be told.
func writeRedacted(f fmt.State) {
	if _, err := io.WriteString(f, "[redacted]"); err != nil {
		return
	}
}

// Format renders the file [redacted] under every verb; only save writes it.
func (stored) Format(f fmt.State, _ rune) { writeRedacted(f) }

// credentials is the file as the command holds it: the tokens as secrets that
// render redacted on every path but the file's.
type credentials struct {
	Server string
	// LoginID names one login, kept across its refreshes: a command that finds
	// another under the lock stops rather than act as whoever signed in since.
	LoginID          string
	CAFile           string
	AccessToken      webauth.Secret
	AccessExpiresAt  time.Time
	RefreshToken     webauth.Secret
	Access           string
	AccessClientID   string
	AccessSecretFile string
}

// String, GoString, LogValue and Format render nothing of the sign-in's tokens.
func (credentials) String() string             { return "[redacted]" }
func (credentials) GoString() string           { return "[redacted]" }
func (credentials) LogValue() slog.Value       { return slog.StringValue("[redacted]") }
func (credentials) Format(f fmt.State, _ rune) { writeRedacted(f) }

// credentialsDir is the directory the file lives in: $XDG_CONFIG_HOME/billet, else
// ~/.config/billet. BILLET_WS_CONFIG_DIR names another, for a person who keeps
// several control planes apart.
func credentialsDir(env cli.Env) (string, error) {
	if d := env.Getenv("BILLET_WS_CONFIG_DIR"); d != "" {
		return d, nil
	}

	if d := env.Getenv("XDG_CONFIG_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "billet"), nil
	}

	home := env.Getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		return "", errors.New("neither XDG_CONFIG_HOME nor HOME names a directory to keep the sign-in in; " +
			"set BILLET_WS_CONFIG_DIR")
	}

	return filepath.Join(home, ".config", "billet"), nil
}

// errNotSignedIn is a command run before `billet ws login`.
var errNotSignedIn = errors.New("not signed in: run `billet ws login --server <the control plane's address>`")

// loadCredentials reads the file, errNotSignedIn when there is none. A file another
// user may read is refused: it holds the person's tokens.
func loadCredentials(dir string) (credentials, error) {
	path := filepath.Join(dir, credentialsFile)

	// A REGULAR FILE, NOT THROUGH A LINK: what is read is this sign-in's own file,
	// and opening it waits on no FIFO and opens no device.
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return credentials{}, errNotSignedIn
	}
	if err != nil {
		return credentials{}, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	if info.Mode().Perm()&0o077 != 0 {
		return credentials{}, fmt.Errorf("%s may be read by others than you (mode %#o); it holds your tokens, "+
			"so it is not used: run `billet ws login` again", path, info.Mode().Perm())
	}
	if !ownedBy(info, os.Geteuid()) {
		return credentials{}, fmt.Errorf("%s is not yours; it is not used: run `billet ws login` again", path)
	}

	// ONE DOCUMENT, WHOLE: a file past the bound, or holding more than one, is not
	// a sign-in this command wrote.
	raw, err := io.ReadAll(io.LimitReader(f, maxSignInFile+1))
	var s stored
	if err != nil || len(raw) > maxSignInFile || json.Unmarshal(raw, &s) != nil {
		return credentials{}, fmt.Errorf("%s is not a sign-in this billet wrote; run `billet ws login` again", path)
	}

	// AN EXPIRY THAT DOES NOT PARSE IS ONE PAST: the token is refreshed before use.
	expires, err := time.Parse(time.RFC3339, s.AccessExpiresAt)
	if err != nil {
		expires = time.Time{}
	}

	// A SERVER LOGIN WOULD NOT HAVE TAKEN (plain http off this machine, a path) is
	// no sign-in's: nothing is sent to it, logout's revocation included.
	if s.Server != "" {
		if normal, err := normalServer(s.Server); err != nil || normal != s.Server {
			return credentials{}, fmt.Errorf("%s names a server this billet would not sign in to; run `billet ws "+
				"login` again", path)
		}
	}

	creds := credentials{Server: s.Server, LoginID: s.LoginID, CAFile: s.CAFile,
		AccessToken: webauth.Secret(s.AccessToken), AccessExpiresAt: expires,
		RefreshToken: webauth.Secret(s.RefreshToken), Access: s.Access, AccessClientID: s.AccessClientID,
		AccessSecretFile: s.AccessSecretFile}

	// A SIGN-IN IS ITS SERVER AND BOTH TOKENS: a file without them is not one this
	// command wrote whole, and nothing is decided from it. What it holds is handed
	// back with errPartialSignIn, read under the same checks as a whole one, for
	// logout alone to revoke.
	if s.Server == "" || s.AccessToken == "" || s.RefreshToken == "" {
		return creds, fmt.Errorf("%s is not a sign-in this billet wrote; run `billet ws login` again: %w", path,
			errPartialSignIn)
	}

	return creds, nil
}

// maxSignInFile bounds a sign-in file: what this command writes is under 2 KiB.
const maxSignInFile = 64 << 10

// errPartialSignIn is a sign-in file read whole, its own and private, that lacks
// its server or a token.
var errPartialSignIn = errors.New("the sign-in is not whole")

// saveCredentials writes the file durably, the person's alone.
func saveCredentials(dir string, c *credentials) error {
	var installer durablefile.Installer

	if err := installer.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", dir, err)
	}

	body, err := json.MarshalIndent(stored{Server: c.Server, LoginID: c.LoginID, CAFile: c.CAFile, AccessToken: c.AccessToken.Reveal(),
		AccessExpiresAt: c.AccessExpiresAt.UTC().Format(time.RFC3339), RefreshToken: c.RefreshToken.Reveal(),
		Access: c.Access, AccessClientID: c.AccessClientID, AccessSecretFile: c.AccessSecretFile}, "", "  ")
	if err != nil {
		return err
	}
	if len(body)+1 > maxSignInFile {
		return fmt.Errorf("the sign-in would be %d bytes, past the %d this command reads back; nothing was kept",
			len(body)+1, maxSignInFile)
	}

	if _, err := installer.Install(dir, credentialsFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("keep the sign-in in %s: %w", dir, err)
	}

	return nil
}

// removeCredentials removes the file; one already gone is removed.
func removeCredentials(dir string) error {
	err := os.Remove(filepath.Join(dir, credentialsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// lockPoll is how often a command waiting on the sign-in's lock asks for it again.
const lockPoll = 50 * time.Millisecond

// lockWaits is told when another command holds the sign-in's lock, before this
// one waits for it; a test sees the wait.
var lockWaits = func() {}

// lockCredentials takes the lock beside the file until the answer is called, so
// two commands run at once never both spend one refresh token: the control plane
// ends a grant whose replaced refresh token is presented again.
func lockCredentials(ctx context.Context, dir string) (func(), error) {
	var installer durablefile.Installer

	if err := installer.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("make %s: %w", dir, err)
	}

	f, err := os.OpenFile(filepath.Join(dir, credentialsFile+".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G703: the person's own configuration directory, from their own environment
	if err != nil {
		return nil, fmt.Errorf("open the sign-in's lock: %w", err)
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()

			return nil, fmt.Errorf("take the sign-in's lock: %w", err)
		}

		lockWaits()

		// POLLED, so a command waits no longer than its own context: a process that
		// holds the lock and is stopped must not hold this one past its deadline.
		poll := time.NewTicker(lockPoll)
		defer poll.Stop()

		for {
			select {
			case <-ctx.Done():
				_ = f.Close()

				return nil, fmt.Errorf("wait for another billet ws command to finish with the sign-in: %w",
					ctx.Err())
			case <-poll.C:
			}

			err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if err == nil {
				break
			}
			if !errors.Is(err, unix.EWOULDBLOCK) {
				_ = f.Close()

				return nil, fmt.Errorf("take the sign-in's lock: %w", err)
			}
		}
	}

	return func() {
		// CLOSING THE DESCRIPTOR RELEASES THE LOCK whatever the unlock answered.
		if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
			_ = err
		}
		_ = f.Close()
	}, nil
}

// ownedBy says the file info describes is owned by uid, as its stat says; a stat
// that does not say is not.
func ownedBy(info fs.FileInfo, uid int) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return ok && uid >= 0 && uint64(st.Uid) == uint64(uid)
}
