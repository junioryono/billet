package alloc

import "github.com/junioryono/billet/internal/lease"

// The lease vocabulary lives in internal/lease, so the node wire and the node
// runtime can name a lease without importing the ledger writer. These aliases
// keep every existing caller compiling; #356 Phase 2 removes them once the
// callers name lease directly.
type (
	Phase            = lease.Phase
	Lease            = lease.Lease
	ImageCache       = lease.ImageCache
	ActionsCache     = lease.ActionsCache
	BuildCache       = lease.BuildCache
	BuildCaches      = lease.BuildCaches
	CacheObservation = lease.CacheObservation
	CacheStoreReport = lease.CacheStoreReport
	CacheStoreState  = lease.CacheStoreState
	CacheStoreReason = lease.CacheStoreReason
	Disruption       = lease.Disruption
	JobUsage         = lease.JobUsage
	UsageSeries      = lease.UsageSeries
	JobCounters      = lease.JobCounters
	JobDestinations  = lease.JobDestinations
	JobDestination   = lease.JobDestination
	TapTotals        = lease.TapTotals
	// DestinationOpening is a job's traffic to one destination in one bucket of
	// when its connections opened.
	DestinationOpening = lease.DestinationOpening
	GuestReport        = lease.GuestReport
	JobEgress          = lease.JobEgress
	EgressRefusal      = lease.EgressRefusal
	EgressNames        = lease.EgressNames
	EgressDenial       = lease.EgressDenial
)

const (
	PhaseCapacity           = lease.PhaseCapacity
	PhaseAssigned           = lease.PhaseAssigned
	PhaseLaunching          = lease.PhaseLaunching
	PhaseOnline             = lease.PhaseOnline
	PhaseBusy               = lease.PhaseBusy
	PhaseCustody            = lease.PhaseCustody
	PhaseTeardown           = lease.PhaseTeardown
	PhaseQuarantine         = lease.PhaseQuarantine
	PhaseDone               = lease.PhaseDone
	PhaseFailed             = lease.PhaseFailed
	ImageCacheWarm          = lease.ImageCacheWarm
	ImageCacheCold          = lease.ImageCacheCold
	ImageCacheUnavailable   = lease.ImageCacheUnavailable
	ImageCacheUnused        = lease.ImageCacheUnused
	ImageCacheBypassed      = lease.ImageCacheBypassed
	ActionsCacheServed      = lease.ActionsCacheServed
	ActionsCacheSpliced     = lease.ActionsCacheSpliced
	ActionsCacheDisabled    = lease.ActionsCacheDisabled
	ActionsCacheUnavailable = lease.ActionsCacheUnavailable
	ActionsCacheOff         = lease.ActionsCacheOff
	ActionsCacheUnused      = lease.ActionsCacheUnused
	ActionsCacheBypassed    = lease.ActionsCacheBypassed
	BuildCacheWarm          = lease.BuildCacheWarm
	BuildCacheCold          = lease.BuildCacheCold
	BuildCacheDisabled      = lease.BuildCacheDisabled
	BuildCacheUnavailable   = lease.BuildCacheUnavailable
	BuildCacheUnused        = lease.BuildCacheUnused
	BuildCacheBypassed      = lease.BuildCacheBypassed
	CacheStoreClosed        = lease.CacheStoreClosed
	CacheStoreOpen          = lease.CacheStoreOpen
	CacheStoreProbation     = lease.CacheStoreProbation
	CacheStoreTimeout       = lease.CacheStoreTimeout
	CacheStoreError         = lease.CacheStoreError
	DisruptionNodeForgotten = lease.DisruptionNodeForgotten
	DisruptionGuestAbsent   = lease.DisruptionGuestAbsent
	DisruptionReclaimed     = lease.DisruptionReclaimed
	DisruptionHeldPastLimit = lease.DisruptionHeldPastLimit
	DisruptionRootPoolFull  = lease.DisruptionRootPoolFull
	// RootPoolFullReason marks a job its node stopped because the pool its root disk
	// was on ran out of space (ADR-033). An older plane reads it as an external
	// party's reason, a reclaim, which is a re-run cause too.
	RootPoolFullReason = lease.RootPoolFullReason
	// DisruptionEgressUnrestored and EgressUnrestoredReason mark a job its node stopped
	// because its allowlist's rules had gone and could not be put back (#1450). An older
	// plane reads the reason as an external party's, a reclaim, which is a re-run cause too.
	DisruptionEgressUnrestored = lease.DisruptionEgressUnrestored
	EgressUnrestoredReason     = lease.EgressUnrestoredReason
	UsageCPU                   = lease.UsageCPU
	UsageMemory                = lease.UsageMemory
	UsageOOM                   = lease.UsageOOM
	UsageIO                    = lease.UsageIO
	UsageNet                   = lease.UsageNet
	UsageThreads               = lease.UsageThreads
	UsagePressure              = lease.UsagePressure
	UsageEnergy                = lease.UsageEnergy
	EnergyRAPL                 = lease.EnergyRAPL
	EnergyRAPLUnsplit          = lease.EnergyRAPLUnsplit
	EnergyProcess              = lease.EnergyProcess
	EnergyMeter                = lease.EnergyMeter
	UsageSourceHost            = lease.UsageSourceHost
	UsageSeriesCodec           = lease.UsageSeriesCodec
	UsageSeriesCodecClocked    = lease.UsageSeriesCodecClocked
	UsageSeriesCodecGaps       = lease.UsageSeriesCodecGaps
	MaxUsageSeriesBytes        = lease.MaxUsageSeriesBytes
	MaxJobDestinations         = lease.MaxJobDestinations
	MaxDestinationOpenings     = lease.MaxDestinationOpenings
	SlowReplyMillis            = lease.SlowReplyMillis
	GuestReportCodec           = lease.GuestReportCodec
	MaxEgressRefusedNames      = lease.MaxEgressRefusedNames
	MaxEgressDenied            = lease.MaxEgressDenied
	MaxEgressNamedAddrs        = lease.MaxEgressNamedAddrs
	MaxEgressNamesPerAddr      = lease.MaxEgressNamesPerAddr
	MaxGuestReportBytes        = lease.MaxGuestReportBytes
	TestResultsCodec           = lease.TestResultsCodec
	MaxTestResultsBytes        = lease.MaxTestResultsBytes
)

// ErrLeaseNotFound means the lease does not exist, or is already terminal.
var ErrLeaseNotFound = lease.ErrLeaseNotFound
