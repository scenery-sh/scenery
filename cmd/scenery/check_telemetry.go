package main

import (
	"context"
	"math"
	"time"

	"scenery.sh/internal/devtelemetry"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/generate"
)

type checkTelemetryKey struct{}

func withCheckTelemetry(ctx context.Context, telemetry *cliTelemetryInvocation) context.Context {
	if telemetry == nil {
		return ctx
	}
	return context.WithValue(ctx, checkTelemetryKey{}, telemetry)
}

// checkRecorder collects the bounded workflow facts of one check.
type checkRecorder struct {
	detail devtelemetry.Check
	now    func() time.Time
}

func newCheckRecorder(mode string) *checkRecorder {
	return &checkRecorder{detail: devtelemetry.Check{Mode: mode, Phases: []devtelemetry.CheckPhase{}}, now: time.Now}
}

// phase starts timing name; the returned function ends it.
func (r *checkRecorder) phase(name string) func() {
	started := r.now()
	return func() {
		ms := float64(max(0, r.now().Sub(started))) / float64(time.Millisecond)
		r.detail.Phases = append(r.detail.Phases, devtelemetry.CheckPhase{Name: name, DurationMS: math.Round(ms*100) / 100})
	}
}

func (r *checkRecorder) cacheOutcome(hit bool, reason string) {
	if hit {
		r.detail.Cache = "hit"
		return
	}
	r.detail.Cache = "miss"
	switch {
	case reason == "" || reason == checkCacheHit:
		r.detail.CacheMissReason = "unknown"
	case devtelemetry.BoundedToken(reason):
		r.detail.CacheMissReason = reason
	default:
		r.detail.CacheMissReason = "other"
	}
}

func (r *checkRecorder) goVerification(stats generate.GoVerifyStats, known bool) {
	if !known {
		return
	}
	r.detail.GoVerification = &devtelemetry.GoVerification{
		ChangedModules: stats.ChangedModules, ComparedModules: stats.ComparedModules,
		Targets:            stats.Targets,
		ReusedTargets:      stats.ReusedTargets,
		IncrementalTargets: stats.IncrementalTargets,
		FullTargets:        stats.FullTargets,
		AnalyzedPackages:   stats.AnalyzedPackages,
		Packages:           stats.Packages,
	}
}

// finish records the outcome on the invocation carried by ctx, if any.
func (r *checkRecorder) finish(ctx context.Context, outcome string) {
	telemetry, _ := ctx.Value(checkTelemetryKey{}).(*cliTelemetryInvocation)
	if telemetry == nil {
		return
	}
	r.detail.Outcome = outcome
	detail := r.detail
	if detail.Valid() {
		telemetry.check = &detail
	}
}

// checkMode resolves the check workflow. Without --check or --fix, an
// explicitly declared development purpose outside CI refreshes stale managed
// artifacts; an inferred purpose never changes behavior.
func checkMode(strict, fix bool) string {
	switch {
	case strict:
		return "strict"
	case fix:
		return "fix"
	case explicitExecutionPurpose() == "development" && envpolicy.Get("CI") == "":
		return "development"
	default:
		return "read_only"
	}
}
