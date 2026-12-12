package telemetryreport

import (
	"math"
	"sort"
	"time"

	"scenery.sh/internal/devtelemetry"
)

// TimeToGreenDefinition states what CheckReport.TimeToGreen measures.
const TimeToGreenDefinition = "Per app, a red episode starts at the start of the first failed scenery check completion (nonzero exit, excluding usage errors) after a success or the window start, and ends at the completion (start + duration) of that app's next successful check. Unattributed records and episodes still red at the window end are counted, not timed."

// CheckReport aggregates `scenery check` completions in the window. Records
// counts every check completion; Detailed those carrying workflow detail,
// which older producers did not record. Phase and cache timings use detailed
// records only.
type CheckReport struct {
	Records          int                 `json:"records"`
	Detailed         int                 `json:"detailed"`
	Modes            []Count             `json:"modes"`
	Cache            []CheckCacheTiming  `json:"cache"`
	CacheMissReasons []Count             `json:"cache_miss_reasons"`
	Phases           []StepTiming        `json:"phases"`
	Compilations     int                 `json:"compilations"`
	RefreshedFiles   int                 `json:"refreshed_files"`
	GoVerification   CheckGoVerification `json:"go_verification"`
	TimeToGreen      TimeToGreen         `json:"time_to_green"`
}

// CheckCacheTiming times whole check completions by cache outcome.
type CheckCacheTiming struct {
	Cache string `json:"cache"`
	Timing
}

// CheckGoVerification sums the Go verification counts of the Samples checks
// that observed them. Targets are Go build targets, not Scenery modules.
type CheckGoVerification struct {
	ComparedModules    int `json:"compared_modules"`
	ChangedModules     int `json:"changed_modules"`
	Samples            int `json:"samples"`
	Targets            int `json:"targets"`
	ReusedTargets      int `json:"reused_targets"`
	IncrementalTargets int `json:"incremental_targets"`
	FullTargets        int `json:"full_targets"`
	AnalyzedPackages   int `json:"analyzed_packages"`
	Packages           int `json:"packages"`
}

// TimeToGreen measures red check episodes; see TimeToGreenDefinition.
type TimeToGreen struct {
	Definition string `json:"definition"`
	RecoveryTiming
	// UnattributedFailures counts failed checks without an app identity.
	UnattributedFailures int                 `json:"unattributed_failures"`
	Apps                 []AppRecoveryTiming `json:"apps"`
}

// RecoveryTiming summarizes red episodes: percentiles describe recovered
// episodes only, and p95 is null below 20 samples.
type RecoveryTiming struct {
	Recovered             int    `json:"recovered"`
	Unresolved            int    `json:"unresolved"`
	FailedChecks          int    `json:"failed_checks"`
	PercentileSampleCount int    `json:"percentile_sample_count"`
	P50MS                 *int64 `json:"p50_ms"`
	P95MS                 *int64 `json:"p95_ms"`
}

type AppRecoveryTiming struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	RecoveryTiming
}

// checkSample is one check completion kept until episodes are ordered.
type checkSample struct {
	at       time.Time
	end      time.Time
	ok       bool
	usageErr bool
}

type checkAccumulator struct {
	report  CheckReport
	modes   map[string]int
	misses  map[string]int
	cache   map[string]*timingAccumulator
	phases  map[string]*timingAccumulator
	byApp   map[string][]checkSample
	appName map[string]string
}

func newCheckAccumulator() *checkAccumulator {
	return &checkAccumulator{modes: map[string]int{}, misses: map[string]int{}, cache: map[string]*timingAccumulator{}, phases: map[string]*timingAccumulator{}, byApp: map[string][]checkSample{}, appName: map[string]string{}}
}

// add takes one deduplicated, in-window check completion.
func (a *checkAccumulator) add(record cliRecord) {
	a.report.Records++
	ok := record.ExitCode == 0
	sample := checkSample{at: record.At, end: record.At.Add(time.Duration(record.DurationMS) * time.Millisecond), ok: ok, usageErr: record.DiagnosticCode == "SCN8001"}
	if record.App == nil || record.App.ID == "" {
		if !ok && !sample.usageErr {
			a.report.TimeToGreen.UnattributedFailures++
		}
	} else {
		a.byApp[record.App.ID] = append(a.byApp[record.App.ID], sample)
		a.appName[record.App.ID] = record.App.Name
	}
	detail := record.Check
	if detail == nil || !detail.Valid() {
		return
	}
	a.report.Detailed++
	a.modes[detail.Mode]++
	if detail.CacheMissReason != "" {
		a.misses[detail.CacheMissReason]++
	}
	cliTimingGroup(a.cache, detail.Cache).add(record.DurationMS, ok)
	for _, phase := range detail.Phases {
		// Phases are timed whatever the check's verdict: a failing compile
		// still spent its time.
		cliTimingGroup(a.phases, phase.Name).add(int64(math.Round(phase.DurationMS)), true)
	}
	a.report.Compilations += detail.Compilations
	a.report.RefreshedFiles += detail.RefreshedFiles
	if g := detail.GoVerification; g != nil {
		v := &a.report.GoVerification
		v.Samples++
		v.ComparedModules += g.ComparedModules
		v.ChangedModules += g.ChangedModules
		v.Targets += g.Targets
		v.ReusedTargets += g.ReusedTargets
		v.IncrementalTargets += g.IncrementalTargets
		v.FullTargets += g.FullTargets
		v.AnalyzedPackages += g.AnalyzedPackages
		v.Packages += g.Packages
	}
}

func (a *checkAccumulator) finish() CheckReport {
	report := a.report
	report.Modes = sortedCounts(a.modes, 0)
	report.CacheMissReasons = sortedCounts(a.misses, 0)
	report.Cache = []CheckCacheTiming{}
	for cache, acc := range a.cache {
		report.Cache = append(report.Cache, CheckCacheTiming{Cache: cache, Timing: acc.timing()})
	}
	sort.Slice(report.Cache, func(i, j int) bool { return report.Cache[i].Cache < report.Cache[j].Cache })
	report.Phases = []StepTiming{}
	for _, name := range devtelemetry.CheckPhaseNames {
		if acc := a.phases[name]; acc != nil {
			timing := acc.timing()
			if timing.PercentileSampleCount < 20 {
				timing.P95MS = nil
			}
			report.Phases = append(report.Phases, StepTiming{Step: name, Timing: timing})
		}
	}
	report.TimeToGreen.Definition = TimeToGreenDefinition
	report.TimeToGreen.Apps = []AppRecoveryTiming{}
	var all []int64
	for id, samples := range a.byApp {
		durations, recovery := checkEpisodes(samples)
		all = append(all, durations...)
		if recovery.Recovered+recovery.Unresolved == 0 {
			continue
		}
		report.TimeToGreen.Apps = append(report.TimeToGreen.Apps, AppRecoveryTiming{ID: id, Name: a.appName[id], RecoveryTiming: recovery})
		total := &report.TimeToGreen.RecoveryTiming
		total.Recovered += recovery.Recovered
		total.Unresolved += recovery.Unresolved
		total.FailedChecks += recovery.FailedChecks
	}
	setRecoveryPercentiles(&report.TimeToGreen.RecoveryTiming, all)
	sort.Slice(report.TimeToGreen.Apps, func(i, j int) bool {
		a, b := report.TimeToGreen.Apps[i], report.TimeToGreen.Apps[j]
		if a.Recovered+a.Unresolved != b.Recovered+b.Unresolved {
			return a.Recovered+a.Unresolved > b.Recovered+b.Unresolved
		}
		return a.ID < b.ID
	})
	return report
}

// checkEpisodes orders one app's checks by start and returns the recovered
// episode durations with their summary.
func checkEpisodes(samples []checkSample) ([]int64, RecoveryTiming) {
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].at.Before(samples[j].at) })
	var durations []int64
	var recovery RecoveryTiming
	var redSince time.Time
	red := false
	for _, sample := range samples {
		switch {
		case sample.usageErr:
			continue
		case !sample.ok:
			recovery.FailedChecks++
			if !red {
				red, redSince = true, sample.at
			}
		case red:
			red = false
			recovery.Recovered++
			durations = append(durations, max(0, sample.end.Sub(redSince).Milliseconds()))
		}
	}
	if red {
		recovery.Unresolved++
	}
	setRecoveryPercentiles(&recovery, durations)
	return durations, recovery
}

func setRecoveryPercentiles(recovery *RecoveryTiming, durations []int64) {
	p := percentiles(durations, 50, 95)
	recovery.PercentileSampleCount = len(durations)
	recovery.P50MS, recovery.P95MS = p[0], p[1]
	if len(durations) < 20 {
		recovery.P95MS = nil
	}
}
