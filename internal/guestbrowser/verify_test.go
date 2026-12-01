package guestbrowser

import (
	"slices"
	"strings"
	"testing"
)

// observedOf is what a page reports of a launch that applied id exactly.
func observedOf(id Identity) observed {
	o := observed{
		UserAgent: id.UserAgent, Language: id.Locale, Languages: slices.Clone(id.Languages),
		Timezone: id.Timezone, Screen: id.Screen, Window: id.Window, Scale: id.Scale,
		TouchPoints: id.TouchPoints, CPUs: id.CPUs, DeviceMemory: id.DeviceMemory,
		WebGLRenderer: id.WebGLRenderer, Secure: true, Viewport: Size{Width: 1200, Height: 700},
	}

	if id.Viewport != nil {
		o.Viewport = *id.Viewport
	}

	return o
}

func versionOf(id Identity) version {
	return version{Product: id.product(), UserAgent: id.UserAgent}
}

// THE HEADER CHROME SENDS FOR A LIST OF LANGUAGES: the first unweighted, and each after
// it a tenth less (measured with de-DE, de and en, 2026-12-01).
func TestTheAcceptLanguageHeaderIsWeighedAsChromeWeighsIt(t *testing.T) {
	t.Parallel()

	for languages, want := range map[string]string{
		"de-DE":       "de-DE,de;q=0.9",
		"de-DE,de,en": "de-DE,de;q=0.9,en;q=0.8",
		"en-US,fr-FR": "en-US,en;q=0.9,fr-FR;q=0.8,fr;q=0.7",
		"en-US,en-GB": "en-US,en-GB;q=0.9,en;q=0.8",
		"en-US,en,de,fr,it,es,nl,pl,pt,sv": "en-US,en;q=0.9,de;q=0.8,fr;q=0.7,it;q=0.6,es;q=0.5,nl;q=0.4,pl;q=0.3," +
			"pt;q=0.2,sv;q=0.1",
		"en-US,de-DE,fr-FR,it-IT,es-ES,nl-NL": "en-US,en;q=0.9,de-DE;q=0.8,de;q=0.7,fr-FR;q=0.6,fr;q=0.5,it-IT;q=0.4," +
			"it;q=0.3,es-ES;q=0.2,es;q=0.1,nl-NL;q=0.1,nl;q=0.1",
	} {
		if got := acceptLanguage(strings.Split(languages, ",")); got != want {
			t.Errorf("acceptLanguage(%s) = %q, want %q", languages, got, want)
		}
	}
}

// A LAUNCH THAT DIFFERS ANYWHERE IS REFUSED ON THAT FIELD.
func TestAVerificationNamesTheFieldThatDiffers(t *testing.T) {
	t.Parallel()

	for _, id := range []Identity{validIdentity(), compactIdentity(), headless(validIdentity())} {
		if got := id.mismatch(versionOf(id), observedOf(id)); got != "" {
			t.Errorf("%s %s: a launch that applied it exactly differs on %q", id.Mode, id.Device, got)
		}
	}

	id := compactIdentity()

	cases := map[string]struct {
		edit func(*version, *observed)
		want string
	}{
		"another build":              {func(v *version, _ *observed) { v.Product = "Chrome/158.0.8127.89" }, "chrome"},
		"a product of another name":  {func(v *version, _ *observed) { v.Product = "Chromium/" + id.Chrome }, "chrome"},
		"the version's agent":        {func(v *version, _ *observed) { v.UserAgent += " x" }, "user_agent"},
		"the page's agent":           {func(_ *version, o *observed) { o.UserAgent += " x" }, "user_agent"},
		"another language":           {func(_ *version, o *observed) { o.Language = "en-US" }, "locale"},
		"languages in another order": {func(_ *version, o *observed) { o.Languages = []string{"de-DE", "en", "de"} }, "languages"},
		"another zone":               {func(_ *version, o *observed) { o.Timezone = "UTC" }, "timezone"},
		"another screen":             {func(_ *version, o *observed) { o.Screen.Width++ }, "screen"},
		"another window":             {func(_ *version, o *observed) { o.Window.Height-- }, "window"},
		"another scale":              {func(_ *version, o *observed) { o.Scale = 3 }, "scale"},
		"another viewport":           {func(_ *version, o *observed) { o.Viewport.Width = 500 }, "viewport"},
		"no touch":                   {func(_ *version, o *observed) { o.TouchPoints = 0 }, "touch_points"},
		"more CPUs":                  {func(_ *version, o *observed) { o.CPUs = 16 }, "cpus"},
		"more memory":                {func(_ *version, o *observed) { o.DeviceMemory = 32 }, "device_memory"},
		"not a secure context":       {func(_ *version, o *observed) { o.Secure = false }, "device_memory"},
		"another renderer":           {func(_ *version, o *observed) { o.WebGLRenderer = "llvmpipe" }, "webgl_renderer"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v, o := versionOf(id), observedOf(id)
			c.edit(&v, &o)

			if got := id.mismatch(v, o); got != c.want {
				t.Errorf("mismatch = %q, want %q", got, c.want)
			}
		})
	}

	// A DESKTOP'S VIEWPORT IS WHATEVER ITS WINDOW LEAVES, and is not held.
	desktop := validIdentity()
	o := observedOf(desktop)
	o.Viewport = Size{Width: 1, Height: 1}

	if got := desktop.mismatch(versionOf(desktop), o); got != "" {
		t.Errorf("a desktop is held to its viewport: %q", got)
	}
}
