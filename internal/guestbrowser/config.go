package guestbrowser

import "log/slog"

// Config is what the engine runs with.
type Config struct {
	// Chrome is the browser binary, Google Chrome's own (not its wrapper script).
	Chrome string
	// Xvfb is the virtual display a headful launch draws on.
	Xvfb string
	// User is the account Chrome and Xvfb run as: never root, so Chrome's sandbox is its
	// own.
	User string
	// State is the root-owned directory each launch's profile and display cookie are
	// made under, and a saved pack kept.
	State string
	// PolicyDir is where the policy is installed; empty is PolicyDir.
	PolicyDir string
	// FontDirs are the font directories the identity's digest covers; nil is FontDirs.
	FontDirs []string
	// Hook adds to every launch; nil adds nothing.
	Hook LaunchHook
	// Log receives fixed words only.
	Log *slog.Logger

	// marker and markerOwner are the barrier's proof; empty is UniqueMarker and root.
	marker      string
	markerOwner uint32
	// observedBy and exitedBy are the real tests' views: what a verification read, and
	// a profile after its browser exited cleanly and before it is packed.
	observedBy func(version, observed)
	exitedBy   func(profile string)
}
