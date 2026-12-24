package validation

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// ProfileSuggestion is advisory. An unknown check must not become executable
// merely because a new file appeared under an existing directory.
type ProfileSuggestion struct {
	Name     string   `json:"name"`
	Paths    []string `json:"paths"`
	Guidance string   `json:"guidance"`
}

var unsafeProfileChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
var literalGlob = strings.NewReplacer("[", "[[]", "*", "[*]", "?", "[?]", "\\", "\\\\")

func (plan ResolvedPlan) suggestProfiles(omittedSources []string) []ProfileSuggestion {
	paths := omittedSources
	for _, item := range plan.Selection.Coverage {
		if item.Status == "unverified" && len(item.Profiles) == 0 {
			paths = append(paths, item.Path)
		}
	}
	slices.Sort(paths)
	var suggestions []ProfileSuggestion
	dirs := map[string]int{}
	used := map[string]bool{}
	for _, name := range plan.configuredNames {
		used[name] = true
	}
	for _, file := range paths {
		dir := path.Dir(file)
		i, found := dirs[dir]
		if !found {
			base := strings.Trim(unsafeProfileChars.ReplaceAllString(dir, "-"), "-")
			if base == "" {
				base = "root"
			}
			name := base
			for n := 2; used[name] || reservedProfileName(name); n++ {
				name = fmt.Sprintf("%s-%d", base, n)
			}
			used[name] = true
			i = len(suggestions)
			dirs[dir] = i
			guidance := "Add the checks for these paths to validation.profiles." + name + ".commands in .scenery.json."
			suggestions = append(suggestions, ProfileSuggestion{Name: name, Guidance: guidance})
		}
		suggestion := &suggestions[i]
		suggestion.Paths = append(suggestion.Paths, "./"+literalGlob.Replace(file))
	}
	for i := range suggestions {
		suggestion := &suggestions[i]
		if slices.ContainsFunc(suggestion.Paths, func(file string) bool { return strings.HasSuffix(file, ".rs") }) {
			suggestion.Guidance += " Choose a Cargo command with the features and target that compile these sources."
		}
		if slices.ContainsFunc(suggestion.Paths, func(file string) bool { return strings.HasSuffix(file, ".wgsl") }) {
			suggestion.Guidance += " Compile these shaders or run a renderer check that loads them."
		}
	}
	return suggestions
}
