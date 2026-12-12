package compiler

import (
	"sync"
	"sync/atomic"

	"scenery.sh/internal/workspacetx"
)

// Compile reuse keeps the most recent valid graphs of a long-lived process
// and hands out private copies while the workspace provably still compiles to
// them. Every compile entry point (Compile, CompileContext,
// CompileUnvalidatedContext, CompileDeclarationsUnvalidatedContext and Check)
// consults it, so the dev owner's watch scan, build preparation, dev host,
// worker rebuild planning and SQL lifecycle share one graph per root and
// revision mode instead of compiling it once each.
//
// A remembered graph is reused only when all of these hold right now:
//   - SnapshotUnchanged: source membership and declaration bytes of every
//     source directory, symlink-free source paths, and the workspace revision
//     of the same mode (implementation files in full mode; declared resource
//     inputs and scenery.lock in declarations-only mode);
//   - every filesystem fact the compile observed outside the revision
//     (target directories, module path resolution, symlink-free checks,
//     assistant packages, go.mod reads, the .scenery.json auth configuration)
//     replays to the same outcome.
//
// Graphs that are invalid, read registry packages or caches, or cannot be
// deep-copied are never remembered. Nothing is persisted. Reuse is off until
// EnableCompileReuse: a one-shot command compiles each root once, and the
// private copy would only add cost there.

var compileReuseEnabled atomic.Bool

// EnableCompileReuse turns on validated in-memory graph reuse for the rest of
// this process. Long-lived owners that compile the same root repeatedly call
// it once at startup.
func EnableCompileReuse() {
	compileReuseEnabled.Store(true)
}

const compileReuseCapacity = 8

type compileReuseKey struct {
	root             string
	declarationsOnly bool
}

type compileReuseEntry struct {
	key          compileReuseKey
	result       *Result // private; never returned to callers
	observations []fsObservation
}

var compileReuse struct {
	sync.Mutex
	entries []*compileReuseEntry // most recently used last
}

var compileReuseCount struct {
	hits, misses, stores atomic.Int64
}

// compileReuseStats counts graphs served from a validated remembered compile,
// compiles that found no reusable graph, and graphs remembered.
type compileReuseStats struct {
	hits, misses, stores int64
}

func compileReuseCounters() compileReuseStats {
	return compileReuseStats{
		hits:   compileReuseCount.hits.Load(),
		misses: compileReuseCount.misses.Load(),
		stores: compileReuseCount.stores.Load(),
	}
}

// forgetCompileReuse drops every remembered graph.
func forgetCompileReuse() {
	compileReuse.Lock()
	compileReuse.entries = nil
	compileReuse.Unlock()
}

func lookupCompileReuse(key compileReuseKey) *compileReuseEntry {
	compileReuse.Lock()
	defer compileReuse.Unlock()
	for _, entry := range compileReuse.entries {
		if entry.key == key {
			return entry
		}
	}
	return nil
}

func dropCompileReuse(stale *compileReuseEntry) {
	compileReuse.Lock()
	defer compileReuse.Unlock()
	for i, entry := range compileReuse.entries {
		if entry == stale {
			compileReuse.entries = append(compileReuse.entries[:i], compileReuse.entries[i+1:]...)
			return
		}
	}
}

func storeCompileReuse(entry *compileReuseEntry) {
	compileReuse.Lock()
	defer compileReuse.Unlock()
	kept := compileReuse.entries[:0]
	for _, existing := range compileReuse.entries {
		if existing.key != entry.key {
			kept = append(kept, existing)
		}
	}
	kept = append(kept, entry)
	if len(kept) > compileReuseCapacity {
		kept = kept[len(kept)-compileReuseCapacity:]
	}
	compileReuse.entries = kept
	compileReuseCount.stores.Add(1)
}

func (entry *compileReuseEntry) touch() {
	compileReuse.Lock()
	defer compileReuse.Unlock()
	for i, existing := range compileReuse.entries {
		if existing == entry {
			compileReuse.entries = append(append(compileReuse.entries[:i:i], compileReuse.entries[i+1:]...), entry)
			return
		}
	}
}

// reuseCompile returns a private copy of the remembered graph for key when
// the current workspace provably still compiles to it.
func reuseCompile(key compileReuseKey, mode workspacetx.ReadMode) (*Result, bool) {
	entry := lookupCompileReuse(key)
	if entry == nil {
		compileReuseCount.misses.Add(1)
		return nil, false
	}
	if !entry.current(mode) {
		dropCompileReuse(entry)
		compileReuseCount.misses.Add(1)
		return nil, false
	}
	result, ok := cloneResult(entry.result)
	if !ok {
		dropCompileReuse(entry)
		compileReuseCount.misses.Add(1)
		return nil, false
	}
	entry.touch()
	compileReuseCount.hits.Add(1)
	return result, true
}

func (entry *compileReuseEntry) current(mode workspacetx.ReadMode) bool {
	unchanged, err := snapshotUnchanged(entry.result, mode)
	if err != nil || !unchanged {
		// A snapshot error is reported by the fresh compile that follows.
		return false
	}
	for _, observation := range entry.observations {
		if !observation.replay() {
			return false
		}
	}
	return true
}

// rememberCompile keeps a private copy of a freshly compiled graph when it is
// eligible for reuse.
func rememberCompile(key compileReuseKey, result *Result, observations []fsObservation, opaque bool) {
	if opaque || !compileReusable(result) {
		return
	}
	private, ok := cloneResult(result)
	if !ok {
		return
	}
	storeCompileReuse(&compileReuseEntry{key: key, result: private, observations: observations})
}

// compileReusable admits valid local graphs only. Invalid graphs gain nothing
// (SnapshotUnchanged recompiles them) and registry-backed graphs depend on
// inputs outside the workspace.
func compileReusable(result *Result) bool {
	if result == nil || result.ContractStatus != "valid" || result.Manifest == nil || result.WorkspaceRevision == "" {
		return false
	}
	for _, source := range result.Sources {
		if source == nil || source.External {
			return false
		}
	}
	return true
}
