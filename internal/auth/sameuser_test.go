package auth

import "testing"

// O-01: central's name for the user who logged in must be the typed one, by the rules
// DHIS2 itself reads a typed username with.
func TestSameUser(t *testing.T) {
	for _, c := range []struct {
		typed, central string
		want           bool
	}{
		{"nurse_a", "nurse_a", true},
		{"nurse_a ", "nurse_a", true},        // a blank from the keyboard
		{"\u00a0nurse_a\n", "nurse_a", true}, // pasted from a document
		{" nurse_a", " nurse_a", true},       // an old account whose name has one
		{"Nurse_A", "nurse_a", false},        // two users on central
		{"nurse_a", " nurse_a", false},
		{"nurse a", "nursea", false},
		{"nurse_a", "mallory", false},
		{"nurse_a", "", false},
		{"", "", false},
	} {
		if got := sameUser(c.typed, c.central); got != c.want {
			t.Errorf("typed %q, central says %q: %v", c.typed, c.central, got)
		}
	}
}
