package fleetops

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

const webhookDeployment = "0123456789abcdef0123456789abcdef"

// webhookHost is a control plane's config over a state directory holding this
// deployment's identity and its first sealing key, with application backend registered.
func webhookHost(t *testing.T) string {
	t.Helper()

	stateDir := filepath.Join(t.TempDir(), "server")
	if _, err := state.AdoptDeploymentID(stateDir, webhookDeployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	cfgPath := writeJobsConfig(t, stateDir)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	if _, _, _, err := app.MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, webhookDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	closeDB()

	apps(t, cfgPath, "", "create", "--name", "backend", "--owner", "acme")

	return cfgPath
}

// The address a test sets: its path and query are the credential.
const hookAddress = "https://hooks.example/v1/s3cr3t-path?token=t0k3n"

// fileAddress is another address, set from a file, so what the file set is told apart
// from what standard input set before it.
const fileAddress = "https://hooks.example/v2/s3cr3t-file?token=t0k3n"

func leaksAddress(text string) bool {
	return strings.Contains(text, "s3cr3t") || strings.Contains(text, "t0k3n") || strings.Contains(text, "hooks.example")
}

// AN OPERATOR SETS AN APPLICATION'S WEBHOOK FROM STANDARD INPUT OR A FILE ONLY THEY READ,
// IS SHOWN ITS SECRET ONCE ON STDOUT, AND NOTHING PRINTED SHOWS THE ADDRESS, its host
// included; an address as an argument is refused unread, a file others can read refused.
func TestAnOperatorSetsAWebhookAndSeesItsSecretOnce(t *testing.T) {
	cfg := webhookHost(t)

	secret, notes := apps(t, cfg, hookAddress+"\n", "webhook", "set", "backend", "--url-stdin")
	secret = strings.TrimSpace(secret)

	if !strings.HasPrefix(secret, "whsec_") || strings.Contains(secret, "\n") {
		t.Fatalf("stdout carried %q; want the secret alone", secret)
	}

	if !strings.Contains(notes, "shown once") || strings.Contains(notes, secret) || leaksAddress(notes) {
		t.Fatalf("stderr said %q", notes)
	}

	for _, args := range [][]string{
		{"webhook", "set", "backend", hookAddress},
		{"webhook", "set", "backend", "--url-file=" + hookAddress},
		{"webhook", "show", hookAddress},
		{"webhook", "set", "backend", "hooks.example/v1/s3cr3t-path"},
		{"webhook", "show", "hooks.example:8443/s3cr3t-path"},
		{"webhook", "test", "backend", "--wait=localhost:8080/hooks/s3cr3t"},
		{"webhook", "show", "10.0.0.5:8443/s3cr3t"},
		{"webhook", "show", "10.0.0.5/s3cr3t"},
		{"webhook", "show", "[::1]:8443/s3cr3t"},
		{"webhook", "show", "s3cr3t-host:8443"},
		{"webhook", "show", "hooks.example?token=t0k3n"},
		{"webhook", "show", "https:/hooks.example/s3cr3t"},
		{"webhook", "set", "backend", "--https://hooks.example/s3cr3t"},
		{"webhook", "set", "backend", "--url-stdin=https://hooks.example/s3cr3t?a=b"},
		{"webhook", "show", "whsec_s3cr3tMfKQ9r8GKYqrTwjUPD8ILPZIo2La"},
		{"webhook", "hooks.example:443/s3cr3t"},
		{"webhook", "show", "//hooks.example/s3cr3t"},
		{"webhook", "show", "user@hooks.example/s3cr3t"},
		{"webhook", "show", "user:s3cr3t@hooks.example"},
		{"webhook", "show", "s3cr3t@hooks.example:8443"},
	} {
		printed, err := webhookRefusal(t, cfg, args...)
		if err == nil || !strings.Contains(err.Error(), "never given as an argument") || leaksAddress(err.Error()) ||
			leaksAddress(printed) || strings.Contains(err.Error()+printed, "whsec_") {
			t.Errorf("%v answered %v, printing %q", args, err, printed)
		}
	}

	// ANY OTHER ARGUMENT A COMMAND DOES NOT TAKE, OR A NAME NO APPLICATION HAS, IS REFUSED
	// WITHOUT BEING QUOTED, since what was given may be an address however it is written.
	for args, want := range map[[5]string]string{
		{"webhook", "set", "backend", "--url-stdin", "s3cr3t-stray"}:  "not ones it takes",
		{"webhook", "test", "backend", "--wait=s3cr3t", ""}:           "not ones it takes",
		{"webhook", "test", "backend", "--s3cr3t-flag", ""}:           "not ones it takes",
		{"webhook", "show", "hooks.example-s3cr3t", "", ""}:           "no application has that id or name",
		{"webhook", "rotate-secret", "s3cr3t.example", "", ""}:        "no application has that id or name",
		{"webhook", "remove", "t0k3n", "", ""}:                        "no application has that id or name",
		{"webhook", "test", "hooks.example/no-scheme-s3cr3t", "", ""}: "never given as an argument",
		{"webhook", "set", "backend", "--url-file", "t0k3n/hook.url"}: "names an absolute path",
		{"webhook", "s3cr3t-command", "", "", ""}:                     "not an applications webhook command",
	} {
		given := slices.DeleteFunc(slices.Clone(args[:]), func(s string) bool { return s == "" })

		printed, err := webhookRefusal(t, cfg, given...)
		if err == nil || !strings.Contains(err.Error(), want) || leaksAddress(err.Error()) || leaksAddress(printed) {
			t.Errorf("%v answered %v, printing %q; want %q, quoting nothing", given, err, printed, want)
		}
	}

	// A REQUEST FOR HELP IS ANSWERED, as every command answers it.
	if out, _ := webhookHelp(t, cfg, "webhook", "test", "-h"); !strings.Contains(out, "-wait") {
		t.Errorf("help printed %q", out)
	}

	// A FILE OTHERS CAN READ IS REFUSED; ONE ONLY ITS OWNER READS IS TAKEN.
	file := filepath.Join(t.TempDir(), "hook.url")
	if err := os.WriteFile(file, []byte(fileAddress), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := appsErr(t, cfg, "", "webhook", "set", "backend", "--url-file", file); err == nil ||
		!strings.Contains(err.Error(), "readable only by its owner") || leaksAddress(err.Error()) {
		t.Errorf("a file others can read answered %v", err)
	}

	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}

	again, _ := apps(t, cfg, "", "webhook", "set", "backend", "--url-file", file)
	if again = strings.TrimSpace(again); !strings.HasPrefix(again, "whsec_") || again == secret {
		t.Fatalf("a second set printed %q; want a new secret", again)
	}

	// WHAT WAS SET IS THE ADDRESS THE FILE HELD, as the deliverer opens it.
	if got := openedAddress(t, cfg); got != fileAddress {
		t.Fatalf("the webhook opens to an address of %d bytes, not the one given", len(got))
	}

	// A PLAIN-HTTP ADDRESS TO ANOTHER HOST CARRIES ITS CREDENTIAL IN THE CLEAR.
	if err := appsErr(t, cfg, "http://hooks.example/x\n", "webhook", "set", "backend", "--url-stdin"); err == nil ||
		!strings.Contains(err.Error(), "plain http to another host") || leaksAddress(err.Error()) {
		t.Errorf("a plain-http address answered %v", err)
	}

	shown, _ := apps(t, cfg, "", "webhook", "show", "backend")
	if leaksAddress(shown) || strings.Contains(shown, again) || !strings.Contains(shown, "version 2") {
		t.Fatalf("show printed %q", shown)
	}

	asJSON, _ := apps(t, cfg, "", "webhook", "show", "backend", "--json")

	var got webhookJSON
	if err := json.Unmarshal([]byte(asJSON), &got); err != nil || !got.Configured || got.Version != 2 ||
		leaksAddress(asJSON) {
		t.Fatalf("show --json printed %s, %v", asJSON, err)
	}
}

// A ROTATION PRINTS A NEW SECRET ONCE AND KEEPS THE OLD ONE SIGNING FOR ITS GRACE; A TEST
// QUEUES AN EVENT THE WEBHOOK IS OWED; A REMOVAL GIVES UP ON IT AND LEAVES NO WEBHOOK.
func TestAnOperatorRotatesTestsAndRemovesAWebhook(t *testing.T) {
	cfg := webhookHost(t)

	if err := appsErr(t, cfg, "", "webhook", "rotate-secret", "backend"); err == nil ||
		!strings.Contains(err.Error(), "no webhook") {
		t.Fatalf("a rotation with no webhook answered %v", err)
	}

	first, _ := apps(t, cfg, hookAddress, "webhook", "set", "backend", "--url-stdin")

	rotated, notes := apps(t, cfg, "", "webhook", "rotate-secret", "backend")
	if rotated = strings.TrimSpace(rotated); !strings.HasPrefix(rotated, "whsec_") ||
		rotated == strings.TrimSpace(first) || !strings.Contains(notes, "24h") {
		t.Fatalf("a rotation printed %q, %q", rotated, notes)
	}

	if shown, _ := apps(t, cfg, "", "webhook", "show", "backend"); !strings.Contains(shown, "still signs") {
		t.Fatalf("show after a rotation printed %q", shown)
	}

	out, _ := apps(t, cfg, "", "webhook", "test", "backend", "--wait", "0")
	if !strings.Contains(out, "Queued a webhook.test event") {
		t.Fatalf("a test printed %q", out)
	}

	a := ledgerOf(t, cfg)

	ap, err := a.ApplicationNamed(t.Context(), "backend")
	if err != nil {
		t.Fatal(err)
	}

	if counts, err := a.WebhookDeliveryCounts(t.Context(), ap.ID); err != nil || counts[alloc.DeliveryPending] != 1 {
		t.Fatalf("after a test the deliveries are %v, %v", counts, err)
	}

	removed, _ := apps(t, cfg, "", "webhook", "remove", "backend")
	if !strings.Contains(removed, "Removed application") {
		t.Fatalf("a removal printed %q", removed)
	}

	if counts, err := a.WebhookDeliveryCounts(t.Context(), ap.ID); err != nil || counts[alloc.DeliveryPending] != 0 ||
		counts[alloc.DeliveryFailed] != 1 {
		t.Fatalf("after the removal the deliveries are %v, %v", counts, err)
	}

	if shown, _ := apps(t, cfg, "", "webhook", "show", "backend"); !strings.Contains(shown, "has no webhook") ||
		!strings.Contains(shown, "its webhook was removed") {
		t.Fatalf("show after the removal printed %q", shown)
	}

	if err := appsErr(t, cfg, "", "webhook", "test", "backend"); err == nil ||
		!strings.Contains(err.Error(), "no webhook") {
		t.Fatalf("a test with no webhook answered %v", err)
	}
}

// webhookRefusal runs `billet applications` with args and answers all it printed,
// stdout and stderr together, and its error.
func webhookRefusal(t *testing.T, cfg string, args ...string) (string, error) {
	t.Helper()

	env, out, errs := appsEnv("")
	err := runApplications(t.Context(), env, append(args, "--config", cfg), acmeOwner)

	return out.String() + errs.String(), err
}

// webhookHelp runs `billet applications` with args, a request for help, and answers what
// it printed.
func webhookHelp(t *testing.T, cfg string, args ...string) (string, string) {
	t.Helper()

	env, out, errs := appsEnv("")
	if err := runApplications(t.Context(), env, append(args, "--config", cfg), acmeOwner); err != nil &&
		!errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help answered %v", err)
	}

	return out.String(), errs.String()
}

// openedAddress is the address application backend's webhook opens to, as the deliverer
// opens it.
func openedAddress(t *testing.T, cfgPath string) string {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	a := ledgerOf(t, cfgPath)

	ap, err := a.ApplicationNamed(t.Context(), "backend")
	if err != nil {
		t.Fatal(err)
	}

	hook, err := app.OpenApplicationWebhook(t.Context(), a, app.SealingRing(t.Context(), cfg, webhookDeployment, a),
		ap.ID, time.Now())
	if err != nil {
		t.Fatalf("OpenApplicationWebhook: %v", err)
	}

	return string(hook.URL())
}
