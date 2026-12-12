package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/scn"
)

// A compile reads a few filesystem facts that are not part of the workspace
// revision: whether a declared target directory exists, whether a module
// source path is a local directory, a symlink-free check of a declared path,
// an assistant package.json. Compile reuse replays every such observation
// before it trusts a remembered graph, so a newly created, deleted or
// replaced path invalidates the graph exactly like an edited source.

type fsObservationKind uint8

const (
	observeLstat fsObservationKind = iota + 1
	observeStat
	observeReadFile
	observeSymlinkFree
	observeAuthConfig
)

type fsObservationKey struct {
	kind fsObservationKind
	root string // symlink-free checks are anchored at root
	path string
}

type fsObservation struct {
	fsObservationKey
	outcome string
}

// compileRecorder collects the observations of one compile. Observations of
// concurrent compiles in this process reach every active recorder: extra
// observations only make reuse more conservative.
type compileRecorder struct {
	mu           sync.Mutex
	observations map[fsObservationKey]string
	// opaque marks a compile whose inputs cannot be replayed cheaply (an
	// immutable registry cache, or a path observed twice with different
	// outcomes); such a graph is never reused.
	opaque bool
}

var activeRecorders struct {
	sync.Mutex
	set   map[*compileRecorder]struct{}
	count atomic.Int32
}

func startCompileRecorder() *compileRecorder {
	recorder := &compileRecorder{observations: map[fsObservationKey]string{}}
	activeRecorders.Lock()
	if activeRecorders.set == nil {
		activeRecorders.set = map[*compileRecorder]struct{}{}
	}
	activeRecorders.set[recorder] = struct{}{}
	activeRecorders.count.Add(1)
	activeRecorders.Unlock()
	return recorder
}

// stop detaches the recorder and returns its observations in a stable order.
func (r *compileRecorder) stop() ([]fsObservation, bool) {
	activeRecorders.Lock()
	if _, ok := activeRecorders.set[r]; ok {
		delete(activeRecorders.set, r)
		activeRecorders.count.Add(-1)
	}
	activeRecorders.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	observations := make([]fsObservation, 0, len(r.observations))
	for key, outcome := range r.observations {
		observations = append(observations, fsObservation{fsObservationKey: key, outcome: outcome})
	}
	return observations, r.opaque
}

func recordObservation(key fsObservationKey, outcome string, opaque bool) {
	if activeRecorders.count.Load() == 0 {
		return
	}
	activeRecorders.Lock()
	defer activeRecorders.Unlock()
	for recorder := range activeRecorders.set {
		recorder.mu.Lock()
		if opaque {
			recorder.opaque = true
		} else if previous, ok := recorder.observations[key]; ok && previous != outcome {
			recorder.opaque = true
		} else {
			recorder.observations[key] = outcome
		}
		recorder.mu.Unlock()
	}
}

// markCompileOpaque records that the running compile consumed an input that
// reuse does not replay.
func markCompileOpaque() {
	recordObservation(fsObservationKey{}, "", true)
}

func errorOutcome(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return "missing"
	}
	return "error:" + err.Error()
}

func infoOutcome(info fs.FileInfo, err error) string {
	if err != nil {
		return errorOutcome(err)
	}
	return "type:" + strconv.FormatUint(uint64(info.Mode().Type()), 16)
}

func dataOutcome(data []byte, err error) string {
	if err != nil {
		return errorOutcome(err)
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func symlinkOutcome(err error) string {
	if err != nil {
		return "error:" + err.Error()
	}
	return "ok"
}

// authConfigOutcome is the framework auth configuration a compile projects;
// .scenery.json lies outside the workspace revision.
func authConfigOutcome(config appcfg.AuthConfig, err error) string {
	if err != nil {
		return errorOutcome(err)
	}
	data, err := json.Marshal(config)
	if err != nil {
		return "error:" + err.Error()
	}
	return dataOutcome(data, nil)
}

// observedLstat is os.Lstat for compile inputs outside the workspace revision.
func observedLstat(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	recordObservation(fsObservationKey{kind: observeLstat, path: path}, infoOutcome(info, err), false)
	return info, err
}

// observedStat is os.Stat for compile inputs outside the workspace revision.
func observedStat(path string) (fs.FileInfo, error) {
	info, err := os.Stat(path)
	recordObservation(fsObservationKey{kind: observeStat, path: path}, infoOutcome(info, err), false)
	return info, err
}

// observedReadFile is os.ReadFile for compile inputs outside the workspace
// revision.
func observedReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	recordObservation(fsObservationKey{kind: observeReadFile, path: path}, dataOutcome(data, err), false)
	return data, err
}

// observedRejectPathSymlinks is scn.RejectPathSymlinks recorded for reuse.
func observedRejectPathSymlinks(root, path string) error {
	err := scn.RejectPathSymlinks(root, path)
	recordObservation(fsObservationKey{kind: observeSymlinkFree, root: root, path: path}, symlinkOutcome(err), false)
	return err
}

// replay reports whether the observation still holds on the filesystem.
func (o fsObservation) replay() bool {
	var current string
	switch o.kind {
	case observeLstat:
		current = infoOutcome(os.Lstat(o.path))
	case observeStat:
		current = infoOutcome(os.Stat(o.path))
	case observeReadFile:
		current = dataOutcome(os.ReadFile(o.path))
	case observeSymlinkFree:
		current = symlinkOutcome(scn.RejectPathSymlinks(o.root, o.path))
	case observeAuthConfig:
		current = authConfigOutcome(discoverFrameworkAuthConfig(o.path))
	default:
		return false
	}
	return current == o.outcome
}
