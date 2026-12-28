package api

import (
	"strings"
	"unicode/utf8"
)

// maxCandidates bounds the names Closest compares.
const maxCandidates = 20000

// Closest returns the candidate that key most likely misspells, or "" when
// none is near it. Case is no difference; a few changed, missing, extra or
// swapped characters are.
func Closest(key string, candidates []string) string {
	want := []rune(strings.ToLower(key))
	best, bestDistance := "", min(3, max(1, len(want)/3))+1
	for _, c := range candidates[:min(len(candidates), maxCandidates)] {
		if n := utf8.RuneCountInString(c) - len(want); c == key || n >= bestDistance || -n >= bestDistance {
			continue
		}
		if d := distance(want, []rune(strings.ToLower(c))); d < bestDistance {
			best, bestDistance = c, d
		}
	}
	return best
}

// distance counts the edits between a and b: insertions, deletions,
// substitutions and swaps of neighbours.
func distance(a, b []rune) int {
	var before []int
	prev, row := make([]int, len(b)+1), make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			row[j] = min(prev[j]+1, row[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				row[j] = min(row[j], before[j-2]+1)
			}
		}
		before, prev, row = prev, row, append(before[:0], make([]int, len(b)+1)...)
	}
	return prev[len(b)]
}
