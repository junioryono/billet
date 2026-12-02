package scaleset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	gh "github.com/actions/scaleset"

	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/server"
)

// DefaultRunnerGroup is where a scale set lands when a tier names no group.
const DefaultRunnerGroup = gh.DefaultRunnerGroup

// groupFor resolves the runner group a tier's scale set lives in, and refuses
// a named group on a repository target before anything is asked.
//
// A REPOSITORY HAS NO RUNNER GROUPS TO NAME. Its runners are its own, so the
// only group a scale set there can land in is the service's default, and a tier
// naming another one is a config error the control plane must not paper over
// by asking GitHub about a group that cannot exist — the answer would be a
// "group not found" that reads as a permissions problem.
func (c *Client) groupFor(group string) (string, error) {
	if group == "" {
		group = DefaultRunnerGroup
	}

	if c.target.Scope() == billetgithub.ScopeRepository && group != DefaultRunnerGroup {
		return "", fmt.Errorf("scaleset: runner group %q on repository target %s: %w",
			group, c.target, billetgithub.ErrNoRunnerGroups)
	}

	return group, nil
}

// ValidateTrustedRunnerGroup verifies the GitHub-side workflow boundary before
// Billet gives a pool trusted launch authority.
func (c *Client) ValidateTrustedRunnerGroup(ctx context.Context, group string,
	workflows []string,
) error {
	// REFUSED BEFORE ANY CALL. A trusted pool is a policy GitHub enforces on a
	// runner group, and a repository has none, so there is nothing that could
	// vouch for trust here; config refuses the tier at load and this is the
	// same rule at the layer that would otherwise mint.
	if c.target.Scope() == billetgithub.ScopeRepository {
		return fmt.Errorf("scaleset: trusted tier on repository target %s: %w",
			c.target, billetgithub.ErrNoRunnerGroups)
	}
	if group == "" {
		group = DefaultRunnerGroup
	}
	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return fmt.Errorf("scaleset: find trusted runner group %q: %w", group, c.tokens.named(err))
	}
	if rg == nil {
		return fmt.Errorf("scaleset: trusted runner group %q does not exist", group)
	}
	if rg.IsDefault || group == DefaultRunnerGroup {
		return fmt.Errorf("scaleset: the default runner group cannot back a trusted pool")
	}
	if c.policy == nil {
		return fmt.Errorf("scaleset: trusted runner-group policy validation is not configured")
	}
	if err := c.policy.ValidateTrustedRunnerGroup(ctx, rg.ID, workflows); err != nil {
		return fmt.Errorf("scaleset: validate trusted runner group %q: %w", group, err)
	}
	return nil
}

// ValidatePrivatePool proves GitHub keeps public repositories out of the pool a
// tier's runners join: on an organization, the runner group the scale set
// scaleSetID is in, or before one exists (scaleSetID zero) the group the tier
// names, the default group when it names none; on a repository target, the
// repository itself.
//
// THE GROUP IS THE SCALE SET'S, NOT THE NAME'S, once there is a set: a
// registration joins the set by its id, and a group renamed after the set was
// made would otherwise answer for a pool the runner never enters.
func (c *Client) ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error {
	if c.policy == nil {
		return fmt.Errorf("scaleset: private-pool validation is not configured")
	}

	if c.target.Scope() == billetgithub.ScopeRepository {
		if err := c.policy.ValidatePrivatePool(ctx, 0); err != nil {
			return fmt.Errorf("scaleset: validate the private pool on %s: %w", c.target, err)
		}

		return nil
	}

	if scaleSetID > 0 {
		set, err := c.gh.GetRunnerScaleSetByID(ctx, scaleSetID)
		if err != nil {
			return fmt.Errorf("scaleset: read scale set %d: %w", scaleSetID, c.tokens.named(err))
		}
		if set == nil || set.RunnerGroupID <= 0 {
			return fmt.Errorf("scaleset: scale set %d did not say which runner group it is in, so "+
				"billet cannot tell whether a public repository could reach it", scaleSetID)
		}

		if err := c.policy.ValidatePrivatePool(ctx, set.RunnerGroupID); err != nil {
			return fmt.Errorf("scaleset: validate the private pool of scale set %d: %w", scaleSetID, err)
		}

		return nil
	}

	if group == "" {
		group = DefaultRunnerGroup
	}

	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return fmt.Errorf("scaleset: find runner group %q: %w", group, c.tokens.named(err))
	}
	if rg == nil {
		return fmt.Errorf("scaleset: runner group %q does not exist", group)
	}

	if err := c.policy.ValidatePrivatePool(ctx, rg.ID); err != nil {
		return fmt.Errorf("scaleset: validate the private pool of runner group %q: %w", group, err)
	}

	return nil
}

// RecoverRunner proves an exact legacy registration belongs to a scale set,
// then reads its busy state through the credential-holding organization client.
func (c *Client) RecoverRunner(
	ctx context.Context, runnerName string,
) (billetgithub.RunnerRecovery, error) {
	if c.policy == nil {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: runner recovery is not configured")
	}
	runner, err := c.gh.GetRunnerByName(ctx, runnerName)
	if err != nil {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: find runner %q for recovery: %w",
			runnerName, c.tokens.named(err))
	}
	if runner == nil {
		return billetgithub.RunnerRecovery{}, nil
	}
	if runner.ID <= 0 || runner.Name != runnerName || runner.RunnerScaleSetID <= 0 {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: runner %q has an invalid scale-set identity",
			runnerName)
	}
	recovery, err := c.policy.InspectScaleSetRunner(ctx, runnerName, int64(runner.ID))
	if err != nil {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: recover runner %q: %w",
			runnerName, err)
	}
	if !recovery.Present {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: runner %q exists in its scale set but not in organization state",
			runnerName)
	}
	if recovery.RunnerID != int64(runner.ID) {
		return billetgithub.RunnerRecovery{}, fmt.Errorf("scaleset: organization state for runner %q returned id %d, not the scale-set id %d",
			runnerName, recovery.RunnerID, runner.ID)
	}
	return recovery, nil
}

// The listener reaches InspectRunner by asserting its registry, which is this
// client; without the method the offline retirement is silently off.
var _ server.RunnerInspector = (*Client)(nil)

// InspectRunner answers the listener's question about one pool registration.
// Anything RecoverRunner cannot establish is an error, never an absent runner:
// the listener retires only on a positive answer.
func (c *Client) InspectRunner(ctx context.Context, runnerName string, runnerID int64) (server.RunnerState, error) {
	recovery, err := c.RecoverRunner(ctx, runnerName)
	if err != nil {
		return server.RunnerState{}, err
	}
	if !recovery.Present {
		return server.RunnerState{}, nil
	}
	if runnerID > 0 && recovery.RunnerID != runnerID {
		return server.RunnerState{}, fmt.Errorf("scaleset: runner %q now has id %d, not the pool's %d",
			runnerName, recovery.RunnerID, runnerID)
	}

	return server.RunnerState{Present: true, Online: recovery.Online, Busy: recovery.Busy,
		ID: recovery.RunnerID}, nil
}

// WithdrawRunner deletes exactly this runner id and nothing else.
//
// NO NAME LOOKUP, unlike RemoveRunner, whose lookup answering "absent" returns
// success without a DELETE ever being sent. The listener treats a nil here as
// GitHub's own refusal having been consulted, so only an acknowledged DELETE of
// the inspected id may produce it.
func (c *Client) WithdrawRunner(ctx context.Context, runnerID int64) error {
	if runnerID <= 0 {
		return errors.New("scaleset: withdrawing a runner needs its id")
	}

	if err := c.gh.RemoveRunner(ctx, runnerID); err != nil {
		return fmt.Errorf("scaleset: withdraw runner %d: %w", runnerID, err)
	}

	return nil
}

// ScaleSet is billet's view of one provisioned scale set.
type ScaleSet struct {
	ID    int
	Name  string
	Group string
}

// EnsureScaleSet makes a tier's scale set exist and returns it.
//
// GitHub has no upsert here, so this is get-then-create — and the not-found
// answer is (nil, nil), which is why it is checked explicitly rather than by
// testing the error. A nil scale set with a nil error read as success would
// dereference on the next line.
//
// The create is retried through a second get on conflict. billet holds an
// exclusive lock on its state directory so two of its own processes cannot race
// here, but nothing stops an operator creating the scale set in the UI between
// the get and the create, and losing that race should be indistinguishable from
// winning it.
func (c *Client) EnsureScaleSet(ctx context.Context, name, group string, labels []string) (*ScaleSet, error) {
	group, err := c.groupFor(group)
	if err != nil {
		return nil, err
	}

	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return nil, fmt.Errorf("scaleset: find runner group %q: %w", group, c.tokens.named(err))
	}

	if rg == nil {
		return nil, fmt.Errorf("scaleset: runner group %q does not exist", group)
	}

	existing, err := c.gh.GetRunnerScaleSet(ctx, rg.ID, name)
	if err != nil {
		return nil, fmt.Errorf("scaleset: look up scale set %q: %w", name, c.tokens.named(err))
	}

	if existing != nil {
		// Adopted only if it is actually the scale set billet asked for.
		//
		// Name and group identify it, but LABELS decide which `runs-on` values
		// route here. A set someone created by hand with the same name and an
		// extra label silently pulls work into this tier that billet never
		// advertised for — and the tier's capacity accounting is sized for its own
		// labels, so the overflow lands as jobs that queue behind capacity that
		// was never meant for them.
		if err := checkLabels(name, existing, labels); err != nil {
			return nil, err
		}

		return &ScaleSet{ID: existing.ID, Name: existing.Name, Group: group}, nil
	}

	created, err := c.gh.CreateRunnerScaleSet(ctx, &gh.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: rg.ID,
		Labels:        toLabels(labels),
		// Runner self-update is left ENABLED. GitHub stops queuing to runners more
		// than about a month old, so disabling updates converts a maintenance task
		// into a silent outage on someone else's schedule. billet rebuilds images
		// instead, and that is a decision the image pipeline owns rather than one
		// to smuggle in through a scale-set flag.
		RunnerSetting: gh.RunnerSetting{DisableUpdate: false},
	})
	if err != nil {
		// Lost the race, most likely. Ask again before reporting a failure: an
		// operator who created it in the UI a moment ago is not an error.
		if again, getErr := c.gh.GetRunnerScaleSet(ctx, rg.ID, name); getErr == nil && again != nil {
			// The SAME label check as the ordinary adoption path. Losing a create
			// race and inheriting whatever the winner configured is the exact
			// routing bug that check exists to prevent, reached by a different
			// door — and this door is the more likely one, because the thing
			// billet raced with is usually a human in the UI.
			if err := checkLabels(name, again, labels); err != nil {
				return nil, err
			}

			c.log.Info("scale set already existed; adopting it", "name", name, "group", group)

			return &ScaleSet{ID: again.ID, Name: again.Name, Group: group}, nil
		}

		return nil, fmt.Errorf("scaleset: create scale set %q: %w", name, err)
	}

	return &ScaleSet{ID: created.ID, Name: created.Name, Group: group}, nil
}

// DeleteScaleSet removes a tier's scale set from GitHub.
//
// This exists because THERE IS NO OTHER WAY. A scale set created through the API
// has no delete control in GitHub's UI — the org's runner list shows it with no
// options menu, and its detail page offers statistics and nothing else. Verified
// against a real organization, not inferred.
//
// Looked up by NAME rather than by id, because the id is billet's internal handle
// and the name is what an operator has: the tier label from their own billet.yaml.
//
// By default it refuses a scale set whose labels are not this tier's, exactly as
// adoption does. FORCE exists because that refusal would otherwise be a trap:
// labels drift, and then billet will not delete it and the UI cannot, which is
// precisely the stuck state this function exists to prevent.
//
// Returns whether something was actually deleted. "Removed it" and "there was
// nothing there" look identical to an operator otherwise, and they are not:
// absence is scoped to the runner group being asked about, so a tier created under
// a DIFFERENT group reports absent here while the original survives.
func (c *Client) DeleteScaleSet(
	ctx context.Context, name, group string, labels []string, force bool,
) (bool, error) {
	return c.deleteScaleSet(ctx, name, group, labels, force, 0)
}

// DeleteDescribedScaleSet is DeleteScaleSet for the scale set an operator was shown, by
// the id Describe gave: one of that name found with another id is refused and nothing
// deleted, since what was confirmed was another set, and so is whatever billet keeps
// by that id (#950).
func (c *Client) DeleteDescribedScaleSet(
	ctx context.Context, name, group string, labels []string, force bool, id int,
) (bool, error) {
	if id <= 0 {
		return false, fmt.Errorf("scaleset: a described scale set needs its id, got %d", id)
	}

	return c.deleteScaleSet(ctx, name, group, labels, force, id)
}

// deleteScaleSet is DeleteScaleSet, refusing a set whose id is not described when
// described is not zero.
func (c *Client) deleteScaleSet(
	ctx context.Context, name, group string, labels []string, force bool, described int,
) (bool, error) {
	group, err := c.groupFor(group)
	if err != nil {
		return false, err
	}

	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return false, fmt.Errorf("scaleset: find runner group %q: %w", group, c.tokens.named(err))
	}

	if rg == nil {
		return false, fmt.Errorf("scaleset: runner group %q does not exist", group)
	}

	existing, err := c.gh.GetRunnerScaleSet(ctx, rg.ID, name)
	if err != nil {
		return false, fmt.Errorf("scaleset: look up scale set %q: %w", name, c.tokens.named(err))
	}

	if existing == nil {
		// Idempotent on purpose: teardown is the operation most likely to be
		// re-run after a partial failure, so this is not an error. It IS reported
		// as distinct from a deletion, because "nothing here" only means nothing
		// in THIS runner group.
		return false, nil
	}

	if described != 0 && existing.ID != described {
		return false, fmt.Errorf("scaleset: scale set %q in runner group %q is now id %d, not the id %d "+
			"that was shown and confirmed; nothing was deleted, and the teardown can be run again",
			name, group, existing.ID, described)
	}

	if err := checkLabels(name, existing, labels); err != nil {
		if !force {
			return false, fmt.Errorf("%w\n\nIf the labels drifted and this scale set is genuinely "+
				"billet's, delete it with --force --tier %s; GitHub's UI cannot remove it either, "+
				"so refusing without an escape hatch would leave it unremovable", err, name)
		}

		c.log.Warn("deleting a scale set whose labels do not match the tier, because --force",
			"name", name, "group", group, "id", existing.ID,
			"labels", labelNames(existing), "tier_labels", labels)
	}

	if err := c.gh.DeleteRunnerScaleSet(ctx, existing.ID); err != nil {
		return false, fmt.Errorf("scaleset: delete scale set %q: %w", name, c.tokens.named(err))
	}

	c.log.Info("deleted scale set", "name", name, "group", group, "id", existing.ID)

	return true, nil
}

// Describe reports what a scale set of this name looks like on GitHub, so a
// destructive command can show the operator the actual object rather than the
// name they typed. Returns nil when there is nothing by that name.
func (c *Client) Describe(ctx context.Context, name, group string) (*ScaleSet, []string, error) {
	group, err := c.groupFor(group)
	if err != nil {
		return nil, nil, err
	}

	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return nil, nil, fmt.Errorf("scaleset: find runner group %q: %w", group, c.tokens.named(err))
	}

	if rg == nil {
		return nil, nil, fmt.Errorf("scaleset: runner group %q does not exist", group)
	}

	existing, err := c.gh.GetRunnerScaleSet(ctx, rg.ID, name)
	if err != nil {
		return nil, nil, fmt.Errorf("scaleset: look up scale set %q: %w", name, c.tokens.named(err))
	}

	if existing == nil {
		return nil, nil, nil
	}

	return &ScaleSet{ID: existing.ID, Name: existing.Name, Group: group}, labelNames(existing), nil
}

// labelNames pulls the plain names off a scale set's typed labels.
func labelNames(set *gh.RunnerScaleSet) []string {
	out := make([]string, 0, len(set.Labels))
	for _, l := range set.Labels {
		out = append(out, l.Name)
	}

	sort.Strings(out)

	return out
}

// checkLabels refuses a scale set whose labels are not the ones requested.
//
// It reports rather than patches. Rewriting somebody else's labels is a
// destructive act on an object billet did not create, and the operator who set
// them may have had a reason — so the answer is to say exactly what differs and
// let them decide.
func checkLabels(name string, existing *gh.RunnerScaleSet, want []string) error {
	have := make(map[string]bool, len(existing.Labels))
	for _, l := range existing.Labels {
		have[l.Name] = true
	}

	wanted := make(map[string]bool, len(want))
	for _, l := range want {
		wanted[l] = true
	}

	var missing, extra []string

	for l := range wanted {
		if !have[l] {
			missing = append(missing, l)
		}
	}

	for l := range have {
		if !wanted[l] {
			extra = append(extra, l)
		}
	}

	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}

	sort.Strings(missing)
	sort.Strings(extra)

	return fmt.Errorf(
		"scaleset: a scale set named %q already exists with different labels "+
			"(missing %v, unexpected %v). billet will not rewrite labels it did not set — "+
			"fix them in GitHub, or point this tier at a different name",
		name, missing, extra)
}

// toLabels turns billet's plain label strings into GitHub's typed ones.
func toLabels(labels []string) []gh.Label {
	out := make([]gh.Label, 0, len(labels))
	for _, l := range labels {
		out = append(out, gh.Label{Name: l, Type: "User"})
	}

	return out
}

// JITRunner is a single-use runner registration.
//
// The encoded config is a CREDENTIAL until it is consumed. It is the thing that
// lets a process register as this runner and receive the job's token, so it gets
// the same treatment as the App private key: it cannot be rendered by fmt, by
// encoding/json, or by slog, and the raw value comes out only through Config()
// where the call site is visible in review.
//
// "No registration token ever enters the guest" is a claim billet makes, and it
// is true — but it must not be read as "no credential enters the guest". This
// one does. What is defensible is that it is single-use for one ephemeral pool
// registration, which the runner consumes before any workflow step.
//
//nolint:recvcheck // String/GoString/Format take VALUE receivers deliberately: a pointer-receiver String is not consulted when a value is formatted, which is how the App key leaked through %v before.
type JITRunner struct {
	// RunnerID is GitHub's id for the registration, needed to remove it.
	RunnerID int64
	// Name is the runner name billet asked for.
	Name string

	encodedConfig string
}

// Config returns the encoded JIT configuration.
//
// Named rather than exported as a field so that every use is a call a reader can
// find, and so no reflection-based encoder reaches it by accident.
func (j *JITRunner) Config() string { return j.encodedConfig }

// RunnerName is the name GitHub registered, falling back to the requested one
// when GitHub does not send it back.
//
// The distinction matters because the encoded registration identifies GitHub's
// runner, and teardown has to remove THAT one.
func (j *JITRunner) RunnerName() string { return j.Name }

// ID is GitHub's durable runner identity.
func (j *JITRunner) ID() int64 { return j.RunnerID }

// String redacts. See the type comment.
func (j JITRunner) String() string {
	return fmt.Sprintf("scaleset.JITRunner{RunnerID:%d Name:%q config:[redacted]}", j.RunnerID, j.Name)
}

// GoString covers %#v, which does not consult String.
func (j JITRunner) GoString() string { return j.String() }

// Format covers every verb, not just the ones fmt.Stringer is asked for. A verb
// fmt does not recognise for a struct falls back to printing the fields — which
// is how %d printed the App private key after String had already been added.
//
// The verb is deliberately ignored: there is no verb for which rendering this
// value differently is worth the chance of rendering it at all.
func (j JITRunner) Format(f fmt.State, _ rune) {
	// A write failure here is the caller's broken writer, and returning it is not
	// possible through this interface. What matters is that nothing else is
	// written in its place.
	if _, err := f.Write([]byte(j.String())); err != nil {
		return
	}
}

// MarshalJSON keeps the config out of anything that serializes to JSON,
// including slog's JSON handler, which ignores fmt entirely.
func (j JITRunner) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(struct {
		RunnerID int64  `json:"runner_id"`
		Name     string `json:"name"`
		Config   string `json:"config"`
	}{RunnerID: j.RunnerID, Name: j.Name, Config: "[redacted]"})
	if err != nil {
		return nil, fmt.Errorf("scaleset: marshal redacted jit runner: %w", err)
	}

	return out, nil
}

// LogValue is what slog asks for before falling back to reflection.
func (j JITRunner) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int64("runner_id", j.RunnerID),
		slog.String("name", j.Name),
		slog.String("config", "[redacted]"),
	)
}

// redactBody replaces an error whose text may contain a response body.
//
// It DROPS the message rather than scrubbing it. The config is base64 with no
// fixed marker to match on, so a filter would be guessing — and the App flow
// already established that filtering a body for secrets cannot work, because a
// secret out of its field is an opaque string. The chain survives, so errors.Is
// and errors.As still classify it.
func redactBody(err error) error { return &redactedError{err: err} }

// redactedError refuses to render an error, and refuses to hand it over.
type redactedError struct{ err error }

func (e *redactedError) Error() string {
	return "[redacted: this endpoint's response body carries the JIT credential]"
}

// Unwrap deliberately returns NOTHING.
//
// This is the same bug as the App manifest conversion, remade three weeks after
// it was fixed there: sanitising Error() while Unwrap hands back the original
// leaves the credential one errors.As away. Any reporter that walks causes and
// serialises them — which is what a structured logger does — renders the vendor
// error and its response body.
//
// There the fix was to rebuild the chain, because the code was a known string
// that could be found and removed. Here it cannot be: the JIT config is base64
// with no marker, so there is nothing to scrub and the only safe chain is no
// chain. What is lost is errors.Is/errors.As against the vendor's error, and
// nothing in billet classifies on it — the status is already in the message, and
// this endpoint's failures are all handled the same way.
func (e *redactedError) Unwrap() error { return nil }

// JITConfig generates a single-use credential for one ephemeral pool runner.
//
// One config creates one runner. GitHub may route that runner any job admitted
// to the scale set; the runner consumes at most one and is then destroyed. That
// is what makes the credential in it acceptable to hand to a guest.
func (c *Client) JITConfig(ctx context.Context, scaleSetID int, runnerName, workFolder string) (*JITRunner, error) {
	if workFolder == "" {
		workFolder = "_work"
	}

	cfg, err := c.gh.GenerateJitRunnerConfig(ctx, &gh.RunnerScaleSetJitRunnerSetting{
		Name:       runnerName,
		WorkFolder: workFolder,
	}, scaleSetID)
	if err != nil {
		// The vendor's error carries the whole HTTP response body, and THIS
		// endpoint's success body contains the encoded JIT config. A proxy that
		// forwards a 200 body under a non-200 status therefore puts a live
		// credential inside an error that would otherwise be logged verbatim.
		//
		// Same shape as the App manifest conversion, and the same answer: this
		// endpoint's body is never rendered. The status and the runner name are
		// what an operator can act on anyway.
		return nil, fmt.Errorf("scaleset: generate JIT config for %q: %w",
			runnerName, redactBody(err))
	}

	if cfg == nil || cfg.EncodedJITConfig == "" {
		return nil, fmt.Errorf("scaleset: GitHub returned no JIT config for %q", runnerName)
	}

	out := &JITRunner{Name: runnerName, encodedConfig: cfg.EncodedJITConfig}
	if cfg.Runner != nil {
		// GitHub's name wins when it sends one. The encoded registration
		// identifies the runner GitHub created, so anything that later has to
		// find or deregister it has to use that name — carrying the requested one
		// forward would work right up until the two differed, and the symptom
		// would be a runner nobody can remove.
		if cfg.Runner.Name != "" {
			out.Name = cfg.Runner.Name
		}

		// int64 because that is what RemoveRunner takes, and removing an orphaned
		// registration is the operation that has to work when something has gone
		// wrong. Upstream is inconsistent with itself here — RunnerReference.ID and
		// GetRunner use int while RemoveRunner uses int64 — so billet picks the
		// width its cleanup path needs and converts once.
		out.RunnerID = int64(cfg.Runner.ID)
	}

	return out, nil
}

// RemoveRunner removes the exact ephemeral registration before compute teardown.
// Name is the restart-safe fallback when the numeric id was not yet observed.
func (c *Client) RemoveRunner(ctx context.Context, runnerID int64, runnerName string) error {
	if runnerName != "" {
		runner, err := c.gh.GetRunnerByName(ctx, runnerName)
		if err != nil {
			return fmt.Errorf("scaleset: find runner %q before removal: %w", runnerName, c.tokens.named(err))
		}
		if runner == nil {
			return nil
		}
		if runnerID != 0 && runnerID != int64(runner.ID) {
			return fmt.Errorf("scaleset: runner %q now has id %d, not the expected %d; refusing to remove a replacement registration",
				runnerName, runner.ID, runnerID)
		}
		runnerID = int64(runner.ID)
	}
	if runnerID == 0 {
		return errors.New("scaleset: runner removal needs an id or name")
	}
	if err := c.gh.RemoveRunner(ctx, runnerID); err != nil {
		if errors.Is(err, gh.JobStillRunningError) {
			return fmt.Errorf("scaleset: remove runner %q (%d): %w: %w", runnerName, runnerID,
				server.ErrRunnerBusy, err)
		}
		return fmt.Errorf("scaleset: remove runner %q (%d): %w", runnerName, runnerID, err)
	}
	return nil
}

// RunnerGroup is what the Actions service answered for a group name.
type RunnerGroup struct {
	ID        int
	Name      string
	IsDefault bool
}

// ErrRunnerGroupAbsent is LookupRunnerGroup's answer when the service names no
// group, distinct from a request that failed.
var ErrRunnerGroupAbsent = errors.New("scaleset: the service answered no runner group by that name")

// LookupRunnerGroup asks the Actions service for a runner group by name and
// returns exactly what it answered, so a live measurement can record the
// service's answer at a scope nothing documents. Every provisioning call
// resolves the group through the same lookup; this is that lookup with nothing
// decided on top of it, and the repository-scope rule (a named group there is
// refused before the service is asked) applies here too.
func (c *Client) LookupRunnerGroup(ctx context.Context, group string) (*RunnerGroup, error) {
	group, err := c.groupFor(group)
	if err != nil {
		return nil, err
	}

	rg, err := c.gh.GetRunnerGroupByName(ctx, group)
	if err != nil {
		return nil, fmt.Errorf("scaleset: find runner group %q: %w", group, c.tokens.named(err))
	}

	if rg == nil {
		return nil, fmt.Errorf("scaleset: find runner group %q: %w", group, ErrRunnerGroupAbsent)
	}

	return &RunnerGroup{ID: rg.ID, Name: rg.Name, IsDefault: rg.IsDefault}, nil
}
