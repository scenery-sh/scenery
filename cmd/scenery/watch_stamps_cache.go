package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"scenery.sh/internal/app"
	"scenery.sh/internal/atomicfile"
)

const watchStampCacheVersion = 1

type persistedFileStamp struct {
	ModTimeNano int64    `json:"mt"`
	ChangeTime  int64    `json:"ct"`
	Device      uint64   `json:"dv"`
	Inode       uint64   `json:"in"`
	Size        int64    `json:"sz"`
	Mode        uint32   `json:"md"`
	Hash        string   `json:"h"`
	Embed       bool     `json:"em,omitempty"`
	GoEmbeds    []string `json:"ge,omitempty"`
}

type watchStampCacheFile struct {
	Version          int                           `json:"version"`
	Files            map[string]persistedFileStamp `json:"files"`
	GeneratedContent map[string]persistedFileStamp `json:"generated_content,omitempty"`
	CompilerFiles    map[string]persistedFileStamp `json:"compiler_files,omitempty"`
}

func watchStampCachePath(root string) string {
	return filepath.Join(root, ".scenery", "cache", "watch-stamps.json")
}

// loadWatchStampCache reloads persisted file metadata/hashes from the previous
// dev session so the initial watch scan can reuse content hashes via
// reusableStamp (which verifies ctime, device, inode, size, mode, and mtime).
func loadWatchStampCache(root string) fileSnapshot {
	path := watchStampCachePath(root)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fileSnapshot{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}
	}
	var cached watchStampCacheFile
	if err := json.Unmarshal(data, &cached); err != nil || cached.Version != watchStampCacheVersion {
		return fileSnapshot{}
	}
	snapshot := fileSnapshot{
		files:            make(map[string]fileStamp, len(cached.Files)),
		generatedContent: make(map[string]fileStamp, len(cached.GeneratedContent)),
		compilerFiles:    make(map[string]fileStamp, len(cached.CompilerFiles)),
	}
	for rel, item := range cached.Files {
		if app.IsConfigFilename(filepath.Base(rel)) {
			continue
		}
		stamp := item.toFileStamp()
		snapshot.files[rel] = stamp
		if filepath.Ext(rel) == ".go" {
			storeGoEmbedPatterns(filepath.Join(root, filepath.FromSlash(rel)), stamp, item.GoEmbeds)
		}
	}
	for rel, item := range cached.GeneratedContent {
		snapshot.generatedContent[rel] = item.toFileStamp()
	}
	for rel, item := range cached.CompilerFiles {
		snapshot.compilerFiles[rel] = item.toFileStamp()
	}
	return snapshot
}

// saveWatchStampCache atomically persists file stamps from snapshot so future
// `scenery up` runs avoid re-reading and re-hashing unchanged files.
func saveWatchStampCache(root string, snapshot fileSnapshot) {
	payload, ok := buildWatchStampCachePayload(root, snapshot)
	if !ok {
		return
	}
	writeWatchStampCachePayload(root, payload)
}

// saveWatchStampCacheAsync snapshots the stamp maps synchronously (so later
// mutations to snapshot cannot race) and writes the JSON file in the background.
func saveWatchStampCacheAsync(root string, snapshot fileSnapshot) {
	payload, ok := buildWatchStampCachePayload(root, snapshot)
	if !ok {
		return
	}
	go writeWatchStampCachePayload(root, payload)
}

func buildWatchStampCachePayload(root string, snapshot fileSnapshot) (watchStampCacheFile, bool) {
	if len(snapshot.files) == 0 {
		return watchStampCacheFile{}, false
	}
	payload := watchStampCacheFile{
		Version:          watchStampCacheVersion,
		Files:            make(map[string]persistedFileStamp, len(snapshot.files)),
		GeneratedContent: make(map[string]persistedFileStamp, len(snapshot.generatedContent)),
		CompilerFiles:    make(map[string]persistedFileStamp, len(snapshot.compilerFiles)),
	}
	for rel, stamp := range snapshot.files {
		if app.IsConfigFilename(filepath.Base(rel)) {
			continue
		}
		entry := persistedFromFileStamp(stamp)
		if filepath.Ext(rel) == ".go" {
			if patterns, ok := cachedGoEmbedPatterns(filepath.Join(root, filepath.FromSlash(rel)), stamp); ok && len(patterns) > 0 {
				entry.GoEmbeds = patterns
			}
		}
		payload.Files[rel] = entry
	}
	for rel, stamp := range snapshot.generatedContent {
		payload.GeneratedContent[rel] = persistedFromFileStamp(stamp)
	}
	for rel, stamp := range snapshot.compilerFiles {
		payload.CompilerFiles[rel] = persistedFromFileStamp(stamp)
	}
	return payload, true
}

func writeWatchStampCachePayload(root string, payload watchStampCacheFile) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = atomicfile.Write(watchStampCachePath(root), encoded, 0o644, atomicfile.Options{})
}

func (p persistedFileStamp) toFileStamp() fileStamp {
	return fileStamp{
		modTime:    time.Unix(0, p.ModTimeNano).UTC(),
		changeTime: p.ChangeTime,
		device:     p.Device,
		inode:      p.Inode,
		size:       p.Size,
		mode:       p.Mode,
		hash:       p.Hash,
		embed:      p.Embed,
	}
}

func persistedFromFileStamp(stamp fileStamp) persistedFileStamp {
	return persistedFileStamp{
		ModTimeNano: stamp.modTime.UTC().UnixNano(),
		ChangeTime:  stamp.changeTime,
		Device:      stamp.device,
		Inode:       stamp.inode,
		Size:        stamp.size,
		Mode:        stamp.mode,
		Hash:        stamp.hash,
		Embed:       stamp.embed,
	}
}
