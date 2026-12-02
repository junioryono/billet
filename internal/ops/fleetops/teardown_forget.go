package fleetops

import (
	"context"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
)

// forgetScaleSet drops billet's record of having created a scale set.
//
// Opened through OpenAdmin because a control plane may be running: this is a
// bounded write by a command with a person waiting on it, not a scheduling
// decision, and refusing to run against a live deployment would make teardown
// unusable exactly when it is needed.
//
// TAKES THE ALREADY-LOADED CONFIG. Reloading it here would give a second place
// for the path to be wrong and a second failure to swallow.
//
// The ONE thing it treats as nothing to do is a config that names no state
// directory, which cannot hold a record. Every other failure is returned: a
// ledger that will not open is a row left behind, and the caller says so rather
// than printing Done over it.
func forgetScaleSet(ctx context.Context, cfg *config.Config, target, group, label string) error {
	if cfg == nil || cfg.Server == nil || cfg.Server.IdentityDir == "" {
		return nil
	}

	db, err := app.OpenLedger(ctx, cfg, app.LedgerOperator)
	if err != nil {
		return fmt.Errorf("open the ledger at %s: %w", cfg.Server.IdentityDir, err)
	}
	defer func() { _ = db.Close() }()

	return db.ForgetScaleSet(ctx, target, group, label)
}

// keptTier is the label of the declared tier whose scale set this is: the tier the
// config declares with this name as its scale set and this runner group, whose
// listener is the one that keeps assignments for that set.
//
// ONLY THAT TIER, never a label: a scale set left under another name or group, which
// `--tier --runner-group` reaches with a tier made up for it, may share its name with
// a live tier's label, whose kept assignments are owed to the live set (Codex review,
// 2026-12-02).
func keptTier(cfg *config.Config, t config.Tier) (string, bool) {
	if cfg == nil {
		return "", false
	}

	for i := range cfg.Tiers {
		declared := &cfg.Tiers[i]
		// WITHOUT CASE, as GitHub resolves a scale set's name and group.
		if strings.EqualFold(declared.ScaleSetName(), t.ScaleSetName()) &&
			strings.EqualFold(groupOrDefault(declared.RunnerGroup), groupOrDefault(t.RunnerGroup)) {
			return declared.Label, true
		}
	}

	return "", false
}

// forgetKeptAssignments ends the kept assignments of a tier whose scale set is gone
// from its runner group (#950): GitHub never sends their cancellations, so nothing
// else would. Opened as forgetScaleSet opens the ledger, for its reasons, and it
// returns how many it ended.
func forgetKeptAssignments(ctx context.Context, cfg *config.Config, tier string) (int64, error) {
	if cfg == nil || cfg.Server == nil || cfg.Server.IdentityDir == "" {
		return 0, nil
	}

	db, err := app.OpenLedger(ctx, cfg, app.LedgerOperator)
	if err != nil {
		return 0, fmt.Errorf("open the ledger at %s: %w", cfg.Server.IdentityDir, err)
	}
	defer func() { _ = db.Close() }()

	return db.ForgetKeptAssignments(ctx, tier)
}
