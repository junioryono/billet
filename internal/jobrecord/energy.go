package jobrecord

import (
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cloudenergy"
)

// EnergyEstimate is a job's energy by cloudenergy's model, false for every job
// that has no estimate.
//
// ONLY A LEASE THAT BOUGHT A SHAPE IS ESTIMATED: it ran on a machine billet
// rented, where nothing of billet's reads the host. A host-backed job with no
// energy measured is a node without node.monitoring, or a reading that failed,
// and a model standing in for either would hide it. A job whose energy was
// measured is never estimated too.
func EnergyEstimate(instanceType string, u *alloc.JobUsage, vcpu int64, d time.Duration,
	ran bool,
) (cloudenergy.Estimate, bool) {
	if instanceType == "" || !ran || (u != nil && u.Measured(alloc.UsageEnergy)) {
		return cloudenergy.Estimate{}, false
	}

	return cloudenergy.Of(vcpu, d)
}

// RecordEnergyEstimate is EnergyEstimate for one job's record.
//
// OVER THE DURATION `billet jobs stats` TAKES, from the start to GitHub's result,
// not the runtime the text report prints beside it, which runs to the lease's
// archive: one job is estimated, or not, alike in both.
func RecordEnergyEstimate(rec alloc.JobRecord, u *alloc.RecordedUsage) (cloudenergy.Estimate, bool) {
	var measured *alloc.JobUsage
	if u != nil {
		measured = &u.JobUsage
	}
	d, ran := rec.Duration()

	return EnergyEstimate(rec.InstanceType, measured, rec.VCPU, d, ran)
}

// EnergyEstimateJSON is a job's estimate in its record: the figure, what the
// model was given, and its coefficients.
type EnergyEstimateJSON struct {
	Joules          float64 `json:"joules"`
	Method          string  `json:"method"`
	VCPU            int64   `json:"vcpu"`
	DurationSeconds float64 `json:"duration_seconds"`
	Utilization     float64 `json:"assumed_utilization"`
	MinWattsPerVCPU float64 `json:"min_watts_per_vcpu"`
	MaxWattsPerVCPU float64 `json:"max_watts_per_vcpu"`
}

// EnergyEstimateJSONOf is nil for a job with no estimate.
func EnergyEstimateJSONOf(e cloudenergy.Estimate, ok bool) *EnergyEstimateJSON {
	if !ok {
		return nil
	}

	return &EnergyEstimateJSON{Joules: float64(e.Microjoules) / 1e6, Method: e.Method(), VCPU: e.VCPU,
		DurationSeconds: e.Duration.Seconds(), Utilization: e.Utilization,
		MinWattsPerVCPU: cloudenergy.MinWattsPerVCPU, MaxWattsPerVCPU: cloudenergy.MaxWattsPerVCPU}
}

// PredictionJSON is a job's prediction in its record. RuntimeSeconds and
// ErrorSeconds are null while the job has no runtime.
type PredictionJSON struct {
	MedianSeconds  float64  `json:"median_seconds"`
	P90Seconds     float64  `json:"p90_seconds"`
	Samples        int      `json:"samples"`
	Level          string   `json:"level"`
	RuntimeSeconds *float64 `json:"runtime_seconds"`
	ErrorSeconds   *float64 `json:"error_seconds"`
}

// PredictionJSONOf is a job's prediction member, nil with none.
func PredictionJSONOf(rec alloc.JobRecord) *PredictionJSON {
	p := rec.Predicted
	if p == nil {
		return nil
	}

	out := &PredictionJSON{MedianSeconds: p.Median.Seconds(), P90Seconds: p.P90.Seconds(),
		Samples: p.Samples, Level: string(p.Level)}

	if d, ok := rec.Runtime(); ok {
		runtime, off := d.Seconds(), (d - p.Median).Seconds()
		out.RuntimeSeconds, out.ErrorSeconds = &runtime, &off
	}

	return out
}
