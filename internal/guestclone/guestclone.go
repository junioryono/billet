// Package guestclone clones a new workspace's repository into its checkout (#1150):
// the request its node writes into the guest's metadata, the clone the guest runs, the
// outcome it records, and the one exchange the node's provider speaks to the guest's
// status service over vsock.
//
// THE GUEST CLONES, THE NODE ASKS. The workspace's agent runs `billet guest clone run`
// once the checkout is mounted and before anything of the owner's runs, and the clone
// is authenticated by git's credential helper (`billet guest repository-token`), so the
// repository's token is never in an argument, the environment, the remote's URL or the
// checkout's configuration. `billet guest clone serve` is root, listens on vsock Port,
// answers the host's CID alone, and says what became of the clone: one request line,
// "status", answered by one JSON line, and nothing written.
//
// WHAT THE GUEST SAYS IS ITS OWN WORD, and decides nothing: a node never quotes it, an
// answer it cannot read is could-not-tell, and could-not-tell is a clone still pending,
// never a failed one. A reason is one of a closed set, never anything git wrote.
//
// A leaf: the standard library and x/sys/unix.
package guestclone

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Port is the status service's vsock port: below 1024, so a process in the guest
// without CAP_NET_BIND_SERVICE cannot bind it and answer for the clone (the secrets'
// receiver's measurement, guestsecrets.Port, holds here: uid 1000 was refused every port
// below 1024 with EACCES on billet's guest kernel).
const Port = 1010

// DefaultDir is where the guest keeps its clone's outcome: root's alone.
const DefaultDir = "/run/billet/clone"

// outcomeFile is the outcome's name in its directory.
const outcomeFile = "outcome.json"

// ExchangeBound is how long one status exchange may take: one line each way.
const ExchangeBound = 10 * time.Second

// maxLine bounds one line of the exchange's, and the outcome's record.
const maxLine = 512

// maxRequest bounds a request as the metadata carries it: past the largest that encodes,
// a repository of 201 bytes and a ref of 255, each byte at most two once escaped (a quote).
const maxRequest = 2048

// Request is what the node asks the guest to clone: the workspace's repository, from the
// host's own record of the workspace, and the ref its owner asked for, empty for the
// repository's default branch.
type Request struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
}

// Check refuses a request whose repository or ref this package's grammars refuse.
func (r Request) Check() error {
	if err := CheckRepository(r.Repository); err != nil {
		return err
	}

	return CheckRef(r.Ref)
}

// Encode is r as the metadata carries it, refused when Check refuses it.
func (r Request) Encode() (string, error) {
	if err := r.Check(); err != nil {
		return "", err
	}

	// NOTHING ESCAPED FOR HTML: encoding/json writes `&`, `<` and `>` as six bytes each,
	// which a ref may hold many of, past what maxRequest reads.
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(r); err != nil {
		return "", fmt.Errorf("guestclone: encode the request: %w", err)
	}

	return strings.TrimSuffix(b.String(), "\n"), nil
}

// ParseRequest reads one request, strictly: one JSON object of a request's fields and
// nothing after it, both fields named, and both by the grammars.
func ParseRequest(raw []byte) (Request, error) {
	if len(raw) > maxRequest {
		return Request{}, fmt.Errorf("guestclone: a request of %d bytes, past the %d one is read to", len(raw), maxRequest)
	}

	if err := oneOfEachKey(raw, "repository", "ref"); err != nil {
		return Request{}, err
	}

	var fields struct {
		Repository *string `json:"repository"`
		Ref        *string `json:"ref"`
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&fields); err != nil {
		return Request{}, errors.New("guestclone: the request is not one JSON object of a request's fields")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Request{}, errors.New("guestclone: the request is followed by more")
	}

	if fields.Repository == nil || fields.Ref == nil {
		return Request{}, errors.New("guestclone: the request does not name both its repository and its ref")
	}

	r := Request{Repository: *fields.Repository, Ref: *fields.Ref}

	return r, r.Check()
}

// ForkRequest is what the node asks a fork's guest (#1150): the branch its copy of the
// view is left on, a fresh branch at the copied HEAD. The view is the guest's second cache
// slot, which the host maps.
type ForkRequest struct {
	Branch string `json:"branch"`
}

// CheckBranch refuses a branch a fork could not be left on: one CheckRef refuses, none, a
// whole commit's name, HEAD, or a name already beginning with refs/, which git would read
// as another kind of ref than a branch.
func CheckBranch(branch string) error {
	switch {
	case branch == "":
		return errors.New("guestclone: a fork names the branch it is left on")
	case IsCommit(branch), branch == "HEAD", strings.HasPrefix(branch, "refs/"):
		return fmt.Errorf("guestclone: the branch %q is not a branch's short name", bounded(branch))
	}

	return CheckRef(branch)
}

// Check refuses a request whose branch CheckBranch refuses.
func (r ForkRequest) Check() error { return CheckBranch(r.Branch) }

// Encode is r as the metadata carries it, refused when Check refuses it.
func (r ForkRequest) Encode() (string, error) {
	if err := r.Check(); err != nil {
		return "", err
	}

	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(r); err != nil {
		return "", fmt.Errorf("guestclone: encode the fork's request: %w", err)
	}

	return strings.TrimSuffix(b.String(), "\n"), nil
}

// ParseForkRequest reads one fork's request, strictly, as ParseRequest reads a clone's.
func ParseForkRequest(raw []byte) (ForkRequest, error) {
	if len(raw) > maxRequest {
		return ForkRequest{}, fmt.Errorf("guestclone: a request of %d bytes, past the %d one is read to", len(raw),
			maxRequest)
	}

	if err := oneOfEachKey(raw, "branch"); err != nil {
		return ForkRequest{}, err
	}

	var fields struct {
		Branch *string `json:"branch"`
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&fields); err != nil {
		return ForkRequest{}, errors.New("guestclone: the request is not one JSON object of a fork's fields")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ForkRequest{}, errors.New("guestclone: the request is followed by more")
	}

	if fields.Branch == nil {
		return ForkRequest{}, errors.New("guestclone: the fork's request names no branch")
	}

	r := ForkRequest{Branch: *fields.Branch}

	return r, r.Check()
}

// repositoryGrammar is owner/name in GitHub's characters, each half at most 100.
var repositoryGrammar = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$`)

// CheckRepository refuses anything but owner/name in GitHub's characters, a half of "."
// or ".." among it, since the repository is written into the clone's URL.
func CheckRepository(repository string) error {
	owner, name, _ := strings.Cut(repository, "/")
	if !repositoryGrammar.MatchString(repository) || owner == "." || owner == ".." || name == "." || name == ".." {
		return fmt.Errorf("guestclone: the repository %q is not owner/name in GitHub's characters", bounded(repository))
	}

	return nil
}

// maxRef bounds a ref, as GitHub bounds a branch's name.
const maxRef = 255

// commitGrammar is a whole commit's name as one may be written: SHA-1's 40 hexadecimal
// digits or SHA-256's 64, in either case.
var commitGrammar = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

// canonicalCommit is a whole commit's name as git writes one: in lower case.
var canonicalCommit = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// IsCommit reports whether ref names a commit whole, in either case, rather than a branch
// or a tag.
func IsCommit(ref string) bool { return commitGrammar.MatchString(ref) }

// CheckRef refuses a ref git would not take as a branch's or a tag's short name, or a
// whole commit: empty is the repository's default branch. git's own rules
// (git-check-ref-format), and no leading "-", which git would read as an option, and
// nothing a shell or the metadata would read as anything else.
func CheckRef(ref string) error {
	if ref == "" || IsCommit(ref) {
		return nil
	}

	refuse := func(why string) error {
		return fmt.Errorf("guestclone: the ref %q %s", bounded(ref), why)
	}

	switch {
	case len(ref) > maxRef:
		return refuse(fmt.Sprintf("is longer than the %d bytes a ref may be", maxRef))
	case strings.HasPrefix(ref, "-"):
		return refuse("begins with \"-\"")
	case strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/"):
		return refuse("begins or ends with \"/\"")
	case strings.HasSuffix(ref, "."):
		return refuse("ends with \".\"")
	case strings.Contains(ref, ".."), strings.Contains(ref, "//"), strings.Contains(ref, "@{"), ref == "@":
		return refuse("holds \"..\", \"//\" or \"@{\", or is \"@\"")
	}

	for _, r := range ref {
		if r < 0x21 || r == 0x7f || r > 0x7e || strings.ContainsRune("~^:?*[\\", r) {
			return refuse("holds a character git does not take in a ref, or one outside printable ASCII")
		}
	}

	for _, part := range strings.Split(ref, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return refuse("has a part beginning with \".\" or ending with \".lock\"")
		}
	}

	return nil
}

// State is where a clone is.
type State string

const (
	// Pending is a clone not yet ended, or not yet begun: and anything that cannot be
	// told, which is never a failed clone.
	Pending State = "pending"
	// Cloned is a checkout that holds the repository at the ref asked.
	Cloned State = "cloned"
	// Refused is a clone that ended without the repository, for its Reason.
	Refused State = "refused"
)

// Reason is why a clone was refused, a closed set.
type Reason string

const (
	// RefNotFound is a ref the repository does not have.
	RefNotFound Reason = "ref_not_found"
	// Unreachable is a repository GitHub refused the guest, or one that does not exist:
	// GitHub answers both alike to a reader it does not admit.
	Unreachable Reason = "unreachable"
	// Network is a GitHub the guest could not reach.
	Network Reason = "network"
	// NotEmpty is a checkout that already held something other than a repository.
	NotEmpty Reason = "not_empty"
	// Interrupted is a checkout holding an earlier clone that never finished, left as it
	// is for its owner.
	Interrupted Reason = "interrupted"
	// TimedOut is a clone that ran past its bound.
	TimedOut Reason = "timed_out"
	// Failed is a clone that ended any other way.
	Failed Reason = "failed"
)

// The reasons a fork's copy of its source's checkout is refused for (#1150), beside
// NotEmpty, Interrupted, TimedOut and Failed, which a fork's copy is refused for as a
// clone is.
const (
	// ViewUnreadable is a view the guest could not read: no device, a mount refused, or a
	// read that failed.
	ViewUnreadable Reason = "view_unreadable"
	// ViewNoRepository is a view whose checkout holds no repository at its root.
	ViewNoRepository Reason = "view_no_repository"
	// ViewUnsafe is a view holding what a copy refuses: a device file, a tree past the depth
	// one is copied to, or a repository not plain (a .git that names another's objects,
	// refs or configuration).
	ViewUnsafe Reason = "view_unsafe"
	// ViewIncomplete is a copy whose repository git found objects missing from.
	ViewIncomplete Reason = "view_incomplete"
)

var reasons = map[Reason]bool{RefNotFound: true, Unreachable: true, Network: true, NotEmpty: true,
	Interrupted: true, TimedOut: true, Failed: true, ViewUnreadable: true, ViewNoRepository: true,
	ViewUnsafe: true, ViewIncomplete: true}

// Valid reports whether r is one of the closed set, a clone's or a fork's.
func (r Reason) Valid() bool { return reasons[r] }

// Reasons is a clone's closed set, for a package that spells it again and holds itself to
// it.
func Reasons() []Reason {
	return []Reason{RefNotFound, Unreachable, Network, NotEmpty, Interrupted, TimedOut, Failed}
}

// ForkReasons is a fork's closed set, likewise.
func ForkReasons() []Reason {
	return []Reason{ViewUnreadable, ViewNoRepository, ViewUnsafe, ViewIncomplete, NotEmpty, Interrupted, TimedOut,
		Failed}
}

// Outcome is what became of a clone. Commit is the commit a cloned checkout holds, the
// guest's word, and nothing else carries one.
type Outcome struct {
	State  State  `json:"state"`
	Reason Reason `json:"reason,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// Check refuses an outcome no guest of this package's would write: a state outside the
// three, a reason on anything but a refusal or a refusal without one, and a commit on
// anything but a clone, or one that is no commit's name.
func (o Outcome) Check() error {
	switch o.State {
	case Pending:
		if o.Reason != "" || o.Commit != "" {
			return errors.New("guestclone: a pending outcome carries a reason or a commit")
		}
	case Cloned:
		// NO COMMIT IS A REPOSITORY WITH NONE, which GitHub's empty repository is.
		if o.Reason != "" || (o.Commit != "" && !canonicalCommit.MatchString(o.Commit)) {
			return errors.New("guestclone: a cloned outcome carries a reason, or a commit git would not write")
		}
	case Refused:
		if !o.Reason.Valid() || o.Commit != "" {
			return errors.New("guestclone: a refused outcome names no reason of the closed set, or a commit")
		}
	default:
		return errors.New("guestclone: an outcome in no state of the three")
	}

	return nil
}

// encode is o's line, its newline included.
func (o Outcome) encode() ([]byte, error) {
	if err := o.Check(); err != nil {
		return nil, err
	}

	out, err := json.Marshal(o)
	if err != nil {
		return nil, fmt.Errorf("guestclone: encode the outcome: %w", err)
	}

	return append(out, '\n'), nil
}

// oneOfEachKey refuses a JSON object that names one key twice, which encoding/json reads
// as its last value, or a key that is not one of names spelled exactly, which it matches
// to a field whatever its case, or a null, which it reads as the field's zero value: an
// answer saying two things is neither of them.
func oneOfEachKey(raw []byte, names ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("guestclone: not one JSON object")
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return errors.New("guestclone: not one JSON object")
		}

		key, ok := tok.(string)
		if !ok || seen[key] {
			return errors.New("guestclone: a JSON object naming a key twice")
		}

		if !slices.Contains(names, key) {
			return errors.New("guestclone: a JSON object naming a key of no field")
		}

		seen[key] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return errors.New("guestclone: not one JSON object")
		}

		if string(value) == "null" {
			return errors.New("guestclone: a JSON object whose field is null")
		}
	}

	return nil
}

// decodeOutcome reads one outcome, strictly.
func decodeOutcome(raw []byte) (Outcome, error) {
	if err := oneOfEachKey(raw, "state", "reason", "commit"); err != nil {
		return Outcome{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var o Outcome
	if err := dec.Decode(&o); err != nil {
		return Outcome{}, errors.New("guestclone: the outcome is not one JSON object of an outcome's fields")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Outcome{}, errors.New("guestclone: the outcome is followed by more")
	}

	return o, o.Check()
}

// WriteOutcome records o in dir, whole or not at all: written beside, synced, and
// renamed over the last. The directory is made root's alone.
func WriteOutcome(dir string, o Outcome) error {
	line, err := o.encode()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("guestclone: make %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".outcome-*")
	if err != nil {
		return fmt.Errorf("guestclone: record the outcome: %w", err)
	}

	name := tmp.Name()

	_, werr := tmp.Write(line)
	serr := tmp.Sync()
	cerr := tmp.Close()

	if err := errors.Join(werr, serr, cerr); err != nil {
		return errors.Join(fmt.Errorf("guestclone: record the outcome: %w", err), os.Remove(name))
	}

	if err := os.Rename(name, filepath.Join(dir, outcomeFile)); err != nil {
		return errors.Join(fmt.Errorf("guestclone: record the outcome: %w", err), os.Remove(name))
	}

	return nil
}

// ReadOutcome is the outcome recorded in dir: Pending when none is, and an error for a
// record that cannot be read, which is could-not-tell.
func ReadOutcome(dir string) (Outcome, error) {
	f, err := os.Open(filepath.Join(dir, outcomeFile))
	if errors.Is(err, os.ErrNotExist) {
		return Outcome{State: Pending}, nil
	}

	if err != nil {
		return Outcome{}, fmt.Errorf("guestclone: read the outcome: %w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxLine+1))
	if err != nil {
		return Outcome{}, fmt.Errorf("guestclone: read the outcome: %w", err)
	}

	if len(raw) > maxLine {
		return Outcome{}, errors.New("guestclone: the outcome's record is past its bound")
	}

	return decodeOutcome(bytes.TrimSuffix(raw, []byte("\n")))
}

// requestStatus is the one request the service answers.
const requestStatus = "status"

// ErrUnanswered is a status exchange the service did not answer with an outcome it
// could read: what became of the clone cannot be told, so it is pending.
var ErrUnanswered = errors.New("guestclone: the status service did not answer")

// deadliner is a stream whose reads and writes can be bounded.
type deadliner interface{ SetDeadline(t time.Time) error }

// Status asks the service at the far end of stream what became of the clone: the node's
// half. An error is ErrUnanswered or a stream's own, could-not-tell either way; an
// Outcome is the guest's word.
func Status(ctx context.Context, stream io.ReadWriter) (Outcome, error) {
	deadline := time.Now().Add(ExchangeBound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	if d, ok := stream.(deadliner); ok {
		if err := d.SetDeadline(deadline); err != nil {
			return Outcome{}, fmt.Errorf("guestclone: bound the exchange: %w", err)
		}
	}

	if _, err := io.WriteString(stream, requestStatus+"\n"); err != nil {
		return Outcome{}, fmt.Errorf("%w: ask: %w", ErrUnanswered, err)
	}

	line, err := readLine(bufio.NewReaderSize(stream, maxLine+1))
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: %w", ErrUnanswered, err)
	}

	o, err := decodeOutcome([]byte(line))
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: it answered something else", ErrUnanswered)
	}

	return o, nil
}

// Answer reads one request from stream and answers it with what read says: the
// service's half of one exchange. A request that is not "status", or an outcome read
// cannot give, is answered with nothing, which the node reads as could-not-tell.
func Answer(stream io.ReadWriter, read func() (Outcome, error)) error {
	line, err := readLine(bufio.NewReaderSize(stream, maxLine+1))
	if err != nil {
		return err
	}

	if line != requestStatus {
		return errors.New("guestclone: a request that is not one the service answers")
	}

	o, err := read()
	if err != nil {
		return err
	}

	out, err := o.encode()
	if err != nil {
		return err
	}

	if _, err := stream.Write(out); err != nil {
		return fmt.Errorf("guestclone: answer: %w", err)
	}

	return nil
}

// readLine reads one line of at most maxLine bytes, without its newline.
func readLine(r *bufio.Reader) (string, error) {
	var line []byte

	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", fmt.Errorf("guestclone: read a line: %w", err)
		}

		if b == '\n' {
			return string(line), nil
		}

		if len(line) >= maxLine {
			return "", errors.New("guestclone: a line past its bound")
		}

		line = append(line, b)
	}
}

// bounded keeps a value quoted in an error short.
func bounded(s string) string {
	const limit = 64
	if len(s) <= limit {
		return s
	}

	return s[:limit] + "..."
}
