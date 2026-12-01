package guestbrowser

import (
	"slices"
	"strings"
)

// LaunchHook is the one way anything is added to a launch: the stealth module (#1033,
// ee/) implements it, and the engine has no stealth of its own. It is asked once per
// start, with the identity being launched, before Chrome is.
type LaunchHook interface {
	Launch(id Identity) (Addition, error)
}

// Addition is what a hook adds to a launch.
type Addition struct {
	// Args are Chrome switches, each "--name" or "--name=value", after the engine's own.
	Args []string
	// Env are KEY=VALUE entries added to Chrome's environment.
	Env []string
	// DocumentScripts run in every page's main world before the page's own scripts.
	DocumentScripts []string
}

// The bounds an addition is held to.
const (
	maxAdditionArgs    = 64
	maxAdditionScripts = 16
	maxAdditionScript  = 256 << 10
)

// reservedSwitches are the switches a hook may not name, because the engine's own
// guarantees rest on them: where the profile is and how it is encrypted, how CDP is
// reached and who may reach it, the sandbox, the policies, the identity's own switches
// and how Chrome renders.
var reservedSwitches = []string{
	"user-data-dir", "profile-directory", "password-store",
	"remote-debugging-pipe", "remote-debugging-port", "remote-debugging-address", "remote-debugging-io-pipes",
	"remote-allow-origins", "remote-debugging-targets",
	"no-sandbox", "disable-setuid-sandbox", "no-zygote", "single-process", "disable-gpu-sandbox",
	"disable-seccomp-filter-sandbox", "disable-namespace-sandbox",
	"headless", "screen-info", "window-size", "window-position", "force-device-scale-factor", "ozone-platform",
	"lang", "accept-lang", "use-angle", "use-gl", "enable-unsafe-swiftshader",
	"no-first-run", "no-default-browser-check", "disable-component-update",
	"policy", "enable-automation", "disable-web-security", "user-data-migrated",
	"load-extension", "disable-extensions-except", "enable-logging", "log-file", "v", "vmodule",
	"log-net-log", "net-log-capture-mode", "net-log-max-size-mb", "log-level", "enable-crash-reporter",
	"disk-cache-dir", "remote-debugging-socket-name",
	// WHAT RUNS A CHILD PROCESS SOME OTHER WAY undoes the sandbox as surely as turning it
	// off, and a profile kept in memory alone undoes the pack.
	"browser-subprocess-path", "renderer-cmd-prefix", "gpu-launcher", "utility-cmd-prefix", "plugin-launcher",
	"ppapi-plugin-launcher", "zygote-cmd-prefix", "incognito", "guest", "bwsi",
}

// reservedEnv are the environment names a hook may not set; reservedEnvPrefixes the
// families it may not set any of: what fonts fontconfig reads, and where XDG says a
// user's configuration and data are, decide the fonts the identity's digest pinned.
var (
	reservedEnv         = []string{"HOME", "PATH", "TZ", "LANG", "LANGUAGE", "DISPLAY", "XAUTHORITY"}
	reservedEnvPrefixes = []string{"LC_", "LD_", "FONTCONFIG_", "XDG_"}
)

// checkAddition refuses an addition that names what the engine reserves, or that is not
// a switch at all: a bare argument would be a URL Chrome opens.
func checkAddition(a Addition) error {
	if len(a.Args) > maxAdditionArgs || len(a.Env) > maxAdditionArgs || len(a.DocumentScripts) > maxAdditionScripts {
		return ErrStartFailed
	}

	for _, arg := range a.Args {
		name, ok := strings.CutPrefix(arg, "--")
		if !ok || name == "" || strings.ContainsAny(arg, "\x00\n") {
			return ErrStartFailed
		}

		name, _, _ = strings.Cut(name, "=")
		if name == "" || slices.Contains(reservedSwitches, strings.ToLower(name)) {
			return ErrStartFailed
		}
	}

	for _, kv := range a.Env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" || strings.ContainsAny(kv, "\x00\n") || slices.Contains(reservedEnv, key) ||
			slices.ContainsFunc(reservedEnvPrefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			return ErrStartFailed
		}
	}

	for _, s := range a.DocumentScripts {
		if s == "" || len(s) > maxAdditionScript {
			return ErrStartFailed
		}
	}

	return nil
}
