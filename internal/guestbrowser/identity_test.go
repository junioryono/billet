package guestbrowser

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// validIdentity is a desktop identity every check passes.
func validIdentity() Identity {
	return Identity{
		Chrome:        "158.0.8127.88",
		UserAgent:     "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36",
		Locale:        "de-DE",
		Languages:     []string{"de-DE", "de", "en"},
		Timezone:      "Europe/Berlin",
		Screen:        Size{Width: 1920, Height: 1080},
		Window:        Size{Width: 1280, Height: 800},
		Scale:         1,
		Device:        DeviceDesktop,
		Mode:          ModeHeadful,
		Rendering:     RenderingSoftware,
		CPUs:          4,
		DeviceMemory:  8,
		WebGLRenderer: "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)",
		Fonts:         "sha256:" + strings.Repeat("ab", 32),
	}
}

// compactIdentity is a compact identity every check passes.
func compactIdentity() Identity {
	id := validIdentity()
	id.Device = DeviceCompact
	id.Screen = Size{Width: 412, Height: 915}
	id.Window = Size{Width: 600, Height: 1000}
	id.Viewport = &Size{Width: 412, Height: 800}
	id.TouchPoints = 5
	id.Scale = 2.625

	return id
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// fieldOf is the field an identity refusal names, failing the test for anything else.
func fieldOf(t *testing.T, err error) string {
	t.Helper()

	e, ok := errors.AsType[*Error](err)
	if !ok || e.Code != CodeIdentityInvalid {
		t.Fatalf("got %v, want an identity_invalid refusal", err)
	}

	return e.Field
}

func TestAValidIdentityDecodesWithItsDefaults(t *testing.T) {
	t.Parallel()

	id := validIdentity()
	id.Mode, id.Device, id.Rendering = "", "", ""

	got, err := DecodeIdentity(mustMarshal(t, id))
	if err != nil {
		t.Fatalf("DecodeIdentity: %v", err)
	}

	if got.Mode != ModeHeadful || got.Device != DeviceDesktop || got.Rendering != RenderingSoftware {
		t.Errorf("defaults: mode %q device %q rendering %q; want headful, desktop and software",
			got.Mode, got.Device, got.Rendering)
	}

	if err := compactIdentity().Validate(); err != nil {
		t.Errorf("a compact identity was refused: %v", err)
	}
}

// EVERY FIELD IS HELD TO WHAT THE ENGINE CAN APPLY EXACTLY, and a refusal names it.
func TestEachFieldIsRefusedByName(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		field string
		edit  func(*Identity)
	}{
		"a build that is not four numbers": {"chrome", func(id *Identity) { id.Chrome = "158" }},
		"no user agent":                    {"user_agent", func(id *Identity) { id.UserAgent = "" }},
		"a user agent with a newline":      {"user_agent", func(id *Identity) { id.UserAgent = "a\nb" }},
		"a locale that is not a tag":       {"locale", func(id *Identity) { id.Locale = "de_DE" }},
		"languages not led by the locale":  {"languages", func(id *Identity) { id.Languages = []string{"en", "de-DE"} }},
		"a language twice":                 {"languages", func(id *Identity) { id.Languages = []string{"de-DE", "de", "de"} }},
		"no languages":                     {"languages", func(id *Identity) { id.Languages = nil }},
		"more languages than Chrome weighs": {"languages", func(id *Identity) {
			id.Languages = []string{"de-DE", "de", "en", "fr", "it", "es", "nl", "pl", "pt", "sv", "da"}
		}},
		"a zone that does not exist":      {"timezone", func(id *Identity) { id.Timezone = "Europe/Atlantis" }},
		"a zone that is a path":           {"timezone", func(id *Identity) { id.Timezone = "../../etc/passwd" }},
		"a screen too small":              {"screen", func(id *Identity) { id.Screen.Width = 100 }},
		"a scale too large":               {"scale", func(id *Identity) { id.Scale = 5 }},
		"a scale finer than a thousandth": {"scale", func(id *Identity) { id.Scale = 1.0001 }},
		"a mode there is not":             {"mode", func(id *Identity) { id.Mode = "kiosk" }},
		"hardware rendering":              {"rendering", func(id *Identity) { id.Rendering = "gpu" }},
		"a device class there is not":     {"device", func(id *Identity) { id.Device = "phone" }},
		"a window narrower than Chrome makes": {"window", func(id *Identity) {
			id.Window.Width = MinWindowWidth - 1
		}},
		"a desktop window larger than its screen": {"window", func(id *Identity) { id.Window.Width = 2000 }},
		"a headful window as large as its screen": {"window", func(id *Identity) { id.Window = id.Screen }},
		"a window of fractional device pixels": {"window", func(id *Identity) {
			id.Scale = 1.25
			id.Screen = Size{Width: 1536, Height: 864}
			id.Window = Size{Width: 1535, Height: 800}
		}},
		"a desktop screen with fractional pixels": {"window", func(id *Identity) {
			id.Screen = Size{Width: 1001, Height: 1080}
			id.Window = Size{Width: 1000, Height: 800}
			id.Scale = 1.5
		}},
		"a desktop with a viewport":        {"viewport", func(id *Identity) { id.Viewport = &Size{Width: 400, Height: 400} }},
		"a desktop with touch":             {"touch_points", func(id *Identity) { id.TouchPoints = 1 }},
		"no CPUs":                          {"cpus", func(id *Identity) { id.CPUs = 0 }},
		"a memory that is no power of two": {"device_memory", func(id *Identity) { id.DeviceMemory = 3 }},
		"no renderer":                      {"webgl_renderer", func(id *Identity) { id.WebGLRenderer = "" }},
		"fonts that are not a digest":      {"fonts", func(id *Identity) { id.Fonts = "sha256:xyz" }},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			id := validIdentity()
			c.edit(&id)

			if got := fieldOf(t, id.Validate()); got != c.field {
				t.Errorf("refused on %q, want %q", got, c.field)
			}

			if !slices.Contains(Fields, c.field) {
				t.Errorf("%q is not one of Fields", c.field)
			}
		})
	}
}

func TestACompactIdentityIsHeldToItsViewportAndTouch(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		field string
		edit  func(*Identity)
	}{
		"no viewport":                      {"viewport", func(id *Identity) { id.Viewport = nil }},
		"a viewport wider than its window": {"viewport", func(id *Identity) { id.Viewport.Width = 700 }},
		"a viewport wider than its screen": {"viewport", func(id *Identity) { id.Viewport.Width = 500 }},
		"no touch":                         {"touch_points", func(id *Identity) { id.TouchPoints = 0 }},
		"too many touch points":            {"touch_points", func(id *Identity) { id.TouchPoints = 11 }},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			id := compactIdentity()
			c.edit(&id)

			if got := fieldOf(t, id.Validate()); got != c.field {
				t.Errorf("refused on %q, want %q", got, c.field)
			}
		})
	}

	// A COMPACT WINDOW MAY BE LARGER THAN ITS SCREEN: the screen is the emulated one.
	if err := compactIdentity().Validate(); err != nil {
		t.Errorf("a compact window larger than its screen was refused: %v", err)
	}
}

func TestDecodingRefusesWhatAnIdentityDoesNotSay(t *testing.T) {
	t.Parallel()

	good := mustMarshal(t, validIdentity())

	cases := map[string][]byte{
		"an unknown field": []byte(strings.Replace(string(good), `{"chrome"`, `{"stealth":true,"chrome"`, 1)),
		"trailing data":    append(append([]byte{}, good...), []byte(` {}`)...),
		"not JSON":         []byte("chrome=158"),
		// VALID BUT FOR ITS SIZE, so only the bound can refuse it.
		"larger than 16 KiB": append(append([]byte{}, good...), []byte(strings.Repeat(" ", maxIdentity))...),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := DecodeIdentity(data); !errors.Is(err, ErrIdentityInvalid) {
				t.Errorf("DecodeIdentity = %v, want ErrIdentityInvalid", err)
			}
		})
	}
}

// THE LAUNCH NEVER DISABLES THE SANDBOX AND NEVER SETS THE USER AGENT, keeps CDP on the
// pipe and the loopback, and stores cookies so another host can read them.
func TestTheLaunchCarriesTheEnginesOwnSwitches(t *testing.T) {
	t.Parallel()

	for _, id := range []Identity{validIdentity(), compactIdentity(), headless(validIdentity()), headless(compactIdentity())} {
		args := id.chromeArgs("/var/lib/billet/browser/launch-1/profile")

		for _, want := range []string{"--user-data-dir=/var/lib/billet/browser/launch-1/profile", "--remote-debugging-pipe",
			"--remote-debugging-port=0", "--remote-debugging-address=127.0.0.1", "--password-store=basic",
			"--use-angle=swiftshader", "--enable-unsafe-swiftshader", "--lang=de-DE", "--accept-lang=de-DE,de,en"} {
			if !slices.Contains(args, want) {
				t.Errorf("%s %s: no %s in %q", id.Mode, id.Device, want, args)
			}
		}

		for _, arg := range args {
			name, _, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			if name == "no-sandbox" || name == "user-agent" || name == "disable-setuid-sandbox" ||
				name == "remote-allow-origins" {
				t.Errorf("%s %s: the launch carries %s", id.Mode, id.Device, arg)
			}
		}
	}
}

func headless(id Identity) Identity {
	id.Mode = ModeHeadless

	return id
}

func TestEachModeAndClassDrawsAsTheIdentitySays(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		id      Identity
		want    []string
		without []string
		display Size
	}{
		"headful desktop": {validIdentity(), []string{"--ozone-platform=x11", "--force-device-scale-factor=1",
			"--window-size=1280,800"}, []string{"--headless"}, Size{1920, 1080}},
		"headless desktop": {headless(validIdentity()), []string{"--headless",
			"--screen-info={1920x1080 devicePixelRatio=1}"}, []string{"--ozone-platform=x11"}, Size{1920, 1080}},
		// A COMPACT DEVICE'S SCREEN AND SCALE ARE THE PAGE'S EMULATION, so the display is
		// its window at one device pixel each.
		"headful compact": {compactIdentity(), []string{"--ozone-platform=x11", "--window-size=600,1000"},
			[]string{"--force-device-scale-factor=2.625"}, Size{664, 1064}},
		"headless compact": {headless(compactIdentity()), []string{"--screen-info={664x1064}"}, nil, Size{664, 1064}},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			args := c.id.chromeArgs("/p")

			for _, w := range c.want {
				if !slices.Contains(args, w) {
					t.Errorf("no %s in %q", w, args)
				}
			}

			for _, w := range c.without {
				if slices.Contains(args, w) {
					t.Errorf("%s in %q", w, args)
				}
			}

			if got := c.id.displaySize(); got != c.display {
				t.Errorf("display %v, want %v", got, c.display)
			}
		})
	}

	desktop := validIdentity()
	desktop.Scale = 1.5

	if got := desktop.displaySize(); got != (Size{2880, 1620}) {
		t.Errorf("a desktop at 1.5 draws on %v, want 2880x1620 device pixels", got)
	}

	if validIdentity().emulated() != nil {
		t.Error("a desktop page is emulated")
	}

	em := compactIdentity().emulated()
	if em == nil || em.viewport != (Size{412, 800}) || em.screen != (Size{412, 915}) || em.scale != 2.625 || em.touch != 5 {
		t.Errorf("a compact page's emulation is %+v", em)
	}
}

func TestTheEnvironmentNamesTheZoneAndOnlyAHeadfulDisplay(t *testing.T) {
	t.Parallel()

	env := validIdentity().chromeEnv("/home/b", ":3", "/run/x")
	for _, want := range []string{"TZ=Europe/Berlin", "HOME=/home/b", "DISPLAY=:3", "XAUTHORITY=/run/x", "LANGUAGE=de_DE"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %q", want, env)
		}
	}

	for _, kv := range headless(validIdentity()).chromeEnv("/home/b", "", "") {
		if strings.HasPrefix(kv, "DISPLAY=") || strings.HasPrefix(kv, "XAUTHORITY=") {
			t.Errorf("a headless launch carries %s", kv)
		}
	}
}

// A CLONE SHARES NOTHING: what is done to it is never done to the identity it came from.
func TestACloneSharesNothingWithItsIdentity(t *testing.T) {
	t.Parallel()

	id := validIdentity()
	id.Viewport = &Size{Width: 390, Height: 700}

	c := id.clone()
	c.Languages[0] = "xx"
	c.Viewport.Width = 1

	if id.Languages[0] == "xx" || id.Viewport.Width == 1 {
		t.Errorf("a change to the clone reached the identity: %v, %+v", id.Languages, id.Viewport)
	}
}
