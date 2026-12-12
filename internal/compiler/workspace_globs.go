package compiler

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// globMatcher holds pattern segments split once. A workspace-revision walk
// tests every file against the same constant include/exclude patterns, so
// splitting them per file is pure repeated work.
type globMatcher [][]string

func newGlobMatcher(patterns []string) globMatcher {
	if len(patterns) == 0 {
		return nil
	}
	matcher := make(globMatcher, 0, len(patterns))
	for _, pattern := range patterns {
		matcher = append(matcher, strings.Split(filepath.ToSlash(pattern), "/"))
	}
	return matcher
}

func (m globMatcher) matches(value string) bool {
	if len(m) == 0 {
		return false
	}
	var storage [16]string
	return m.matchesSegments(splitGlobValue(value, storage[:0]))
}

func (m globMatcher) matchesSegments(segments []string) bool {
	for _, pattern := range m {
		if matchGlobSegments(pattern, segments) {
			return true
		}
	}
	return false
}

// coversDirectory reports whether one pattern matches every path beneath
// directory, which is the case for a pattern that names the directory segment
// by segment and ends in `**`. It is deliberately conservative: a pattern of
// another shape may cover the directory too, and the directory is then walked.
func (m globMatcher) coversDirectory(directory string) bool {
	if len(m) == 0 {
		return false
	}
	var storage [16]string
	segments := splitGlobValue(directory, storage[:0])
	for _, pattern := range m {
		if len(pattern) != len(segments)+1 || pattern[len(segments)] != "**" {
			continue
		}
		covered := true
		for index, segment := range segments {
			if pattern[index] == "**" || !matchGlobSegment(pattern[index], segment) {
				covered = false
				break
			}
		}
		if covered {
			return true
		}
	}
	return false
}

// Common workspace paths fit on the caller's stack. Deeper paths allocate one
// correctly sized slice, preserving empty segments and the same glob grammar.
func splitGlobValue(value string, storage []string) []string {
	value = filepath.ToSlash(value)
	count := strings.Count(value, "/") + 1
	if cap(storage) < count {
		storage = make([]string, 0, count)
	}
	for segment := range strings.SplitSeq(value, "/") {
		storage = append(storage, segment)
	}
	return storage
}

func matchGlobSegments(pattern, value []string) bool {
	if len(pattern) == 0 {
		return len(value) == 0
	}
	if pattern[0] == "**" {
		for index := 0; index <= len(value); index++ {
			if matchGlobSegments(pattern[1:], value[index:]) {
				return true
			}
		}
		return false
	}
	if len(value) == 0 {
		return false
	}
	return matchGlobSegment(pattern[0], value[0]) && matchGlobSegments(pattern[1:], value[1:])
}

// matchGlobSegment matches `*`/`?` with rune semantics. Walk UTF-8 byte
// boundaries directly so even long filenames need no temporary rune slices.
func matchGlobSegment(pattern, value string) bool {
	patternIndex, valueIndex := 0, 0
	starPattern, starValue := -1, 0
	for valueIndex < len(value) {
		if patternIndex < len(pattern) && pattern[patternIndex] == '*' {
			starPattern, starValue = patternIndex, valueIndex
			patternIndex++
			continue
		}
		if patternIndex < len(pattern) {
			patternRune, patternWidth := utf8.DecodeRuneInString(pattern[patternIndex:])
			valueRune, valueWidth := utf8.DecodeRuneInString(value[valueIndex:])
			if patternRune == '?' || patternRune == valueRune {
				patternIndex += patternWidth
				valueIndex += valueWidth
				continue
			}
		}
		if starPattern < 0 {
			return false
		}
		_, width := utf8.DecodeRuneInString(value[starValue:])
		starValue += width
		patternIndex, valueIndex = starPattern+1, starValue
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == '*' {
		patternIndex++
	}
	return patternIndex == len(pattern)
}

// A file must match the final segment of at least one inclusion pattern.
// Avoid allocating relative paths for unrelated files in large build trees.
func (m globMatcher) mayIncludeFile(name string) bool {
	for _, pattern := range m {
		last := pattern[len(pattern)-1]
		if last == "**" || matchGlobSegment(last, name) {
			return true
		}
	}
	return false
}
