package fleetops

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
)

// The bounds of what `billet applications` lists.
const (
	keysListed  = 200
	eventsShown = 20
)

// applicationsListed is a page of `billet applications list`; a variable only so
// a sequential test can fill a page without a thousand applications.
var applicationsListed = 1000

// maxKeyExpiry bounds a key's --expires-in.
const maxKeyExpiry = 5 * 365 * 24 * time.Hour

// ownerResolver names an application's owner by GitHub's id (app.ResolveServedOwner
// in the binary).
type ownerResolver func(ctx context.Context, cfg *config.Config, login string) (github.Account, error)

const applicationsUsage = "usage: billet applications list [--json] | create --name <name> --owner <login> " +
	"[--contexts N] [--concurrent-sessions N] [--sessions-per-minute N] | show <application> [--json] | " +
	"quota <application> [--contexts N] [--concurrent-sessions N] [--sessions-per-minute N] | " +
	"embed <application> (--origin <https origin> ... | --none) | " +
	"remove <application> | keys create <application> --scopes <scopes> [--label <text>] [--expires-in <duration>] " +
	"[--json] | keys list <application> [--json] | keys revoke <key id or prefix> | keys revoke --stdin | " +
	"webhook set <application> (--url-file PATH | --url-stdin) | webhook show <application> [--json] | " +
	"webhook rotate-secret <application> | webhook remove <application> | webhook test <application> [--wait D]"

// Applications is the operator's registry of applications (#1025, ADR-044): the
// programs that call the control plane's API with keys of their own. Every write
// is a ledger write the edge reads at each request, so a revoked key is refused on
// its next request and the edge's watch ends what it was running.
func Applications(ctx context.Context, env cli.Env, args []string) error {
	return runApplications(ctx, env, args, app.ResolveServedOwner)
}

func runApplications(ctx context.Context, env cli.Env, args []string, resolve ownerResolver) error {
	if len(args) == 0 {
		return errors.New(applicationsUsage)
	}

	// A WHOLE KEY IS NEVER AN ARGUMENT, which every process on the host can read, and
	// is refused before any parser can quote it back or a label keep it: a key goes
	// to `keys revoke --stdin`, and nowhere else on the command line.
	for _, arg := range args {
		if holdsWholeKey(arg) || isBareKey(arg) {
			return errors.New("billet applications: an argument looks like an application key (bak_ and its 43 " +
				"characters, or those 43 alone), which is never given as an argument: name a key by its id or its listed " +
				"prefix, or pipe it to `keys revoke --stdin`; a name or label of 43 letters, digits, - and _ that encodes " +
				"32 bytes exactly as a key does is taken for one, so choose another")
		}
	}

	switch args[0] {
	case "list":
		return cmdApplicationsList(ctx, env, args[1:])
	case "create":
		return cmdApplicationsCreate(ctx, env, args[1:], resolve)
	case "show":
		return cmdApplicationsShow(ctx, env, args[1:])
	case "quota":
		return cmdApplicationsQuota(ctx, env, args[1:])
	case "embed":
		return cmdApplicationsEmbed(ctx, env, args[1:])
	case "remove":
		return cmdApplicationsRemove(ctx, env, args[1:])
	case "keys":
		return cmdApplicationKeys(ctx, env, args[1:])
	case "webhook":
		return cmdApplicationsWebhook(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown applications command %q; try list, create, show, quota, embed, remove, keys or webhook",
		args[0])
}

// operatorBy is who an operator's write names.
func operatorBy() string {
	if name := alertMuter(); name != "" {
		return "operator " + name
	}

	return "operator"
}

// The ways an applications command opens the ledger.
const (
	// forReading is a report's open, which never creates or migrates a ledger.
	forReading = false
	// forWriting is an operator's open, under the deployment's lock.
	forWriting = true
)

// openApplications opens the configuration and, from that one reading of it, the
// ledger for an applications command, and says when the edge does not yet take
// keys: what the command decides from the configuration (an owner, a ceiling) and
// the ledger it writes are then one deployment's, never two reads of one path a
// replacement could fall between.
func openApplications(ctx context.Context, env cli.Env, cfgPath string, writes bool,
) (*config.Config, *alloc.Allocator, func(), error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, nil, err
	}

	var (
		a       *alloc.Allocator
		closeDB func()
	)
	if writes {
		a, _, closeDB, err = app.OpenOperatorWith(ctx, cfg)
	} else {
		a, closeDB, err = app.OpenReportWith(ctx, cfg)
	}
	if err != nil {
		return nil, nil, nil, err
	}

	if applicationsBlock(cfg) == nil {
		fmt.Fprintln(env.Stderr, "note: server.edge.applications is not set, so the edge takes no application's "+
			"key until it is")
	}

	return cfg, a, closeDB, nil
}

// applicationsBlock is server.edge.applications, nil when absent.
func applicationsBlock(cfg *config.Config) *config.EdgeApplicationsConfig {
	if cfg.Server == nil || cfg.Server.Edge == nil {
		return nil
	}

	return cfg.Server.Edge.Applications
}

// quotasOf is a configuration's quotas as an application's.
func quotasOf(q config.EdgeApplicationQuotas) application.Quotas {
	return application.Quotas{Contexts: q.Contexts, ConcurrentSessions: q.ConcurrentSessions,
		SessionsPerMinute: q.SessionsPerMinute}
}

// applicationNamed is the application an id, or a standing application's name,
// names.
func applicationNamed(ctx context.Context, a *alloc.Allocator, name string) (alloc.Application, error) {
	if name == "" {
		return alloc.Application{}, errors.New("name an application by its id or its name")
	}

	found, err := a.Application(ctx, name)
	if errors.Is(err, alloc.ErrApplicationNotFound) {
		found, err = a.ApplicationNamed(ctx, name)
	}
	if errors.Is(err, alloc.ErrApplicationNotFound) {
		return alloc.Application{}, fmt.Errorf("no application has the id or the name %s; `billet applications "+
			"list` shows them", strconv.Quote(name))
	}

	return found, err
}

// applicationJSON is one application in a --json answer.
type applicationJSON struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	OwnerLogin         string `json:"owner_login"`
	OwnerID            int64  `json:"owner_id"`
	OwnerType          string `json:"owner_type"`
	Contexts           int    `json:"contexts"`
	ConcurrentSessions int    `json:"concurrent_sessions"`
	SessionsPerMinute  int    `json:"sessions_per_minute"`
	CreatedAt          string `json:"created_at"`
	CreatedBy          string `json:"created_by"`
	RemovedAt          string `json:"removed_at,omitempty"`
	RemovedBy          string `json:"removed_by,omitempty"`
	// EmbedOrigins are the sites that may frame its sessions' live view (#1026), and
	// EmbedOriginsUnreadable says the ledger holds a list billet did not write.
	EmbedOrigins           []string `json:"embed_origins"`
	EmbedOriginsUnreadable bool     `json:"embed_origins_unreadable,omitempty"`
}

func applicationOut(a *alloc.Application) applicationJSON {
	out := applicationJSON{ID: a.ID, Name: a.Name, OwnerLogin: a.Owner.Login, OwnerID: a.Owner.ID,
		OwnerType: a.Owner.Type, Contexts: a.Quotas.Contexts, ConcurrentSessions: a.Quotas.ConcurrentSessions,
		SessionsPerMinute: a.Quotas.SessionsPerMinute, CreatedAt: appStamp(a.CreatedAt), CreatedBy: a.CreatedBy,
		EmbedOrigins: append([]string{}, a.EmbedOrigins...), EmbedOriginsUnreadable: a.EmbedOriginsUnreadable}
	if !a.Stands() {
		out.RemovedAt, out.RemovedBy = appStamp(a.RemovedAt), a.RemovedBy
	}

	return out
}

// keyJSON is one key in a --json answer: never the key.
type keyJSON struct {
	ID            string   `json:"id"`
	Prefix        string   `json:"prefix"`
	Label         string   `json:"label"`
	Scopes        []string `json:"scopes"`
	CreatedAt     string   `json:"created_at"`
	CreatedBy     string   `json:"created_by"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	LastUsedAt    string   `json:"last_used_at,omitempty"`
	RevokedAt     string   `json:"revoked_at,omitempty"`
	RevokedReason string   `json:"revoked_reason,omitempty"`
	RevokedBy     string   `json:"revoked_by,omitempty"`
	State         string   `json:"state"`
}

func keyOut(k *alloc.ApplicationKey, now time.Time) keyJSON {
	return keyJSON{ID: k.ID, Prefix: k.Prefix, Label: k.Label, Scopes: k.Scopes, CreatedAt: appStamp(k.CreatedAt),
		CreatedBy: k.CreatedBy, ExpiresAt: appStamp(k.ExpiresAt), LastUsedAt: appStamp(k.LastUsedAt),
		RevokedAt: appStamp(k.RevokedAt), RevokedReason: string(k.RevokedReason), RevokedBy: k.RevokedBy,
		State: keyState(k, now)}
}

// keyState is a key's state in one word.
func keyState(k *alloc.ApplicationKey, now time.Time) string {
	switch {
	case !k.RevokedAt.IsZero(), !k.ApplicationRemovedAt.IsZero():
		return "revoked"
	case k.StandsAt(now):
		return "standing"
	}

	return "expired"
}

// appStamp is a time as the applications commands print it, empty for none.
func appStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

// orDash is s, or a dash for nothing.
func orDash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

// printJSON writes v as one indented JSON document.
func printJSON(env cli.Env, what string, v any) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the %s: %w", what, err)
	}
	if _, err := env.Stdout.Write(append(body, '\n')); err != nil {
		return fmt.Errorf("write the %s: %w", what, err)
	}

	return nil
}

func cmdApplicationsList(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications list", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the applications as one JSON array")
	after := fs.String("after", "", "list the page after this cursor, as a full page names it")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	// A PAGE BEGINS AT THE PLACE THE LAST ONE ENDED (#1113), carried whole in the
	// cursor that page printed, never looked up again: an application removed since
	// would otherwise move the place, and the standing ones after it be skipped.
	var cursor *alloc.ApplicationCursor
	afterGiven := false
	fs.Visit(func(f *flag.Flag) { afterGiven = afterGiven || f.Name == "after" })
	if afterGiven {
		at, err := parseApplicationCursor(*after)
		if err != nil {
			return err
		}
		cursor = &at
	}

	apps, err := a.ApplicationsAfter(ctx, cursor, applicationsListed)
	if err != nil {
		return err
	}
	more := ""
	if len(apps) == applicationsListed {
		more = applicationCursorText(alloc.CursorAfter(&apps[len(apps)-1]))
	}

	if *asJSON {
		out := make([]applicationJSON, 0, len(apps))
		for i := range apps {
			out = append(out, applicationOut(&apps[i]))
		}

		if more != "" {
			fmt.Fprintf(env.Stderr, "billet applications list: %d listed, standing ones first; there may be more: "+
				"list them with --after %s\n", applicationsListed, more)
		}

		return printJSON(env, "applications", out)
	}

	switch {
	case len(apps) == 0 && cursor != nil:
		fmt.Fprintln(env.Stdout, "No more applications follow.")

		return nil
	case len(apps) == 0:
		fmt.Fprintln(env.Stdout, "No application is registered.")

		return nil
	}

	// EVERY NAME AN OPERATOR OR GITHUB CHOSE IS QUOTED, so none can forge a line.
	fmt.Fprintf(env.Stdout, "%-32s  %-8s  %-24s  %-20s  %s\n", "APPLICATION", "STATE", "NAME", "OWNER", "QUOTAS")
	for i := range apps {
		ap := &apps[i]
		state := "standing"
		if !ap.Stands() {
			state = "removed"
		}
		fmt.Fprintf(env.Stdout, "%-32s  %-8s  %-24s  %-20s  %d contexts, %d at once, %d a minute\n", ap.ID, state,
			strconv.Quote(ap.Name), strconv.Quote(ap.Owner.Login), ap.Quotas.Contexts, ap.Quotas.ConcurrentSessions,
			ap.Quotas.SessionsPerMinute)
	}
	if more != "" {
		fmt.Fprintf(env.Stdout, "(%d listed, standing ones first; there may be more: list them with --after %s)\n",
			applicationsListed, more)
	}

	return nil
}

// applicationCursorText is a page's place as `list --after` takes it: whether the
// application there stood, when it was made in nanoseconds, and its id.
func applicationCursorText(c alloc.ApplicationCursor) string {
	state := "standing"
	if c.Removed {
		state = "removed"
	}

	return fmt.Sprintf("%s.%d.%s", state, c.CreatedAt.UnixNano(), c.ID)
}

// parseApplicationCursor reads a cursor applicationCursorText wrote.
func parseApplicationCursor(text string) (alloc.ApplicationCursor, error) {
	state, rest, ok := strings.Cut(text, ".")
	nanos, id, ok2 := strings.Cut(rest, ".")
	n, err := strconv.ParseInt(nanos, 10, 64)
	if !ok || !ok2 || err != nil || (state != "standing" && state != "removed") || len(id) != 32 {
		return alloc.ApplicationCursor{}, errors.New("billet applications list --after takes the cursor a full " +
			"page printed, as standing.<nanoseconds>.<id>")
	}

	return alloc.ApplicationCursor{Removed: state == "removed", CreatedAt: time.Unix(0, n).UTC(), ID: id}, nil
}

// quotaFlags are the three quota flags a create or a quota change takes.
type quotaFlags struct {
	contexts, concurrent, perMinute *int
}

func addQuotaFlags(fs *flag.FlagSet, what string) quotaFlags {
	return quotaFlags{
		contexts:   fs.Int("contexts", 0, "how many browser contexts it may keep"+what),
		concurrent: fs.Int("concurrent-sessions", 0, "how many browser sessions it may hold at once"+what),
		perMinute:  fs.Int("sessions-per-minute", 0, "how many browser sessions it may start in a minute"+what),
	}
}

// change is the quotas the flags given name, each nil when its flag was not
// given.
func (q quotaFlags) change(fs *flag.FlagSet) alloc.QuotaChange {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	var c alloc.QuotaChange
	if given["contexts"] {
		c.Contexts = q.contexts
	}
	if given["concurrent-sessions"] {
		c.ConcurrentSessions = q.concurrent
	}
	if given["sessions-per-minute"] {
		c.SessionsPerMinute = q.perMinute
	}

	return c
}

// over is base with each quota flag given replacing its member.
func (q quotaFlags) over(fs *flag.FlagSet, base application.Quotas) application.Quotas {
	c := q.change(fs)
	if c.Contexts != nil {
		base.Contexts = *c.Contexts
	}
	if c.ConcurrentSessions != nil {
		base.ConcurrentSessions = *c.ConcurrentSessions
	}
	if c.SessionsPerMinute != nil {
		base.SessionsPerMinute = *c.SessionsPerMinute
	}

	return base
}

func cmdApplicationsCreate(ctx context.Context, env cli.Env, args []string, resolve ownerResolver) error {
	fs := cli.NewFlagSet("billet applications create", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	name := fs.String("name", "", "the application's name, unique among those standing")
	owner := fs.String("owner", "", "the GitHub organisation or user this deployment serves that owns it")
	asJSON := fs.Bool("json", false, "print the application as JSON")
	quotas := addQuotaFlags(fs, "; absent, server.edge.applications.defaults")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("billet applications create takes --name and --owner, and no other argument")
	}
	if err := alloc.CheckApplicationName(*name); err != nil {
		return fmt.Errorf("billet applications create --name: %w", err)
	}
	if *owner == "" {
		return errors.New("billet applications create needs --owner, the account this deployment serves that owns it")
	}

	cfg, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	block := applicationsBlock(cfg)
	q := quotas.over(fs, quotasOf(block.EffectiveDefaults()))

	// THE OWNER BY GITHUB'S ID, read through the installation that serves it, before
	// anything is written.
	account, err := resolve(ctx, cfg, *owner)
	if err != nil {
		return fmt.Errorf("billet applications create --owner %s: %w", strconv.Quote(*owner), err)
	}

	created, err := a.CreateApplication(ctx, alloc.NewApplication{Name: *name,
		Owner:  alloc.ApplicationOwner{ID: account.ID, Login: account.Login, Type: string(account.Type)},
		Quotas: q, Ceilings: quotasOf(block.EffectiveCeilings()), By: operatorBy()})
	if err != nil {
		return err
	}

	if *asJSON {
		if err := printJSON(env, "application", applicationOut(&created)); err != nil {
			return fmt.Errorf("application %s was registered: %w", created.ID, err)
		}

		return nil
	}

	fmt.Fprintf(env.Stdout, "Registered application %s, %s, owned by %s (%d). Make it a key with `billet "+
		"applications keys create %s --scopes ...`.\n", created.ID, strconv.Quote(created.Name),
		strconv.Quote(created.Owner.Login), created.Owner.ID, created.ID)

	return nil
}

func cmdApplicationsShow(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications show", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the application, its keys and its events as JSON")
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}
	keys, err := a.ApplicationKeys(ctx, ap.ID, keysListed)
	if err != nil {
		return err
	}
	events, err := a.ApplicationEvents(ctx, ap.ID, eventsShown)
	if err != nil {
		return err
	}
	now := time.Now()

	if *asJSON {
		type eventJSON struct {
			At     string `json:"at"`
			Kind   string `json:"kind"`
			KeyID  string `json:"key_id,omitempty"`
			Actor  string `json:"actor"`
			Detail string `json:"detail"`
		}
		out := struct {
			applicationJSON
			Keys   []keyJSON   `json:"keys"`
			Events []eventJSON `json:"events"`
		}{applicationJSON: applicationOut(&ap), Keys: []keyJSON{}, Events: []eventJSON{}}
		for i := range keys {
			out.Keys = append(out.Keys, keyOut(&keys[i], now))
		}
		for _, e := range events {
			out.Events = append(out.Events, eventJSON{At: appStamp(e.At), Kind: e.Kind, KeyID: e.KeyID, Actor: e.Actor,
				Detail: e.Detail})
		}

		return printJSON(env, "application", out)
	}

	state := "standing"
	if !ap.Stands() {
		state = "removed " + appStamp(ap.RemovedAt) + " by " + strconv.Quote(ap.RemovedBy)
	}
	fmt.Fprintf(env.Stdout, "Application %s %s (%s)\n", ap.ID, strconv.Quote(ap.Name), state)
	fmt.Fprintf(env.Stdout, "  owner:  %s, GitHub %s %d\n", strconv.Quote(ap.Owner.Login), ap.Owner.Type, ap.Owner.ID)
	fmt.Fprintf(env.Stdout, "  quotas: %d contexts, %d sessions at once, %d sessions a minute\n",
		ap.Quotas.Contexts, ap.Quotas.ConcurrentSessions, ap.Quotas.SessionsPerMinute)
	embeds := embedWords(ap.EmbedOrigins)
	if ap.EmbedOriginsUnreadable {
		embeds = "unreadable: the ledger holds a list billet did not write, so nowhere frames the live view; " +
			"set it again with `billet applications embed`"
	}

	fmt.Fprintf(env.Stdout, "  embeds: %s\n", embeds)
	fmt.Fprintf(env.Stdout, "  made:   %s by %s\n\n", appStamp(ap.CreatedAt), strconv.Quote(ap.CreatedBy))
	printKeys(env, keys, now)

	fmt.Fprintln(env.Stdout, "\nRecent events:")
	for _, e := range events {
		fmt.Fprintf(env.Stdout, "  %s  %-20s  %s  %s\n", appStamp(e.At), e.Kind, strconv.Quote(e.Actor),
			strconv.Quote(e.Detail))
	}

	return nil
}

// printKeys lists keys as an operator reads them: never the key, which billet
// does not keep.
func printKeys(env cli.Env, keys []alloc.ApplicationKey, now time.Time) {
	if len(keys) == 0 {
		fmt.Fprintln(env.Stdout, "No key.")

		return
	}

	fmt.Fprintf(env.Stdout, "%-32s  %-12s  %-8s  %-20s  %-20s  %-20s  %-30s  %s\n", "KEY", "PREFIX", "STATE",
		"LAST USED", "EXPIRES", "CREATED", "SCOPES", "LABEL")
	for i := range keys {
		k := &keys[i]
		fmt.Fprintf(env.Stdout, "%-32s  %-12s  %-8s  %-20s  %-20s  %-20s  %-30s  %s\n", k.ID, k.Prefix,
			keyState(k, now), orDash(appStamp(k.LastUsedAt)), orDash(appStamp(k.ExpiresAt)), appStamp(k.CreatedAt),
			strings.Join(k.Scopes, " "), strconv.Quote(k.Label))
	}
	if len(keys) == keysListed {
		fmt.Fprintf(env.Stdout, "(the first %d, standing keys first and each set newest first; there may be more)\n",
			keysListed)
	}
}

func cmdApplicationsQuota(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications quota", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	quotas := addQuotaFlags(fs, "; absent, unchanged")
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	cfg, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	// ONLY THE QUOTAS NAMED, laid over the row in the transaction that writes them,
	// so another operator's change of another quota meanwhile stands.
	change := quotas.change(fs)
	if change == (alloc.QuotaChange{}) {
		return errors.New("billet applications quota: give --contexts, --concurrent-sessions or " +
			"--sessions-per-minute")
	}

	ceilings := quotasOf(applicationsBlock(cfg).EffectiveCeilings())
	q, err := a.SetApplicationQuotas(ctx, ap.ID, change, ceilings, operatorBy())
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Application %s now holds at most %d contexts and %d sessions at once, and starts at "+
		"most %d sessions a minute.\n", strconv.Quote(ap.Name), q.Contexts, q.ConcurrentSessions, q.SessionsPerMinute)

	// A QUOTA NOBODY NAMED STAYS WHERE IT WAS (#1117), and is said to be above
	// today's ceiling, so an operator who lowered the ceiling knows to name it.
	for _, kept := range []struct {
		name        string
		quota, ceil int
	}{
		{"--contexts", q.Contexts, ceilings.Contexts},
		{"--concurrent-sessions", q.ConcurrentSessions, ceilings.ConcurrentSessions},
		{"--sessions-per-minute", q.SessionsPerMinute, ceilings.SessionsPerMinute},
	} {
		if kept.quota > kept.ceil {
			fmt.Fprintf(env.Stdout, "Its %s of %d stays above today's ceiling of %d; name it to lower it.\n",
				strings.TrimPrefix(kept.name, "--"), kept.quota, kept.ceil)
		}
	}

	return nil
}

// embedWords is an application's embed origins as an operator reads them.
func embedWords(origins []string) string {
	if len(origins) == 0 {
		return "nowhere (no site may frame its sessions' live view)"
	}

	return strings.Join(origins, " ")
}

// originFlags is the repeated --origin flag of `applications embed`.
type originFlags []string

func (o *originFlags) String() string {
	return strings.Join(*o, " ")
}

func (o *originFlags) Set(s string) error {
	*o = append(*o, s)

	return nil
}

// cmdApplicationsEmbed replaces an application's embed origins (#1026, ADR-050): the
// https origins whose pages may frame its sessions' live view, named whole each time,
// or none.
func cmdApplicationsEmbed(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications embed", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	var origins originFlags

	fs.Var(&origins, "origin", "an https origin that may frame the application's sessions' live view "+
		"(https://, a host and an optional port, nothing after it); repeat it for each, the whole list every time")
	none := fs.Bool("none", false, "let no site frame the application's sessions' live view")

	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	switch {
	case *none && len(origins) > 0:
		return errors.New("billet applications embed: give --origin for each origin, or --none, not both")
	case !*none && len(origins) == 0:
		return errors.New("billet applications embed: give --origin for each origin that may frame the live view " +
			"(the whole list, which replaces what the application has), or --none for none")
	}

	// REFUSED BEFORE THE LEDGER IS OPENED: the same parser the write holds them to.
	if _, err := application.ParseEmbedOrigins(origins); err != nil {
		return fmt.Errorf("billet applications embed: %w", err)
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	kept, err := a.SetApplicationEmbedOrigins(ctx, ap.ID, origins, operatorBy())
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Application %s's sessions' live view may now be framed by: %s. A new page load sees "+
		"this within 30 seconds; a view already open stays open, and is ended by revoking its token.\n",
		strconv.Quote(ap.Name), embedWords(kept))

	return nil
}

func cmdApplicationsRemove(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	revoked, err := a.RemoveApplication(ctx, ap.ID, operatorBy())
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Removed application %s and revoked its %d keys not yet revoked. Each is refused on its next "+
		"request, and the edge ends what it was running.\n", strconv.Quote(ap.Name), revoked)

	return nil
}

func cmdApplicationKeys(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New(applicationsUsage)
	}

	switch args[0] {
	case "create":
		return cmdKeysCreate(ctx, env, args[1:])
	case "list":
		return cmdKeysList(ctx, env, args[1:])
	case "revoke":
		return cmdKeysRevoke(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown applications keys command %q; try create, list or revoke", args[0])
}

func cmdKeysCreate(ctx context.Context, env cli.Env, args []string) error {
	// A CLOSED STREAM IS A WRITE ERROR, never the end of the process, from the
	// command's first write: a notice on a closed stderr before the key is made must
	// not end it either, and what follows the commit answers either stream failing
	// (#1108).
	cli.ReportBrokenPipes()

	fs := cli.NewFlagSet("billet applications keys create", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopes := fs.String("scopes", "", "the scopes it carries, separated by commas or spaces: "+
		strings.Join(webauth.ApplicationScopes(), ", "))
	label := fs.String("label", "", "a label to tell the key by, such as where it is used")
	expiresIn := fs.Duration("expires-in", 0, "how long until it expires, such as 720h; absent, it lasts until revoked")
	asJSON := fs.Bool("json", false, "print the key and what it is as JSON")
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	parsed, err := webauth.ParseApplicationScopes(*scopes)
	if err != nil {
		return fmt.Errorf("billet applications keys create --scopes: %w", err)
	}
	if err := application.CheckName(*label, false); err != nil {
		return fmt.Errorf("billet applications keys create --label: %w", err)
	}
	// A GIVEN EXPIRY IS A REAL ONE: zero, or a computed lifetime that reached it, is
	// refused, never taken as a key that lasts until revoked.
	expiryGiven := false
	fs.Visit(func(f *flag.Flag) { expiryGiven = expiryGiven || f.Name == "expires-in" })
	if expiryGiven && (*expiresIn <= 0 || *expiresIn > maxKeyExpiry) {
		return fmt.Errorf("billet applications keys create --expires-in is %s; it is more than 0 and at most %s; "+
			"leave it out for a key that lasts until revoked", *expiresIn, maxKeyExpiry)
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	key, err := webauth.NewToken(webauth.ApplicationKeyPrefix)
	if err != nil {
		return err
	}

	var expires time.Time
	if expiryGiven {
		expires = time.Now().Add(*expiresIn)
	}

	made, err := a.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: ap.ID, Hash: key.Hash(),
		Prefix: webauth.KeyDisplayPrefix(key), Label: *label, Scopes: parsed, ExpiresAt: expires, By: operatorBy()})
	if err != nil {
		return err
	}

	// THE KEY ONCE, ON STDOUT ALONE, so it can be piped where it goes; what it is,
	// and that it is never shown again, on stderr. A write that fails lost the only
	// copy there is, so the key is named for its revocation and the command fails.
	var shown []byte
	if *asJSON {
		out := struct {
			keyJSON
			Key string `json:"key"`
		}{keyJSON: keyOut(&made, time.Now()), Key: key.Reveal()}
		body, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("encode key %s: revoke it with `billet applications keys revoke %s`: %w", made.ID,
				made.ID, err)
		}
		body = append(body, '\n')
		shown = body
	} else {
		shown = []byte(key.Reveal() + "\n")
	}
	// WHAT WAS MADE IS SAID ON STDERR FIRST, before stdout is touched: a stdout whose
	// reader has gone can end the process at the write (SIGPIPE), and the operator
	// still knows which key to revoke.
	fmt.Fprintf(env.Stderr, "Made key %s (%s) of application %s, carrying %s. If it does not reach where it "+
		"goes, revoke it with `billet applications keys revoke %s`.\n", made.ID, made.Prefix,
		strconv.Quote(ap.Name), strings.Join(made.Scopes, ", "), made.ID)
	fmt.Fprintln(env.Stderr, "WARNING: this key is shown once and never again; billet keeps only its hash. Store it "+
		"now where the application reads it.")

	if _, err := env.Stdout.Write(shown); err != nil {
		return fmt.Errorf("billet applications keys create: key %s was made, but it could not be written out, and "+
			"billet keeps no copy; revoke it with `billet applications keys revoke %s` and make another: %w",
			made.ID, made.ID, err)
	}

	return nil
}

func cmdKeysList(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications keys list", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the keys as one JSON array")
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}
	keys, err := a.ApplicationKeys(ctx, ap.ID, keysListed)
	if err != nil {
		return err
	}
	now := time.Now()

	if *asJSON {
		out := make([]keyJSON, 0, len(keys))
		for i := range keys {
			out = append(out, keyOut(&keys[i], now))
		}
		if len(keys) == keysListed {
			fmt.Fprintf(env.Stderr, "billet applications keys list: the first %d, standing keys first; there may be "+
				"more\n", keysListed)
		}

		return printJSON(env, "keys", out)
	}

	printKeys(env, keys, now)

	return nil
}

// holdsWholeKey says an argument carries a whole application key, anywhere in it (a
// flag's value included).
func holdsWholeKey(arg string) bool {
	i := strings.Index(arg, webauth.ApplicationKeyPrefix)
	if i < 0 {
		return false
	}

	// COUNTED ONLY TO A WHOLE KEY'S LENGTH, so an argument packed with prefixes
	// is read in linear time.
	run := 0
	for _, c := range arg[i+len(webauth.ApplicationKeyPrefix):] {
		if run >= wholeKeyChars || !isKeyChar(c) {
			break
		}
		run++
	}

	return run >= wholeKeyChars || holdsWholeKey(arg[i+len(webauth.ApplicationKeyPrefix):])
}

// isBareKey says an argument, or a flag's value after its equals sign, is a key
// pasted without its prefix: exactly 43 characters that decode, strictly, as the
// 32 random bytes a key is. A parser or a config read that failed on it would
// quote it whole. A name of that length whose last character leaves bits a key's
// encoding never sets is no key, and passes.
func isBareKey(arg string) bool {
	if _, value, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(arg, "-") {
		arg = value
	}
	if len(arg) != bareKeyChars {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(arg)

	return err == nil && len(raw) == 32
}

// bareKeyChars is how many characters follow a key's prefix: 256 bits in
// base64url.
const bareKeyChars = 43

// isKeyChar says c is one of the base64url characters a key is written in.
func isKeyChar(c rune) bool {
	return strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", c)
}

// wholeKeyChars is how many key characters after bak_ the guard takes for a whole
// key: a key has 43 (256 bits in base64url), so a run of 40 is one with at most a
// few lost to a cut, and nothing an operator names a label, a path or a prefix by.
const wholeKeyChars = 40

// keyListedChars is how many of a key's characters its listed prefix shows.
const keyListedChars = 8

// maxKeyRead bounds what a revoke reads from stdin for a key.
const maxKeyRead = 1024

func cmdKeysRevoke(ctx context.Context, env cli.Env, args []string) error {
	// THE PARSER SAYS NOTHING OF WHAT IT WAS GIVEN: an argument it cannot place may be
	// a key pasted without its prefix (one beginning with a dash reads as a flag), and
	// its own diagnostic would quote it to the terminal and any log around it.
	fs := cli.NewFlagSet("billet applications keys revoke", io.Discard)
	cfgPath := cli.AddConfigFlag(fs)
	fromStdin := fs.Bool("stdin", false, "read the key itself from stdin, as for a key that leaked")
	named, err := cli.ParseWithName(fs, args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		// A REQUEST FOR HELP quotes nothing, and is answered as every command answers it.
		fs.SetOutput(env.Stdout)
		fs.Usage()

		return err
	case err != nil:
		return errors.New("usage: billet applications keys revoke <key id or prefix> | --stdin " +
			"[--config <path>]: a key's id, eight or more of its id's first digits, or its listed prefix, alone")
	}

	// A WHOLE KEY AS AN ARGUMENT was refused before anything was parsed
	// (runApplications).
	switch {
	case *fromStdin && named != "":
		return errors.New("billet applications keys revoke: give a key's id or prefix, or --stdin, not both")
	case !*fromStdin && named == "":
		return errors.New("usage: billet applications keys revoke <key id or prefix> | --stdin")
	}

	name := ""
	if !*fromStdin {
		if name, err = keyNamed(named); err != nil {
			return err
		}
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	var id string
	if *fromStdin {
		if id, err = keyFromStdin(ctx, env, a); err != nil {
			return err
		}

		revoked, err := a.RevokeApplicationKey(ctx, id, alloc.ApplicationKeyRevoked, operatorBy())
		if err != nil {
			return err
		}
		if !revoked {
			return fmt.Errorf("billet applications keys revoke: key %s had already been revoked", id)
		}
	} else {
		// THE NAME IS RESOLVED IN THE TRANSACTION THAT REVOKES, so a key made meanwhile
		// that shares it makes it ambiguous rather than leaving the first one revoked.
		id, err = a.RevokeApplicationKeyNamed(ctx, name, alloc.ApplicationKeyRevoked, operatorBy())
		switch {
		case errors.Is(err, alloc.ErrApplicationKeyNotFound):
			return fmt.Errorf("billet applications keys revoke: no key not yet revoked is named %s", name)
		case errors.Is(err, alloc.ErrApplicationKeyAmbiguous):
			return fmt.Errorf("billet applications keys revoke: more than one key is named %s; give more of its id",
				name)
		case err != nil:
			return err
		}
	}

	fmt.Fprintf(env.Stdout, "Revoked key %s. It is refused on its next request, and the edge ends what it was "+
		"running.\n", id)

	return nil
}

// keyNamed is the one key not yet revoked an id, a prefix of 8 or more of an id's
// digits, or a listed prefix names.
func keyNamed(name string) (string, error) {
	// NOTHING GIVEN HERE IS QUOTED BACK unless it is a name's shape: what is not could
	// be a key pasted without its prefix, which a log would then keep.
	if rest, ok := strings.CutPrefix(name, webauth.ApplicationKeyPrefix); ok {
		if len(rest) != keyListedChars || strings.IndexFunc(rest, func(c rune) bool { return !isKeyChar(c) }) >= 0 {
			return "", errors.New("billet applications keys revoke: a name beginning bak_ is a key's listed prefix, " +
				"bak_ and eight characters; `billet applications keys list` shows them")
		}

		return name, nil
	}

	name = strings.ToLower(name)
	if len(name) < minSessionPrefix || len(name) > sessionIDLength || strings.Trim(name, "0123456789abcdef") != "" {
		return "", fmt.Errorf("billet applications keys revoke: what was given is not a key's id, a prefix of %d or "+
			"more of its digits, or its listed prefix; `billet applications keys list` shows them", minSessionPrefix)
	}

	return name, nil
}

// keyFromStdin is the key whose whole self is on stdin, read by its hash.
func keyFromStdin(ctx context.Context, env cli.Env, a *alloc.Allocator) (string, error) {
	if env.Stdin == nil {
		return "", errors.New("billet applications keys revoke --stdin: there is no stdin to read the key from")
	}

	line, err := bufio.NewReader(io.LimitReader(env.Stdin, maxKeyRead)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("billet applications keys revoke --stdin: read the key: %w", err)
	}

	key := webauth.Secret(strings.TrimSpace(line))
	if !strings.HasPrefix(key.Reveal(), webauth.ApplicationKeyPrefix) {
		return "", errors.New("billet applications keys revoke --stdin: what stdin held is not an application's key")
	}

	k, err := a.ApplicationKeyByHash(ctx, key.Hash())
	if errors.Is(err, alloc.ErrApplicationKeyNotFound) {
		return "", errors.New("billet applications keys revoke --stdin: no key this control plane holds is that " +
			"one, or it was forgotten long after it ended")
	}
	if err != nil {
		return "", err
	}

	return k.ID, nil
}
