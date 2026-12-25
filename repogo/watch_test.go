package main

import "testing"

// A word keeps one event by its whole name or a family by its first part; no
// words keep everything.
func TestWatchWanted(t *testing.T) {
	for _, tc := range []struct {
		words  []string
		method string
		want   bool
	}{
		{nil, "chats.changed", true},
		{[]string{"chats.changed"}, "chats.changed", true},
		{[]string{"chats"}, "chats.changed", true},
		{[]string{"chat"}, "chats.changed", false},
		{[]string{"git", "apps.changed"}, "apps.changed", true},
		{[]string{"git"}, "apps.changed", false},
	} {
		if got := wanted(tc.words, tc.method); got != tc.want {
			t.Errorf("wanted(%v, %q) = %t, want %t", tc.words, tc.method, got, tc.want)
		}
	}
}
