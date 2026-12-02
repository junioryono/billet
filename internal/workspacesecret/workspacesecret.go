// Package workspacesecret is the vocabulary a workspace secret is described in
// (#1008): the scope it belongs to, the environment variable or file it becomes, and
// the rules both its declaration and its delivery apply, so the two hold one rule and
// not two copies of it.
//
// A SECRET'S WRITER CAN RUN CODE IN EVERY WORKSPACE THAT RECEIVES IT, whatever billet
// polices: a value in an environment variable or a file a tool reads is code for that
// tool. So the rules here refuse only what is never legitimate (a name the dynamic
// loader, a shell or an interpreter reads on start, a path git or a tool executes on
// entry, a path outside the two roots), and who may declare at all is decided above
// this package, by what the control plane proves about the writer.
//
// THE WORDS, NOT THE STORE, as internal/workspace is for a workspace: the ledger's
// writes stay in internal/alloc, and the guest's delivery in its own command. A LEAF:
// the standard library only.
package workspacesecret

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ScopeKind is who a secret belongs to. The vocabulary is closed in Go, for the
// reason migration 35 gives.
type ScopeKind string

const (
	// ScopeOwner is one person's secret, in one organisation, reaching only their
	// workspaces on the repositories its access list names.
	ScopeOwner ScopeKind = "owner"
	// ScopeRepository is a repository's secret, reaching every workspace on it.
	ScopeRepository ScopeKind = "repository"
	// ScopeOrganisation is an organisation's secret, reaching its workspaces on every
	// repository or on those its list names. Declared by nobody yet: nothing the
	// workspaces App holds proves an organisation's admin (the workspace secrets
	// record, 2026-11-30).
	ScopeOrganisation ScopeKind = "organisation"
)

// Valid reports whether k is one of the closed vocabulary.
func (k ScopeKind) Valid() bool {
	return k == ScopeOwner || k == ScopeRepository || k == ScopeOrganisation
}

// rank orders scopes from the widest to the narrowest: a narrower one wins by name.
func (k ScopeKind) rank() int {
	switch k {
	case ScopeOrganisation:
		return 1
	case ScopeRepository:
		return 2
	case ScopeOwner:
		return 3
	default:
		return 0
	}
}

// Narrower reports whether a secret of kind k wins, by name, over one of kind other
// that a workspace also receives.
//
// THE LOWEST LEVEL WINS, as GitHub's Codespaces secrets do (docs.github.com,
// "Managing development environment secrets for your repository or organization",
// read 2026-11-30: a repository's secret takes precedence over an organisation's of
// the same name). An owner's secret is narrower still: one person, on the
// repositories they listed.
func (k ScopeKind) Narrower(other ScopeKind) bool { return k.rank() > other.rank() }

// Scope is one scope, by GitHub's numeric ids, never a login or a name: a login can
// be renamed and then taken by someone else, and a scope named by it would follow
// the name to its new holder (the rule migration 88 records).
type Scope struct {
	Kind ScopeKind
	// Organisation is the organisation's id: an owner's and an organisation's scope.
	Organisation int64
	// User is the person's id: an owner's scope.
	User int64
	// Repository is the repository's id: a repository's scope.
	Repository int64
}

// ErrBadScope is a scope that names no one: an unknown kind, or an id that is not
// GitHub's.
var ErrBadScope = errors.New("workspacesecret: a scope is an owner (organisation and user), a repository " +
	"or an organisation, each by a positive GitHub id")

// Owner is a person's scope in an organisation.
func Owner(organisation, user int64) Scope {
	return Scope{Kind: ScopeOwner, Organisation: organisation, User: user}
}

// Repository is a repository's scope.
func Repository(id int64) Scope { return Scope{Kind: ScopeRepository, Repository: id} }

// Organisation is an organisation's scope.
func Organisation(id int64) Scope { return Scope{Kind: ScopeOrganisation, Organisation: id} }

// Validate refuses a scope that names no one, or names more than its kind does.
func (s Scope) Validate() error {
	var ok bool

	switch s.Kind {
	case ScopeOwner:
		ok = s.Organisation > 0 && s.User > 0 && s.Repository == 0
	case ScopeRepository:
		ok = s.Repository > 0 && s.Organisation == 0 && s.User == 0
	case ScopeOrganisation:
		ok = s.Organisation > 0 && s.User == 0 && s.Repository == 0
	}

	if !ok {
		return ErrBadScope
	}

	return nil
}

// ID is the scope's key in the ledger: the organisation and the user for an owner
// ("<org>:<user>"), else the one id.
func (s Scope) ID() string {
	switch s.Kind {
	case ScopeOwner:
		return strconv.FormatInt(s.Organisation, 10) + ":" + strconv.FormatInt(s.User, 10)
	case ScopeRepository:
		return strconv.FormatInt(s.Repository, 10)
	case ScopeOrganisation:
		return strconv.FormatInt(s.Organisation, 10)
	default:
		return ""
	}
}

// String names the scope by its kind and ids, which are not secret.
func (s Scope) String() string { return string(s.Kind) + " " + s.ID() }

// ParseScope is the scope a ledger row names, refused unless it is exactly what ID
// renders: a row another writer spelled differently is not this scope.
func ParseScope(kind ScopeKind, id string) (Scope, error) {
	var s Scope

	switch kind {
	case ScopeOwner:
		org, user, ok := strings.Cut(id, ":")
		if !ok {
			return Scope{}, fmt.Errorf("%w: owner scope %q is not <organisation>:<user>", ErrBadScope, id)
		}

		s = Owner(parseID(org), parseID(user))
	case ScopeRepository:
		s = Repository(parseID(id))
	case ScopeOrganisation:
		s = Organisation(parseID(id))
	default:
		return Scope{}, fmt.Errorf("%w: %q is not a scope kind", ErrBadScope, kind)
	}

	if err := s.Validate(); err != nil || s.ID() != id {
		return Scope{}, fmt.Errorf("%w: %s scope %q", ErrBadScope, kind, id)
	}

	return s, nil
}

// parseID is a positive decimal id, or zero for anything else.
func parseID(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}

	return n
}

// TargetKind is what a secret becomes in a workspace.
type TargetKind string

const (
	// TargetEnv is an environment variable in the agent's and an attached person's
	// sessions.
	TargetEnv TargetKind = "env"
	// TargetFile is a file at a declared path, on memory-backed storage.
	TargetFile TargetKind = "file"
)

// Valid reports whether t is one of the closed vocabulary.
func (t TargetKind) Valid() bool { return t == TargetEnv || t == TargetFile }

// The environment-name rules.
const maxEnvName = 256

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnvPrefixes are names a dynamic loader, a shell, git or an interpreter
// reads on start: a value there is code, run before anything the workspace chose.
var reservedEnvPrefixes = []string{
	"LD_", "DYLD_", "GIT_", "BASH_", "PYTHON", "PERL5", "RUBY", "NODE_",
}

// reservedEnvNames are single names of the same kind: a shell's search path, its
// startup file, its prompt hook, its field separator.
var reservedEnvNames = []string{
	"PATH", "ENV", "HOME", "SHELL", "PROMPT_COMMAND", "IFS", "CDPATH", "SHELLOPTS", "BASHOPTS", "ZDOTDIR",
}

// ReservedByBillet are the names billet sets in a workspace itself, which a secret
// may not replace: its own prefix, and the variables its repository token is offered
// to the GitHub CLI and git under (#512). The guest's delivery reads this list.
var ReservedByBillet = []string{"BILLET_", "GH_TOKEN", "GITHUB_TOKEN"}

// ErrReservedName is an environment name a secret may not be declared as.
var ErrReservedName = errors.New("workspacesecret: that environment variable is reserved")

// CheckEnvName refuses a name that is not a portable environment variable's, and one
// that is reserved. The reserved prefixes and names are compared without regard to
// case: a variable differing only in case from a reserved one is never what a
// workspace needs, and a tool that folds case would read it.
func CheckEnvName(name string) error {
	if len(name) > maxEnvName || !envNameRe.MatchString(name) {
		return fmt.Errorf("workspacesecret: an environment variable is a letter or underscore, then letters, "+
			"digits and underscores, at most %d bytes", maxEnvName)
	}

	upper := strings.ToUpper(name)

	for _, prefix := range reservedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("%w: %s starts with %s, which a loader, a shell, git or an interpreter reads on start",
				ErrReservedName, name, prefix)
		}
	}

	if slices.Contains(reservedEnvNames, upper) {
		return fmt.Errorf("%w: %s is read by a shell on start", ErrReservedName, name)
	}

	for _, own := range ReservedByBillet {
		if upper == own || (strings.HasSuffix(own, "_") && strings.HasPrefix(upper, own)) {
			return fmt.Errorf("%w: billet sets %s itself", ErrReservedName, name)
		}
	}

	return nil
}

// Root is where a file secret's path is resolved from.
type Root string

const (
	// RootCheckout is the workspace's checkout: a path written relative, such as
	// api/.env.
	RootCheckout Root = "checkout"
	// RootHome is the workspace user's home: a path written ~/...
	RootHome Root = "home"
)

// SecretsDir is the one directory in the home billet provides for secret files, on
// memory-backed storage: a tool whose file belongs elsewhere in the home is pointed
// here, unless the file is one of HomeConfirmRequired.
const SecretsDir = ".billet/secrets"

// The path rules' bounds.
const (
	// maxPath is what fits a PostgreSQL B-tree index entry beside the scope's columns
	// (an entry is at most about a third of a page), so a path the leaf accepts is one
	// both engines can index.
	maxPath      = 1024
	maxComponent = 255
)

// checkoutConfirmNames are files, anywhere in a checkout, that a tool executes or
// reads as configuration on entry or on build. A secret may stand at one only when
// its declaration names that exact path and its scope's admin confirms it.
var checkoutConfirmNames = []string{
	".envrc", "Makefile", "makefile", "GNUmakefile", ".npmrc", ".yarnrc", ".yarnrc.yml", ".pnpmfile.cjs",
	".bashrc", ".bash_profile", ".profile", ".zshrc",
	"docker-compose.override.yml", "docker-compose.override.yaml",
	"compose.override.yml", "compose.override.yaml",
}

// checkoutConfirmDirs are directories, anywhere in a checkout, whose files a tool
// runs as hooks or loads as configuration.
// checkoutRootConfirmPaths are files a tool reads only at the checkout's root, as
// configuration, so they need a confirmation there and nowhere else.
var checkoutRootConfirmPaths = []string{".devcontainer.json"}

var checkoutConfirmDirs = []string{".husky", ".githooks", ".vscode", ".devcontainer"}

// HomeConfirmRequired are the paths in the home, outside SecretsDir, at which a
// secret may stand, each only when its declaration names it and its scope's admin
// confirms it: tools read them where they are, and several can run a command
// (ssh's ProxyCommand, the AWS CLI's credential_process, a kubeconfig's exec plugin,
// a shell's startup file, git's configuration).
var HomeConfirmRequired = []string{
	".ssh/config", ".aws/config", ".aws/credentials", ".kube/config", ".npmrc", ".netrc",
	".bashrc", ".bash_profile", ".profile", ".zshrc", ".gitconfig",
}

// Path is a file secret's validated path.
type Path struct {
	Root Root
	// Rel is the path below its root, slash-separated, every component checked.
	Rel string
	// ConfirmRequired says a tool executes or reads the file on entry, so it is
	// declared only with its scope admin's confirmation.
	ConfirmRequired bool
}

// String is the path as it is declared: relative for the checkout, ~/ for the home.
func (p Path) String() string {
	if p.Root == RootHome {
		return "~/" + p.Rel
	}

	return p.Rel
}

// ErrRefusedPath is a path a file secret may never stand at.
var ErrRefusedPath = errors.New("workspacesecret: a file secret may not stand there")

// ErrConfirmRequired is a path a tool executes or reads on entry, declared without
// its scope admin's confirmation.
var ErrConfirmRequired = errors.New("workspacesecret: a tool executes or reads that file on entry, so it is " +
	"declared only with its scope admin's confirmation")

// ParsePath checks a declared path: relative is under the checkout, ~/ under the
// home. It refuses one that escapes, names .git, or is outside the two roots, and
// marks one a tool executes on entry. Whether the path crosses a symlink is the
// guest's to check, on the filesystem it delivers into, because only the guest sees
// one.
func ParsePath(declared string) (Path, error) {
	if declared == "" || len(declared) > maxPath || !utf8.ValidString(declared) {
		return Path{}, fmt.Errorf("%w: a path is valid UTF-8, between 1 and %d bytes", ErrRefusedPath, maxPath)
	}

	for _, r := range declared {
		if unicode.IsControl(r) || r == '\\' {
			return Path{}, fmt.Errorf("%w: a path carries no control character and no backslash", ErrRefusedPath)
		}
	}

	root, rel := RootCheckout, declared
	if after, ok := strings.CutPrefix(declared, "~/"); ok {
		root, rel = RootHome, after
	}

	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "~") {
		return Path{}, fmt.Errorf("%w: a path is relative to the checkout, or ~/ for the home, never absolute",
			ErrRefusedPath)
	}

	components := strings.Split(rel, "/")

	for _, c := range components {
		switch {
		case c == "" || c == "." || c == "..":
			return Path{}, fmt.Errorf("%w: a path has no empty, . or .. component", ErrRefusedPath)
		case len(c) > maxComponent:
			return Path{}, fmt.Errorf("%w: a path component is at most %d bytes", ErrRefusedPath, maxComponent)
		case strings.EqualFold(c, ".git"):
			return Path{}, fmt.Errorf("%w: nothing is delivered into a .git directory, whose files git runs",
				ErrRefusedPath)
		}
	}

	p := Path{Root: root, Rel: rel}

	if root == RootHome {
		switch {
		case strings.HasPrefix(rel, SecretsDir+"/"):
		case slices.Contains(HomeConfirmRequired, rel):
			p.ConfirmRequired = true
		default:
			return Path{}, fmt.Errorf("%w: in the home a file secret stands under ~/%s/, or at one of the "+
				"configuration files a tool reads where it is (%s)", ErrRefusedPath, SecretsDir,
				strings.Join(HomeConfirmRequired, ", "))
		}

		return p, nil
	}

	base := components[len(components)-1]
	if slices.Contains(checkoutConfirmNames, base) || isOneOf(components[:len(components)-1], checkoutConfirmDirs) ||
		slices.Contains(checkoutRootConfirmPaths, rel) {
		p.ConfirmRequired = true
	}

	return p, nil
}

func isOneOf(components, set []string) bool {
	return slices.ContainsFunc(components, func(c string) bool { return slices.Contains(set, c) })
}

// CheckTarget is the one check a declaration and a delivery both make: the name or
// path is one a secret may be, and a path a tool executes on entry was confirmed.
func CheckTarget(kind TargetKind, name string, confirmed bool) error {
	switch kind {
	case TargetEnv:
		if confirmed {
			return errors.New("workspacesecret: only a file path is confirmed")
		}

		return CheckEnvName(name)
	case TargetFile:
		p, err := ParsePath(name)
		if err != nil {
			return err
		}

		if p.ConfirmRequired && !confirmed {
			return fmt.Errorf("%w: %s", ErrConfirmRequired, p)
		}

		if !p.ConfirmRequired && confirmed {
			return fmt.Errorf("workspacesecret: %s is confirmed, and nothing at it needs confirming", p)
		}

		if p.String() != name {
			return fmt.Errorf("%w: %q is not written as billet writes it", ErrRefusedPath, name)
		}

		return nil
	default:
		return fmt.Errorf("workspacesecret: %q is not env or file", kind)
	}
}

// The bounds on what a workspace receives. Each is stated in the workspace secrets
// decision record: none is a metadata service's cap, because values never travel
// through one.
const (
	// MaxEnvValue is one environment variable's value.
	MaxEnvValue = 32 << 10
	// MaxFileValue is one file's contents.
	MaxFileValue = 1 << 20
	// MaxUnion is everything one workspace receives together.
	MaxUnion = 4 << 20
	// MaxEntries is how many names one workspace receives together, whatever their
	// sizes, counted after precedence.
	MaxEntries = 1024
	// MaxEnvironment is one workspace's environment values together, each counted as
	// NAME=value and its terminator, as an exec's environment holds it: Linux refuses an
	// exec whose environment passes a quarter of the stack limit (2 MiB at the default
	// 8 MiB), so a larger one would break every exec in the workspace, and the rest of
	// that room is a process's own (ADR-043, stage 4).
	MaxEnvironment = 256 << 10
)

// Delivered is one secret of a set a workspace is delivered: its target, its name or
// declared path, and its value.
type Delivered struct {
	Target TargetKind
	Name   string
	Value  Value
}

// CheckDelivered is the one check of a whole delivered set, which the wire, the plane
// and the guest each make: every target one a declaration may name (a path that needs
// confirming was confirmed when it was declared, which a set carries no word of), no
// target named twice, each value within its bound, and the set within MaxEntries,
// MaxUnion and MaxEnvironment. Its words name a secret by its place, never by its value.
func CheckDelivered(set []Delivered) error {
	if len(set) > MaxEntries {
		return fmt.Errorf("workspacesecret: a set of %d secrets, more than the %d a workspace receives", len(set),
			MaxEntries)
	}

	seen := make(map[string]bool, len(set))
	union, env := 0, 0

	for i, d := range set {
		confirmed := false

		if d.Target == TargetFile {
			p, err := ParsePath(d.Name)
			if err != nil {
				return fmt.Errorf("secret %d: %w", i, err)
			}

			confirmed = p.ConfirmRequired
		}

		if err := CheckTarget(d.Target, d.Name, confirmed); err != nil {
			return fmt.Errorf("secret %d: %w", i, err)
		}

		key := string(d.Target) + "\x00" + d.Name
		if seen[key] {
			return fmt.Errorf("workspacesecret: secret %d names a target an earlier one names", i)
		}

		seen[key] = true

		if err := d.Value.Check(d.Target); err != nil {
			return fmt.Errorf("secret %d: %w", i, err)
		}

		union += d.Value.Len()
		if d.Target == TargetEnv {
			env += len(d.Name) + 1 + d.Value.Len() + 1
		}
	}

	switch {
	case union > MaxUnion:
		return fmt.Errorf("%w: a set of %d bytes, past the %d a workspace receives", ErrValueTooLarge, union, MaxUnion)
	case env > MaxEnvironment:
		return fmt.Errorf("%w: an environment of %d bytes, past the %d a workspace's processes are given",
			ErrValueTooLarge, env, MaxEnvironment)
	}

	return nil
}

// ErrValueTooLarge is a value past its bound.
var ErrValueTooLarge = errors.New("workspacesecret: the value is past its bound")

// Value is a secret's plaintext.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, so a Value in any
// struct, slice, log attribute or error renders as "[redacted secret value]". Reveal
// is the one way to its bytes, and its callers are the sealer and the delivery.
//
// ITS BYTES ARE TWO POINTERS DEEP: fmt prints a value with its methods turned off
// for a verb that does not fit it (%t on a struct, %w on what is no error) and for an
// unexported field, and then follows one pointer to a struct, a slice or an array,
// never a second; so the bytes are behind a pointer to a pointer, as sealing.Value's
// are (#1024).
type Value struct{ p **valueBytes }

type valueBytes struct{ b []byte }

// NewValue holds a copy of b.
func NewValue(b []byte) Value {
	p := &valueBytes{b: slices.Clone(b)}

	return Value{p: &p}
}

func (v Value) bytes() []byte {
	if v.p == nil || *v.p == nil {
		return nil
	}

	return (*v.p).b
}

// Reveal is a copy of the value's bytes.
func (v Value) Reveal() []byte { return slices.Clone(v.bytes()) }

// Len is the value's length in bytes, which is not secret.
func (v Value) Len() int { return len(v.bytes()) }

// Check refuses a value its target cannot hold: an environment variable's is at most
// MaxEnvValue with no NUL, which no environment can carry; a file's at most
// MaxFileValue.
func (v Value) Check(kind TargetKind) error {
	// AN UNMADE VALUE IS NO VALUE: the zero Value would seal as an empty one over a
	// credential, where NewValue of nothing is an empty value someone chose.
	if v.p == nil {
		return errors.New("workspacesecret: the value was never made")
	}

	switch kind {
	case TargetEnv:
		if len(v.bytes()) > MaxEnvValue {
			return fmt.Errorf("%w: an environment variable's value is at most %d bytes", ErrValueTooLarge, MaxEnvValue)
		}

		if slices.Contains(v.bytes(), 0) {
			return errors.New("workspacesecret: an environment variable's value carries no NUL byte")
		}
	case TargetFile:
		if len(v.bytes()) > MaxFileValue {
			return fmt.Errorf("%w: a file's contents are at most %d bytes", ErrValueTooLarge, MaxFileValue)
		}
	default:
		return fmt.Errorf("workspacesecret: %q is not env or file", kind)
	}

	return nil
}

const redactedValue = "[redacted secret value]"

// String covers %v and %s.
func (Value) String() string { return redactedValue }

// GoString covers %#v, which does not consult String.
func (Value) GoString() string { return redactedValue }

// Format covers every other verb.
func (Value) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedValue)
}

// MarshalJSON renders the redaction, never the bytes.
func (Value) MarshalJSON() ([]byte, error) { return json.Marshal(redactedValue) }

// MarshalText renders the redaction, for encoders that prefer it.
func (Value) MarshalText() ([]byte, error) { return []byte(redactedValue), nil }

// LogValue is the slog-safe rendering.
func (Value) LogValue() slog.Value { return slog.StringValue(redactedValue) }

// SealingOwner is the scope's owner within the workspace-secrets sealing domain
// (internal/sealing, #1024): its kind and id, "<kind>:<id>", the one name the scope's
// data key is held under and the ledger's resolution joins it by.
func (s Scope) SealingOwner() string { return string(s.Kind) + ":" + s.ID() }

// SealedField is one field a value is sealed for besides its domain, its owner and
// its data key: a name and its value, which internal/sealing binds by name.
type SealedField struct{ Name, Value string }

// SealedFields are what a declaration's value is sealed for: the declaration's id,
// target and name, and the version the value is. The one list the sealer and every
// opener build a value's place from, so a ciphertext moved to another row, another
// name or an older version does not open.
func SealedFields(id string, target TargetKind, name string, version int64) []SealedField {
	return []SealedField{
		{Name: "secret", Value: id},
		{Name: "target", Value: string(target)},
		{Name: "name", Value: name},
		{Name: "version", Value: strconv.FormatInt(version, 10)},
	}
}

// SourceTokenFields are what a source's token is sealed for: the source's id and the
// token's version, under names no value's fields use, so a token sealed under a
// scope's data key never opens as one of its values, nor a value as a token.
func SourceTokenFields(sourceID string, version int64) []SealedField {
	return []SealedField{
		{Name: "source", Value: sourceID},
		{Name: "token-version", Value: strconv.FormatInt(version, 10)},
	}
}
