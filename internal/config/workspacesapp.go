package config

import (
	"fmt"
	"path/filepath"
)

// WorkspacesAppConfig is a target's `workspaces_app`: the second GitHub App a
// workspace pushes its branch and opens its pull request through (ADR-017, #512).
//
// A SECOND APP, NEVER A WIDER ONE. A workspace needs `contents: write` and
// `pull_requests: write`, and the runner App holds exactly what registering runners
// needs, refused in both directions when it holds anything else. So workspaces get
// an App of their own per target, created by the manifest flow and verified the same
// way, and the runner App's claim that billet cannot read your code stays true of
// it. The installation's repository selection is the target's policy: a token is
// minted only for a repository the installation covers, and only after GitHub says
// the workspace's owner may write to it.
type WorkspacesAppConfig struct {
	AppID int64 `yaml:"app_id"`
	// ClientID is the App's client identifier, recorded because the manifest
	// conversion hands it over; nothing signs with it.
	ClientID       string `yaml:"client_id,omitempty"`
	InstallationID int64  `yaml:"installation_id"`
	// PrivateKeyPath is the App's private key. Under the file identity backend
	// only: Parameter Store, a token broker and the backup archive do not carry it
	// yet (#991).
	PrivateKeyPath string `yaml:"private_key_path"`
}

// absolute is path made absolute, or as it is when that cannot be done.
func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}

	return path
}

// absoluteKeyPaths is keyPaths keyed by each path made absolute.
func absoluteKeyPaths(keyPaths map[string]string) map[string]string {
	out := make(map[string]string, len(keyPaths))
	for path, where := range keyPaths {
		out[absolute(path)] = where
	}

	return out
}

// WorkspacesAppKeyFollowUp is the issue that brings a workspaces App's key to the
// identity store, the broker and the archive.
const WorkspacesAppKeyFollowUp = "#991"

// validateWorkspacesApp checks one target's `workspaces_app`, under the field
// prefix the target was written at. ownAppID is the target's runner App.
func validateWorkspacesApp(where string, w *WorkspacesAppConfig, ownAppID int64) []error {
	if w == nil {
		return nil
	}

	where += ".workspaces_app"

	var errs []error

	if w.AppID <= 0 {
		errs = append(errs, fmt.Errorf("%s.app_id is required; run `billet github-app create --workspaces`", where))
	}

	// THE SAME APP IS THE WIDENING THIS BLOCK EXISTS TO REFUSE: the runner App
	// verified against two permission sets at once could satisfy neither.
	if w.AppID > 0 && w.AppID == ownAppID {
		errs = append(errs, fmt.Errorf("%s.app_id %d is the target's own App; workspaces need an App of their "+
			"own, so the runner App keeps exactly the permissions registering runners needs", where, w.AppID))
	}

	if w.InstallationID <= 0 {
		errs = append(errs, fmt.Errorf("%s.installation_id is required; creating an App does not install it", where))
	}

	return errs
}

// validateWorkspacesAppKeyPaths applies the identity-backend rule to every target's
// workspaces App: a file path under the file backend, and the block refused where
// its key has nowhere to live yet. keyPaths holds every runner key's cleaned path
// and is extended here, so no two credentials share a file. It is asked of every
// config with a workspaces App, a control plane's or not, since the block is the
// same credential wherever it is written.
func (c *Config) validateWorkspacesAppKeyPaths(keyPaths map[string]string) []error {
	var errs []error

	// NO TARGET'S RUNNER APP IS ANY TARGET'S WORKSPACES APP: one App in both roles,
	// through two key files, is the widening the second App exists to refuse.
	// BY THE TARGET HOLDING EACH, so a target sharing a runner App through `app` is
	// told whose it is, never matched against itself.
	runners := map[int64]string{}
	for _, t := range c.GitHubTargets() {
		if t.HoldsOwnApp() {
			runners[t.AppID] = t.Where()
		}
	}

	for _, t := range c.GitHubTargets() {
		w := t.WorkspacesApp
		if w == nil {
			continue
		}

		where := t.Where() + ".workspaces_app"

		if other, ok := runners[w.AppID]; ok && w.AppID > 0 && other != t.Where() {
			errs = append(errs, fmt.Errorf("%s.app_id %d is %s's runner App; workspaces need an App of their own",
				where, w.AppID, other))
		}

		switch {
		case c.Server != nil && c.Server.TokenBroker != nil:
			errs = append(errs, fmt.Errorf("%s is written and server.token_broker is set: a broker mints no "+
				"workspace token yet, and a workspaces App's key is kept only in a file on this host (%s)",
				where, WorkspacesAppKeyFollowUp))

			continue
		case c.Server != nil && c.Server.IdentityBackendKind() == IdentitySSM:
			errs = append(errs, fmt.Errorf("%s is written and server.identity.backend is %s: a workspaces "+
				"App's key is kept only in a file under the file backend so far (%s)", where, IdentitySSM,
				WorkspacesAppKeyFollowUp))

			continue
		}

		if w.PrivateKeyPath == "" {
			errs = append(errs, fmt.Errorf("%s.private_key_path is required", where))

			continue
		}

		// COMPARED ABSOLUTELY TOO: a runner key written relative and a workspaces key
		// written absolute can be one file.
		cleaned := filepath.Clean(w.PrivateKeyPath)
		if other, dup := keyPaths[cleaned]; dup {
			errs = append(errs, fmt.Errorf("%s.private_key_path names %s, which %s already names: every App "+
				"holds its own key", where, w.PrivateKeyPath, other))
		} else if other, dup := absoluteKeyPaths(keyPaths)[absolute(cleaned)]; dup {
			errs = append(errs, fmt.Errorf("%s.private_key_path names %s, which %s already names as another "+
				"path to the same file: every App holds its own key", where, w.PrivateKeyPath, other))
		}

		keyPaths[cleaned] = where
	}

	return errs
}
