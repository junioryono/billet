package simulated

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// The golden and workspace capabilities, modelled in memory (ADR-017). Nothing
// runs, so a golden is a record of what its capture would have published, a
// workspace volume is a map of file names to contents, a generation is a copy of
// that map, and a view is another. The contract is not weakened for that: every
// evidence is compared exactly, a generation runs at most once, an absent golden is
// ErrGoldenAbsent, and everything is scoped by the deployment that owns it.

// goldenRecord is a golden this host holds.
type goldenRecord struct {
	owner    string
	evidence provider.SnapshotEvidence
	shared   bool
}

// volumeRecord is a workspace's checkout volume. clone is what became of the clone its
// create asked for (#1150), nil when none was: a volume, so a launch asked again finds
// the clone made, as a guest finds it in its checkout.
type volumeRecord struct {
	owner  string
	files  map[string]string
	branch string
	clone  *guestclone.Outcome
}

// generationRecord is a suspension.
type generationRecord struct {
	owner    string
	evidence provider.GenerationEvidence
	files    map[string]string
	branch   string
	ran      bool
	// clone is what became of the clone of the volume it copied, which its resume carries.
	clone *guestclone.Outcome
	// sealed is the generation's state as its suspend sealed it, which its resume opens
	// (#514): a resume given another key than its suspend's is refused, as a real one is.
	sealed []byte
}

// generationState is what the simulated suspend seals as a generation's state.
func generationState(generation string) []byte {
	return []byte("simulated state of generation " + generation)
}

// sealGeneration seals generation's state through sealer, whole.
func sealGeneration(sealer provider.GenerationSealer, generation string) ([]byte, error) {
	var sealed bytes.Buffer

	w, err := sealer.Seal(generation, provider.GenerationState, &sealed)
	if err != nil {
		return nil, err
	}

	if _, err := w.Write(generationState(generation)); err != nil {
		return nil, errors.Join(err, w.Close())
	}

	if err := w.Close(); err != nil {
		return nil, err
	}

	return sealed.Bytes(), nil
}

// openGeneration proves sealed opens through sealer as generation's state.
func openGeneration(sealer provider.GenerationSealer, generation string, sealed []byte) error {
	r, err := sealer.Open(generation, provider.GenerationState, bytes.NewReader(sealed))
	if err != nil {
		return err
	}

	got, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	if !bytes.Equal(got, generationState(generation)) {
		return errors.New("the generation's state opened as something else")
	}

	return nil
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// StoreID is this host's golden store: one per host, because a simulated host
// shares storage with nothing.
func (p *Provider) StoreID(context.Context) (string, error) {
	return fmt.Sprintf("simulated:%p", p.host), nil
}

// Fingerprint is this host's compatibility fingerprint for a guest of image: the
// same on every simulated host, as two identical machines' would be.
func (p *Provider) Fingerprint(_ context.Context, image string) (string, error) {
	if image == "" {
		return "", errors.New("simulated: a fingerprint is for an image, and none was named")
	}

	return digest("simulated-host", image), nil
}

// Capture publishes what a golden build's VMM would have captured, and answers its
// evidence. Only a golden build of this deployment is captured.
func (p *Provider) Capture(ctx context.Context, instance, snapshot, scope string) (provider.SnapshotEvidence, error) {
	if err := ctx.Err(); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if err := provider.CheckScope(scope); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %w", err)
	}

	builder, ours := provider.LeaseOf(instance)
	if !ours {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %s names no lease", instance)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: there is no microVM %s to capture", instance)
	}

	if r.workload != provider.WorkloadGoldenBuild {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %s was not launched as a golden build", instance)
	}

	// AN APPLICATION'S BUILD ONLY BY ITS OWN CAPTURE (#518), as a firecracker host takes it.
	if r.application != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %s is an application's build, and is captured "+
			"only naming its application and the tokens it clears", instance)
	}

	return p.captureLocked(r, builder, snapshot, scope)
}

// captureLocked publishes r's golden; the caller holds the host's lock.
func (p *Provider) captureLocked(r *record, builder, snapshot, scope string) (provider.SnapshotEvidence, error) {
	r.captured = true

	if existing, ok := p.host.goldens[snapshot]; ok {
		if existing.owner == p.owner && existing.evidence.Builder == builder {
			return existing.evidence, nil
		}

		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: snapshot %s is already published", snapshot)
	}

	ev := provider.SnapshotEvidence{
		Deployment: p.owner, Builder: builder, Scope: scope,
		Disk:        "golden-" + builder + "@g1",
		Fingerprint: digest("simulated-host", r.image),
		Record:      digest("record", builder, snapshot, scope),
		State:       digest("state", builder, snapshot),
		Memory:      digest("memory", builder, snapshot),
	}

	p.host.goldens[snapshot] = &goldenRecord{owner: p.owner, evidence: ev}

	return ev, nil
}

// golden reads the golden want names, refusing what is not it.
func (p *Provider) golden(snapshot string, want provider.SnapshotEvidence) (*goldenRecord, error) {
	if missing := want.Missing(); missing != "" {
		return nil, fmt.Errorf("simulated: %w: no %s to check it against", provider.ErrGoldenNotExpected, missing)
	}

	g, ok := p.host.goldens[snapshot]
	if !ok || g.owner != p.owner {
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrGoldenAbsent, snapshot)
	}

	if g.evidence != want {
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrGoldenNotExpected, snapshot)
	}

	return g, nil
}

// ShareGolden marks a golden fetchable by the hosts of its store.
func (p *Provider) ShareGolden(_ context.Context, snapshot string, want provider.SnapshotEvidence) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	g, err := p.golden(snapshot, want)
	if err != nil {
		return err
	}

	g.shared = true

	return nil
}

// FetchGolden succeeds when this host already holds the golden: one simulated host
// is its own store.
func (p *Provider) FetchGolden(_ context.Context, snapshot string, want provider.SnapshotEvidence) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	_, err := p.golden(snapshot, want)

	return err
}

// RemoveGolden removes this host's copy. Running workspaces restored from it keep
// running, as a real fork keeps its hard link.
func (p *Provider) RemoveGolden(_ context.Context, snapshot string, want provider.SnapshotEvidence) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	g, ok := p.host.goldens[snapshot]
	if !ok {
		return nil
	}

	if g.owner != p.owner || g.evidence != want {
		return fmt.Errorf("simulated: %w: %s", provider.ErrGoldenNotExpected, snapshot)
	}

	delete(p.host.goldens, snapshot)

	return nil
}

// GoldenDisks lists every golden family this host's store holds, with the
// deployment that owns it.
func (p *Provider) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	if err := p.inventoryError(ctx); err != nil {
		return nil, fmt.Errorf("simulated: list goldens: %w", err)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	var out []provider.GoldenDisk

	for snapshot, g := range p.host.goldens {
		out = append(out, provider.GoldenDisk{
			Builder: g.evidence.Builder, Deployment: g.owner, Snapshot: snapshot,
			Scope: g.evidence.Scope, Generations: []string{g.evidence.Disk}, Shared: g.shared,
		})
	}

	slices.SortFunc(out, func(a, b provider.GoldenDisk) int {
		switch {
		case a.Builder < b.Builder:
			return -1
		case a.Builder > b.Builder:
			return 1
		default:
			return 0
		}
	})

	return out, nil
}

// ReclaimGolden removes a golden family this deployment owns, refusing one it does
// not.
func (p *Provider) ReclaimGolden(_ context.Context, builder string) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	for snapshot, g := range p.host.goldens {
		if g.evidence.Builder != builder {
			continue
		}

		if g.owner != p.owner {
			return fmt.Errorf("simulated: golden family of %s belongs to deployment %s", builder, g.owner)
		}

		delete(p.host.goldens, snapshot)
	}

	return nil
}

// WorkspaceReady is nil unless the harness said otherwise.
func (p *Provider) WorkspaceReady(context.Context) error {
	return p.ready()
}

func (p *Provider) ready() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.notReady != nil {
		return fmt.Errorf("simulated: %w: %w", provider.ErrWorkspaceNotReady, p.notReady)
	}

	return nil
}

// FailWorkspaces makes WorkspaceReady answer err until it is called again with nil.
func (p *Provider) FailWorkspaces(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.notReady = err
}

// checkWorkspace refuses a spec that is not a workspace's, on a host that runs none.
func (p *Provider) checkWorkspace(spec provider.Spec) error {
	if err := p.ready(); err != nil {
		return err
	}

	return p.checkWorkspaceSpec(spec)
}

// checkWorkspaceSpec refuses a spec that is not a workspace's, whatever the host.
func (p *Provider) checkWorkspaceSpec(spec provider.Spec) error {
	switch {
	case spec.Workload != provider.WorkloadWorkspace || spec.Workspace == nil:
		return fmt.Errorf("simulated: %s is not a workspace's spec", spec.Name)
	case spec.JITConfig != "" || len(spec.Command) > 0:
		return fmt.Errorf("simulated: workspace %s carries a runner registration or command", spec.Name)
	case spec.Workspace.WorkspaceID == "" || spec.Workspace.Volume == "":
		return fmt.Errorf("simulated: workspace %s names no workspace or volume", spec.Name)
	}

	if _, ours := provider.LeaseOf(spec.Name); !ours {
		return fmt.Errorf("simulated: %s names no lease", spec.Name)
	}

	return p.Accepts(spec.Trust)
}

// launchUntilStopped records an instance that runs until it is destroyed or
// suspended. The caller holds nothing.
func (p *Provider) launchUntilStopped(ctx context.Context, spec provider.Spec, ws, volume string) (*provider.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := p.Accepts(spec.Trust); err != nil {
		return nil, fmt.Errorf("%w (%s)", err, spec.Name)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	return p.recordLocked(spec, ws, volume)
}

func (p *Provider) recordLocked(spec provider.Spec, ws, volume string) (*provider.Instance, error) {
	if existing, ok := p.host.instances[spec.Name]; ok {
		// THE SAME LAUNCH ASKED AGAIN is the same instance: the control plane asks
		// whenever an answer is lost.
		if existing.owner == p.owner && existing.workload == spec.Workload && existing.workspace == ws &&
			existing.volume == volume {
			return p.render(existing), nil
		}

		return nil, fmt.Errorf("simulated: an instance named %s already exists on this host (id %s)",
			spec.Name, existing.id)
	}

	// A TOKEN FOR ANOTHER REPOSITORY THAN THE WORKSPACE'S IS REFUSED BEFORE ANYTHING
	// STARTS, as the guest's document refuses it.
	if tok := deliveredToken(spec); tok != nil && !strings.EqualFold(tok.Repository, spec.Workspace.Repository) {
		return nil, fmt.Errorf("simulated: %s is workspace %s's, for %s, and was handed a token for %s", spec.Name,
			spec.Workspace.WorkspaceID, spec.Workspace.Repository, tok.Repository)
	}

	p.host.next++

	r := &record{
		id: "sim-" + strconv.Itoa(p.host.next), name: spec.Name, owner: p.owner, startedAt: p.now(),
		vcpu: spec.VCPU, memory: spec.Memory, workload: spec.Workload, workspace: ws, volume: volume,
		image: spec.Image,
	}
	if spec.Workspace != nil {
		r.previews = slices.Clone(spec.Workspace.PreviewPorts)
		r.previewURLs = slices.Clone(spec.Workspace.PreviewURLs)
		r.repository = spec.Workspace.Repository
		r.conversation, r.resume = spec.Workspace.AgentConversation, spec.Workspace.AgentResume
		r.prompt, r.permissionMode = spec.Workspace.AgentPrompt, spec.Workspace.AgentPermissionMode

		if tok := deliveredToken(spec); tok != nil {
			p.host.installLocked(r, tok, tokenByStart)
		}
	}
	p.host.instances[spec.Name] = r

	return p.render(r), nil
}

// LaunchWorkspace restores a golden into a workspace VMM and attaches its volume,
// created empty on its first VMM.
//
// ASKED AGAIN, THE SAME INSTANCE, found before anything a new restore needs is asked
// for: a launch whose answer was lost still runs whatever has become of its golden or
// of the host's readiness since, as Firecracker's does.
func (p *Provider) LaunchWorkspace(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if spec.Workspace != nil {
		if err := p.checkWorkspaceSpec(spec); err != nil {
			return nil, err
		}

		// FOUND AND ANSWERED UNDER ONE LOCK, so a destroy in between leaves nothing to
		// answer, and the launch takes the validated path below.
		p.host.mu.Lock()
		existing, ok := p.host.instances[spec.Name]

		if ok && existing.owner == p.owner && existing.workload == spec.Workload &&
			existing.workspace == spec.Workspace.WorkspaceID && existing.volume == spec.Workspace.Volume {
			defer p.host.mu.Unlock()

			// AND HANDED ITS TOKEN AGAIN, as a launch asked again delivers it (#1001), only
			// for the repository it was started for.
			if tok := deliveredToken(spec); tok != nil {
				if !strings.EqualFold(tok.Repository, existing.repository) {
					return nil, fmt.Errorf("simulated: %s is %s's, and was handed a token for %s", spec.Name,
						existing.repository, tok.Repository)
				}

				p.host.installLocked(existing, tok, tokenByStart)
			}

			return p.render(existing), nil
		}

		p.host.mu.Unlock()
	}

	if err := p.checkWorkspace(spec); err != nil {
		return nil, err
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if _, err := p.golden(snapshot, want); err != nil {
		return nil, err
	}

	volume := spec.Workspace.Volume
	if v, ok := p.host.volumes[volume]; ok && v.owner != p.owner {
		return nil, fmt.Errorf("simulated: volume %s belongs to another deployment", volume)
	} else if !ok {
		v = &volumeRecord{owner: p.owner, files: map[string]string{}}
		p.host.volumes[volume] = v

		// A NEW CHECKOUT ASKED TO CLONE HOLDS THE CLONE, as its guest would make it
		// before anything of its owner's runs (#1150): what the harness scripted for its
		// repository and ref, or the repository at the ref.
		if clone := spec.Workspace.Clone; clone != nil {
			o := p.host.cloneOutcomeLocked(spec.Workspace.Repository, clone.Ref)
			v.clone = &o

			if o.State == guestclone.Cloned {
				v.files[".git/HEAD"] = "ref: " + clone.Ref
				v.branch = clone.Ref
			}
		}
	}

	p.host.ownerIDs[spec.Workspace.WorkspaceID] = spec.Workspace.OwnerID

	return p.recordLocked(spec, spec.Workspace.WorkspaceID, volume)
}

// OwnerIDOf is the owner's GitHub id workspace's last VMM here was started with, zero for
// none.
func (h *Host) OwnerIDOf(workspace string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.ownerIDs[workspace]
}

// cloneOutcomeLocked is what a clone of repository at ref becomes on this host: what
// the harness scripted, or a clone of a commit named for both.
func (h *Host) cloneOutcomeLocked(repository, ref string) guestclone.Outcome {
	if o, ok := h.clones[strings.ToLower(repository)+"@"+ref]; ok {
		return o
	}

	return guestclone.Outcome{State: guestclone.Cloned,
		Commit: strings.TrimPrefix(digest("commit", strings.ToLower(repository), ref), "sha256:")[:40]}
}

// ScriptViewRefusal makes every later view refused for good for reason, as a source's
// host refuses one it cannot take (#1150).
func (h *Host) ScriptViewRefusal(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.viewRefusal = reason
}

// ScriptForkRefusal makes every later fork's copy refused for good for reason, as a
// fork's guest refuses one it cannot make (#1150).
func (h *Host) ScriptForkRefusal(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.forkRefusal = reason
}

// ScriptClone makes every later clone of repository at ref become o, as a guest's would:
// a refusal, or one still pending.
func (h *Host) ScriptClone(repository, ref string, o guestclone.Outcome) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.clones[strings.ToLower(repository)+"@"+ref] = o
}

// CloneOutcome says what became of a running workspace's clone, from its checkout: a
// VMM whose checkout was never asked to clone is answered NotAsked.
func (p *Provider) CloneOutcome(ctx context.Context, instance, workspace string) (provider.CloneOutcome, error) {
	if err := ctx.Err(); err != nil {
		return provider.CloneOutcome{}, err
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace || r.workspace != workspace {
		return provider.CloneOutcome{}, fmt.Errorf("simulated: %s is not workspace %s's VMM", instance, workspace)
	}

	v, ok := p.host.volumes[r.volume]
	if !ok || v.clone == nil {
		return provider.CloneOutcome{NotAsked: true}, nil
	}

	return provider.CloneOutcome{Outcome: *v.clone}, nil
}

// SuspendWorkspace copies the workspace's volume into a generation, records it,
// and then stops the VMM. Asked again for a generation it already completed, it
// answers that generation's evidence.
func (p *Provider) SuspendWorkspace(
	ctx context.Context, req provider.SuspendRequest,
) (provider.GenerationEvidence, provider.Teardown, error) {
	if err := ctx.Err(); err != nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested, err
	}

	instance, generation := req.Instance, req.Generation

	// A SUSPEND WITH NOTHING TO SEAL ITS GENERATION UNDER writes none (#514), as a real
	// backend's does.
	if req.Sealer == nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested,
			errors.New("simulated: a suspend is given no sealer, and writes no generation in the clear")
	}

	source, ours := provider.LeaseOf(instance)
	if !ours || generation == "" {
		return provider.GenerationEvidence{}, provider.TeardownRequested,
			fmt.Errorf("simulated: a suspend names a lease's instance and a generation")
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if g, ok := p.host.generations[generation]; ok {
		if g.owner != p.owner || g.evidence.Source != source {
			return provider.GenerationEvidence{}, provider.TeardownRequested,
				fmt.Errorf("simulated: generation %s is another suspend's", generation)
		}

		if r, running := p.host.instances[instance]; running && r.owner == p.owner {
			delete(p.host.instances, instance)
		}

		return g.evidence, provider.TeardownStopped, nil
	}

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace {
		return provider.GenerationEvidence{}, provider.TeardownRequested,
			fmt.Errorf("simulated: there is no workspace VMM %s to suspend", instance)
	}

	v := p.host.volumes[r.volume]

	sealed, err := sealGeneration(req.Sealer, generation)
	if err != nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested,
			fmt.Errorf("simulated: seal generation %s: %w", generation, err)
	}

	ev := provider.GenerationEvidence{
		Workspace: r.workspace, Generation: generation, Source: source,
		Fingerprint: digest("simulated-host", r.image), Record: digest("generation-record", generation),
		State: digest("generation-state", generation), Memory: digest("generation-memory", generation),
		SystemSnap: "billet-" + source + "@" + generation, VolumeSnap: r.volume + "@" + generation,
	}

	g := &generationRecord{owner: p.owner, evidence: ev, sealed: sealed}
	if v != nil {
		g.files, g.branch, g.clone = maps.Clone(v.files), v.branch, v.clone
	}

	p.host.generations[generation] = g

	delete(p.host.instances, instance)

	return ev, provider.TeardownStopped, nil
}

// ResumeWorkspace runs a generation in a new VMM, at most once: a generation a
// resume already ran is refused, whatever the ledger says.
func (p *Provider) ResumeWorkspace(
	ctx context.Context, spec provider.Spec, want provider.GenerationEvidence, sealer provider.GenerationSealer,
) (*provider.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if sealer == nil {
		return nil, errors.New("simulated: a resume is given no sealer to open its generation with")
	}

	if err := p.checkWorkspace(spec); err != nil {
		return nil, err
	}

	if missing := want.Missing(); missing != "" {
		return nil, fmt.Errorf("simulated: %w: no %s", provider.ErrGenerationNotExpected, missing)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	g, ok := p.host.generations[want.Generation]
	if !ok || g.owner != p.owner || g.evidence != want {
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrGenerationNotExpected, want.Generation)
	}

	if existing, running := p.host.instances[spec.Name]; running && existing.owner == p.owner {
		// THE SAME CHECKS AS A RENEWAL'S, before a token is handed over: this workspace's
		// VMM, for its own repository.
		if tok := deliveredToken(spec); tok != nil {
			if existing.workload != provider.WorkloadWorkspace || existing.workspace != spec.Workspace.WorkspaceID ||
				!strings.EqualFold(tok.Repository, existing.repository) {
				return nil, fmt.Errorf("simulated: %s is not workspace %s's VMM for %s", spec.Name,
					spec.Workspace.WorkspaceID, tok.Repository)
			}

			p.host.installLocked(existing, tok, tokenByStart)
		}

		return p.render(existing), nil
	}

	if g.ran {
		return nil, fmt.Errorf("simulated: generation %s already ran once and never runs again", want.Generation)
	}

	// OPENED UNDER THE RESUME'S KEY BEFORE IT IS SPENT, as a real backend proves its state
	// opens before it claims the generation: another key leaves it unspent and refused.
	if err := openGeneration(sealer, want.Generation, g.sealed); err != nil {
		return nil, fmt.Errorf("simulated: generation %s does not open under the resume's key: %w", want.Generation,
			err)
	}

	// A TOKEN FOR ANOTHER REPOSITORY IS REFUSED BEFORE THE GENERATION IS SPENT OR THE CHECKOUT
	// REPLACED, so a corrected start can still resume it.
	if tok := deliveredToken(spec); tok != nil && !strings.EqualFold(tok.Repository, spec.Workspace.Repository) {
		return nil, fmt.Errorf("simulated: %s is workspace %s's, for %s, and was handed a token for %s", spec.Name,
			spec.Workspace.WorkspaceID, spec.Workspace.Repository, tok.Repository)
	}

	g.ran = true

	p.host.volumes[spec.Workspace.Volume] = &volumeRecord{owner: p.owner, files: maps.Clone(g.files), branch: g.branch,
		clone: g.clone}

	return p.recordLocked(spec, spec.Workspace.WorkspaceID, spec.Workspace.Volume)
}

// TakeView copies a running workspace's checkout into a view.
func (p *Provider) TakeView(ctx context.Context, instance, workspace, view string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace || r.workspace != workspace {
		return "", fmt.Errorf("simulated: there is no VMM %s of workspace %s to take a view of", instance, workspace)
	}

	if p.host.viewRefusal != "" {
		return "", &provider.ForkRefused{Reason: p.host.viewRefusal}
	}

	snap := r.volume + "@view-" + view
	if _, ok := p.host.views[snap]; !ok {
		files := map[string]string{}
		if v := p.host.volumes[r.volume]; v != nil {
			files = maps.Clone(v.files)
		}

		p.host.views[snap] = files
	}

	return snap, nil
}

// ReleaseView drops a view.
func (p *Provider) ReleaseView(_ context.Context, from provider.CheckoutView) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if from.Snap != "" {
		delete(p.host.views, from.Snap)

		return nil
	}

	// NO SNAPSHOT NAMED: the view is released by its id, as a view whose answer was
	// lost is.
	for snap := range p.host.views {
		if strings.HasSuffix(snap, "@view-"+from.ID) {
			delete(p.host.views, snap)
		}
	}

	return nil
}

// ForkCheckout copies a view's files into a workspace's volume and puts it on
// branch.
func (p *Provider) ForkCheckout(ctx context.Context, instance string, from provider.CheckoutView, branch string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if branch == "" {
		return errors.New("simulated: a fork names the branch it is left on")
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if p.host.forkRefusal != "" {
		return &provider.ForkRefused{Reason: p.host.forkRefusal}
	}

	files, ok := p.host.views[from.Snap]
	if !ok {
		return fmt.Errorf("simulated: there is no view %s to fork from", from.Snap)
	}

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace {
		return fmt.Errorf("simulated: there is no workspace VMM %s to fork into", instance)
	}

	p.host.volumes[r.volume] = &volumeRecord{owner: p.owner, files: maps.Clone(files), branch: branch}

	return nil
}

// CheckoutMayHoldData answers whether a launch ever made the volume, which is when a
// guest is given it here; another deployment's is could-not-tell.
func (p *Provider) CheckoutMayHoldData(_ context.Context, volume string) (bool, error) {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	v, ok := p.host.volumes[volume]
	if ok && v.owner != p.owner {
		return false, fmt.Errorf("simulated: volume %s belongs to another deployment", volume)
	}

	return ok, nil
}

// DiscardWorkspace removes a destroyed workspace's volume and generations.
func (p *Provider) DiscardWorkspace(_ context.Context, _, volume string, generations []string) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if v, ok := p.host.volumes[volume]; ok {
		if v.owner != p.owner {
			return fmt.Errorf("simulated: volume %s belongs to another deployment", volume)
		}

		delete(p.host.volumes, volume)
	}

	for _, gen := range generations {
		if g, ok := p.host.generations[gen]; ok && g.owner == p.owner {
			delete(p.host.generations, gen)
		}
	}

	return nil
}

// WriteVolumeFile writes a file into a workspace's volume, as an agent in it would:
// the harness's way to put a checkout somewhere a suspend, a resume and a fork
// must carry.
func (h *Host) WriteVolumeFile(volume, name, content string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	v, ok := h.volumes[volume]
	if !ok {
		return fmt.Errorf("simulated: no volume %s", volume)
	}

	v.files[name] = content

	return nil
}

// VolumeFile reads a file of a workspace's volume, and the branch it is on.
func (h *Host) VolumeFile(volume, name string) (string, string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	v, ok := h.volumes[volume]
	if !ok {
		return "", "", false
	}

	content, found := v.files[name]

	return content, v.branch, found
}

// Restart removes every instance on this host and keeps its storage, as a machine
// that restarted under them would: the harness's seam for compute that vanished
// without anything billet asked.
func (h *Host) Restart() {
	h.mu.Lock()
	defer h.mu.Unlock()

	clear(h.instances)
}

// HasVolume reports whether a workspace volume exists on this host.
func (h *Host) HasVolume(volume string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	_, ok := h.volumes[volume]

	return ok
}

// The capabilities a workspace node assembles from, asserted where they are
// declared so a change to either side fails the build here.
var (
	_ provider.GoldenCapturer        = (*Provider)(nil)
	_ provider.GoldenSharer          = (*Provider)(nil)
	_ provider.GoldenFetcher         = (*Provider)(nil)
	_ provider.GoldenRemover         = (*Provider)(nil)
	_ provider.GoldenReclaimer       = (*Provider)(nil)
	_ provider.HostFingerprinter     = (*Provider)(nil)
	_ provider.GoldenStore           = (*Provider)(nil)
	_ provider.WorkspaceHost         = (*Provider)(nil)
	_ provider.WorkspaceSuspender    = (*Provider)(nil)
	_ provider.RepositoryTokenHolder = (*Provider)(nil)
)

// deliveredToken is the repository token a spec's delivery stage hands its guest, a
// copy, or nil.
func deliveredToken(spec provider.Spec) *agentauth.RepositoryToken {
	if spec.Workspace == nil || spec.Workspace.Deliveries.RepositoryToken == nil {
		return nil
	}

	tok := *spec.Workspace.Deliveries.RepositoryToken

	return &tok
}

// UpdateRepositoryToken replaces a running workspace's repository token, refusing an
// instance that is not this deployment's workspace and a token the guest's document
// refuses, as Firecracker's does.
func (p *Provider) UpdateRepositoryToken(ctx context.Context, instance, workspace string,
	tok agentauth.RepositoryToken,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := tok.Validate(); err != nil {
		return fmt.Errorf("simulated: %w", err)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace || r.workspace != workspace ||
		!strings.EqualFold(r.repository, tok.Repository) {
		return fmt.Errorf("simulated: there is no VMM %s of workspace %s, for %s, to give a repository token",
			instance, workspace, tok.Repository)
	}

	p.host.installLocked(r, &tok, tokenByRenewal)

	return nil
}

// A running workspace's secrets reach the simulated guest here, as Firecracker's do.
var _ provider.WorkspaceSecretsHolder = (*Provider)(nil)

// DeliverWorkspaceSecrets hands a running workspace's guest its whole set of secrets,
// refusing an instance that is not this deployment's workspace, as Firecracker's does: a
// simulated guest holds the set's identity alone, never a name or a value, and a set
// older than it is answered with the one it holds.
func (p *Provider) DeliverWorkspaceSecrets(ctx context.Context, instance, workspace string, set guestsecrets.Set) (
	provider.SecretsOutcome, error,
) {
	if err := ctx.Err(); err != nil {
		return provider.SecretsOutcome{}, err
	}

	if err := set.Check(); err != nil {
		return provider.SecretsOutcome{}, fmt.Errorf("simulated: %w", err)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace || r.workspace != workspace {
		return provider.SecretsOutcome{}, fmt.Errorf("simulated: there is no VMM %s of workspace %s to give its "+
			"secrets", instance, workspace)
	}

	if r.secrets != nil && r.secrets.Newer(set) {
		held := guestsecrets.Set{Epoch: r.secrets.Epoch, Sequence: r.secrets.Sequence}

		return provider.SecretsOutcome{Held: &held}, nil
	}

	held := guestsecrets.Set{Epoch: set.Epoch, Sequence: set.Sequence}
	r.secrets = &held

	return provider.SecretsOutcome{}, nil
}

// installLocked hands r's guest tok, as via says, and keeps it in the host's history.
func (h *Host) installLocked(r *record, tok *agentauth.RepositoryToken, via string) {
	r.token, r.tokenVia = tok, via
	h.installed = append(h.installed, InstalledToken{Workspace: r.workspace, Token: *tok, ByStart: via == tokenByStart})
}

// RepositoryTokensOf is every repository token a guest of workspace was handed, oldest
// first.
func (h *Host) RepositoryTokensOf(workspace string) []InstalledToken {
	h.mu.Lock()
	defer h.mu.Unlock()

	var out []InstalledToken

	for _, it := range h.installed {
		if it.Workspace == workspace {
			out = append(out, it)
		}
	}

	return out
}

// RestoredReleased reports a resumed instance released once it runs: the simulated
// backend restores no guest, so nothing in it waits to be proved unique.
func (p *Provider) RestoredReleased(ctx context.Context, instance string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	i, ok := p.host.instances[instance]

	return ok && i.owner == p.owner, nil
}

// AgentStart is the conversation the running VMM of workspace started its agent on, and
// whether it resumed it rather than began it (#1037); found is whether one runs.
func (h *Host) AgentStart(workspace string) (string, bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, r := range h.instances {
		if r.workload == provider.WorkloadWorkspace && r.workspace == workspace {
			return r.conversation, r.resume, true
		}
	}

	return "", false, false
}

// AgentTask is what the running VMM of workspace asked its agent when its conversation
// began, and how it asks for permissions (#1321); found is whether one runs.
func (h *Host) AgentTask(workspace string) (string, string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, r := range h.instances {
		if r.workload == provider.WorkloadWorkspace && r.workspace == workspace {
			return r.prompt, r.permissionMode, true
		}
	}

	return "", "", false
}

// PreviewURLs is what the guest of the running VMM of workspace was told its preview
// URLs are, and whether one runs.
func (h *Host) PreviewURLs(workspace string) ([]provider.PreviewURL, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, r := range h.instances {
		if r.workload == provider.WorkloadWorkspace && r.workspace == workspace {
			return slices.Clone(r.previewURLs), true
		}
	}

	return nil, false
}
