package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// The refusals of an application's writes and reads (#1025).
var (
	// ErrApplicationNotFound is an id no application was registered under, or a
	// name no standing application holds.
	ErrApplicationNotFound = errors.New("alloc: no such application")
	// ErrApplicationNameTaken is a name a standing application already holds.
	ErrApplicationNameTaken = errors.New("alloc: a standing application already has that name")
	// ErrApplicationRemoved is a write to an application that was removed.
	ErrApplicationRemoved = errors.New("alloc: the application was removed")
	// ErrTooManyApplicationKeys is a key refused because its application holds
	// application.MaxStandingKeys standing keys already.
	ErrTooManyApplicationKeys = errors.New("alloc: the application holds as many standing keys as one may")
	// ErrApplicationKeyNotFound is a key never made, or one forgotten past
	// retention: either way it names nobody.
	ErrApplicationKeyNotFound = errors.New("alloc: no such application key")
	// ErrEmbedOrigins is a list of embed origins application.ParseEmbedOrigins refuses;
	// its error says which and why.
	ErrEmbedOrigins = errors.New("alloc: the embed origins are not ones an application may name")
)

// ApplicationKeyEnd is why a key was revoked.
type ApplicationKeyEnd string

// The ways a key ends before its expiry. Expiry writes nothing: a key past its
// expires_at is over whatever its row says.
const (
	// ApplicationKeyRevoked is an operator's revocation.
	ApplicationKeyRevoked ApplicationKeyEnd = "revoked"
	// ApplicationKeyApplicationRemoved is a key its application's removal ended.
	ApplicationKeyApplicationRemoved ApplicationKeyEnd = "application_removed"
)

// ApplicationOwner is the served GitHub account an application belongs to, by
// GitHub's id, with its login and type as they were when it was registered.
type ApplicationOwner struct {
	ID    int64
	Login string
	// Type is GitHub's word for the account: User or Organization.
	Type string
}

// Application is one application as the ledger holds it. RemovedAt is zero while
// it stands.
type Application struct {
	ID        string
	Name      string
	Owner     ApplicationOwner
	Quotas    application.Quotas
	CreatedAt time.Time
	CreatedBy string
	RemovedAt time.Time
	RemovedBy string
	// EmbedOrigins are the sites that may frame its sessions' live view (#1026), sorted;
	// none frames nowhere. EmbedOriginsUnreadable says the row holds a list billet did not
	// write, which frames nowhere and is read as none until it is set again.
	EmbedOrigins           []string
	EmbedOriginsUnreadable bool
}

// Stands says the application was not removed. A removal is for good, so it
// needs no clock.
func (a *Application) Stands() bool { return a.RemovedAt.IsZero() }

// NewApplication is an application to register: its name, its owner as GitHub
// named it, its quotas and the ceiling they are held to, and who registered it.
type NewApplication struct {
	Name     string
	Owner    ApplicationOwner
	Quotas   application.Quotas
	Ceilings application.Quotas
	By       string
}

// ApplicationKey is one key as the ledger holds it, with its application's name
// and whether that application was removed.
type ApplicationKey struct {
	ID            string
	ApplicationID string
	// ApplicationName is the application's name now, read with the key.
	ApplicationName string
	// Prefix is the key's own first characters, as it is listed.
	Prefix    string
	Label     string
	Scopes    []string
	CreatedAt time.Time
	CreatedBy string
	// ExpiresAt is zero for a key made with no expiry.
	ExpiresAt  time.Time
	LastUsedAt time.Time
	RevokedAt  time.Time
	// RevokedReason and RevokedBy say why and by whom, empty while it stands.
	RevokedReason ApplicationKeyEnd
	RevokedBy     string
	// ApplicationRemovedAt is when its application was removed, zero while it
	// stands.
	ApplicationRemovedAt time.Time
}

// StandsAt says the key authorises anything at now: not revoked, not expired,
// and its application not removed. A time the ledger could not parse is never
// standing.
func (k *ApplicationKey) StandsAt(now time.Time) bool {
	return k.RevokedAt.IsZero() && k.ApplicationRemovedAt.IsZero() && !k.CreatedAt.IsZero() &&
		(k.ExpiresAt.IsZero() || now.Before(k.ExpiresAt))
}

// NewApplicationKey is a key to make: its application, the SHA-256 of the key,
// its listed prefix, its label, its scopes (the closed set webauth names, checked
// by the caller; here only their shape), when it expires (zero for never) and who
// made it.
type NewApplicationKey struct {
	ApplicationID string
	Hash          string
	Prefix        string
	Label         string
	Scopes        []string
	ExpiresAt     time.Time
	By            string
}

// ApplicationEvent is one thing done to an application.
type ApplicationEvent struct {
	At     time.Time
	Kind   string
	KeyID  string
	Actor  string
	Detail string
}

// EndedApplicationKey is a key that was revoked, and when.
type EndedApplicationKey struct {
	ID        string
	RevokedAt time.Time
}

var (
	// keyPrefixShape is a key's listed prefix: billet's key prefix and eight of the
	// key's base64url characters.
	keyPrefixShape = regexp.MustCompile(`^bak_[A-Za-z0-9_-]{8}$`)
	// scopeShape is one scope as webauth spells them: lower-case words and a colon.
	scopeShape = regexp.MustCompile(`^[a-z]+(:[a-z-]+)?$`)
)

// ownerTypes are GitHub's words for the accounts an application may belong to.
var ownerTypes = []string{"User", "Organization"}

// actorShape bounds who a write names, which an operator's command and the edge
// fill and nobody else.
func checkActor(by string) error {
	if by == "" || len(by) > 255 || strings.ContainsAny(by, "\x00\r\n") {
		return errors.New("alloc: a write to an application names who made it, on one line")
	}

	return nil
}

// CheckApplicationName says name is one an application may be registered under:
// one application.CheckName keeps, and never 32 hexadecimal digits, since the
// commands take an application by its id or its name, and a name another's id
// could be would name that other one.
func CheckApplicationName(name string) error {
	if err := application.CheckName(name, true); err != nil {
		return fmt.Errorf("alloc: %w", err)
	}
	if edgeSessionID.MatchString(strings.ToLower(name)) {
		return errors.New("alloc: an application's name is not 32 hexadecimal digits, which is how an " +
			"application's id is written")
	}

	return nil
}

// CreateApplication registers an application, refusing a name a standing one
// holds, and records it, in one transaction.
func (a *Allocator) CreateApplication(ctx context.Context, n NewApplication) (Application, error) {
	switch {
	case CheckApplicationName(n.Name) != nil:
		return Application{}, CheckApplicationName(n.Name)
	case n.Owner.ID <= 0 || n.Owner.Login == "" || len(n.Owner.Login) > 39 || !slices.Contains(ownerTypes, n.Owner.Type):
		return Application{}, errors.New("alloc: an application's owner is a GitHub account by its numeric id, " +
			"its login and its type")
	case n.Quotas.Validate(n.Ceilings) != nil:
		return Application{}, fmt.Errorf("alloc: %w", n.Quotas.Validate(n.Ceilings))
	case checkActor(n.By) != nil:
		return Application{}, checkActor(n.By)
	}

	id, err := newLeaseID()
	if err != nil {
		return Application{}, err
	}

	var out Application

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// ASKED IN THE TRANSACTION THAT WRITES, so two registrations of one name at
		// once cannot both pass; the partial unique index holds it too.
		switch _, err := q.ReadStandingApplicationNamed(ctx, n.Name); {
		case err == nil:
			return fmt.Errorf("%w: %s", ErrApplicationNameTaken, strconv.Quote(n.Name))
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the application named %s: %w", strconv.Quote(n.Name), err)
		}

		now := a.now()
		if err := q.CreateApplication(ctx, ledgerdb.CreateApplicationParams{
			ApplicationID: id, Name: n.Name, OwnerID: n.Owner.ID, OwnerLogin: n.Owner.Login, OwnerType: n.Owner.Type,
			MaxContexts: int64(n.Quotas.Contexts), MaxConcurrentSessions: int64(n.Quotas.ConcurrentSessions),
			MaxSessionsPerMinute: int64(n.Quotas.SessionsPerMinute), CreatedAt: ts(now), CreatedBy: n.By,
		}); err != nil {
			return fmt.Errorf("alloc: write application %s: %w", id, err)
		}

		if err := a.recordApplicationEventTx(ctx, q, id, application.EventCreated, "", n.By,
			"owner "+n.Owner.Login+" ("+strconv.FormatInt(n.Owner.ID, 10)+"), "+quotasDetail(n.Quotas)); err != nil {
			return err
		}

		out = Application{ID: id, Name: n.Name, Owner: n.Owner, Quotas: n.Quotas, CreatedAt: parseStamp(ts(now)),
			CreatedBy: n.By}

		return nil
	})

	return out, err
}

// quotasDetail is quotas as an event records them.
func quotasDetail(q application.Quotas) string {
	return fmt.Sprintf("contexts %d, concurrent sessions %d, sessions per minute %d", q.Contexts,
		q.ConcurrentSessions, q.SessionsPerMinute)
}

// recordApplicationEventTx writes one event in the transaction of what it records.
func (a *Allocator) recordApplicationEventTx(ctx context.Context, q state.WriteOps, appID, kind, keyID, actor,
	detail string,
) error {
	id, err := newLeaseID()
	if err != nil {
		return err
	}

	if err := q.CreateApplicationEvent(ctx, ledgerdb.CreateApplicationEventParams{
		ID: id, At: ts(a.now()), Kind: kind, ApplicationID: appID, KeyID: keyID, Actor: actor, Detail: detail,
	}); err != nil {
		return fmt.Errorf("alloc: record the %s event: %w", kind, err)
	}

	return nil
}

func applicationFrom(r *ledgerdb.Application) Application {
	return withEmbedOrigins(Application{ID: r.ApplicationID, Name: r.Name,
		Owner: ApplicationOwner{ID: r.OwnerID, Login: r.OwnerLogin, Type: r.OwnerType},
		Quotas: application.Quotas{Contexts: int(r.MaxContexts), ConcurrentSessions: int(r.MaxConcurrentSessions),
			SessionsPerMinute: int(r.MaxSessionsPerMinute)},
		CreatedAt: parseStamp(r.CreatedAt), CreatedBy: r.CreatedBy, RemovedAt: endedStamp(r.RemovedAt),
		RemovedBy: r.RemovedBy}, r.EmbedOrigins)
}

// withEmbedOrigins is a with the embed origins its row keeps, space-separated: never nil,
// so an application with none answers an empty list, and a row billet did not write is
// none and says it is unreadable.
func withEmbedOrigins(a Application, stored string) Application {
	origins, err := application.StoredEmbedOrigins(stored)
	if err != nil {
		a.EmbedOrigins, a.EmbedOriginsUnreadable = []string{}, true

		return a
	}

	a.EmbedOrigins = origins

	return a
}

// Application reads one application by its id, standing or removed.
// ErrApplicationNotFound is an id never registered; any other error is
// could-not-tell.
func (a *Allocator) Application(ctx context.Context, id string) (Application, error) {
	if !edgeSessionID.MatchString(id) {
		return Application{}, ErrApplicationNotFound
	}

	var out Application

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadApplication(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		}
		out = applicationFrom(&r)

		return nil
	})

	return out, err
}

// ApplicationNamed reads the standing application a name names.
func (a *Allocator) ApplicationNamed(ctx context.Context, name string) (Application, error) {
	if name == "" {
		return Application{}, ErrApplicationNotFound
	}

	var out Application

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadStandingApplicationNamed(ctx, name)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read the application named %s: %w", strconv.Quote(name), err)
		}
		out = applicationFrom(&r)

		return nil
	})

	return out, err
}

// Applications is every application, standing or removed, newest first, at most
// limit.
func (a *Allocator) Applications(ctx context.Context, limit int) ([]Application, error) {
	return a.ApplicationsAfter(ctx, nil, limit)
}

// ApplicationCursor is a place in Applications' order (#1113): whether the
// application there stood when its page was read, when it was made, and its id.
// It is the place itself, never a lookup of the application, so a page continues
// where the last one ended even when that application was removed since: an
// application removed between pages moves to the removed ones, which follow, and
// is never skipped.
type ApplicationCursor struct {
	Removed   bool
	CreatedAt time.Time
	ID        string
}

// CursorAfter is the place of ap, as its page read it.
func CursorAfter(ap *Application) ApplicationCursor {
	return ApplicationCursor{Removed: !ap.RemovedAt.IsZero(), CreatedAt: ap.CreatedAt, ID: ap.ID}
}

// ApplicationsAfter is the page of at most limit applications that follows after
// in Applications' order (#1113): standing ones first, each set newest first. A nil
// after is the first page; a page of limit rows may have more after its last.
func (a *Allocator) ApplicationsAfter(ctx context.Context, after *ApplicationCursor, limit int,
) ([]Application, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of applications holds at least one")
	}

	cursor := ledgerdb.ListApplicationsParams{AfterStanding: -1, MaxRows: int64(limit)}
	if after != nil {
		if !edgeSessionID.MatchString(after.ID) {
			return nil, errors.New("alloc: a cursor names an application by its id")
		}
		cursor.AfterStanding = 0
		if after.Removed {
			cursor.AfterStanding = 1
		}
		cursor.AfterCreated, cursor.AfterID = ts(after.CreatedAt), after.ID
	}

	var out []Application

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListApplications(ctx, cursor)
		if err != nil {
			return fmt.Errorf("alloc: list the applications: %w", err)
		}

		out = make([]Application, 0, len(rows))
		for i := range rows {
			out = append(out, applicationFrom(&rows[i]))
		}

		return nil
	})

	return out, err
}

// QuotaChange is the quotas a change names, each nil when it leaves that one as
// it stands.
type QuotaChange struct {
	Contexts, ConcurrentSessions, SessionsPerMinute *int
}

// heldTo is what each quota after the change is held to (#1117): today's ceiling
// for a quota the change names, and for one it does not, at least what it already
// is. A ceiling lowered since an application was raised never refuses a change of
// another quota, and never lowers one nobody named: an application is taken below
// what it uses only by an operator who names that quota.
func (c QuotaChange) heldTo(ceilings, stored application.Quotas) application.Quotas {
	if c.Contexts == nil {
		ceilings.Contexts = max(ceilings.Contexts, stored.Contexts)
	}
	if c.ConcurrentSessions == nil {
		ceilings.ConcurrentSessions = max(ceilings.ConcurrentSessions, stored.ConcurrentSessions)
	}
	if c.SessionsPerMinute == nil {
		ceilings.SessionsPerMinute = max(ceilings.SessionsPerMinute, stored.SessionsPerMinute)
	}

	return ceilings
}

// empty says the change names no quota.
func (c QuotaChange) empty() bool {
	return c.Contexts == nil && c.ConcurrentSessions == nil && c.SessionsPerMinute == nil
}

// over is q with the change's quotas in place of its own.
func (c QuotaChange) over(q application.Quotas) application.Quotas {
	if c.Contexts != nil {
		q.Contexts = *c.Contexts
	}
	if c.ConcurrentSessions != nil {
		q.ConcurrentSessions = *c.ConcurrentSessions
	}
	if c.SessionsPerMinute != nil {
		q.SessionsPerMinute = *c.SessionsPerMinute
	}

	return q
}

// SetApplicationQuotas changes the quotas a change names of a standing
// application, held to ceilings, and records the change, and answers the quotas
// it now has. The change is laid over the row read in the transaction that writes
// it, so two changes of different quotas at once never undo each other.
func (a *Allocator) SetApplicationQuotas(ctx context.Context, id string, change QuotaChange,
	ceilings application.Quotas, by string,
) (application.Quotas, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return application.Quotas{}, ErrApplicationNotFound
	case change.empty():
		return application.Quotas{}, errors.New("alloc: a change of quotas names at least one")
	case checkActor(by) != nil:
		return application.Quotas{}, checkActor(by)
	}

	var quotas application.Quotas

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		r, err := q.ReadApplication(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		case r.RemovedAt != "":
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
		}

		stored := applicationFrom(&r).Quotas
		quotas = change.over(stored)
		if err := quotas.Validate(change.heldTo(ceilings, stored)); err != nil {
			return fmt.Errorf("alloc: %w", err)
		}

		n, err := q.SetApplicationQuotas(ctx, ledgerdb.SetApplicationQuotasParams{
			MaxContexts: int64(quotas.Contexts), MaxConcurrentSessions: int64(quotas.ConcurrentSessions),
			MaxSessionsPerMinute: int64(quotas.SessionsPerMinute), ApplicationID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: set application %s's quotas: %w", id, err)
		}
		if n == 0 {
			return standingOrWhy(ctx, q, id)
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventQuotasChanged, "", by, quotasDetail(quotas))
	})

	return quotas, err
}

// SetApplicationEmbedOrigins is an operator's replacement of a standing application's
// embed origins (#1026, `billet applications embed`): held to
// application.ParseEmbedOrigins, recorded in the same transaction, and answered as they
// now are. None frames nowhere; a list equal to the one kept writes and records nothing.
func (a *Allocator) SetApplicationEmbedOrigins(ctx context.Context, id string, origins []string, by string,
) ([]string, error) {
	return a.setEmbedOrigins(ctx, id, origins, by, "")
}

// SetApplicationEmbedOriginsByKey is the application's own replacement of its embed
// origins (PUT /api/v1/application/embed-origins), by the key that asked: a key's id,
// which must still stand in the write's own transaction, so a key revoked while its
// request waited for the writer changes nothing. An id of no key's shape is refused
// before anything is read.
//
// Its keys' changes are bounded, application.EmbedOriginChangesPerMinute a minute, an
// *application.Exceeded refusing the next: each is an event the ledger keeps. A list
// equal to the one kept is answered from a read, without the writer, once the key is
// seen to stand.
func (a *Allocator) SetApplicationEmbedOriginsByKey(ctx context.Context, id, keyID string, origins []string,
	by string,
) ([]string, error) {
	if !edgeSessionID.MatchString(keyID) {
		return nil, ErrApplicationNotFound
	}

	if !edgeSessionID.MatchString(id) {
		return nil, ErrApplicationNotFound
	}

	parsed, err := application.ParseEmbedOrigins(origins)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEmbedOrigins, err)
	}

	// AN UNCHANGED LIST TAKES NO WRITER, answered from reads of the key's changes, then the
	// row, then the key, each of which may see its own moment (PostgreSQL's READ
	// COMMITTED). THE CHANGES FIRST: a row read after them is at least as new, so a change
	// another request committed between them makes this list unchanged rather than one
	// refused past a bound it no longer needs. THE KEY LAST: a revocation or a removal never
	// comes back, so a key that is not revoked after the row was read was not revoked when
	// it was; its expiry is judged at one moment, as everywhere.
	unchanged := false

	err = a.db.View(ctx, func(db querier) error {
		q := state.ReadQueries(db)

		// ONE INSTANT for this read's window and its judgement.
		now := a.now()

		keyChanges, err := a.keyEmbedChanges(ctx, q, id, now)
		if err != nil {
			return err
		}

		r, err := q.ReadApplication(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		}

		if err := keyStandsTx(ctx, q, keyID, id, a.now()); err != nil {
			return err
		}

		if r.RemovedAt != "" {
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
		}

		unchanged = r.EmbedOrigins == strings.Join(parsed, " ")
		if unchanged {
			return nil
		}

		// A KEY PAST ITS BOUND IS REFUSED HERE, without the writer; the transaction asks
		// again, and its answer is the one that holds.
		return embedChangesExceeded(keyChanges, now)
	})

	switch {
	case err != nil:
		return nil, err
	case unchanged:
		return parsed, nil
	}

	return a.setEmbedOrigins(ctx, id, origins, by, keyID)
}

// keyEmbedChanges is when each change an application's keys made to its embed origins
// in the minute up to now happened, newest first, at most the bound's worth.
func (a *Allocator) keyEmbedChanges(ctx context.Context, q state.ReadOps, id string, now time.Time,
) ([]string, error) {
	at, err := q.ApplicationKeyEventsSince(ctx, ledgerdb.ApplicationKeyEventsSinceParams{
		ApplicationID: id, Kind: application.EventEmbedOrigins, Since: ts(now.Add(-time.Minute)), Until: ts(now),
		MaxRows: application.EmbedOriginChangesPerMinute,
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read application %s's embed origins changes: %w", id, err)
	}

	return at, nil
}

// embedChangesExceeded refuses a key's change once the minute up to now holds the bound's
// worth, naming when one more would fit: when the oldest of the newest bound's worth leaves
// it (changes are newest first). Nil admits. A change read earlier that has left the
// minute by now counts nothing.
func embedChangesExceeded(changes []string, now time.Time) error {
	since := now.Add(-time.Minute)

	// IN THE MINUTE UP TO NOW, as the read asked for: a change stamped after now (a clock
	// stepped back since the read) counts nothing, and one whose stamp does not read counts,
	// since it cannot be shown to have left.
	in := 0
	for _, at := range changes {
		t := parseStamp(at)
		if t.IsZero() || (t.After(since) && !t.After(now)) {
			in++
		}
	}

	if in < application.EmbedOriginChangesPerMinute {
		return nil
	}

	return &application.Exceeded{Which: application.QuotaEmbedOriginChanges,
		Limit: application.EmbedOriginChangesPerMinute, RetryAfter: retryAfter(changes[len(changes)-1], now)}
}

// retryAfter is how long until a change counted at oldest leaves the minute's window,
// from a second to the minute: a stamp that does not read waits the whole minute.
func retryAfter(oldest string, now time.Time) time.Duration {
	at := parseStamp(oldest)
	if at.IsZero() {
		return time.Minute
	}

	return min(max(at.Add(time.Minute).Sub(now), time.Second), time.Minute)
}

// setEmbedOrigins is both: keyID is the key held to standing, or empty for an operator's,
// which only SetApplicationEmbedOrigins passes.
func (a *Allocator) setEmbedOrigins(ctx context.Context, id string, origins []string, by, keyID string,
) ([]string, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return nil, ErrApplicationNotFound
	case checkActor(by) != nil:
		return nil, checkActor(by)
	}

	parsed, err := application.ParseEmbedOrigins(origins)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEmbedOrigins, err)
	}

	stored := strings.Join(parsed, " ")

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// THE KEY THAT ASKED STANDS NOW, in the transaction that writes, before anything else.
		if keyID != "" {
			if err := keyStandsTx(ctx, q, keyID, id, a.now()); err != nil {
				return err
			}
		}

		// ONE INSTANT for the window read and the judgement of it.
		now := a.now()

		var keyChanges []string
		if keyID != "" {
			var err error
			if keyChanges, err = a.keyEmbedChanges(ctx, q, id, now); err != nil {
				return err
			}
		}

		r, err := q.ReadApplication(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		case r.RemovedAt != "":
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
		case r.EmbedOrigins == stored:
			// NOTHING CHANGES, and nothing is recorded: a retry is not a change.
			return nil
		}

		// A KEY'S CHANGES ARE BOUNDED, and only its application's keys' are counted: an
		// operator's are neither counted nor refused. JUDGED ONCE, so the refusal and the
		// write it stands in for are one answer.
		if exceeded := embedChangesExceeded(keyChanges, now); exceeded != nil {
			return exceeded
		}

		n, err := q.SetApplicationEmbedOrigins(ctx, ledgerdb.SetApplicationEmbedOriginsParams{
			EmbedOrigins: stored, ApplicationID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: set application %s's embed origins: %w", id, err)
		}
		if n == 0 {
			return standingOrWhy(ctx, q, id)
		}

		detail := stored
		if detail == "" {
			detail = "none"
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventEmbedOrigins, keyID, by, detail)
	})
	if err != nil {
		return nil, err
	}

	return parsed, nil
}

// BrowserSessionEmbedOrigins is the embed origins of the standing application browser
// session id is of, which its viewer page names as its frame-ancestors: none for a
// session that does not exist or whose application was removed. An error is
// could-not-tell, which the page answers by framing nowhere.
func (a *Allocator) BrowserSessionEmbedOrigins(ctx context.Context, id string) ([]string, error) {
	if !edgeSessionID.MatchString(id) {
		return []string{}, nil
	}

	var out []string

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadBrowserSessionEmbedOrigins(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read browser session %s's embed origins: %w", id, err)
		}

		out = []string{}
		if len(rows) == 1 {
			// A ROW BILLET DID NOT WRITE IS COULD-NOT-TELL, which frames nowhere.
			origins, err := application.StoredEmbedOrigins(rows[0])
			if err != nil {
				return fmt.Errorf("alloc: browser session %s's application's embed origins: %w", id, err)
			}

			out = origins
		}

		return nil
	})

	return out, err
}

// standingOrWhy is why a write that matched no standing row of application id
// wrote nothing: it was removed, or there is none.
func standingOrWhy(ctx context.Context, q state.WriteOps, id string) error {
	r, err := q.ReadApplication(ctx, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrApplicationNotFound
	case err != nil:
		return fmt.Errorf("alloc: read application %s: %w", id, err)
	case r.RemovedAt != "":
		return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
	}

	return fmt.Errorf("alloc: application %s stands, and its write matched nothing", id)
}

// RemoveApplication ends a standing application and revokes every key of it,
// recording both, in one transaction, and answers how many keys it revoked.
func (a *Allocator) RemoveApplication(ctx context.Context, id, by string) (int64, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return 0, ErrApplicationNotFound
	case checkActor(by) != nil:
		return 0, checkActor(by)
	}

	var revoked int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		n, err := q.RemoveApplication(ctx, ledgerdb.RemoveApplicationParams{RemovedAt: now, RemovedBy: by,
			ApplicationID: id})
		if err != nil {
			return fmt.Errorf("alloc: remove application %s: %w", id, err)
		}
		if n == 0 {
			return standingOrWhy(ctx, q, id)
		}

		// EVERY KEY IN THE SAME TRANSACTION, so no key outlives its application by a
		// moment the edge could read it in, and the watch sees each one revoked.
		if revoked, err = q.RevokeApplicationKeysOf(ctx, ledgerdb.RevokeApplicationKeysOfParams{
			RevokedAt: now, RevokedReason: string(ApplicationKeyApplicationRemoved), RevokedBy: by, ApplicationID: id,
		}); err != nil {
			return fmt.Errorf("alloc: revoke application %s's keys: %w", id, err)
		}

		// ITS CONTEXTS END WITH IT (ADR-044): deleted, and every one's data key shredded,
		// so nothing it kept opens from any copy of the store again.
		if err := a.deleteApplicationContextsTx(ctx, q, id, by); err != nil {
			return err
		}

		// AND ITS WEBHOOK (#1028): removed, its data key shredded, and what it was still owed
		// given up on, so nothing is sent for an application that no longer stands.
		if _, err := a.removeWebhookTx(ctx, q, id, by, "its application was removed"); err != nil {
			return err
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventRemoved, "", by,
			strconv.FormatInt(revoked, 10)+" keys revoked")
	})

	return revoked, err
}

// checkScopes holds a key's scopes to the shape the ledger keeps: at least one,
// each spelled as webauth spells a scope, sorted, none twice. Which scopes exist
// is webauth's, checked by whoever makes a key and again by the edge that reads
// one.
func checkScopes(scopes []string) error {
	if len(scopes) == 0 || len(scopes) > 16 {
		return errors.New("alloc: a key carries between one and sixteen scopes")
	}
	for i, s := range scopes {
		if !scopeShape.MatchString(s) {
			return fmt.Errorf("alloc: %s is not spelled as a scope", strconv.Quote(s))
		}
		if i > 0 && scopes[i-1] >= s {
			return errors.New("alloc: a key's scopes are sorted, each once")
		}
	}

	return nil
}

// CreateApplicationKey makes one key of a standing application, refusing one
// past application.MaxStandingKeys counted in the same transaction, and records
// it. It answers the key as written.
func (a *Allocator) CreateApplicationKey(ctx context.Context, n NewApplicationKey) (ApplicationKey, error) {
	switch {
	case !edgeSessionID.MatchString(n.ApplicationID):
		return ApplicationKey{}, ErrApplicationNotFound
	case !edgeSessionHash.MatchString(n.Hash):
		return ApplicationKey{}, errors.New("alloc: a key is kept as its SHA-256, 64 lower-case hex digits")
	case !keyPrefixShape.MatchString(n.Prefix):
		return ApplicationKey{}, errors.New("alloc: a key is listed by bak_ and eight of its characters")
	case application.CheckName(n.Label, false) != nil:
		return ApplicationKey{}, fmt.Errorf("alloc: a key's label: %w", application.CheckName(n.Label, false))
	case checkScopes(n.Scopes) != nil:
		return ApplicationKey{}, checkScopes(n.Scopes)
	case checkActor(n.By) != nil:
		return ApplicationKey{}, checkActor(n.By)
	}

	id, err := newLeaseID()
	if err != nil {
		return ApplicationKey{}, err
	}

	var out ApplicationKey

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := a.now()

		if !n.ExpiresAt.IsZero() && !n.ExpiresAt.After(now) {
			return errors.New("alloc: a key expires after it is made")
		}

		app, err := q.ReadApplication(ctx, n.ApplicationID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", n.ApplicationID, err)
		case app.RemovedAt != "":
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, n.ApplicationID)
		}

		// COUNTED IN THE TRANSACTION THAT WRITES, so two keys made at once cannot
		// both pass a count of one short of the bound.
		standing, err := q.CountStandingApplicationKeys(ctx, ledgerdb.CountStandingApplicationKeysParams{
			ApplicationID: n.ApplicationID, Now: ts(now),
		})
		if err != nil {
			return fmt.Errorf("alloc: count application %s's keys: %w", n.ApplicationID, err)
		}
		if standing >= application.MaxStandingKeys {
			return fmt.Errorf("%w: %s holds %d; revoke one first", ErrTooManyApplicationKeys, strconv.Quote(app.Name),
				standing)
		}

		expires := ""
		if !n.ExpiresAt.IsZero() {
			expires = ts(n.ExpiresAt)
		}
		if err := q.CreateApplicationKey(ctx, ledgerdb.CreateApplicationKeyParams{
			KeyID: id, ApplicationID: n.ApplicationID, KeyHash: n.Hash, DisplayPrefix: n.Prefix, Label: n.Label,
			Scopes: strings.Join(n.Scopes, " "), CreatedAt: ts(now), CreatedBy: n.By, ExpiresAt: expires,
		}); err != nil {
			return fmt.Errorf("alloc: write a key of application %s: %w", n.ApplicationID, err)
		}

		if err := a.recordApplicationEventTx(ctx, q, n.ApplicationID, application.EventKeyCreated, id, n.By,
			n.Prefix+", scopes "+strings.Join(n.Scopes, " ")); err != nil {
			return err
		}

		out = ApplicationKey{ID: id, ApplicationID: n.ApplicationID, ApplicationName: app.Name, Prefix: n.Prefix,
			Label: n.Label, Scopes: slices.Clone(n.Scopes), CreatedAt: parseStamp(ts(now)), CreatedBy: n.By,
			ExpiresAt: parseStamp(expires)}

		return nil
	})

	return out, err
}

func applicationKeyFrom(r *ledgerdb.ReadApplicationKeyRow) ApplicationKey {
	return ApplicationKey{ID: r.KeyID, ApplicationID: r.ApplicationID, ApplicationName: r.ApplicationName,
		Prefix: r.DisplayPrefix, Label: r.Label, Scopes: strings.Split(r.Scopes, " "), CreatedAt: parseStamp(r.CreatedAt),
		CreatedBy: r.CreatedBy, ExpiresAt: expiryStamp(r.ExpiresAt), LastUsedAt: parseStamp(r.LastUsedAt),
		RevokedAt: endedStamp(r.RevokedAt), RevokedReason: ApplicationKeyEnd(r.RevokedReason), RevokedBy: r.RevokedBy,
		ApplicationRemovedAt: endedStamp(r.ApplicationRemovedAt)}
}

// expiryStamp is a written expiry as a time: one that was written and does not
// parse is an expiry long past, never none.
func expiryStamp(raw string) time.Time {
	return endedStamp(raw)
}

// ApplicationKeyByHash reads the key a SHA-256 names, with its application.
// ErrApplicationKeyNotFound is no such key; any other error is could-not-tell.
func (a *Allocator) ApplicationKeyByHash(ctx context.Context, hash string) (ApplicationKey, error) {
	if !edgeSessionHash.MatchString(hash) {
		return ApplicationKey{}, ErrApplicationKeyNotFound
	}

	var out ApplicationKey

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadApplicationKeyByHash(ctx, hash)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationKeyNotFound
		case err != nil:
			return fmt.Errorf("alloc: read an application key: %w", err)
		}
		row := ledgerdb.ReadApplicationKeyRow(r)
		out = applicationKeyFrom(&row)

		return nil
	})

	return out, err
}

// ApplicationKey reads one key by its public id, as ApplicationKeyByHash does.
func (a *Allocator) ApplicationKey(ctx context.Context, id string) (ApplicationKey, error) {
	if !edgeSessionID.MatchString(id) {
		return ApplicationKey{}, ErrApplicationKeyNotFound
	}

	var out ApplicationKey

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadApplicationKey(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationKeyNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application key %s: %w", id, err)
		}
		out = applicationKeyFrom(&r)

		return nil
	})

	return out, err
}

// ApplicationKeys is one application's keys, ended or not, those standing now
// first, then newest first, at most limit.
func (a *Allocator) ApplicationKeys(ctx context.Context, applicationID string, limit int) ([]ApplicationKey, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of keys holds at least one")
	}

	var out []ApplicationKey

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListApplicationKeys(ctx, ledgerdb.ListApplicationKeysParams{
			ApplicationID: applicationID, Now: ts(a.now()), MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's keys: %w", applicationID, err)
		}

		out = make([]ApplicationKey, 0, len(rows))
		for i := range rows {
			row := ledgerdb.ReadApplicationKeyRow(rows[i])
			out = append(out, applicationKeyFrom(&row))
		}

		return nil
	})

	return out, err
}

// RevokeApplicationKey revokes one key, once, recording it in the same
// transaction, and answers whether this call revoked it.
func (a *Allocator) RevokeApplicationKey(ctx context.Context, id string, why ApplicationKeyEnd, by string,
) (bool, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return false, nil
	case checkActor(by) != nil:
		return false, checkActor(by)
	}

	var revoked bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		revoked, err = a.revokeKeyTx(ctx, state.WriteQueries(tx), id, why, by)

		return err
	})

	return revoked, err
}

// ErrApplicationKeyAmbiguous is a name more than one key not yet revoked answers
// to.
var ErrApplicationKeyAmbiguous = errors.New("alloc: more than one key is named so")

// RevokeApplicationKeyNamed revokes the one key not yet revoked whose id starts
// with name or whose listed prefix is name, resolved in the transaction that
// revokes it, and answers its id: ErrApplicationKeyNotFound for none, and
// ErrApplicationKeyAmbiguous for more than one, nothing revoked.
func (a *Allocator) RevokeApplicationKeyNamed(ctx context.Context, name string, why ApplicationKeyEnd, by string,
) (string, error) {
	switch {
	case name == "":
		return "", errors.New("alloc: an empty name names every key")
	case checkActor(by) != nil:
		return "", checkActor(by)
	}

	var id string

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ids, err := q.ListStandingApplicationKeysNamed(ctx, name)
		switch {
		case err != nil:
			return fmt.Errorf("alloc: find the keys %s names: %w", strconv.Quote(name), err)
		case len(ids) == 0:
			return ErrApplicationKeyNotFound
		case len(ids) > 1:
			return ErrApplicationKeyAmbiguous
		}

		revoked, err := a.revokeKeyTx(ctx, q, ids[0], why, by)
		switch {
		case err != nil:
			return err
		case !revoked:
			return ErrApplicationKeyNotFound
		}
		id = ids[0]

		return nil
	})

	return id, err
}

// revokeKeyTx revokes key id once and records it, inside a write, answering
// whether this call revoked it.
func (a *Allocator) revokeKeyTx(ctx context.Context, q state.WriteOps, id string, why ApplicationKeyEnd, by string,
) (bool, error) {
	r, err := q.ReadApplicationKey(ctx, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read application key %s: %w", id, err)
	}

	n, err := q.RevokeApplicationKey(ctx, ledgerdb.RevokeApplicationKeyParams{
		RevokedAt: ts(a.now()), RevokedReason: string(why), RevokedBy: by, KeyID: id,
	})
	if err != nil {
		return false, fmt.Errorf("alloc: revoke application key %s: %w", id, err)
	}
	if n == 0 {
		return false, nil
	}

	return true, a.recordApplicationEventTx(ctx, q, r.ApplicationID, application.EventKeyRevoked, id, by,
		r.DisplayPrefix+", "+string(why))
}

// TouchApplicationKey records that a key was used at at, only ever moving later
// and only on a key not revoked. It decides nothing: an operator reads it to tell
// a dead key from one in use.
func (a *Allocator) TouchApplicationKey(ctx context.Context, id string, at time.Time) error {
	if !edgeSessionID.MatchString(id) {
		return nil
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).TouchApplicationKey(ctx, ledgerdb.TouchApplicationKeyParams{
			At: ts(at), KeyID: id,
		}); err != nil {
			return fmt.Errorf("alloc: record application key %s's use: %w", id, err)
		}

		return nil
	})
}

// ApplicationKeysEndedSince is the keys revoked after the cursor (since,
// afterID), oldest first, at most limit, as EdgeSessionsEndedSince pages.
func (a *Allocator) ApplicationKeysEndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]EndedApplicationKey, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of ended keys holds at least one")
	}

	var out []EndedApplicationKey

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListApplicationKeysEndedSince(ctx,
			ledgerdb.ListApplicationKeysEndedSinceParams{Since: ts(since), AfterID: afterID, MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list the application keys revoked since %s: %w", ts(since), err)
		}

		out = make([]EndedApplicationKey, 0, len(rows))
		for _, r := range rows {
			out = append(out, EndedApplicationKey{ID: r.KeyID, RevokedAt: endedStamp(r.RevokedAt)})
		}

		return nil
	})

	return out, err
}

// ForgetApplicationKeysBefore deletes the keys revoked or expired before before,
// and answers how many. The events that recorded them stay.
func (a *Allocator) ForgetApplicationKeysBefore(ctx context.Context, before time.Time) (int64, error) {
	var forgot int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).DeleteApplicationKeysBefore(ctx, ts(before))
		if err != nil {
			return fmt.Errorf("alloc: forget the application keys that ended before %s: %w", ts(before), err)
		}
		forgot = n

		return nil
	})

	return forgot, err
}

// ApplicationEvents is what was done to one application, newest first, at most
// limit.
func (a *Allocator) ApplicationEvents(ctx context.Context, applicationID string, limit int,
) ([]ApplicationEvent, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of events holds at least one")
	}

	var out []ApplicationEvent

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListApplicationEvents(ctx, ledgerdb.ListApplicationEventsParams{
			ApplicationID: applicationID, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's events: %w", applicationID, err)
		}

		out = make([]ApplicationEvent, 0, len(rows))
		for _, r := range rows {
			out = append(out, ApplicationEvent{At: parseStamp(r.At), Kind: r.Kind, KeyID: r.KeyID, Actor: r.Actor,
				Detail: r.Detail})
		}

		return nil
	})

	return out, err
}
