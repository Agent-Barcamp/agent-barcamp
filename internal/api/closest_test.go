package api

import "testing"

func TestClosest(t *testing.T) {
	list := []string{"feat/login", "feat/logout", "main", "README.md"}
	for key, want := range map[string]string{
		"feat/logni": "feat/login",
		"feat/logn":  "feat/login",
		"readme.md":  "README.md",
		"mian":       "main",
		"main":       "",
		"release":    "",
		"x":          "",
	} {
		if got := Closest(key, list); got != want {
			t.Errorf("Closest(%q) = %q, want %q", key, got, want)
		}
	}
}
