package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// Workspace secrets (#1008, ADR-043): what a person signed in declares that their
// own workspaces, or a repository's, receive, and the values billet holds for them.
// One place decides who may (SecretOps), over a backend the assembly gives it that
// proves through the repository's workspaces App and seals in internal/app.
//
// WHO MAY, BY GITHUB'S IDS. An owner's secret is the person's own, by the id GitHub
// gave them, and reaches only repositories GitHub says they may write to; a
// repository's is declared, read, set and removed only by someone GitHub says is its
// admin. Anything that grants (a declaration, a repository's value, a repository
// added to an owner's reach) is proved before it is recorded, and could-not-tell
// refuses; an owner narrowing or removing their own needs nothing but ownership.
//
// A PERSON SIGNED IN WITH GITHUB, and nobody else: a token billet minted was
// approved for workspaces, and a secret's writer runs code in every workspace that
// receives it; an issuer's session sees what its issuer grants, which can be more
// than its linked GitHub account sees, and a repository the person's grant does not
// see is none, before GitHub is asked about it, since the workspaces App reaches
// private repositories the person may not know of.
//
// A VALUE IS NEVER ANSWERED. Every answer names declarations and their states.

// ErrNoSecret is a declaration the backend has no row for.
var ErrNoSecret = errors.New("api: no such workspace secret")

// ErrNoRepository is a repository no workspaces App of this deployment reaches by
// the name given: outside every target, or one GitHub answers 404 for.
var ErrNoRepository = errors.New("api: no workspaces App here reaches that repository")

// ErrNotProved is GitHub's answer that the person is not what the request needs:
// not an admin of the repository, or not able to write to it.
var ErrNotProved = errors.New("api: GitHub does not say the person may")

// SecretRepository is a repository as GitHub answered for it: its id, its owner
// account's id and its owner/name now.
type SecretRepository struct {
	ID, OwnerID int64
	Name        string
}

// Secrets is where the API proves and acts on workspace secrets. A proof's error is
// ErrNoRepository or ErrNotProved for GitHub's refusal, and anything else is
// could-not-tell; an action's error is ErrNoSecret, a *Refusal the backend worded,
// or anything else, could-not-tell.
type Secrets interface {
	// Resolve names a repository by GitHub's ids, read by its owner/name.
	Resolve(ctx context.Context, repository string) (SecretRepository, error)
	// ProveAdmin proves the user an admin of the repository.
	ProveAdmin(ctx context.Context, r SecretRepository, userID int64) error
	// ProveWriter proves the user may write to the repository.
	ProveWriter(ctx context.Context, r SecretRepository, userID int64) error
	Declare(ctx context.Context, req alloc.DeclareSecretRequest) (alloc.WorkspaceSecret, error)
	// Get is one declaration and its reach, read in one snapshot.
	Get(ctx context.Context, id string) (alloc.WorkspaceSecret, []alloc.SecretRepository, error)
	List(ctx context.Context, scope workspacesecret.Scope, limit int) ([]alloc.WorkspaceSecret, error)
	// SetValue seals and records the next version of a declaration's value,
	// answering the version it recorded.
	SetValue(ctx context.Context, id string, v workspacesecret.Value, by string) (int64, error)
	// Remove removes a declaration, answering it as its removal left it.
	Remove(ctx context.Context, id, by string) (alloc.WorkspaceSecret, error)
	// SetRepositories replaces an owner's reach, refusing with a *Refusal of 409
	// when it is no longer prior, what the proofs were decided against, and answers
	// the declaration and its reach as the change left them.
	SetRepositories(ctx context.Context, id string, prior, repos []alloc.SecretRepository, by string) (
		alloc.WorkspaceSecret, []alloc.SecretRepository, error)
	// RecordRefusal records a request GitHub's answer refused, by name, never a value.
	RecordRefusal(ctx context.Context, scope workspacesecret.Scope, target workspacesecret.TargetKind, name, by,
		why string) error
}

// The bounds a request is held to: how many repositories one owner's secret may be
// given in one request, each proved through GitHub before anything is recorded; how
// many declarations a listing answers; how many refusals one person's requests
// record an hour; how many requests one person makes a minute; and how many reads of
// GitHub their requests make an hour, and everyone's together, since each is a read
// through the installation every workspace's token is minted through, which GitHub
// allows 5,000 an hour, so every person's together keep to a fifth of it: 500 a
// window of this budget's, since GitHub's own hour may straddle two of them; and how
// many people are counted at once.
const (
	maxOwnerRepositories = 16
	secretsListed        = 500
	refusalsPerHour      = 30
	requestsPerMinute    = 60
	readsPerHour         = 200
	allReadsPerHour      = 500
	peopleCounted        = 4096
)

// What GitHub reads each kind of question costs: a resolution reads the repository by
// name; a proof reads it by id, the user by id and the collaborator permission.
const (
	resolveReads = 1
	proofReads   = 3
)

// MaxSecretValueBody is the most the edge reads of a value's body: the largest file
// value, base64'd, and room for the object around it.
const MaxSecretValueBody = (workspacesecret.MaxFileValue+2)/3*4 + 4<<10

// BodyLimit is how much of a request's body its route reads when that is more than
// the edge's default, and zero for every other route: PUT
// /api/v1/secrets/{id}/value, its id a secret's, reads up to MaxSecretValueBody.
// path is the request's escaped path, as the router reads its segments.
func BodyLimit(method, path string) int64 {
	if method != http.MethodPut {
		return 0
	}

	// SEGMENTS SPLIT ON THE ESCAPED PATH, then each unescaped, as the router reads
	// them: an escaped slash is part of one segment, an escaped letter is the letter.
	parts := strings.Split(path, "/")
	for i, part := range parts {
		seg, err := url.PathUnescape(part)
		if err != nil {
			return 0
		}

		parts[i] = seg
	}

	if len(parts) == 6 && parts[0] == "" && parts[1] == "api" && parts[2] == "v1" && parts[3] == "secrets" &&
		isSecretID(parts[4]) && parts[5] == "value" {
		return MaxSecretValueBody
	}

	return 0
}

// SecretReach is one repository an owner's secret reaches: GitHub's id for it, and
// its owner/name as GitHub spelled it when it was proved.
type SecretReach struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// SecretDeclaration is one declaration as the API answers it: what a workspace
// receives and the state of its value, never the value.
type SecretDeclaration struct {
	ID string `json:"id"`
	// Scope is owner or repository.
	Scope string `json:"scope"`
	// Repository is a repository secret's owner/name, as GitHub spelled it when it
	// was declared.
	Repository string `json:"repository,omitempty"`
	// Target is env or file, and Name the variable or the path.
	Target    string `json:"target"`
	Name      string `json:"name"`
	Confirmed bool   `json:"confirmed"`
	Source    string `json:"source"`
	// ValueState is unset, current or stale.
	ValueState  string `json:"value_state"`
	Version     int64  `json:"version"`
	ValueAt     string `json:"value_at,omitempty"`
	StaleReason string `json:"stale_reason,omitempty"`
	// Repositories are the repositories an owner's secret reaches, answered by a
	// read of one declaration, a declaration and a change of its reach.
	Repositories []SecretReach `json:"repositories,omitempty"`
	DeclaredAt   string        `json:"declared_at"`
	DeclaredBy   string        `json:"declared_by"`
	RemovedAt    string        `json:"removed_at,omitempty"`
}

// SecretList is the declarations the caller may see for one repository: their own
// in its organisation, and the repository's when GitHub says they are its admin.
type SecretList struct {
	Secrets []SecretDeclaration `json:"secrets"`
	// RepositoryAdmin says GitHub proved the caller the repository's admin, so its
	// own declarations are among Secrets.
	RepositoryAdmin bool `json:"repository_admin"`
}

// DeclareSecretBody declares one name a scope's workspaces receive, with no value.
type DeclareSecretBody struct {
	// Scope is owner (the caller's own) or repository.
	Scope string `json:"scope"`
	// Repository names a repository secret's repository, owner/name.
	Repository string `json:"repository,omitempty"`
	// Repositories are the repositories an owner's secret reaches, owner/name each,
	// all in one organisation.
	Repositories []string `json:"repositories,omitempty"`
	// Env or File, exactly one, is what the value becomes.
	Env  string `json:"env,omitempty"`
	File string `json:"file,omitempty"`
	// Confirm accepts a path a tool executes or reads on entry.
	Confirm bool `json:"confirm,omitempty"`
}

// SecretValueBody is a declaration's next value. Value is required: an empty value
// is "", and a body without one, or with null, writes nothing.
type SecretValueBody struct {
	Value *string `json:"value" nullable:"false"`
	// Encoding is text (the default) or base64, standard and padded with no line
	// breaks, for a file whose bytes are not text.
	Encoding string `json:"encoding,omitempty"`
}

// SecretRepositoriesBody replaces the repositories an owner's secret reaches: those
// it reaches already that Keep names by GitHub's id, kept without asking GitHub, and
// those Add names by owner/name, each proved. Keep is required; empty, with nothing
// added, it reaches none.
type SecretRepositoriesBody struct {
	Keep []int64  `json:"keep" nullable:"false"`
	Add  []string `json:"add,omitempty"`
}

// SecretOps decides who may act on which workspace secret, and acts through the
// backend.
type SecretOps struct {
	s         Secrets
	refusals  perPerson
	requests  perPerson
	proofs    perPerson
	allProofs perPerson
}

// NewSecretOps is the operations over s on clock now; nil s is an edge that offers no
// secrets.
func NewSecretOps(s Secrets, now func() time.Time) *SecretOps {
	return &SecretOps{s: s,
		refusals:  perPerson{now: now, span: time.Hour, limit: refusalsPerHour},
		requests:  perPerson{now: now, span: time.Minute, limit: requestsPerMinute},
		proofs:    perPerson{now: now, span: time.Hour, limit: readsPerHour},
		allProofs: perPerson{now: now, span: time.Hour, limit: allReadsPerHour},
	}
}

var (
	refuseSecretsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge offers no workspace secrets"}
	refuseTokenSecrets = &Refusal{http.StatusForbidden, CodeForbidden,
		"this token was approved for workspaces; workspace secrets are written with a session"}
	refuseSecretsGitHub = &Refusal{http.StatusForbidden, CodeForbidden,
		"workspace secrets are written by a person signed in with GitHub; sign in with GitHub"}
	refuseNoSecret         = &Refusal{http.StatusNotFound, CodeNotFound, "no such workspace secret"}
	refuseSecretUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the workspace secret could not be read or recorded just now; try again"}
	refuseNoRepository = &Refusal{http.StatusNotFound, CodeNotFound,
		"no workspaces App of this deployment reaches that repository"}
	refuseUnproved = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"GitHub could not be asked about that repository just now; try again"}
	refuseOrganisation = &Refusal{http.StatusForbidden, CodeForbidden,
		"an organisation's secrets are refused: nothing this deployment holds proves an organisation's admin"}
	refuseTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many workspace secret requests just now; try again in a minute"}
	refuseTooManyReads = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many questions of GitHub this hour, yours or everyone's; try again later in the hour"}
)

// perPerson counts what each key does in a window of span, at most limit each: the
// refusals a person's requests record in the audit, so a person GitHub refuses cannot
// grow the record by asking again; their requests; and the reads of GitHub they ask
// for. Past peopleCounted keys in one window, one not yet counted is refused too,
// never let through uncounted. The clock is read under the lock, so a window never
// moves back.
type perPerson struct {
	now   func() time.Time
	span  time.Duration
	limit int

	mu     sync.Mutex
	start  time.Time
	counts map[string]int
}

// take says whether key's next one is within its limit, and counts it if so.
func (b *perPerson) take(key string) bool {
	_, ok := b.takeN(key, 1)

	return ok
}

// takeN says whether key's next n fit within its limit, and counts them if so,
// answering the window they were counted in.
func (b *perPerson) takeN(key string, n int) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if now := b.now(); b.counts == nil || now.Sub(b.start) >= b.span {
		b.start, b.counts = now, map[string]int{}
	}

	had, counted := b.counts[key]
	if (!counted && len(b.counts) >= peopleCounted) || had+n > b.limit {
		return time.Time{}, false
	}

	b.counts[key] = had + n

	return b.start, true
}

// give back n of key's counted in the window that began at window, and nothing once
// another window has begun: what was given back there would be another hour's.
func (b *perPerson) give(key string, n int, window time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.start.Equal(window) && b.counts[key] >= n {
		b.counts[key] -= n
	}
}

// secretPerson is who a request acts for: their GitHub id and login, what their
// grant sees, and their words in the audit record.
type secretPerson struct {
	ID    int64
	Login string
	sees  webauth.Scope
}

func (p secretPerson) actor() string { return fmt.Sprintf("github %s (%d)", p.Login, p.ID) }

func (p secretPerson) key() string { return strconv.FormatInt(p.ID, 10) }

// admit is the person a grant acts for, counted against their requests a minute, or
// why it may not touch secrets now: what every route asks first, before it reads a
// query or a body.
func (o *SecretOps) admit(g *webauth.Grant) (secretPerson, *Refusal) {
	switch {
	case o == nil || o.s == nil:
		return secretPerson{}, refuseSecretsNotOffered
	case g.IsToken():
		return secretPerson{}, refuseTokenSecrets
	case g.Principal.Kind != webauth.KindGitHub:
		return secretPerson{}, refuseSecretsGitHub
	}

	id, ok := g.Principal.GitHubID()
	login, named := g.Principal.GitHubLogin()

	if !ok || !named || id <= 0 {
		return secretPerson{}, refuseSecretsGitHub
	}

	p := secretPerson{ID: id, Login: login, sees: g.Scope()}

	if !o.requests.take(p.key()) {
		return secretPerson{}, refuseTooMany
	}

	return p, nil
}

// errTooManyProofs is a read of GitHub past the person's budget, or everyone's.
var errTooManyProofs = errors.New("api: too many reads of GitHub just now")

// reservation is reads of GitHub charged to a person and to everyone's, and the
// windows each was charged in, so a refund is given back where it was taken.
type reservation struct {
	p                secretPerson
	person, everyone time.Time
}

// ask charges reads of GitHub to the person and to everyone's, or refuses them;
// none is charged for nothing.
func (o *SecretOps) ask(p secretPerson, reads int) (reservation, error) {
	r := reservation{p: p}

	if reads <= 0 {
		return r, nil
	}

	var ok bool

	if r.person, ok = o.proofs.takeN(p.key(), reads); !ok {
		return r, errTooManyProofs
	}

	if r.everyone, ok = o.allProofs.takeN("", reads); !ok {
		o.proofs.give(p.key(), reads, r.person)

		return r, errTooManyProofs
	}

	return r, nil
}

// refund gives back reads a reservation took and its request never asked.
func (o *SecretOps) refund(r reservation, reads int) {
	if reads > 0 {
		o.proofs.give(r.p.key(), reads, r.person)
		o.allProofs.give("", reads, r.everyone)
	}
}

// errRepositoryMoved is a repository GitHub now answers for under another id.
var errRepositoryMoved = errors.New("api: the repository is not the one by that id")

// provedAdmin resolves repository and proves the person its admin, reserving the
// whole cost before it asks anything and giving back what an early answer left
// unasked. A repository that resolves to another id than expect, when expect is
// not zero, is errRepositoryMoved; GitHub's refusal of the proof is ErrNotProved,
// answered with the repository it resolved.
func (o *SecretOps) provedAdmin(ctx context.Context, p secretPerson, repository string, expect int64,
) (SecretRepository, error) {
	res, err := o.ask(p, resolveReads+proofReads)
	if err != nil {
		return SecretRepository{}, err
	}

	ref, err := o.s.Resolve(ctx, repository)
	if err != nil {
		o.refund(res, proofReads)

		return SecretRepository{}, err
	}

	if expect != 0 && ref.ID != expect {
		o.refund(res, proofReads)

		return SecretRepository{}, errRepositoryMoved
	}

	return ref, o.s.ProveAdmin(ctx, ref, p.ID)
}

// proofRefusal is a proof's error as the person is told it.
func proofRefusal(err error, needs string) *Refusal {
	switch {
	case errors.Is(err, errTooManyProofs):
		return refuseTooManyReads
	case errors.Is(err, ErrNoRepository):
		return refuseNoRepository
	case errors.Is(err, ErrNotProved):
		return &Refusal{http.StatusForbidden, CodeForbidden, "GitHub does not say you are " + needs}
	}

	return refuseUnproved
}

// secretRefusal is an action's error as the person is told it.
func secretRefusal(err error) *Refusal {
	if r, ok := errors.AsType[*Refusal](err); ok {
		return r
	}

	if errors.Is(err, ErrNoSecret) {
		return refuseNoSecret
	}

	return refuseSecretUnreadable
}

// targetRefusal is a name or path the rules refuse, in billet's words, quoting
// nothing the request wrote.
func targetRefusal(err error) *Refusal {
	words := "that is not a name or path a workspace secret may be"

	switch {
	case errors.Is(err, workspacesecret.ErrReservedName):
		words = "that environment variable is reserved: it changes how a shell or a tool runs, or billet sets it"
	case errors.Is(err, workspacesecret.ErrConfirmRequired):
		words = "a tool executes or reads that file on entry; declare it with confirm"
	case errors.Is(err, workspacesecret.ErrRefusedPath):
		words = "a file secret stands in the checkout or under ~/.billet/secrets/, and never in .git"
	case errors.Is(err, workspacesecret.ErrValueTooLarge):
		words = "the value is past its bound: 32 KiB for an environment variable, 1 MiB for a file"
	}

	return &Refusal{http.StatusBadRequest, CodeBadRequest, words}
}

// visible is the repositories of repos the person's grant sees: an operator may give
// an owner's secret a reach into repositories its owner never saw, and no answer
// names them.
func (p secretPerson) visible(repos []alloc.SecretRepository) []alloc.SecretRepository {
	out := make([]alloc.SecretRepository, 0, len(repos))
	for _, r := range repos {
		if p.sees.Sees(r.Name) {
			out = append(out, r)
		}
	}

	return out
}

// declaration is a declaration as the API answers it.
func declaration(s *alloc.WorkspaceSecret, repos []alloc.SecretRepository) SecretDeclaration {
	d := SecretDeclaration{ID: s.ID, Scope: string(s.Scope.Kind), Target: string(s.Target), Name: s.Name,
		Confirmed: s.Confirmed, Source: string(s.Source), ValueState: string(s.ValueState), Version: s.Version,
		ValueAt: s.ValueAt, StaleReason: s.StaleReason, DeclaredAt: s.DeclaredAt, DeclaredBy: s.DeclaredBy,
		RemovedAt: s.RemovedAt}

	if s.Scope.Kind == workspacesecret.ScopeRepository {
		d.Repository = s.ScopeName
	}

	for _, r := range repos {
		d.Repositories = append(d.Repositories, SecretReach{ID: r.ID, Name: r.Name})
	}

	return d
}

// admin proves the person an admin of the repository a repository secret names:
// resolved again by the name GitHub spelled when it was declared, which must still
// be the same repository by id.
func (o *SecretOps) admin(ctx context.Context, p secretPerson, s *alloc.WorkspaceSecret) *Refusal {
	if !p.sees.Sees(s.ScopeName) {
		return refuseNoRepository
	}

	// A RENAMED OR REPLACED REPOSITORY is not the one the secret was declared for,
	// and could-not-tell.
	if _, err := o.provedAdmin(ctx, p, s.ScopeName, s.Scope.Repository); err != nil {
		return proofRefusal(err, "an admin of "+s.ScopeName)
	}

	return nil
}

// secretAct is what a request does to a declaration it names.
type secretAct int

const (
	// actRead reads a declaration, removed or not.
	actRead secretAct = iota
	// actWrite changes one: its value, its reach or whether it is declared.
	actWrite
)

// mine is a declaration the person may act on. Another person's, an unknown one, a
// repository's whose admin GitHub does not say they are, and for a write a removed
// one, all answer as none; GitHub not answering is could-not-tell. A write GitHub's
// answer refused is recorded against the declaration it named.
func (o *SecretOps) mine(ctx context.Context, p secretPerson, id string, act secretAct) (alloc.WorkspaceSecret,
	[]alloc.SecretRepository, *Refusal,
) {
	if !isSecretID(id) {
		return alloc.WorkspaceSecret{}, nil, refuseNoSecret
	}

	s, reach, err := o.s.Get(ctx, id)
	if err != nil {
		return alloc.WorkspaceSecret{}, nil, secretRefusal(err)
	}

	// A REMOVED ONE TAKES NO WRITE, whoever asks, before GitHub is asked anything.
	if act == actWrite && s.RemovedAt != "" {
		return alloc.WorkspaceSecret{}, nil, refuseNoSecret
	}

	switch s.Scope.Kind {
	case workspacesecret.ScopeOwner:
		if s.Scope.User != p.ID {
			return alloc.WorkspaceSecret{}, nil, refuseNoSecret
		}
	case workspacesecret.ScopeRepository:
		refused := o.admin(ctx, p, &s)

		switch {
		case refused == nil:
		case refused.Status == http.StatusForbidden:
			if act == actWrite {
				o.record(ctx, refused, s.Scope, s.Target, s.Name, p)
			}

			return alloc.WorkspaceSecret{}, nil, refuseNoSecret
		case refused.Status == http.StatusNotFound:
			return alloc.WorkspaceSecret{}, nil, refuseNoSecret
		default:
			return alloc.WorkspaceSecret{}, nil, refused
		}
	default:
		return alloc.WorkspaceSecret{}, nil, refuseNoSecret
	}

	return s, reach, nil
}

// isSecretID is 32 lowercase hexadecimal digits.
func isSecretID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// list is the declarations the person may see for a repository.
func (o *SecretOps) list(ctx context.Context, p secretPerson, repository string) (SecretList, *Refusal) {
	if !p.sees.Sees(repository) {
		return SecretList{}, refuseNoRepository
	}

	ref, err := o.provedAdmin(ctx, p, repository, 0)

	out := SecretList{Secrets: []SecretDeclaration{}}

	switch {
	case err == nil:
		out.RepositoryAdmin = true
	case !errors.Is(err, ErrNotProved):
		return SecretList{}, proofRefusal(err, "able to read that repository")
	}

	own, err := o.s.List(ctx, workspacesecret.Owner(ref.OwnerID, p.ID), secretsListed)
	if err != nil {
		return SecretList{}, refuseSecretUnreadable
	}

	var theirs []alloc.WorkspaceSecret

	if out.RepositoryAdmin {
		if theirs, err = o.s.List(ctx, workspacesecret.Repository(ref.ID), secretsListed); err != nil {
			return SecretList{}, refuseSecretUnreadable
		}
	}

	// THE ROW'S OWN SCOPE DECIDES, whatever the backend answered: each list keeps
	// only the scope it was asked for.
	for _, set := range []struct {
		rows  []alloc.WorkspaceSecret
		scope workspacesecret.Scope
	}{{own, workspacesecret.Owner(ref.OwnerID, p.ID)}, {theirs, workspacesecret.Repository(ref.ID)}} {
		for i := range set.rows {
			if s := &set.rows[i]; s.Scope == set.scope {
				d := declaration(s, nil)

				// THE NAME THIS REQUEST RESOLVED AND PROVED, never one the row was
				// declared under, which may since have been another's.
				if s.Scope.Kind == workspacesecret.ScopeRepository {
					d.Repository = ref.Name
				}

				out.Secrets = append(out.Secrets, d)
			}
		}
	}

	return out, nil
}

// get is one declaration the person may see, with an owner's reach.
func (o *SecretOps) get(ctx context.Context, p secretPerson, id string) (SecretDeclaration, *Refusal) {
	s, reach, refused := o.mine(ctx, p, id, actRead)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	return declaration(&s, p.visible(reach)), nil
}

// add resolves and proves repositories an owner's secret is to reach besides those
// kept: at most maxOwnerRepositories in all, all of organisation (or the first's
// when it is zero), each one the person's grant sees and GitHub says they may write
// to. One that resolves to a repository kept already is that one, and asks for no
// proof.
func (o *SecretOps) add(ctx context.Context, p secretPerson, names []string, organisation int64,
	kept []alloc.SecretRepository,
) ([]alloc.SecretRepository, int64, *Refusal) {
	if len(kept)+len(names) > maxOwnerRepositories {
		return nil, organisation, &Refusal{http.StatusBadRequest, CodeBadRequest,
			fmt.Sprintf("an owner's secret reaches at most %d repositories, named in one request", maxOwnerRepositories)}
	}

	for _, name := range names {
		if !p.sees.Sees(name) {
			return nil, organisation, refuseNoRepository
		}
	}

	// THE WHOLE COST RESERVED FIRST: a request the budget cannot finish asks GitHub
	// nothing, rather than spending what it can before it is refused; and what it
	// did not ask, however it ended, is given back.
	reserved, asked := len(names)*(resolveReads+proofReads), 0

	res, err := o.ask(p, reserved)
	if err != nil {
		return nil, organisation, proofRefusal(err, "")
	}

	defer func() { o.refund(res, reserved-asked) }()

	repos := slices.Clone(kept)
	seen, proved := map[int64]bool{}, map[int64]string{}

	for _, r := range kept {
		seen[r.ID] = true
	}

	for _, name := range names {
		asked += resolveReads

		ref, err := o.s.Resolve(ctx, name)
		if err != nil {
			return nil, organisation, proofRefusal(err, "able to write to that repository")
		}

		if organisation == 0 {
			organisation = ref.OwnerID
		}

		if ref.OwnerID != organisation {
			return nil, organisation, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"an owner's secret reaches repositories of one organisation"}
		}

		// EVERY NAME ADDED IS PROVED, whether or not the reach holds it already: an
		// answer that depended on what it holds would tell which ids it holds. Once
		// a repository and name, however often this request names it: one renamed
		// between two of its names is proved again under the name recorded.
		if name, ok := proved[ref.ID]; !ok || name != ref.Name {
			proved[ref.ID] = ref.Name
			asked += proofReads

			if err := o.s.ProveWriter(ctx, ref, p.ID); err != nil {
				return nil, organisation, proofRefusal(err, "able to write to "+ref.Name)
			}
		}

		// ONE ENTRY A REPOSITORY, UNDER THE NAME THIS REQUEST PROVED: a kept entry's
		// stored name may be one the person no longer sees, and the answer must name
		// every repository the secret will reach, as it does one newly added.
		if seen[ref.ID] {
			if i := slices.IndexFunc(repos, func(r alloc.SecretRepository) bool { return r.ID == ref.ID }); i >= 0 {
				repos[i].Name = ref.Name
			}

			continue
		}

		seen[ref.ID] = true
		repos = append(repos, alloc.SecretRepository{ID: ref.ID, Name: ref.Name})
	}

	return repos, organisation, nil
}

// record records a refusal GitHub's answer decided, for a scope and a name the rules
// accepted, within the person's hourly budget; one that cannot be recorded leaves
// the refusal as it was.
func (o *SecretOps) record(ctx context.Context, refused *Refusal, scope workspacesecret.Scope,
	target workspacesecret.TargetKind, name string, p secretPerson,
) {
	if refused == nil || refused.Status != http.StatusForbidden || scope.Validate() != nil ||
		!o.refusals.take(p.key()) {
		return
	}

	//nolint:errcheck // the refusal is answered whatever the record did: a person is never granted, nor told could-not-tell, because the audit's write failed.
	_ = o.s.RecordRefusal(ctx, scope, target, name, p.actor(), refused.Message)
}

// declare records one declaration, with no value, once GitHub proves the person may
// make it.
func (o *SecretOps) declare(ctx context.Context, p secretPerson, req DeclareSecretBody) (SecretDeclaration,
	*Refusal,
) {
	if (req.Env == "") == (req.File == "") {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"a declaration names exactly one of env and file"}
	}

	target, name := workspacesecret.TargetEnv, req.Env
	if req.File != "" {
		target, name = workspacesecret.TargetFile, req.File
	}

	if err := workspacesecret.CheckTarget(target, name, req.Confirm); err != nil {
		return SecretDeclaration{}, targetRefusal(err)
	}

	d := alloc.DeclareSecretRequest{Target: target, Name: name, Confirmed: req.Confirm, By: p.actor(),
		Policy: alloc.PolicySelected}

	switch workspacesecret.ScopeKind(req.Scope) {
	case workspacesecret.ScopeRepository:
		if len(req.Repositories) > 0 {
			return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"a repository's secret reaches its own repository and names no others"}
		}

		if !p.sees.Sees(req.Repository) {
			return SecretDeclaration{}, refuseNoRepository
		}

		ref, err := o.provedAdmin(ctx, p, req.Repository, 0)
		if err != nil && !errors.Is(err, ErrNotProved) {
			return SecretDeclaration{}, proofRefusal(err, "an admin of that repository")
		}

		d.Scope, d.ScopeName = workspacesecret.Repository(ref.ID), ref.Name

		if err != nil {
			refused := proofRefusal(err, "an admin of "+ref.Name)
			o.record(ctx, refused, d.Scope, target, name, p)

			return SecretDeclaration{}, refused
		}
	case workspacesecret.ScopeOwner:
		if req.Repository != "" || len(req.Repositories) == 0 {
			return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"an owner's secret names the repositories it reaches, at least one, and not one repository"}
		}

		repos, org, refused := o.add(ctx, p, req.Repositories, 0, nil)
		if refused != nil {
			o.record(ctx, refused, workspacesecret.Owner(org, p.ID), target, name, p)

			return SecretDeclaration{}, refused
		}

		d.Scope, d.ScopeName, d.Repositories = workspacesecret.Owner(org, p.ID), p.Login, repos
	case workspacesecret.ScopeOrganisation:
		return SecretDeclaration{}, refuseOrganisation
	default:
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest, "scope is owner or repository"}
	}

	s, err := o.s.Declare(ctx, d)
	if err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	// WHAT WAS RECORDED, never a read after it: a read that failed would tell the
	// person to try again a declaration already made. Its reach in the ledger's
	// order, by id, as every read of it answers.
	reach := slices.Clone(d.Repositories)
	slices.SortFunc(reach, func(a, b alloc.SecretRepository) int { return cmp.Compare(a.ID, b.ID) })

	return declaration(&s, reach), nil
}

// secretBytes is a value's body as the bytes it names, or why it names none.
func secretBytes(req SecretValueBody) ([]byte, *Refusal) {
	if req.Value == nil {
		return nil, &Refusal{http.StatusBadRequest, CodeBadRequest,
			`value is required, as a string; an empty value is ""`}
	}

	switch req.Encoding {
	case "", "text":
		return []byte(*req.Value), nil
	case "base64":
		// STANDARD, PADDED AND WHOLE: the strict decoder still skips line breaks, and
		// a value with them is not the one its writer encoded.
		if strings.ContainsAny(*req.Value, "\r\n") {
			return nil, &Refusal{http.StatusBadRequest, CodeBadRequest, "the value is not standard base64"}
		}

		b, err := base64.StdEncoding.Strict().DecodeString(*req.Value)
		if err != nil {
			clear(b)

			return nil, &Refusal{http.StatusBadRequest, CodeBadRequest, "the value is not standard base64"}
		}

		return b, nil
	}

	return nil, &Refusal{http.StatusBadRequest, CodeBadRequest, "encoding is text or base64"}
}

// setValue seals the next version of a declaration's value.
func (o *SecretOps) setValue(ctx context.Context, p secretPerson, id string, req SecretValueBody) (
	SecretDeclaration, *Refusal,
) {
	raw, refused := secretBytes(req)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	v := workspacesecret.NewValue(raw)
	clear(raw)

	s, _, refused := o.mine(ctx, p, id, actWrite)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	if err := v.Check(s.Target); err != nil {
		return SecretDeclaration{}, targetRefusal(err)
	}

	version, err := o.s.SetValue(ctx, s.ID, v, p.actor())
	if err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	// THE VERSION THIS REQUEST RECORDED, never one a later writer's read would show.
	s.Version, s.ValueState, s.StaleReason, s.ValueAt = version, alloc.SecretCurrent, "", ""

	return declaration(&s, nil), nil
}

// remove removes a declaration and erases its value.
func (o *SecretOps) remove(ctx context.Context, p secretPerson, id string) (SecretDeclaration, *Refusal) {
	s, _, refused := o.mine(ctx, p, id, actWrite)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	removed, err := o.s.Remove(ctx, s.ID, p.actor())
	if err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	return declaration(&removed, nil), nil
}

// setRepositories replaces the repositories an owner's own secret reaches: those it
// reaches already that the request keeps by id, asking GitHub nothing, and those it
// adds, each proved; recorded only if its reach is still what the proofs were
// decided against.
func (o *SecretOps) setRepositories(ctx context.Context, p secretPerson, id string, req SecretRepositoriesBody,
) (SecretDeclaration, *Refusal) {
	if req.Keep == nil {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"keep is required: the ids of the repositories to keep, or an empty list"}
	}

	if len(req.Keep)+len(req.Add) > maxOwnerRepositories {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			fmt.Sprintf("an owner's secret reaches at most %d repositories, named in one request", maxOwnerRepositories)}
	}

	s, current, refused := o.mine(ctx, p, id, actWrite)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	if s.Scope.Kind != workspacesecret.ScopeOwner {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"only an owner's secret names the repositories it reaches"}
	}

	// WHAT IT REACHES THAT KEEP NAMES, and nothing else: an id it does not reach is
	// kept as nothing, answered no differently from one it reaches unseen, so no
	// answer tells which ids its reach holds. A reach that moved since it was read
	// is the ledger's to refuse.
	var kept []alloc.SecretRepository

	for _, r := range current {
		if slices.Contains(req.Keep, r.ID) {
			kept = append(kept, r)
		}
	}

	repos, _, refused := o.add(ctx, p, req.Add, s.Scope.Organisation, kept)
	if refused != nil {
		o.record(ctx, refused, s.Scope, s.Target, s.Name, p)

		return SecretDeclaration{}, refused
	}

	after, reach, err := o.s.SetRepositories(ctx, s.ID, current, repos, p.actor())
	if err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	return declaration(&after, p.visible(reach)), nil
}

// The secret routes' handlers. Each admits its person before it reads a query or a
// body, so a refused or exhausted one costs a decode of nothing.

func (a *API) secretRoute(
	h func(w http.ResponseWriter, r *http.Request, p secretPerson),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		p, refused := a.secrets.admit(g)
		if refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, p)
	}
}

func (a *API) answer(w http.ResponseWriter, status int, v any, refused *Refusal) {
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, status, v)
}

func (a *API) listSecrets(w http.ResponseWriter, r *http.Request, p secretPerson) {
	q := r.URL.Query()
	if len(q["repository"]) != 1 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "repository is given once, as owner/name")

		return
	}

	list, refused := a.secrets.list(r.Context(), p, q.Get("repository"))
	a.answer(w, http.StatusOK, list, refused)
}

func (a *API) getSecret(w http.ResponseWriter, r *http.Request, p secretPerson) {
	d, refused := a.secrets.get(r.Context(), p, r.PathValue("id"))
	a.answer(w, http.StatusOK, d, refused)
}

func (a *API) declareSecret(w http.ResponseWriter, r *http.Request, p secretPerson) {
	var req DeclareSecretBody
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.declare(r.Context(), p, req)
	a.answer(w, http.StatusCreated, d, refused)
}

func (a *API) setSecretValue(w http.ResponseWriter, r *http.Request, p secretPerson) {
	var req SecretValueBody
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.setValue(r.Context(), p, r.PathValue("id"), req)
	a.answer(w, http.StatusOK, d, refused)
}

func (a *API) removeSecret(w http.ResponseWriter, r *http.Request, p secretPerson) {
	d, refused := a.secrets.remove(r.Context(), p, r.PathValue("id"))
	a.answer(w, http.StatusOK, d, refused)
}

func (a *API) setSecretRepositories(w http.ResponseWriter, r *http.Request, p secretPerson) {
	var req SecretRepositoriesBody
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.setRepositories(r.Context(), p, r.PathValue("id"), req)
	a.answer(w, http.StatusOK, d, refused)
}
