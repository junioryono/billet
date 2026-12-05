package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A SIGNED-IN PROBE (#1032) asks a running browser whether its profile is still signed in
// to a site: it opens the application's URL in a page of its own and reads whether the
// application's signed-in selector or its signed-out selector matches. It answers three
// ways, each a positive reading: signed in only when the one matches and the other does
// not, signed out only the other way round, and unknown otherwise, with a reason from a
// closed set. Nothing of the page is answered, logged or quoted: not its address after a
// redirect, its title, or its text.

// ProbeResult is what a probe found.
type ProbeResult string

const (
	ProbeSignedIn  ProbeResult = "signed_in"
	ProbeSignedOut ProbeResult = "signed_out"
	ProbeUnknown   ProbeResult = "unknown"
)

// Valid reports whether r is one of the closed vocabulary.
func (r ProbeResult) Valid() bool {
	return r == ProbeSignedIn || r == ProbeSignedOut || r == ProbeUnknown
}

// ProbeReason is why a probe answered unknown; a definite answer has none.
type ProbeReason string

const (
	// ProbeNeither is a page on which neither selector matched within the bound.
	ProbeNeither ProbeReason = "neither"
	// ProbeBoth is a page on which both matched at the bound's last reading.
	ProbeBoth ProbeReason = "both"
	// ProbeNotLoaded is a page that never became an http or https document within the
	// bound.
	ProbeNotLoaded ProbeReason = "not_loaded"
	// ProbeNavigationFailed is a page Chrome could not load (its error page).
	ProbeNavigationFailed ProbeReason = "navigation_failed"
	// ProbeInvalidSelector is a selector the page's querySelector refused: no asking again
	// changes it.
	ProbeInvalidSelector ProbeReason = "invalid_selector"
)

// Valid reports whether r is one of the closed vocabulary, the empty reason of a definite
// answer included.
func (r ProbeReason) Valid() bool {
	switch r {
	case "", ProbeNeither, ProbeBoth, ProbeNotLoaded, ProbeNavigationFailed, ProbeInvalidSelector:
		return true
	default:
		return false
	}
}

// ProbeAnswer is a probe's answer: a definite one with no reason, or unknown with one.
type ProbeAnswer struct {
	Result ProbeResult
	Reason ProbeReason
}

// valid says a is an answer a probe gives: a result of the vocabulary, a reason with
// unknown alone and unknown never without one.
func (a ProbeAnswer) valid() bool {
	return a.Result.Valid() && a.Reason.Valid() && (a.Result == ProbeUnknown) == (a.Reason != "")
}

// Probe is a signed-in probe as an application registers it: the page to open and the two
// selectors, and how long the probe may take.
type Probe struct {
	URL       string
	SignedIn  string
	SignedOut string
	Within    time.Duration
}

// The probe's bounds.
const (
	MaxProbeURL      = 2048
	MaxProbeSelector = 1024
	// MaxProbeWithin is the longest a probe may take, and MinProbeWithin the shortest.
	MaxProbeWithin = 2 * time.Minute
	// MinProbeWithin leaves a probe room to open its page, load it and see one answer
	// settle (probeSettle): a probe given less could only ever answer unknown.
	MinProbeWithin = 10 * time.Second
	probePoll      = 250 * time.Millisecond
	// probeSettle is how long one answer must hold, reading after reading, before it is
	// given: a page that renders a sign-in link before its script finds the account, or an
	// account shell before its redirect to the sign-in form, answers nothing on a moment.
	probeSettle = 2 * time.Second
	// probeCloseBound bounds closing the probe's page once it has answered.
	probeCloseBound = 5 * time.Second
)

// ErrProbeInvalid is a probe billet does not run: a URL that is not an absolute http or
// https one with no credentials in it, a selector that is empty, too long or not
// printable, or a bound outside MinProbeWithin to MaxProbeWithin.
var ErrProbeInvalid = errors.New("guestbrowser: not a signed-in probe billet runs")

// CheckProbe holds p to the probe's grammar, which the API, the plane, the node and the
// engine each hold a probe to. A refusal names the part refused and never quotes it.
func CheckProbe(p Probe) error {
	if err := checkProbeURL(p.URL); err != nil {
		return err
	}

	for _, s := range []struct{ name, value string }{{"signed_in", p.SignedIn}, {"signed_out", p.SignedOut}} {
		if err := checkSelector(s.value); err != nil {
			return fmt.Errorf("%w: its %s selector %s", ErrProbeInvalid, s.name, err.Error())
		}
	}

	if p.SignedIn == p.SignedOut {
		return fmt.Errorf("%w: its signed_in and signed_out selectors are the same", ErrProbeInvalid)
	}

	if p.Within < MinProbeWithin || p.Within > MaxProbeWithin {
		return fmt.Errorf("%w: it is bounded by %s to %s", ErrProbeInvalid, MinProbeWithin, MaxProbeWithin)
	}

	return nil
}

// checkProbeURL refuses a URL a probe does not open: anything but an absolute http or https
// URL with a host and no user information, at most MaxProbeURL bytes. The API holds an
// application's to https alone; the engine also opens http, for a page on its own loopback.
func checkProbeURL(raw string) error {
	if raw == "" || len(raw) > MaxProbeURL || !utf8.ValidString(raw) || strings.ContainsFunc(raw, unicode.IsSpace) {
		return fmt.Errorf("%w: its URL is 1 to %d bytes with no space", ErrProbeInvalid, MaxProbeURL)
	}

	u, err := url.Parse(raw)

	switch {
	case err != nil:
		return fmt.Errorf("%w: its URL does not parse", ErrProbeInvalid)
	case u.Scheme != "https" && u.Scheme != "http":
		return fmt.Errorf("%w: its URL is an http or https one", ErrProbeInvalid)
	case u.Host == "" || u.Hostname() == "":
		return fmt.Errorf("%w: its URL names a host", ErrProbeInvalid)
	case u.User != nil:
		// A CREDENTIAL IN THE URL is one billet would carry and the page could read.
		return fmt.Errorf("%w: its URL carries no user information", ErrProbeInvalid)
	}

	return nil
}

// checkSelector refuses a selector billet does not keep: empty, longer than
// MaxProbeSelector, not UTF-8, or holding a character that is not printable. Whether a
// browser accepts it is the browser's to say, at the probe (ProbeInvalidSelector).
func checkSelector(s string) error {
	switch {
	case s == "" || len(s) > MaxProbeSelector:
		return fmt.Errorf("is 1 to %d bytes", MaxProbeSelector)
	case !utf8.ValidString(s):
		return errors.New("is UTF-8")
	case strings.ContainsFunc(s, func(r rune) bool { return r == utf8.RuneError || !unicode.IsPrint(r) }):
		return errors.New("holds only printable characters")
	}

	return nil
}

// probeReading is one reading of the probe's page.
type probeReading struct {
	Loaded   bool   `json:"loaded"`
	Protocol string `json:"protocol"`
	In       bool   `json:"in"`
	Out      bool   `json:"out"`
	Refused  bool   `json:"refused"`
}

// probeScript is the one expression a probe evaluates, with the two selectors given as
// JSON string literals, never spliced in as code: a selector is data to querySelector,
// whatever it holds. A selector querySelector refuses is said, never thrown.
func probeScript(signedIn, signedOut string) (string, error) {
	in, err := json.Marshal(signedIn)
	if err != nil {
		return "", err
	}

	out, err := json.Marshal(signedOut)
	if err != nil {
		return "", err
	}

	return `(() => { const r = { loaded: document.readyState !== 'loading', protocol: String(location.protocol), ` +
		`in: false, out: false, refused: false }; try { r.in = document.querySelector(` + string(in) +
		`) !== null; r.out = document.querySelector(` + string(out) + `) !== null; } catch (e) { r.refused = true; } ` +
		`return r; })()`, nil
}

// runProbe opens p's URL in a page of the browser's own, through c, and reads it every
// probePoll until exactly one selector matches or p.Within passes; sessionFor answers the
// page's session once the engine has prepared it. It closes the page before it answers.
func runProbe(ctx context.Context, c cdpCaller, sessionFor func(context.Context, string) (string, error),
	p Probe,
) ProbeAnswer {
	script, err := probeScript(p.SignedIn, p.SignedOut)
	if err != nil {
		return ProbeAnswer{Result: ProbeUnknown, Reason: ProbeNotLoaded}
	}

	ctx, cancel := context.WithTimeout(ctx, p.Within)
	defer cancel()

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := c.Call(ctx, "", "Target.createTarget", map[string]any{"url": p.URL}, &created); err != nil ||
		created.TargetID == "" {
		return ProbeAnswer{Result: ProbeUnknown, Reason: ProbeNotLoaded}
	}

	// THE PAGE IS CLOSED HOWEVER THE PROBE ENDS, within a bound of its own: the probe's may
	// have passed.
	defer callBoundedErr(context.WithoutCancel(ctx), c, "", "Target.closeTarget", //nolint:errcheck // a page left open ends with its browser
		map[string]any{"targetId": created.TargetID}, probeCloseBound)

	session, err := sessionFor(ctx, created.TargetID)
	if err != nil {
		return ProbeAnswer{Result: ProbeUnknown, Reason: ProbeNotLoaded}
	}

	return pollProbe(ctx, c, session, script)
}

// probeWorld is the name of the isolated world a probe reads its page from.
const probeWorld = "billet-probe"

// readIsolated evaluates script in a world of its own on the page's main frame: it shares
// the page's DOM and none of its script's globals, so nothing the page runs (its own code,
// or a third party's it loads) can redefine document.querySelector, or anything the
// script calls, to answer a sign-in the page does not show. A world is made for each
// reading, since a navigation destroys the last.
func readIsolated(ctx context.Context, c cdpCaller, session, script string, out any) error {
	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}

	if err := c.Call(ctx, session, "Page.getFrameTree", nil, &tree); err != nil || tree.FrameTree.Frame.ID == "" {
		return errors.New("guestbrowser: the probe's page has no frame to read")
	}

	var world struct {
		ExecutionContextID int64 `json:"executionContextId"`
	}

	if err := c.Call(ctx, session, "Page.createIsolatedWorld", map[string]any{"frameId": tree.FrameTree.Frame.ID,
		"worldName": probeWorld, "grantUniveralAccess": false}, &world); err != nil || world.ExecutionContextID == 0 {
		return errors.New("guestbrowser: the probe's world could not be made")
	}

	return evaluateIn(ctx, c, session, world.ExecutionContextID, script, out)
}

// pollProbe reads the page in session until an answer has held for probeSettle, or ctx
// ends. A sign-in or a sign-out is given only once every reading across probeSettle said
// it; one still settling when ctx ends is not_loaded, never the answer it was settling on.
func pollProbe(ctx context.Context, c cdpCaller, session, script string) ProbeAnswer {
	last := ProbeNotLoaded

	var (
		held  ProbeResult
		since time.Time
	)

	for {
		var r probeReading

		// A READING THAT FAILED (a navigation tore the page's context down between two
		// readings) decides nothing, and an answer settling starts again: two readings either
		// side of a navigation are not one page that held still.
		if err := readIsolated(ctx, c, session, script, &r); err != nil {
			held = ""
		} else {
			reading := ProbeResult("")

			switch {
			case r.Protocol == "chrome-error:":
				return ProbeAnswer{Result: ProbeUnknown, Reason: ProbeNavigationFailed}
			case r.Protocol != "http:" && r.Protocol != "https:" || !r.Loaded:
				// NOT YET THE PAGE: the blank page a new target opens on, or one still loading.
				last = ProbeNotLoaded
			case r.Refused:
				return ProbeAnswer{Result: ProbeUnknown, Reason: ProbeInvalidSelector}
			case r.In && !r.Out:
				reading = ProbeSignedIn
			case r.Out && !r.In:
				reading = ProbeSignedOut
			case r.In && r.Out:
				last = ProbeBoth
			default:
				last = ProbeNeither
			}

			switch {
			case reading == "":
				held = ""
			case reading != held:
				// A NEW ANSWER STARTS ITS SETTLING, and one it replaced is forgotten.
				held, since, last = reading, time.Now(), ProbeNotLoaded
			case time.Since(since) >= probeSettle:
				return ProbeAnswer{Result: held}
			}
		}

		wait := time.NewTimer(probePoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			return ProbeAnswer{Result: ProbeUnknown, Reason: last}
		case <-wait.C:
		}
	}
}
