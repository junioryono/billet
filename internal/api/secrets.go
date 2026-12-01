package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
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
// refuses; an owner narrowing or removing their own needs nothing but ownership. A
// token billet minted is refused on every route: it was approved for workspaces,
// and a secret's writer runs code in every workspace that receives it.
//
// A REPOSITORY THE PERSON'S GRANT DOES NOT SEE IS NONE, before GitHub is asked about
// it: the workspaces App reaches private repositories the person may not know of.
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
	Get(ctx context.Context, id string) (alloc.WorkspaceSecret, error)
	Repositories(ctx context.Context, id string) ([]alloc.SecretRepository, error)
	List(ctx context.Context, scope workspacesecret.Scope, limit int) ([]alloc.WorkspaceSecret, error)
	// SetValue seals and records the next version of a declaration's value,
	// answering the version it recorded.
	SetValue(ctx context.Context, id string, v workspacesecret.Value, by string) (int64, error)
	Remove(ctx context.Context, id, by string) error
	// SetRepositories replaces an owner's reach, refusing with a *Refusal of 409
	// when it is no longer prior, what the proofs were decided against.
	SetRepositories(ctx context.Context, id string, prior, repos []alloc.SecretRepository, by string) error
	// RecordRefusal records a request GitHub's answer refused, by name, never a value.
	RecordRefusal(ctx context.Context, scope workspacesecret.Scope, target workspacesecret.TargetKind, name, by,
		why string) error
}

// The bounds a request is held to: how many repositories one owner's secret may be
// given in one request, each proved through GitHub before anything is recorded; how
// many declarations a listing answers; how many refusals one person's requests
// record an hour, and how many requests one person makes a minute, since each may
// ask GitHub through the installation every workspace's token is minted through, or
// seal and rewrite a value; and how many people are counted at once.
const (
	maxOwnerRepositories = 16
	secretsListed        = 500
	refusalsPerHour      = 30
	requestsPerMinute    = 60
	peopleCounted        = 4096
)

// MaxSecretValueBody is the most the edge reads of a value's body: the largest file
// value, base64'd, and room for the object around it.
const MaxSecretValueBody = (workspacesecret.MaxFileValue+2)/3*4 + 4<<10

// BodyLimit is how much of a request's body its route reads when that is more than
// the edge's default, and zero for every other route: PUT
// /api/v1/secrets/{id}/value, its id a secret's, reads up to MaxSecretValueBody.
func BodyLimit(method, path string) int64 {
	if method != http.MethodPut {
		return 0
	}

	parts := strings.Split(path, "/")
	if len(parts) == 6 && parts[0] == "" && parts[1] == "api" && parts[2] == "v1" && parts[3] == "secrets" &&
		isSecretID(parts[4]) && parts[5] == "value" {
		return MaxSecretValueBody
	}

	return 0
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
	Repositories []string `json:"repositories,omitempty"`
	DeclaredAt   string   `json:"declared_at"`
	DeclaredBy   string   `json:"declared_by"`
	RemovedAt    string   `json:"removed_at,omitempty"`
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
	Value *string `json:"value"`
	// Encoding is text (the default) or base64, standard and padded with no line
	// breaks, for a file whose bytes are not text.
	Encoding string `json:"encoding,omitempty"`
}

// SecretRepositoriesBody replaces the repositories an owner's secret reaches; an
// empty list reaches none.
type SecretRepositoriesBody struct {
	Repositories []string `json:"repositories"`
}

// SecretOps decides who may act on which workspace secret, and acts through the
// backend.
type SecretOps struct {
	s        Secrets
	now      func() time.Time
	refusals perPerson
	requests perPerson
}

// NewSecretOps is the operations over s on clock now; nil s is an edge that offers no
// secrets.
func NewSecretOps(s Secrets, now func() time.Time) *SecretOps {
	return &SecretOps{s: s, now: now, refusals: perPerson{span: time.Hour, limit: refusalsPerHour},
		requests: perPerson{span: time.Minute, limit: requestsPerMinute}}
}

var (
	refuseSecretsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge offers no workspace secrets"}
	refuseTokenSecrets = &Refusal{http.StatusForbidden, CodeForbidden,
		"this token was approved for workspaces; workspace secrets are written with a session"}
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
)

// perPerson counts what each person does in a window of span, at most limit each:
// the refusals their requests record in the audit, so a person GitHub refuses cannot
// grow the record by asking again, and their requests. Past peopleCounted people in
// one window, a person not yet counted is refused too, never let through uncounted.
type perPerson struct {
	span  time.Duration
	limit int

	mu     sync.Mutex
	start  time.Time
	counts map[string]int
}

// take says whether key's next one is within its limit, and counts it if so.
func (b *perPerson) take(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.counts == nil || now.Sub(b.start) >= b.span || now.Before(b.start) {
		b.start, b.counts = now, map[string]int{}
	}

	n, counted := b.counts[key]
	if (!counted && len(b.counts) >= peopleCounted) || n >= b.limit {
		return false
	}

	b.counts[key] = n + 1

	return true
}

// secretPerson is who a request acts for: their GitHub id and login, what their
// grant sees, and their words in the audit record.
type secretPerson struct {
	ID    int64
	Login string
	sees  webauth.Scope
}

func (p secretPerson) actor() string { return fmt.Sprintf("github %s (%d)", p.Login, p.ID) }

// person is the person a grant acts for, counted against their requests a minute,
// or why it may not touch secrets now.
func (o *SecretOps) person(g *webauth.Grant) (secretPerson, *Refusal) {
	p, refused := o.identify(g)
	if refused != nil {
		return secretPerson{}, refused
	}

	if !o.requests.take(strconv.FormatInt(p.ID, 10), o.now()) {
		return secretPerson{}, refuseTooMany
	}

	return p, nil
}

// identify is the person a grant acts for, or why it may not touch secrets at all,
// asking nothing and counting nothing: what a route checks before it reads a body.
func (o *SecretOps) identify(g *webauth.Grant) (secretPerson, *Refusal) {
	switch {
	case o == nil || o.s == nil:
		return secretPerson{}, refuseSecretsNotOffered
	case g.IsToken():
		return secretPerson{}, refuseTokenSecrets
	}

	id, ok := g.Principal.GitHubID()
	login, named := g.Principal.GitHubLogin()

	if !ok || !named || id <= 0 {
		return secretPerson{}, refuseNotGitHub
	}

	return secretPerson{ID: id, Login: login, sees: g.Scope()}, nil
}

// proofRefusal is a proof's error as the person is told it.
func proofRefusal(err error, needs string) *Refusal {
	switch {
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
		d.Repositories = append(d.Repositories, r.Name)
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

	ref, err := o.s.Resolve(ctx, s.ScopeName)
	if err != nil {
		return proofRefusal(err, "an admin of "+s.ScopeName)
	}

	// A RENAMED OR REPLACED REPOSITORY is not the one the secret was declared for.
	if ref.ID != s.Scope.Repository {
		return refuseUnproved
	}

	if err := o.s.ProveAdmin(ctx, ref, p.ID); err != nil {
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
	*Refusal,
) {
	if !isSecretID(id) {
		return alloc.WorkspaceSecret{}, refuseNoSecret
	}

	s, err := o.s.Get(ctx, id)
	if err != nil {
		return alloc.WorkspaceSecret{}, secretRefusal(err)
	}

	switch s.Scope.Kind {
	case workspacesecret.ScopeOwner:
		if s.Scope.User != p.ID {
			return alloc.WorkspaceSecret{}, refuseNoSecret
		}
	case workspacesecret.ScopeRepository:
		refused := o.admin(ctx, p, &s)

		switch {
		case refused == nil:
		case refused.Status == http.StatusForbidden:
			if act == actWrite {
				o.record(ctx, refused, s.Scope, s.Target, s.Name, p)
			}

			return alloc.WorkspaceSecret{}, refuseNoSecret
		case refused.Status == http.StatusNotFound:
			return alloc.WorkspaceSecret{}, refuseNoSecret
		default:
			return alloc.WorkspaceSecret{}, refused
		}
	default:
		return alloc.WorkspaceSecret{}, refuseNoSecret
	}

	if act == actWrite && s.RemovedAt != "" {
		return alloc.WorkspaceSecret{}, refuseNoSecret
	}

	return s, nil
}

// isSecretID is 32 lowercase hexadecimal digits.
func isSecretID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// List is the declarations the person may see for a repository.
func (o *SecretOps) List(ctx context.Context, g *webauth.Grant, repository string) (SecretList, *Refusal) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretList{}, refused
	}

	if !p.sees.Sees(repository) {
		return SecretList{}, refuseNoRepository
	}

	ref, err := o.s.Resolve(ctx, repository)
	if err != nil {
		return SecretList{}, proofRefusal(err, "able to read that repository")
	}

	out := SecretList{Secrets: []SecretDeclaration{}}

	own, err := o.s.List(ctx, workspacesecret.Owner(ref.OwnerID, p.ID), secretsListed)
	if err != nil {
		return SecretList{}, refuseSecretUnreadable
	}

	err = o.s.ProveAdmin(ctx, ref, p.ID)

	switch {
	case err == nil:
		out.RepositoryAdmin = true
	case !errors.Is(err, ErrNotProved):
		return SecretList{}, proofRefusal(err, "an admin of "+ref.Name)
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
				out.Secrets = append(out.Secrets, declaration(s, nil))
			}
		}
	}

	return out, nil
}

// Get is one declaration the person may see, with an owner's reach.
func (o *SecretOps) Get(ctx context.Context, g *webauth.Grant, id string) (SecretDeclaration, *Refusal) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	s, refused := o.mine(ctx, p, id, actRead)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	var repos []alloc.SecretRepository

	if s.Scope.Kind == workspacesecret.ScopeOwner {
		var err error
		if repos, err = o.s.Repositories(ctx, s.ID); err != nil {
			return SecretDeclaration{}, refuseSecretUnreadable
		}
	}

	return declaration(&s, repos), nil
}

// reach resolves and proves the repositories an owner's secret is to reach: at most
// maxOwnerRepositories, all of organisation (or the first's when it is zero). One it
// reaches already (current, by GitHub's spelling) is kept as it is, asking GitHub
// nothing; each other is one the person's grant sees and GitHub says they may write
// to.
func (o *SecretOps) reach(ctx context.Context, p secretPerson, names []string, organisation int64,
	current []alloc.SecretRepository, empty bool,
) ([]alloc.SecretRepository, int64, *Refusal) {
	if (len(names) == 0 && !empty) || len(names) > maxOwnerRepositories {
		return nil, organisation, &Refusal{http.StatusBadRequest, CodeBadRequest,
			fmt.Sprintf("an owner's secret reaches 1 to %d repositories, named in one request", maxOwnerRepositories)}
	}

	repos := make([]alloc.SecretRepository, 0, len(names))
	seen := map[int64]bool{}

	for _, name := range names {
		if i := retained(current, name); i >= 0 {
			if !seen[current[i].ID] {
				seen[current[i].ID] = true
				repos = append(repos, current[i])
			}

			continue
		}

		if !p.sees.Sees(name) {
			return nil, organisation, refuseNoRepository
		}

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

		if seen[ref.ID] {
			continue
		}

		seen[ref.ID] = true

		if err := o.s.ProveWriter(ctx, ref, p.ID); err != nil {
			return nil, organisation, proofRefusal(err, "able to write to "+ref.Name)
		}

		repos = append(repos, alloc.SecretRepository{ID: ref.ID, Name: ref.Name})
	}

	return repos, organisation, nil
}

// retained is the index in current of the repository name names, as GitHub spelled
// it when it was proved, or -1.
func retained(current []alloc.SecretRepository, name string) int {
	for i := range current {
		if strings.EqualFold(current[i].Name, name) {
			return i
		}
	}

	return -1
}

// record records a refusal GitHub's answer decided, for a scope and a name the rules
// accepted, within the person's hourly budget; one that cannot be recorded leaves
// the refusal as it was.
func (o *SecretOps) record(ctx context.Context, refused *Refusal, scope workspacesecret.Scope,
	target workspacesecret.TargetKind, name string, p secretPerson,
) {
	if refused == nil || refused.Status != http.StatusForbidden || scope.Validate() != nil ||
		!o.refusals.take(strconv.FormatInt(p.ID, 10), o.now()) {
		return
	}

	//nolint:errcheck // the refusal is answered whatever the record did: a person is never granted, nor told could-not-tell, because the audit's write failed.
	_ = o.s.RecordRefusal(ctx, scope, target, name, p.actor(), refused.Message)
}

// Declare records one declaration, with no value, once GitHub proves the person may
// make it.
func (o *SecretOps) Declare(ctx context.Context, g *webauth.Grant, req DeclareSecretBody) (SecretDeclaration,
	*Refusal,
) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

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

		ref, err := o.s.Resolve(ctx, req.Repository)
		if err != nil {
			return SecretDeclaration{}, proofRefusal(err, "an admin of that repository")
		}

		d.Scope, d.ScopeName = workspacesecret.Repository(ref.ID), ref.Name

		if err := o.s.ProveAdmin(ctx, ref, p.ID); err != nil {
			refused := proofRefusal(err, "an admin of "+ref.Name)
			o.record(ctx, refused, d.Scope, target, name, p)

			return SecretDeclaration{}, refused
		}
	case workspacesecret.ScopeOwner:
		if req.Repository != "" {
			return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"an owner's secret names the repositories it reaches, not one repository"}
		}

		repos, org, refused := o.reach(ctx, p, req.Repositories, 0, nil, false)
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
	// person to try again a declaration already made.
	return declaration(&s, d.Repositories), nil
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

// SetValue seals the next version of a declaration's value.
func (o *SecretOps) SetValue(ctx context.Context, g *webauth.Grant, id string, req SecretValueBody) (
	SecretDeclaration, *Refusal,
) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	raw, refused := secretBytes(req)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	v := workspacesecret.NewValue(raw)
	clear(raw)

	s, refused := o.mine(ctx, p, id, actWrite)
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

// Remove removes a declaration and erases its value.
func (o *SecretOps) Remove(ctx context.Context, g *webauth.Grant, id string) (SecretDeclaration, *Refusal) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	s, refused := o.mine(ctx, p, id, actWrite)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	if err := o.s.Remove(ctx, s.ID, p.actor()); err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	// REMOVED, AS THIS REQUEST RECORDED IT: the time is the edge's own reading.
	s.RemovedAt = o.now().UTC().Format(time.RFC3339)

	return declaration(&s, nil), nil
}

// SetRepositories replaces the repositories an owner's own secret reaches, proving
// only those it did not reach already, and recording only if its reach is still
// what the proofs were decided against.
func (o *SecretOps) SetRepositories(ctx context.Context, g *webauth.Grant, id string,
	req SecretRepositoriesBody,
) (SecretDeclaration, *Refusal) {
	p, refused := o.person(g)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	if req.Repositories == nil {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"repositories is required; an empty list reaches none"}
	}

	s, refused := o.mine(ctx, p, id, actWrite)
	if refused != nil {
		return SecretDeclaration{}, refused
	}

	if s.Scope.Kind != workspacesecret.ScopeOwner {
		return SecretDeclaration{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"only an owner's secret names the repositories it reaches"}
	}

	current, err := o.s.Repositories(ctx, s.ID)
	if err != nil {
		return SecretDeclaration{}, refuseSecretUnreadable
	}

	repos, _, refused := o.reach(ctx, p, req.Repositories, s.Scope.Organisation, current, true)
	if refused != nil {
		o.record(ctx, refused, s.Scope, s.Target, s.Name, p)

		return SecretDeclaration{}, refused
	}

	if err := o.s.SetRepositories(ctx, s.ID, current, repos, p.actor()); err != nil {
		return SecretDeclaration{}, secretRefusal(err)
	}

	return declaration(&s, repos), nil
}

// The secret routes' handlers.

func (a *API) listSecrets(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q := r.URL.Query()
	if len(q["repository"]) != 1 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "repository is given once, as owner/name")

		return
	}

	list, refused := a.secrets.List(r.Context(), g, q.Get("repository"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, list)
}

func (a *API) getSecret(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	d, refused := a.secrets.Get(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, d)
}

// secretBody reads a secret route's body once the grant is one that may touch
// secrets at all, so a token's or a stranger's body is never decoded.
func (a *API) secretBody(r *http.Request, g *webauth.Grant, into any) *Refusal {
	if _, refused := a.secrets.identify(g); refused != nil {
		return refused
	}

	return readBody(r, into)
}

func (a *API) declareSecret(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req DeclareSecretBody
	if refused := a.secretBody(r, g, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.Declare(r.Context(), g, req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusCreated, d)
}

func (a *API) setSecretValue(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req SecretValueBody
	if refused := a.secretBody(r, g, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.SetValue(r.Context(), g, r.PathValue("id"), req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, d)
}

func (a *API) removeSecret(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	d, refused := a.secrets.Remove(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, d)
}

func (a *API) setSecretRepositories(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req SecretRepositoriesBody
	if refused := a.secretBody(r, g, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	d, refused := a.secrets.SetRepositories(r.Context(), g, r.PathValue("id"), req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, d)
}
