package api

import "slices"

// UnionRepos returns the repository paths of a and b without empty values
// and duplicates, sorted; never nil, so that it encodes as a list.
func UnionRepos(a, b []string) []string {
	out := []string{}
	for _, r := range slices.Concat(a, b) {
		if r != "" && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}
