package browser_test

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/browser"
)

func TestAContextsStatusIsItsWriterFirstThenItsNewestSave(t *testing.T) {
	t.Parallel()

	ready := &browser.Context{ReadyVersion: "v1"}
	empty := &browser.Context{}
	running := &browser.Writer{SessionID: "s"}
	releasing := &browser.Writer{SessionID: "s", Releasing: true, RequestedAt: time.Unix(1, 0)}

	for name, tc := range map[string]struct {
		c      *browser.Context
		writer *browser.Writer
		newest *browser.Version
		want   browser.Status
	}{
		"nothing saved":             {empty, nil, nil, browser.StatusEmpty},
		"a READY version":           {ready, nil, &browser.Version{State: browser.VersionReady}, browser.StatusReady},
		"a writer running":          {ready, running, nil, browser.StatusLocked},
		"a writer's save in flight": {ready, releasing, &browser.Version{State: browser.VersionSaving}, browser.StatusSaving},
		"a writer asked to release before its save began": {empty, releasing, nil, browser.StatusSaving},
		"its newest save failed": {ready, nil, &browser.Version{State: browser.VersionFailed},
			browser.StatusFailed},
		"its only save failed": {empty, nil, &browser.Version{State: browser.VersionFailed}, browser.StatusFailed},
		"a save in flight with no writer": {ready, nil, &browser.Version{State: browser.VersionSaving},
			browser.StatusSaving},
	} {
		if got := browser.StatusOf(tc.c, tc.writer, tc.newest); got != tc.want {
			t.Errorf("%s: status %s, want %s", name, got, tc.want)
		}
	}
}

func TestAnExternalIDIsTheApplicationsWithinBounds(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"user-42", "connection:9f/ab", "ünïcode", strings.Repeat("x", browser.MaxExternalID)} {
		if err := browser.CheckExternalID(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}

	for _, bad := range []string{"", " padded", "padded ", "a\x00b", "line\nbreak", "\xff", "a\uFFFDb",
		strings.Repeat("x", browser.MaxExternalID+1)} {
		if err := browser.CheckExternalID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	if err := browser.CheckEgressPool(""); err != nil {
		t.Errorf("no egress pool refused: %v", err)
	}

	if err := browser.CheckEgressPool(strings.Repeat("p", browser.MaxEgressPool+1)); err == nil {
		t.Error("an egress pool past its bound accepted")
	}
}

func TestChromeBuildsAreOrderedByTheirFourNumbers(t *testing.T) {
	t.Parallel()

	build, err := browser.ChromeBuild("Chrome/158.0.7600.12")
	if err != nil || build != "158.0.7600.12" {
		t.Fatalf("ChromeBuild = %q, %v", build, err)
	}

	for _, bad := range []string{"HeadlessChrome/158.0.7600.12", "Chrome/158.0.7600", "Chrome/158.0.07600.12",
		"Chrome/158.0.x.12", "Chrome/"} {
		if _, err := browser.ChromeBuild(bad); err == nil {
			t.Errorf("%q read as a build", bad)
		}
	}

	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"158.0.7600.12", "158.0.7600.12", 0},
		{"158.0.7600.9", "158.0.7600.12", -1},
		{"159.0.1.0", "158.0.7600.12", 1},
		{"158.1.0.0", "158.0.9999.99", 1},
	} {
		got, err := browser.CompareBuilds(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareBuilds(%s, %s) = %d, %v; want %d", tc.a, tc.b, got, err, tc.want)
		}
	}
}
