package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A START IS VERIFIED FROM A PAGE'S OWN VIEW before it answers. The page is the engine's
// own, served on the guest's loopback: a secure context, where deviceMemory is defined,
// which about:blank is not (measured 2026-12-01). One evaluation reads everything the
// identity names; a value that differs stops the launch.

// observeScript is what the verification page evaluates.
const observeScript = `(() => {
  let renderer = '';
  try {
    const gl = document.createElement('canvas').getContext('webgl');
    const d = gl && gl.getExtension('WEBGL_debug_renderer_info');
    if (d) renderer = String(gl.getParameter(d.UNMASKED_RENDERER_WEBGL));
  } catch (e) {}
  return {
    ua: navigator.userAgent,
    language: navigator.language,
    languages: Array.from(navigator.languages),
    timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    screen: {width: screen.width, height: screen.height},
    window: {width: outerWidth, height: outerHeight},
    viewport: {width: innerWidth, height: innerHeight},
    scale: devicePixelRatio,
    touch_points: navigator.maxTouchPoints,
    cpus: navigator.hardwareConcurrency,
    device_memory: navigator.deviceMemory === undefined ? 0 : navigator.deviceMemory,
    webgl_renderer: renderer,
    secure: isSecureContext,
  };
})()`

// observed is what the verification page read.
type observed struct {
	UserAgent     string   `json:"ua"`
	Language      string   `json:"language"`
	Languages     []string `json:"languages"`
	Timezone      string   `json:"timezone"`
	Screen        Size     `json:"screen"`
	Window        Size     `json:"window"`
	Viewport      Size     `json:"viewport"`
	Scale         float64  `json:"scale"`
	TouchPoints   int      `json:"touch_points"`
	CPUs          int      `json:"cpus"`
	DeviceMemory  float64  `json:"device_memory"`
	WebGLRenderer string   `json:"webgl_renderer"`
	Secure        bool     `json:"secure"`
}

// version is Browser.getVersion's answer, the parts the engine reads.
type version struct {
	Product   string `json:"product"`
	UserAgent string `json:"userAgent"`
}

// product is the product Browser.getVersion reports for id's build: "Chrome/" and the
// build in either mode (Chrome 158, measured 2026-12-01); only the user agent says
// HeadlessChrome.
func (id Identity) product() string { return "Chrome/" + id.Chrome }

// mismatch is the first field where what Chrome and the page report differs from id,
// or "" when none does. A page that is not a secure context cannot report deviceMemory,
// so it is refused on that field rather than believed.
func (id Identity) mismatch(v version, o observed) string {
	checks := []struct {
		field string
		ok    bool
	}{
		{"chrome", v.Product == id.product()},
		{"user_agent", v.UserAgent == id.UserAgent && o.UserAgent == id.UserAgent},
		{"locale", o.Language == id.Locale},
		{"languages", slices.Equal(o.Languages, id.Languages)},
		{"timezone", o.Timezone == id.Timezone},
		{"screen", o.Screen == id.Screen},
		{"window", o.Window == id.Window},
		{"scale", math.Abs(o.Scale-id.Scale) < 1e-9},
		{"viewport", id.Viewport == nil || o.Viewport == *id.Viewport},
		{"touch_points", o.TouchPoints == id.TouchPoints},
		{"cpus", o.CPUs == id.CPUs},
		{"device_memory", o.Secure && o.DeviceMemory == id.DeviceMemory},
		{"webgl_renderer", o.WebGLRenderer == id.WebGLRenderer},
	}

	for _, c := range checks {
		if !c.ok {
			return c.field
		}
	}

	return ""
}

// The verification's bounds.
const (
	verifyBound   = 30 * time.Second
	verifyPoll    = 100 * time.Millisecond
	readyScript   = `document.readyState === 'complete' && location.href`
	maxEvalResult = 64 << 10
)

// evaluate evaluates expr in session and decodes its value into out.
func evaluate(ctx context.Context, c cdpCaller, session, expr string, out any) error {
	return evaluateIn(ctx, c, session, 0, expr, out)
}

// evaluateIn is evaluate in the execution context contextID, or the page's own for 0.
func evaluateIn(ctx context.Context, c cdpCaller, session string, contextID int64, expr string, out any) error {
	params := map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}
	if contextID != 0 {
		params["contextId"] = contextID
	}

	var raw struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct{} `json:"exceptionDetails"`
	}

	if err := c.Call(ctx, session, "Runtime.evaluate", params, &raw); err != nil {
		return err
	}

	if raw.ExceptionDetails != nil {
		return errors.New("guestbrowser: the verification page threw")
	}

	if len(raw.Result.Value) > maxEvalResult {
		return errors.New("guestbrowser: the verification page answered too much")
	}

	// WHAT DID NOT DECODE IS NOT QUOTED: the error would carry the page's value.
	if json.Unmarshal(raw.Result.Value, out) != nil {
		return errors.New("guestbrowser: the verification page answered something else")
	}

	return nil
}

// awaitReady waits until the page in session has loaded url.
func awaitReady(ctx context.Context, c cdpCaller, session, url string) error {
	for {
		var href any
		if err := evaluate(ctx, c, session, readyScript, &href); err == nil {
			if s, ok := href.(string); ok && strings.TrimSuffix(s, "/") == strings.TrimSuffix(url, "/") {
				return nil
			}
		}

		wait := time.NewTimer(verifyPoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			return ctx.Err()
		case <-wait.C:
		}
	}
}

// acceptLanguage is the Accept-Language header Chrome sends for languages. Chrome
// expands the list first: after a language whose next is not of its own base language,
// the base follows it, unless the base is already there (en-US,fr-FR is sent as
// en-US,en,fr-FR,fr, and de-DE,de,en as it is); then the first is unweighted and each
// after it a tenth less, never less than a tenth (measured 2026-12-01, and asserted by
// the real tests on every run of them).
func acceptLanguage(languages []string) string {
	base := func(l string) string {
		b, _, _ := strings.Cut(l, "-")

		return b
	}

	var expanded []string

	add := func(l string) {
		if !slices.Contains(expanded, l) {
			expanded = append(expanded, l)
		}
	}

	for i, l := range languages {
		add(l)

		if i+1 >= len(languages) || base(languages[i+1]) != base(l) {
			add(base(l))
		}
	}

	parts := make([]string, 0, len(expanded))

	for i, l := range expanded {
		if i == 0 {
			parts = append(parts, l)

			continue
		}

		parts = append(parts, l+";q=0."+strconv.Itoa(max(10-i, 1)))
	}

	return strings.Join(parts, ",")
}
