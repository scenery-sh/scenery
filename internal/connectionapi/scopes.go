package connectionapi

import (
	"fmt"
	"slices"
)

// NormalizeScopes preserves the case and meaning of opaque OAuth scope tokens.
// Each input is one RFC 6749 scope-token, not a whitespace-separated expression.
func NormalizeScopes(scopes []string) ([]string, error) {
	out := slices.Clone(scopes)
	for _, scope := range out {
		if scope == "" {
			return nil, fmt.Errorf("scope must not be empty")
		}
		for _, r := range scope {
			if r < 0x21 || r > 0x7e || r == '"' || r == '\\' {
				return nil, fmt.Errorf("invalid scope token")
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
