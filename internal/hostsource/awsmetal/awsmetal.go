// Package awsmetal is the host source for AWS bare-metal instances (ADR-030), through
// the ec2 provider's pool-host surface, so there is one EC2 client.
//
// WHAT IS MEASURED. On 2026-11-05 four metal types reached their first script 21 to
// 47 s after launch, and a launch past the account's vCPU quota was refused
// synchronously with `VcpuLimitExceeded` and started nothing (the bare-metal hosts
// record). A capacity refusal is the codes the ec2 provider already treats as one. A
// terminated instance's record in a targeted DescribeInstances is the ec2 provider's
// causal proof that an instance ended; not-found is not.
package awsmetal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awsidentity"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostsource"
	"github.com/junioryono/billet/internal/provider/ec2"
)

// Name is this source's kind.
const Name = "aws-metal"

// clientTokenWindow is how long after its first attempt a pool order may be sent again
// under its ClientToken. AWS keeps a token's record for a bounded time it does not
// state; the ec2 provider measured one still refusing a changed relaunch long after the
// fact, and ten minutes is billet's bound, far inside that. Past it, a lost answer waits
// for a person.
const clientTokenWindow = 10 * time.Minute

// hosts is the part of the ec2 provider's pool-host surface this source uses.
type hosts interface {
	Launch(ctx context.Context, l ec2.HostLaunch) (ec2.HostRecord, error)
	Find(ctx context.Context, order string) (ec2.HostRecord, bool, error)
	Describe(ctx context.Context, id string) (ec2.HostRecord, error)
	Terminate(ctx context.Context, id string) error
	Console(ctx context.Context, id string) (string, error)
	Scope() string
}

// Shape is one type a pool may order, with what it is.
type Shape struct {
	Type  string
	Arch  config.Arch
	Image string
	// Nested is a virtual type whose guests need nested virtualisation, which its
	// launch asks EC2 for; never a .metal type.
	Nested bool
}

// Source orders and releases AWS bare-metal instances in one subnet.
type Source struct {
	hosts    hosts
	location string
	shapes   map[string]Shape
	// account answers which AWS account the credentials are in now. It is asked at
	// every Scope, never kept: credentials that rotate into another account without a
	// restart would otherwise read an order placed in the first as absent in the second.
	account func(context.Context) (string, error)
	// code reads EC2's error code out of an error chain; ec2.Code outside a test.
	code func(error) (string, bool)
	// region is the provider's, whose certificate verifies an identity document, and
	// identity verifies one (Witness).
	region   string
	identity *awsidentity.Verifier
}

// Config is what a source is built from beside its provider's pool-host surface.
type Config struct {
	// Region is the provider's region, and Location the subnet's availability zone,
	// the one place this source orders in.
	Region, Location string
	Shapes           []Shape
	// Account answers which AWS account the credentials are in.
	Account func(context.Context) (string, error)
	// Identity verifies a host's identity document, without which Witness never vouches;
	// New refuses a source without it.
	Identity *awsidentity.Verifier
}

// New builds a source over a provider's pool-host surface.
func New(h *ec2.Hosts, cfg Config) (*Source, error) {
	if cfg.Identity == nil {
		return nil, errors.New("awsmetal: a source needs AWS's certificates to verify a host's identity document")
	}

	return newSource(h, cfg)
}

func newSource(h hosts, cfg Config) (*Source, error) {
	location, shapes, account := cfg.Location, cfg.Shapes, cfg.Account
	if cfg.Region == "" {
		return nil, errors.New("awsmetal: a source needs its region, whose certificate verifies an identity document")
	}
	if account == nil {
		return nil, errors.New("awsmetal: a source needs to know its account, because a shared subnet has several")
	}
	if location == "" {
		return nil, errors.New("awsmetal: a source needs the availability zone its subnet is in")
	}
	byType := make(map[string]Shape, len(shapes))
	for _, s := range shapes {
		if s.Type == "" || s.Image == "" || s.Arch == "" {
			return nil, fmt.Errorf("awsmetal: shape %+v needs a type, an architecture and an image", s)
		}
		// A .METAL TYPE HAS KVM WITHOUT ASKING, and a virtual one has none unless its
		// launch asks: a shape saying otherwise would rent a host no guest can start on.
		if s.Nested == config.MetalType(s.Type) {
			return nil, fmt.Errorf("awsmetal: shape %s is nested %v, and a type is nested exactly when it is not "+
				".metal", s.Type, s.Nested)
		}
		if _, dup := byType[s.Type]; dup {
			return nil, fmt.Errorf("awsmetal: shape %s is declared twice", s.Type)
		}
		byType[s.Type] = s
	}
	if len(byType) == 0 {
		return nil, errors.New("awsmetal: a source needs at least one shape")
	}

	return &Source{hosts: h, location: location, shapes: byType, code: ec2.Code, account: account,
		region: cfg.Region, identity: cfg.Identity}, nil
}

var _ hostsource.Source = (*Source)(nil)

// Name is the source's kind.
func (s *Source) Name() string { return Name }

// Scope is the account the credentials are in, the provider's region and subnet, and
// this source's zone. THE ACCOUNT IS PART OF IT because a shared subnet admits several
// accounts, each blind to the others' instances: credentials that changed account
// would read an order back as absent and launch it again.
func (s *Source) Scope(ctx context.Context) (string, error) {
	id, err := s.account(ctx)
	if err != nil {
		return "", fmt.Errorf("awsmetal: which account the credentials are in: %w", err)
	}
	if id == "" {
		return "", errors.New("awsmetal: the credentials named no account")
	}

	return "aws:" + id + ":" + strings.TrimPrefix(s.hosts.Scope(), "aws:") + ":" + s.location, nil
}

// Terms are on-demand EC2's: billed by the second, and a launch measured reaching its
// first script within a minute. The lead time to a registered node is not measured. EC2
// answers `terminated` for an instance it took back, which Gone reads as gone, so a
// released order closes without a person.
func (s *Source) Terms(shape string) (hostsource.Terms, error) {
	if _, ok := s.shapes[shape]; !ok {
		return hostsource.Terms{}, fmt.Errorf("awsmetal: %s is not a declared shape", shape)
	}

	return hostsource.Terms{
		LeadTime: time.Minute, BillingUnit: time.Second, IdempotentFor: clientTokenWindow, ConfirmsGone: true,
	}, nil
}

// Order launches one host of a declared shape in this source's zone.
func (s *Source) Order(ctx context.Context, req hostsource.Request) (hostsource.Host, error) {
	shape, ok := s.shapes[req.Shape]
	switch {
	case !ok:
		return hostsource.Host{}, fmt.Errorf("%w: awsmetal: %s is not a declared shape", hostsource.ErrNotSent, req.Shape)
	case req.Arch != "" && req.Arch != shape.Arch:
		return hostsource.Host{}, fmt.Errorf("%w: awsmetal: %s is %s, not %s", hostsource.ErrNotSent, req.Shape, shape.Arch, req.Arch)
	case req.Location != "" && req.Location != s.location:
		return hostsource.Host{}, fmt.Errorf("%w: awsmetal: this source orders in %s, not %s",
			hostsource.ErrNotSent, s.location, req.Location)
	}
	rec, err := s.hosts.Launch(ctx, ec2.HostLaunch{
		Order:                req.Order,
		InstanceType:         shape.Type,
		Image:                shape.Image,
		NestedVirtualization: shape.Nested,
		UserData:             req.Boot.Reveal(),
	})
	if err != nil {
		return hostsource.Host{}, s.refusal(err)
	}

	return s.host(rec), nil
}

// Find reads back the host an order launched.
func (s *Source) Find(ctx context.Context, order string) (hostsource.Host, bool, error) {
	rec, ok, err := s.hosts.Find(ctx, order)
	if err != nil || !ok {
		return hostsource.Host{}, ok, err
	}

	return s.host(rec), true, nil
}

// Describe reads one host.
func (s *Source) Describe(ctx context.Context, id string) (hostsource.Host, error) {
	rec, err := s.hosts.Describe(ctx, id)
	if err != nil {
		return hostsource.Host{}, err
	}

	return s.host(rec), nil
}

// Gone is gone only on EC2's own `terminated` record for that instance. Not found is
// could-not-tell: DescribeInstances is eventually consistent.
func (s *Source) Gone(ctx context.Context, id string) (hostsource.Presence, error) {
	rec, err := s.hosts.Describe(ctx, id)
	switch {
	case errors.Is(err, ec2.ErrHostNotFound):
		return hostsource.PresenceUnknown, nil
	case err != nil:
		return hostsource.PresenceUnknown, err
	case rec.State == "terminated":
		return hostsource.PresenceGone, nil
	case rec.State == "":
		return hostsource.PresenceUnknown, nil
	}

	return hostsource.PresencePresent, nil
}

// Release terminates the instance the proof names.
func (s *Source) Release(ctx context.Context, proof hostsource.ReleaseProof) error {
	if err := proof.For(proof.Host()); err != nil {
		return err
	}

	return s.hosts.Terminate(ctx, proof.Host())
}

func (s *Source) host(rec ec2.HostRecord) hostsource.Host {
	return hostsource.Host{
		ID:       rec.ID,
		Order:    rec.Order,
		Shape:    rec.InstanceType,
		Location: s.location,
		State:    stateOf(rec.State),
	}
}

// stateOf maps EC2's instance states; anything else is could-not-tell.
func stateOf(state string) hostsource.State {
	switch state {
	case "pending":
		return hostsource.StateProvisioning
	case "running":
		return hostsource.StateRunning
	case "stopping", "stopped":
		// billet never stops a pool host, so one that stopped will not serve again.
		return hostsource.StateFailed
	case "shutting-down", "terminated":
		return hostsource.StateReleasing
	}

	return hostsource.StateUnknown
}

// refusal turns EC2's synchronous refusals into the contract's answers.
func (s *Source) refusal(err error) error {
	if errors.Is(err, ec2.ErrLaunchNotSent) {
		return fmt.Errorf("%w: %w", hostsource.ErrNotSent, err)
	}
	code, ok := s.code(err)
	if !ok {
		return err
	}
	switch {
	case ec2.CapacityRefusal(code):
		return fmt.Errorf("%w: %w", hostsource.ErrNoStock, err)
	case code == "VcpuLimitExceeded":
		// MEASURED 2026-11-05: a launch past the running-instance vCPU quota.
		return fmt.Errorf("%w: %w", hostsource.ErrQuota, err)
	case code == "UnauthorizedOperation":
		return fmt.Errorf("%w: %w", hostsource.ErrRefused, err)
	}

	return err
}
