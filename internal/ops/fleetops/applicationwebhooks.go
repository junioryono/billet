package fleetops

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alerts"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// AN APPLICATION'S WEBHOOK (#1028), which its operator sets: where its events are sent,
// signed. Its address is a credential, as an alert destination's is, so it is read from a
// file only its owner reads or from standard input, never an argument, and nothing the
// commands print quotes any of it; its signing secret is printed once, on stdout alone.

const webhookUsage = "usage: billet applications webhook set <application> (--url-file PATH | --url-stdin) | " +
	"webhook show <application> [--json] | webhook rotate-secret <application> | webhook remove <application> | " +
	"webhook test <application> [--wait DURATION]"

// The bounds of the webhook commands.
const (
	// maxWebhookURLBytes is the longest address read: an address, and one this long is
	// something else.
	maxWebhookURLBytes = 4096
	// failuresShown is how many deliveries given up on `show` lists.
	failuresShown = 10
	// defaultTestWait is how long `test` waits for its delivery's outcome.
	defaultTestWait = 30 * time.Second
	// testPoll is how often `test` reads its delivery while it waits.
	testPoll = 500 * time.Millisecond
)

func cmdApplicationsWebhook(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New(webhookUsage)
	}

	// AN ADDRESS IS NEVER AN ARGUMENT, which every process on the host can read: refused
	// before any parser can quote it back, naming nothing of it.
	for _, arg := range args {
		if looksLikeAddress(arg) {
			return errors.New("billet applications webhook: an argument looks like an address, which is a credential " +
				"and never given as an argument: write it to a file only you can read and name it with --url-file, " +
				"or pipe it to --url-stdin")
		}
	}

	switch args[0] {
	case "set":
		return cmdWebhookSet(ctx, env, args[1:])
	case "show":
		return cmdWebhookShow(ctx, env, args[1:])
	case "rotate-secret":
		return cmdWebhookRotate(ctx, env, args[1:])
	case "remove":
		return cmdWebhookRemove(ctx, env, args[1:])
	case "test":
		return cmdWebhookTest(ctx, env, args[1:])
	}

	// NOT QUOTED: what was given in a command's place may be an address.
	return errors.New("not an applications webhook command; try set, show, rotate-secret, remove or test")
}

// webhookApplication parses a webhook command's flags and its application's name, which
// it requires. THE PARSER SAYS NOTHING OF WHAT IT WAS GIVEN, and a refusal quotes none of
// its arguments, since one may be an address: a request for help alone is answered, on
// stdout, as every command answers it.
func webhookApplication(fs *flag.FlagSet, args []string, stdout io.Writer) (string, error) {
	fs.SetOutput(io.Discard)

	named, err := cli.ParseWithName(fs, args)

	switch {
	case errors.Is(err, flag.ErrHelp):
		fs.SetOutput(stdout)
		fs.Usage()

		return "", err
	case err != nil:
		return "", errors.New("its arguments are not ones it takes (none is quoted here, since one may be an " +
			"address); " + webhookUsage)
	}

	if named == "" {
		return "", errors.New(webhookUsage)
	}

	return named, nil
}

// looksLikeAddress says arg, or a flag's value in it, reads as an address or a signing
// secret: what the commands never take as an argument. An application's name may be any
// printable text, so this errs toward refusing: a scheme, a host and port, a host and a
// path, a query, or a webhook secret.
func looksLikeAddress(arg string) bool {
	arg = strings.TrimSpace(arg)

	for _, part := range []string{arg, strings.TrimLeft(arg, "-")} {
		if addressLike(part) {
			return true
		}

		if _, value, found := strings.Cut(part, "="); found && addressLike(value) {
			return true
		}
	}

	return false
}

// addressLike is looksLikeAddress of one string.
func addressLike(s string) bool {
	s = strings.TrimSpace(s)

	switch {
	case strings.Contains(s, "://") || strings.Contains(s, ":/") || strings.Contains(s, "whsec_"),
		strings.HasPrefix(s, "//"), userAndHost(s):
		return true
	case hostAndPath.MatchString(s) || hostAndPort.MatchString(s):
		return true
	}

	u, err := url.Parse(s)

	return err == nil && u.Scheme != "" && u.Host != ""
}

// userAndHost says s holds a user part before something host-like: an address's
// credentials and host, written without its scheme.
func userAndHost(s string) bool {
	at := strings.LastIndex(s, "@")

	return at >= 0 && strings.ContainsAny(s[at+1:], ".:/")
}

// hostAndPath is a host name with a top-level domain, an IP address, localhost or a
// bracketed IPv6 address, a port or not, and then a path or a query: an address written
// without its scheme.
var hostAndPath = regexp.MustCompile(
	`^([A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,63}|[0-9]{1,3}(\.[0-9]{1,3}){3}|localhost|\[[0-9A-Fa-f:.]+\])` +
		`(:[0-9]{1,5})?[/?]`)

// hostAndPort is any host name with a port: an address written without its scheme or
// its path.
var hostAndPort = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+):\d{1,5}$`)

// webhookApplicationNamed is the application a webhook command names, by its id or its
// name; one that is not found is said so without quoting what was given, which may be an
// address given in the application's place.
func webhookApplicationNamed(ctx context.Context, a *alloc.Allocator, name string) (alloc.Application, error) {
	if name == "" {
		return alloc.Application{}, errors.New("name an application by its id or its name")
	}

	found, err := a.Application(ctx, name)
	if errors.Is(err, alloc.ErrApplicationNotFound) {
		found, err = a.ApplicationNamed(ctx, name)
	}

	if errors.Is(err, alloc.ErrApplicationNotFound) {
		return alloc.Application{}, errors.New("no application has that id or name; `billet applications list` " +
			"shows them")
	}

	return found, err
}

// readWebhookAddress reads a webhook's address from the file path names, held to the
// rules an alert destination's file is (an absolute regular file only its owner reads),
// or from standard input, and holds it to alerts.ParseURL. Nothing it read is quoted.
func readWebhookAddress(env cli.Env, path string, stdin bool) (alerts.URL, error) {
	switch {
	case path != "" && stdin:
		return "", errors.New("give --url-file or --url-stdin, not both")
	case path != "" && !filepath.IsAbs(path):
		// NOT QUOTED: what was given may be the address itself.
		return "", errors.New("--url-file names an absolute path, a file only you can read")
	case path != "":
		return app.AlertAddress(&config.AlertDestination{Name: "webhook", URLFile: path}, env.Getenv)
	case stdin:
		raw, err := io.ReadAll(io.LimitReader(env.Stdin, maxWebhookURLBytes+1))
		if err != nil {
			return "", errors.New("the address could not be read from standard input")
		}

		if len(raw) > maxWebhookURLBytes {
			return "", fmt.Errorf("the address on standard input is longer than %d bytes", maxWebhookURLBytes)
		}

		address, err := alerts.ParseURL(string(raw))
		if err != nil {
			return "", fmt.Errorf("the address on standard input is not usable: %w", err)
		}

		return address, nil
	}

	return "", errors.New("give the address with --url-file PATH (a file only you can read) or --url-stdin")
}

// printSecretOnce writes a webhook's signing secret once, on stdout alone, after saying on
// stderr what it is, so a stdout whose reader has gone still leaves the operator knowing
// to rotate it. A write that fails lost the only copy there is.
func printSecretOnce(env cli.Env, ap *alloc.Application, secret appevent.Secret, what string) error {
	fmt.Fprintf(env.Stderr, "%s application %s's webhook. Its receivers verify each delivery's webhook-signature "+
		"with this secret (the Standard Webhooks scheme).\n", what, strconv.Quote(ap.Name))
	fmt.Fprintln(env.Stderr, "WARNING: this secret is shown once and never again. Store it now where the receiver "+
		"reads it; if it is lost, `billet applications webhook rotate-secret <application>` makes another.")

	if _, err := env.Stdout.Write([]byte(secret.Text() + "\n")); err != nil {
		return fmt.Errorf("billet applications webhook: the secret was made, but it could not be written out, and "+
			"billet shows it never again; make another with `billet applications webhook rotate-secret %s`: %w",
			ap.ID, err)
	}

	return nil
}

func cmdWebhookSet(ctx context.Context, env cli.Env, args []string) error {
	cli.ReportBrokenPipes()

	fs := cli.NewFlagSet("billet applications webhook set", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	urlFile := fs.String("url-file", "", "read the webhook's address from this file, which only its owner may read")
	urlStdin := fs.Bool("url-stdin", false, "read the webhook's address from standard input")

	named, err := webhookApplication(fs, args, env.Stdout)
	if err != nil {
		return err
	}

	// THE ADDRESS IS READ AND HELD TO ITS RULES BEFORE THE LEDGER IS OPENED.
	address, err := readWebhookAddress(env, *urlFile, *urlStdin)
	if err != nil {
		return fmt.Errorf("billet applications webhook set: %w", err)
	}

	// ONE READ OF THE CONFIG opens the ledger and names the keys that seal for it.
	cfg, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	deployment, err := app.SealingDeployment(cfg)
	if err != nil {
		return err
	}

	ap, err := webhookApplicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	secret, err := app.SetApplicationWebhook(ctx, a, app.SealingRing(ctx, cfg, deployment, a), ap.ID, address,
		operatorBy())
	if errors.Is(err, alloc.ErrNoSealingKey) {
		return fmt.Errorf("%w; `billet sealing key init` makes the deployment's first", err)
	}

	if err != nil {
		return err
	}

	return printSecretOnce(env, &ap, secret, "Set")
}

func cmdWebhookRotate(ctx context.Context, env cli.Env, args []string) error {
	cli.ReportBrokenPipes()

	fs := cli.NewFlagSet("billet applications webhook rotate-secret", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	named, err := webhookApplication(fs, args, env.Stdout)
	if err != nil {
		return err
	}

	// ONE READ OF THE CONFIG opens the ledger and names the keys that seal for it.
	cfg, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	deployment, err := app.SealingDeployment(cfg)
	if err != nil {
		return err
	}

	ap, err := webhookApplicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	secret, err := app.RotateApplicationWebhookSecret(ctx, a, app.SealingRing(ctx, cfg, deployment, a), ap.ID,
		operatorBy())
	if errors.Is(err, alloc.ErrApplicationWebhookNotFound) {
		return fmt.Errorf("application %s has no webhook; `billet applications webhook set %s` sets one",
			strconv.Quote(ap.Name), ap.ID)
	}

	if err != nil {
		return err
	}

	if err := printSecretOnce(env, &ap, secret, "Rotated the secret of"); err != nil {
		return err
	}

	fmt.Fprintf(env.Stderr, "The old secret still signs each delivery beside the new one for %s, so the receiver "+
		"can move to the new one without missing any.\n", app.WebhookRotationGrace)

	return nil
}

func cmdWebhookRemove(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications webhook remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	named, err := webhookApplication(fs, args, env.Stdout)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := webhookApplicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	removed, err := a.RemoveApplicationWebhook(ctx, ap.ID, operatorBy())
	if err != nil {
		return err
	}

	if !removed {
		fmt.Fprintf(env.Stdout, "Application %s has no webhook; nothing was removed.\n", strconv.Quote(ap.Name))

		return nil
	}

	fmt.Fprintf(env.Stdout, "Removed application %s's webhook and destroyed its sealed address and secrets. What it "+
		"was still owed is given up on; its events are still kept for the pull stream.\n", strconv.Quote(ap.Name))

	return nil
}

func cmdWebhookTest(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications webhook test", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	wait := fs.Duration("wait", defaultTestWait, "how long to wait for the delivery's outcome; 0 waits not at all")

	named, err := webhookApplication(fs, args, env.Stdout)
	if err != nil {
		return err
	}

	if *wait < 0 {
		return errors.New(webhookUsage)
	}

	id, ap, err := queueWebhookTest(ctx, env, *cfgPath, named)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Queued a webhook.test event (%s) for application %s's webhook; the controller sends "+
		"it.\n", id, strconv.Quote(ap.Name))

	if *wait == 0 {
		return nil
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	deadline := time.Now().Add(*wait)

	poll := time.NewTicker(testPoll)
	defer poll.Stop()

	for {
		d, err := a.WebhookDeliveryOf(ctx, id)
		if err != nil {
			return err
		}

		switch d.State {
		case alloc.DeliveryDelivered:
			fmt.Fprintf(env.Stdout, "Delivered: the webhook answered with a 2xx after %d tries.\n", d.Attempts)

			return nil
		case alloc.DeliveryFailed:
			return fmt.Errorf("the webhook test was given up on after %d tries: %s", d.Attempts, d.LastError)
		}

		if time.Now().After(deadline) {
			why := ""
			if d.LastError != "" {
				why = " Its last try: " + d.LastError + "."
			}

			fmt.Fprintf(env.Stdout, "Not delivered within %s (%d tries so far).%s It is tried again on its "+
				"schedule; `billet applications webhook show %s` says what became of it. Is a controller "+
				"running?\n", *wait, d.Attempts, why, ap.ID)

			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
}

// queueWebhookTest queues a webhook.test event for application named, under an operator's
// open it closes before the wait.
func queueWebhookTest(ctx context.Context, env cli.Env, cfgPath, named string) (string, alloc.Application,
	error,
) {
	_, a, closeDB, err := openApplications(ctx, env, cfgPath, forWriting)
	if err != nil {
		return "", alloc.Application{}, err
	}
	defer closeDB()

	ap, err := webhookApplicationNamed(ctx, a, named)
	if err != nil {
		return "", alloc.Application{}, err
	}

	id, err := a.QueueWebhookTest(ctx, ap.ID, operatorBy())
	if errors.Is(err, alloc.ErrApplicationWebhookNotFound) {
		return "", alloc.Application{}, fmt.Errorf("application %s has no webhook; `billet applications webhook "+
			"set %s` sets one", strconv.Quote(ap.Name), ap.ID)
	}

	return id, ap, err
}

// webhookJSON is an application's webhook in a --json answer: never its address or a
// secret.
type webhookJSON struct {
	Configured     bool           `json:"configured"`
	Version        int64          `json:"version,omitempty"`
	SetAt          string         `json:"set_at,omitempty"`
	SetBy          string         `json:"set_by,omitempty"`
	ChangedAt      string         `json:"changed_at,omitempty"`
	ChangedBy      string         `json:"changed_by,omitempty"`
	PriorSignsTill string         `json:"prior_secret_signs_until,omitempty"`
	Deliveries     map[string]int `json:"deliveries"`
	Failures       []failureJSON  `json:"recent_failures"`
}

type failureJSON struct {
	Event    string `json:"event"`
	Type     string `json:"type"`
	Attempts int64  `json:"attempts"`
	At       string `json:"at"`
	Why      string `json:"why"`
}

func cmdWebhookShow(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications webhook show", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the webhook as JSON")

	named, err := webhookApplication(fs, args, env.Stdout)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := webhookApplicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	out := webhookJSON{Deliveries: map[string]int{}, Failures: []failureJSON{}}

	w, err := a.ReadApplicationWebhook(ctx, ap.ID)

	switch {
	case err == nil:
		out.Configured, out.Version = true, w.Version
		out.SetAt, out.SetBy, out.ChangedAt, out.ChangedBy = appStamp(w.CreatedAt), w.CreatedBy, appStamp(w.ChangedAt),
			w.ChangedBy
		if w.SealedPriorSecret != "" && time.Now().Before(w.PriorUntil) {
			out.PriorSignsTill = appStamp(w.PriorUntil)
		}
	case !errors.Is(err, alloc.ErrApplicationWebhookNotFound):
		return err
	}

	counts, err := a.WebhookDeliveryCounts(ctx, ap.ID)
	if err != nil {
		return err
	}

	for state, n := range counts {
		out.Deliveries[string(state)] = int(n)
	}

	failed, err := a.FailedWebhookDeliveries(ctx, ap.ID, failuresShown)
	if err != nil {
		return err
	}

	for i := range failed {
		f := &failed[i]
		out.Failures = append(out.Failures, failureJSON{Event: f.EventID, Type: string(f.EventType),
			Attempts: f.Attempts, At: appStamp(f.SettledAt), Why: f.LastError})
	}

	if *asJSON {
		return printJSON(env, "webhook", out)
	}

	w2 := bufio.NewWriter(env.Stdout)
	defer w2.Flush()

	if !out.Configured {
		fmt.Fprintf(w2, "Application %s has no webhook; its events are kept for the pull stream alone.\n",
			strconv.Quote(ap.Name))
	} else {
		fmt.Fprintf(w2, "Application %s's webhook (version %d), set %s by %s, last changed %s by %s.\n",
			strconv.Quote(ap.Name), out.Version, out.SetAt, strconv.Quote(out.SetBy), out.ChangedAt,
			strconv.Quote(out.ChangedBy))
		fmt.Fprintln(w2, "  Its address and secrets are sealed, and never shown.")

		if out.PriorSignsTill != "" {
			fmt.Fprintf(w2, "  The rotated-out secret still signs beside the new one until %s.\n", out.PriorSignsTill)
		}
	}

	fmt.Fprintf(w2, "  Deliveries kept (a week): %d pending, %d delivered, %d failed.\n", out.Deliveries["pending"],
		out.Deliveries["delivered"], out.Deliveries["failed"])

	if len(out.Failures) > 0 {
		fmt.Fprintln(w2, "\nRecent deliveries given up on:")

		for _, f := range out.Failures {
			fmt.Fprintf(w2, "  %s  %-22s  %s  after %d tries: %s\n", f.At, f.Type, f.Event, f.Attempts, f.Why)
		}
	}

	return nil
}
