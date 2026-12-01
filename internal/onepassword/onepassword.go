// Package onepassword reads workspace secrets' values from 1Password (#1008,
// ADR-043): a reference in billet's own grammar, a service-account token that
// redacts itself, and the one runner of 1Password's `op` CLI.
//
// NOTHING OP WRITES BUT A VALUE IS READ. A read is a value only when `op` exits 0
// and writes one; every other end (a refused token, a missing item, a rate limit, a
// network that did not answer, a CLI this billet has not met) is ErrUnread, which a
// caller treats as could-not-tell and never as absent. Its standard error is never
// read, so nothing 1Password wrote reaches a message, and no rule here depends on its
// wording, which billet has not measured.
//
// THE TOKEN NEVER LEAVES THE CHILD'S ENVIRONMENT: never an argument, never the
// controller's own environment, never a file. The child's environment is built from
// nothing, so it inherits nothing of the controller's (its ledger's connection,
// the edge's secrets), and its home is a directory of its own, removed after.
//
// `op` IS NAMED BY AN ABSOLUTE PATH, never looked up: on an operator's machine a
// PATH lookup would find a CLI signed in as a person, which billet must never use.
package onepassword

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ErrUnread is a read that did not produce a value: could-not-tell, never absent.
var ErrUnread = errors.New("onepassword: 1Password gave no value")

// ErrTooLarge is a value past what any secret's target holds.
var ErrTooLarge = errors.New("onepassword: the value is past the largest a secret holds")

// ErrBadReference is a reference outside billet's grammar.
var ErrBadReference = errors.New("onepassword: a reference is op://<vault id>/<item id>[/<field>], " +
	"1Password's 26-character ids")

// ErrBadToken is a token that cannot be a service account's.
var ErrBadToken = errors.New("onepassword: a service-account token is one line of printable characters, " +
	"at most 4096 bytes")

// ErrBadRunner is a runner whose `op` is not an absolute path, or that bounds no
// value.
var ErrBadRunner = errors.New("onepassword: op is named by an absolute path, and a read is bounded")

// Reference is one value in 1Password, by the ids of its vault and its item, which
// a rename does not move: a field of the item, or, with no field, a Document item's
// file.
type Reference struct {
	Vault, Item string
	// Field is the field's label or id; empty is the Document's file.
	Field string
}

// idLen is the length of 1Password's vault and item ids (developer.1password.com
// /docs/cli/reference, "a string of 26 numbers and letters", read 2026-12-01).
const idLen = 26

// maxField bounds a field's label.
const maxField = 64

// ParseReference is a reference written as billet writes one: op://<vault id>/
// <item id> for a Document's file, or op://<vault id>/<item id>/<field> for a field,
// the field's label in the characters 1Password allows unescaped (letters, digits,
// -, _, . and a space, never leading or trailing).
func ParseReference(s string) (Reference, error) {
	rest, ok := strings.CutPrefix(s, "op://")
	if !ok {
		return Reference{}, ErrBadReference
	}

	parts := strings.Split(rest, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return Reference{}, ErrBadReference
	}

	r := Reference{Vault: parts[0], Item: parts[1]}
	if len(parts) == 3 {
		r.Field = parts[2]
	}

	if !isID(r.Vault) || !isID(r.Item) || (len(parts) == 3 && !isField(r.Field)) {
		return Reference{}, ErrBadReference
	}

	return r, nil
}

// String is the reference as billet writes it.
func (r Reference) String() string {
	if r.Field == "" {
		return "op://" + r.Vault + "/" + r.Item
	}

	return "op://" + r.Vault + "/" + r.Item + "/" + r.Field
}

// Document reports whether the reference is a Document item's file.
func (r Reference) Document() bool { return r.Field == "" }

func isID(s string) bool {
	if len(s) != idLen {
		return false
	}

	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func isField(s string) bool {
	if s == "" || len(s) > maxField || strings.TrimSpace(s) != s {
		return false
	}

	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' &&
			c != '.' && c != ' ' {
			return false
		}
	}

	return true
}

// Token is a service-account token: a bearer for its vaults, which redacts itself on
// every rendering path, its bytes two pointers deep (as sealing.Value's are).
type Token struct{ p **tokenBytes }

type tokenBytes struct{ s string }

// maxToken bounds a token.
const maxToken = 4096

// NewToken holds a token, refusing one that cannot be a service account's.
func NewToken(s string) (Token, error) {
	if s == "" || len(s) > maxToken {
		return Token{}, ErrBadToken
	}

	for _, c := range s {
		if c <= ' ' || c > '~' {
			return Token{}, ErrBadToken
		}
	}

	p := &tokenBytes{s: s}

	return Token{p: &p}, nil
}

// Reveal is the token's bytes, for the one place that seals it and the one that
// gives it to `op`.
func (t Token) Reveal() string {
	if t.p == nil || *t.p == nil {
		return ""
	}

	return (*t.p).s
}

const redactedToken = "[redacted 1Password token]"

func (Token) String() string               { return redactedToken }
func (Token) GoString() string             { return redactedToken }
func (Token) MarshalJSON() ([]byte, error) { return json.Marshal(redactedToken) }
func (Token) MarshalText() ([]byte, error) { return []byte(redactedToken), nil }
func (Token) LogValue() slog.Value         { return slog.StringValue(redactedToken) }

func (Token) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedToken)
}

// Runner runs `op`.
type Runner struct {
	// Path is `op`, absolute.
	Path string
	// Timeout bounds one read; zero is defaultTimeout.
	Timeout time.Duration
	// Max bounds a value, and must be set; a read past it is ErrTooLarge.
	Max int
}

// defaultTimeout bounds one read of 1Password.
const defaultTimeout = 30 * time.Second

// Read is the value ref names, read with tok.
func (r Runner) Read(ctx context.Context, tok Token, ref Reference) ([]byte, error) {
	if !filepath.IsAbs(r.Path) || r.Max <= 0 {
		return nil, ErrBadRunner
	}

	if tok.Reveal() == "" {
		return nil, ErrBadToken
	}

	if !isID(ref.Vault) || !isID(ref.Item) || (!ref.Document() && !isField(ref.Field)) {
		return nil, ErrBadReference
	}

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	home, err := os.MkdirTemp("", "billet-op-")
	if err != nil {
		return nil, fmt.Errorf("onepassword: a home for op: %w", err)
	}
	defer func() { _ = os.RemoveAll(home) }()

	args := []string{"read", "--no-newline", ref.String()}
	if ref.Document() {
		args = []string{"document", "get", ref.Item, "--vault", ref.Vault}
	}

	//nolint:gosec // G204: an absolute path the operator named, with billet's own arguments over a reference its grammar admitted.
	cmd := exec.CommandContext(ctx, r.Path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Stdin = nil
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "XDG_CONFIG_HOME=" + home, "LC_ALL=C",
		"OP_SERVICE_ACCOUNT_TOKEN=" + tok.Reveal()}

	out := &bounded{max: r.Max + 1}
	cmd.Stdout = out
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		out.clear()

		return nil, ErrUnread
	}

	if out.buf.Len() > r.Max {
		out.clear()

		return nil, ErrTooLarge
	}

	// AN EMPTY READ IS NO VALUE: an empty secret is one billet holds, never one a
	// read it cannot tell from a failure supplies.
	if out.buf.Len() == 0 {
		return nil, ErrUnread
	}

	return out.buf.Bytes(), nil
}

// bounded keeps at most max bytes and discards the rest, so a program that writes
// without end cannot grow a value without end.
type bounded struct {
	buf bytes.Buffer
	max int
}

func (b *bounded) Write(p []byte) (int, error) {
	if left := b.max - b.buf.Len(); left > 0 {
		b.buf.Write(p[:min(len(p), left)])
	}

	return len(p), nil
}

func (b *bounded) clear() {
	clear(b.buf.Bytes())
	b.buf.Reset()
}
