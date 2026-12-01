package guestbrowser

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Size is a width and a height in CSS pixels.
type Size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Device is a device class.
type Device string

// The device classes. Compact is the same honest user agent with a narrow responsive
// viewport, touch and a device scale factor; it is never a mobile user agent.
const (
	DeviceDesktop Device = "desktop"
	DeviceCompact Device = "compact"
)

// Mode is how Chrome draws.
type Mode string

// The modes. Headful, on a virtual display, is the default: its user agent is Chrome's
// own, with nothing replaced. Headless reports HeadlessChrome, as Chrome does.
const (
	ModeHeadful  Mode = "headful"
	ModeHeadless Mode = "headless"
)

// Rendering is how Chrome renders; a guest has no GPU, so software is the one value.
type Rendering string

// RenderingSoftware is SwiftShader, on every host.
const RenderingSoftware Rendering = "software"

// Identity is what a launch applies and what a page then reads, pinned by the caller (a
// context, #1023) and never changed between runs. Each field is one of Fields by its
// JSON name, and a refusal names that and never the value.
type Identity struct {
	// Chrome is the exact build, as Browser.getVersion's product reports it after
	// "Chrome/".
	Chrome string `json:"chrome"`
	// UserAgent is the user agent Chrome reports for this build and mode, which the
	// engine verifies and never sets.
	UserAgent string `json:"user_agent"`
	// Locale is navigator.language and Chrome's own language.
	Locale string `json:"locale"`
	// Languages is navigator.languages, in order, the first of them Locale; the
	// Accept-Language header is made from them.
	Languages []string `json:"languages"`
	// Timezone is the IANA zone a page's Intl reports.
	Timezone string `json:"timezone"`
	// Screen is screen.width and screen.height.
	Screen Size `json:"screen"`
	// Window is the window's outer size, outerWidth and outerHeight.
	Window Size `json:"window"`
	// Scale is devicePixelRatio.
	Scale float64 `json:"scale"`
	// Device is the device class; empty is desktop.
	Device Device `json:"device"`
	// Viewport is a compact device's innerWidth and innerHeight, and absent on a
	// desktop.
	Viewport *Size `json:"viewport,omitempty"`
	// TouchPoints is navigator.maxTouchPoints: zero on a desktop, at least one on a
	// compact device.
	TouchPoints int `json:"touch_points"`
	// Mode is headful or headless; empty is headful.
	Mode Mode `json:"mode"`
	// Rendering is software; empty is software.
	Rendering Rendering `json:"rendering"`
	// CPUs is navigator.hardwareConcurrency, which the guest's shape decides.
	CPUs int `json:"cpus"`
	// DeviceMemory is navigator.deviceMemory, which the guest's memory decides.
	DeviceMemory float64 `json:"device_memory"`
	// WebGLRenderer is WebGL's unmasked renderer string.
	WebGLRenderer string `json:"webgl_renderer"`
	// Fonts is the digest of the guest's installed fonts, FontDigest's answer.
	Fonts string `json:"fonts"`
}

// Fields are the names a refusal of an identity may carry.
var Fields = []string{
	"chrome", "user_agent", "locale", "languages", "timezone", "screen", "window", "scale", "device",
	"viewport", "touch_points", "mode", "rendering", "cpus", "device_memory", "webgl_renderer", "fonts",
}

// The bounds an identity is held to. MinWindowWidth is the narrowest window Chrome
// makes: asked for 360, it made 500, headful and headless alike (Chrome 158, measured
// 2026-12-01), so a narrower viewport is a compact device's emulated one. A headful
// window as large as its screen came out one device pixel smaller each way, so it is
// held to less than its screen, and a compact device's display is its window with
// compactMargin around it (measured).
const (
	compactMargin  = 64
	maxIdentity    = 16 << 10
	MinWindowWidth = 500
	minWindowH     = 300
	maxSide        = 8192
	minViewport    = 240
	maxLanguages   = 10
	maxTouchPoints = 10
	maxCPUs        = 1024
	maxText        = 512
)

var (
	chromeBuild = regexp.MustCompile(`^\d{1,4}(\.\d{1,6}){3}$`)
	localeTag   = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{1,8}){0,3}$`)
	zoneName    = regexp.MustCompile(`^(UTC|[A-Z][A-Za-z_]*(/[A-Za-z0-9_+-]+){1,2})$`)
	fontsDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// invalid is the refusal of an identity on field.
func invalid(field string) error { return &Error{Code: CodeIdentityInvalid, Field: field} }

// DecodeIdentity reads one identity strictly: no field it does not name, nothing after
// it, at most 16 KiB, its defaults filled and every field validated.
func DecodeIdentity(data []byte) (Identity, error) {
	if len(data) > maxIdentity {
		return Identity{}, ErrIdentityInvalid
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var id Identity
	if err := dec.Decode(&id); err != nil {
		return Identity{}, ErrIdentityInvalid
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Identity{}, ErrIdentityInvalid
	}

	id = id.withDefaults()

	return id, id.Validate()
}

// clone is id with nothing shared: its languages and its viewport are copies.
func (id Identity) clone() Identity {
	id.Languages = slices.Clone(id.Languages)

	if id.Viewport != nil {
		v := *id.Viewport
		id.Viewport = &v
	}

	return id
}

// withDefaults is id with the defaults an omitted mode, device and rendering mean.
func (id Identity) withDefaults() Identity {
	if id.Mode == "" {
		id.Mode = ModeHeadful
	}

	if id.Device == "" {
		id.Device = DeviceDesktop
	}

	if id.Rendering == "" {
		id.Rendering = RenderingSoftware
	}

	return id
}

// GuestFields are the fields the guest decides and a caller may ask the engine to learn
// (#1022): the build of the Chrome its golden carries, the user agent that build reports,
// and what the VM's shape, its renderer and its fonts make a page read. A context (#1023)
// pins them once learned; a start that learns them reads each from its page, never
// guesses it.
var GuestFields = []string{"chrome", "user_agent", "cpus", "device_memory", "webgl_renderer", "fonts"}

// Chosen is id with every guest field cleared: what a caller chooses, and what a start
// that learns is sent.
func (id Identity) Chosen() Identity {
	id = id.clone()
	id.Chrome, id.UserAgent, id.WebGLRenderer, id.Fonts = "", "", "", ""
	id.CPUs, id.DeviceMemory = 0, 0

	return id
}

// SameChoices reports whether a and b chose the same, their defaults filled: a learned
// identity is the one asked for, with only its guest fields read from the guest.
func SameChoices(a, b Identity) bool {
	ca, cb := a.withDefaults().Chosen(), b.withDefaults().Chosen()

	return reflect.DeepEqual(ca, cb)
}

// learned is id with its guest fields as Chrome and the page reported them, and fonts as
// the engine read them: what a start that learns verifies and answers.
func (id Identity) learned(v version, o observed, fonts string) Identity {
	id = id.clone()
	id.Chrome = strings.TrimPrefix(v.Product, "Chrome/")
	id.UserAgent = v.UserAgent
	id.CPUs = o.CPUs
	id.DeviceMemory = o.DeviceMemory
	id.WebGLRenderer = o.WebGLRenderer
	id.Fonts = fonts

	return id
}

// DecodeChosenIdentity reads one identity a start that learns is sent, as DecodeIdentity
// reads a whole one, refusing one that names any guest field: a learn never takes a
// value the caller offered as the guest's.
func DecodeChosenIdentity(data []byte) (Identity, error) {
	if len(data) > maxIdentity {
		return Identity{}, ErrIdentityInvalid
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var id Identity
	if err := dec.Decode(&id); err != nil {
		return Identity{}, ErrIdentityInvalid
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Identity{}, ErrIdentityInvalid
	}

	id = id.withDefaults()

	return id, id.ValidateChosen()
}

// ValidateChosen refuses an identity to learn from: one naming a guest field, by that
// field, or one whose chosen fields Validate would refuse, by the first.
func (id Identity) ValidateChosen() error {
	guest := []struct {
		field string
		empty bool
	}{
		{"chrome", id.Chrome == ""}, {"user_agent", id.UserAgent == ""}, {"cpus", id.CPUs == 0},
		{"device_memory", id.DeviceMemory == 0}, {"webgl_renderer", id.WebGLRenderer == ""},
		{"fonts", id.Fonts == ""},
	}

	for _, g := range guest {
		if !g.empty {
			return invalid(g.field)
		}
	}

	for _, c := range id.checks() {
		if !slices.Contains(GuestFields, c.field) && !c.ok {
			return invalid(c.field)
		}
	}

	return nil
}

// Validate refuses an identity the engine cannot apply exactly, naming the first field
// it refuses.
func (id Identity) Validate() error {
	for _, c := range id.checks() {
		if !c.ok {
			return invalid(c.field)
		}
	}

	return nil
}

// fieldCheck is one field's verdict.
type fieldCheck struct {
	field string
	ok    bool
}

// checks are every field's verdict, in the order a refusal names the first.
func (id Identity) checks() []fieldCheck {
	return []fieldCheck{
		{"chrome", chromeBuild.MatchString(id.Chrome)},
		{"user_agent", printable(id.UserAgent)},
		{"locale", localeTag.MatchString(id.Locale)},
		{"languages", id.languagesValid()},
		{"timezone", zoneValid(id.Timezone)},
		{"screen", sideValid(id.Screen.Width, 320) && sideValid(id.Screen.Height, 240)},
		{"scale", scaleValid(id.Scale)},
		{"mode", id.Mode == ModeHeadful || id.Mode == ModeHeadless},
		{"rendering", id.Rendering == RenderingSoftware},
		{"device", id.Device == DeviceDesktop || id.Device == DeviceCompact},
		{"window", id.windowValid()},
		{"viewport", id.viewportValid()},
		{"touch_points", id.touchValid()},
		{"cpus", id.CPUs >= 1 && id.CPUs <= maxCPUs},
		{"device_memory", memoryValid(id.DeviceMemory)},
		{"webgl_renderer", printable(id.WebGLRenderer)},
		{"fonts", fontsDigest.MatchString(id.Fonts)},
	}
}

func printable(s string) bool {
	if s == "" || len(s) > maxText {
		return false
	}

	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}

	return true
}

func (id Identity) languagesValid() bool {
	if len(id.Languages) == 0 || len(id.Languages) > maxLanguages || id.Languages[0] != id.Locale {
		return false
	}

	for i, l := range id.Languages {
		if !localeTag.MatchString(l) || slices.Contains(id.Languages[:i], l) {
			return false
		}
	}

	return true
}

// zoneValid is a zone name of the expected shape that this guest's zone database holds,
// since Chrome takes the zone from TZ.
func zoneValid(name string) bool {
	if !zoneName.MatchString(name) {
		return false
	}

	_, err := time.LoadLocation(name)

	return err == nil
}

func sideValid(n, low int) bool { return n >= low && n <= maxSide }

// integral says x is a whole number, within what a decimal scale's product can miss by.
func integral(x float64) bool { return math.Abs(x-math.Round(x)) < 1e-9 }

// scaleValid is a scale from 0.5 to 4 in thousandths, so that a screen's device pixels
// and Chrome's flag are exact.
func scaleValid(s float64) bool { return s >= 0.5 && s <= 4 && integral(s*1000) }

// memoryValid is a power of two from a quarter, which is what deviceMemory reports.
func memoryValid(m float64) bool {
	if m < 0.25 || m > 1024 {
		return false
	}

	_, exp := math.Frexp(m)

	return m == math.Ldexp(0.5, exp)
}

// windowValid is a window Chrome makes at exactly that size: at least MinWindowWidth
// wide, and on a desktop within its screen (headful, smaller than it), with the screen
// and the window whole numbers of device pixels.
func (id Identity) windowValid() bool {
	w := id.Window
	if w.Width < MinWindowWidth || w.Height < minWindowH || w.Width > maxSide-compactMargin ||
		w.Height > maxSide-compactMargin {
		return false
	}

	if id.Device != DeviceDesktop {
		return true
	}

	fits := w.Width <= id.Screen.Width && w.Height <= id.Screen.Height
	if id.Mode != ModeHeadless {
		fits = w.Width < id.Screen.Width && w.Height < id.Screen.Height
	}

	whole := func(n int) bool { return integral(float64(n) * id.Scale) }

	return fits && whole(id.Screen.Width) && whole(id.Screen.Height) && whole(w.Width) && whole(w.Height)
}

// viewportValid is no viewport on a desktop, and on a compact device one that fits its
// window and its screen.
func (id Identity) viewportValid() bool {
	if id.Device != DeviceCompact {
		return id.Viewport == nil
	}

	v := id.Viewport

	return v != nil && v.Width >= minViewport && v.Height >= minViewport &&
		v.Width <= id.Window.Width && v.Height <= id.Window.Height &&
		v.Width <= id.Screen.Width && v.Height <= id.Screen.Height
}

func (id Identity) touchValid() bool {
	if id.Device == DeviceCompact {
		return id.TouchPoints >= 1 && id.TouchPoints <= maxTouchPoints
	}

	return id.TouchPoints == 0
}

// formatScale is a scale as Chrome's flags take it.
func formatScale(s float64) string { return strconv.FormatFloat(s, 'f', -1, 64) }

// displaySize is the virtual screen in device pixels: a desktop's screen at its scale,
// and a compact device's window with a margin round it, since the screen and the scale
// its pages read are their emulation's.
func (id Identity) displaySize() Size {
	if id.Device == DeviceCompact {
		return Size{Width: id.Window.Width + compactMargin, Height: id.Window.Height + compactMargin}
	}

	return Size{
		Width:  int(math.Round(float64(id.Screen.Width) * id.Scale)),
		Height: int(math.Round(float64(id.Screen.Height) * id.Scale)),
	}
}

// emulation is what a compact device's every page is given at attach, before it runs.
type emulation struct {
	viewport Size
	screen   Size
	scale    float64
	touch    int
}

// emulated is the per-page emulation a compact identity needs, or nil.
func (id Identity) emulated() *emulation {
	if id.Device != DeviceCompact || id.Viewport == nil {
		return nil
	}

	return &emulation{viewport: *id.Viewport, screen: id.Screen, scale: id.Scale, touch: id.TouchPoints}
}

// chromeArgs is the launch's argv after the binary: the engine's own switches, then the
// identity's. It never disables the sandbox, and never sets the user agent.
func (id Identity) chromeArgs(profile string) []string {
	args := []string{
		"--user-data-dir=" + profile,
		"--remote-debugging-pipe",
		"--remote-debugging-port=0",
		"--remote-debugging-address=127.0.0.1",
		"--password-store=basic",
		"--use-angle=swiftshader",
		"--enable-unsafe-swiftshader",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-component-update",
		"--lang=" + id.Locale,
		"--accept-lang=" + strings.Join(id.Languages, ","),
		"--window-position=0,0",
		"--window-size=" + strconv.Itoa(id.Window.Width) + "," + strconv.Itoa(id.Window.Height),
	}

	display := id.displaySize()

	switch id.Mode {
	case ModeHeadless:
		info := "{" + strconv.Itoa(display.Width) + "x" + strconv.Itoa(display.Height)
		if id.Device == DeviceDesktop {
			info += " devicePixelRatio=" + formatScale(id.Scale)
		}

		args = append(args, "--headless", "--screen-info="+info+"}")
	default:
		args = append(args, "--ozone-platform=x11")
		if id.Device == DeviceDesktop {
			args = append(args, "--force-device-scale-factor="+formatScale(id.Scale))
		}
	}

	return args
}

// chromeEnv is the launch's whole environment. display and xauthority are empty for a
// headless launch.
func (id Identity) chromeEnv(home, display, xauthority string) []string {
	env := []string{
		"HOME=" + home,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"TZ=" + id.Timezone,
		"LANG=C.UTF-8",
		"LANGUAGE=" + strings.ReplaceAll(id.Locale, "-", "_"),
	}

	if display != "" {
		env = append(env, "DISPLAY="+display, "XAUTHORITY="+xauthority)
	}

	return env
}
