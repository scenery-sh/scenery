package devtelemetry

import (
	"math"
	"slices"
)

// Check describes the workflow of one `scenery check` invocation. Every field
// is a bounded vocabulary token or a count: no paths, arguments or messages.
type Check struct {
	// Mode is read_only (default), strict (--check), fix (--fix) or
	// development (explicit development purpose refreshing managed artifacts).
	Mode string `json:"mode"`
	// Cache is hit, miss or bypass (a check the result cache cannot answer,
	// such as a rolling-upgrade proof).
	Cache string `json:"cache"`
	// CacheMissReason is a bounded token naming why the cache missed.
	CacheMissReason string       `json:"cache_miss_reason,omitempty"`
	Outcome         string       `json:"outcome"`
	Phases          []CheckPhase `json:"phases"`
	// Compilations counts contract compilations the check performed.
	Compilations int `json:"compilations"`
	// RefreshedFiles counts managed generated files the check rewrote.
	RefreshedFiles int `json:"refreshed_files"`
	// GoVerification is present only when the check analyzed Go targets and
	// observed their reuse; absence means unknown, never zero.
	GoVerification *GoVerification `json:"go_verification,omitempty"`
}

// CheckPhase is the wall time of one check phase.
type CheckPhase struct {
	Name       string  `json:"name"`
	DurationMS float64 `json:"duration_ms"`
}

// GoVerification counts Go verification targets and packages one check
// observed. Targets are Go build targets, not Scenery modules.
type GoVerification struct {
	ComparedModules    int `json:"compared_modules,omitempty"`
	ChangedModules     int `json:"changed_modules,omitempty"`
	Targets            int `json:"targets"`
	ReusedTargets      int `json:"reused_targets"`
	IncrementalTargets int `json:"incremental_targets"`
	FullTargets        int `json:"full_targets"`
	// AnalyzedPackages counts packages type-checked by this check;
	// Packages counts the packages the verified targets comprise.
	AnalyzedPackages int `json:"analyzed_packages"`
	Packages         int `json:"packages"`
}

// CheckPhaseNames is the closed vocabulary of check phases.
var CheckPhaseNames = []string{"cache_lookup", "compile", "generate", "recompile", "implementation_check", "worker_bundle", "rolling_upgrade", "cache_record"}

var (
	checkModes    = []string{"read_only", "strict", "fix", "development"}
	checkCaches   = []string{"hit", "miss", "bypass"}
	checkOutcomes = []string{"valid", "invalid", "error"}
)

// Valid reports whether c uses only the closed vocabulary and sane counts, so
// a reader can drop a foreign or corrupt detail without losing the record.
func (c *Check) Valid() bool {
	if c == nil || !slices.Contains(checkModes, c.Mode) || !slices.Contains(checkCaches, c.Cache) || !slices.Contains(checkOutcomes, c.Outcome) {
		return false
	}
	if c.CacheMissReason != "" && (c.Cache != "miss" || !BoundedToken(c.CacheMissReason)) {
		return false
	}
	if c.Compilations < 0 || c.RefreshedFiles < 0 || len(c.Phases) > len(CheckPhaseNames) {
		return false
	}
	for _, phase := range c.Phases {
		if !slices.Contains(CheckPhaseNames, phase.Name) || phase.DurationMS < 0 || math.IsNaN(phase.DurationMS) || math.IsInf(phase.DurationMS, 0) {
			return false
		}
	}
	if g := c.GoVerification; g != nil {
		if g.ChangedModules < 0 || g.ComparedModules < g.ChangedModules || g.Targets < 0 || g.ReusedTargets < 0 || g.IncrementalTargets < 0 || g.FullTargets < 0 || g.AnalyzedPackages < 0 || g.Packages < 0 ||
			g.ReusedTargets+g.IncrementalTargets+g.FullTargets != g.Targets || g.AnalyzedPackages > g.Packages {
			return false
		}
	}
	return true
}

// BoundedToken accepts short lower-case snake_case vocabulary tokens.
func BoundedToken(value string) bool {
	if value == "" || len(value) > 48 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}
