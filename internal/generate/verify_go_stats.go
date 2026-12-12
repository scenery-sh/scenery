package generate

import (
	"sync"

	"scenery.sh/internal/compiler"
)

// GoVerifyStats counts what the incremental Go verification of one compiler
// result did. Targets are Go build targets, not Scenery modules.
type GoVerifyStats struct {
	ComparedModules    int
	ChangedModules     int
	Targets            int
	ReusedTargets      int
	IncrementalTargets int
	FullTargets        int
	AnalyzedPackages   int
	Packages           int
}

var goVerifyTrackers sync.Map // *compiler.Result -> *goVerifyTracker

type goVerifyTracker struct {
	mu         sync.Mutex
	stats      GoVerifyStats
	observed   bool
	incomplete bool
}

// TrackGoVerify observes the incremental Go verification of result until the
// returned function is called. That function reports the counts and whether
// every target's verification was observed completely; an implementation
// proof, a result without Go targets, or a failed target analysis whose
// package count is unknown reports false, which callers treat as unknown.
func TrackGoVerify(result *compiler.Result) func() (GoVerifyStats, bool) {
	if result == nil {
		return func() (GoVerifyStats, bool) { return GoVerifyStats{}, false }
	}
	tracker := &goVerifyTracker{}
	goVerifyTrackers.Store(result, tracker)
	return func() (GoVerifyStats, bool) {
		goVerifyTrackers.CompareAndDelete(result, tracker)
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		return tracker.stats, tracker.observed && !tracker.incomplete
	}
}

// recordModuleContracts counts current module instances against the previous
// successful verification. App-level resources have a separate digest.
func recordModuleContracts(result *compiler.Result, current, previous map[string]string) {
	value, ok := goVerifyTrackers.Load(result)
	if !ok || len(previous) == 0 {
		return
	}
	tracker := value.(*goVerifyTracker)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for module, digest := range current {
		if module == "app" {
			continue
		}
		tracker.stats.ComparedModules++
		if previous[module] != digest {
			tracker.stats.ChangedModules++
		}
	}
}

type goVerifyOutcome int

const (
	goVerifyFailed goVerifyOutcome = iota
	goVerifyReused
	goVerifyIncremental
	goVerifyFull
)

// recordGoVerifyTarget adds one target's outcome to result's tracker, if any.
// analyzed and packages count the target's type-checked and total packages.
func recordGoVerifyTarget(result *compiler.Result, outcome goVerifyOutcome, analyzed, packages int) {
	value, ok := goVerifyTrackers.Load(result)
	if !ok {
		return
	}
	tracker := value.(*goVerifyTracker)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.observed = true
	if outcome == goVerifyFailed {
		tracker.incomplete = true
		return
	}
	stats := &tracker.stats
	stats.Targets++
	switch outcome {
	case goVerifyReused:
		stats.ReusedTargets++
	case goVerifyIncremental:
		stats.IncrementalTargets++
	case goVerifyFull:
		stats.FullTargets++
	}
	stats.AnalyzedPackages += analyzed
	stats.Packages += max(packages, analyzed)
}
