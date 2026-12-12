package main

import "testing"

func TestIsZombieChildStat(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		self int
		want bool
	}{
		{"zombie of pid 1", "42 (erl_child_setup) Z 1 42 42 0 -1", 1, true},
		{"zombie with spaces and paren in comm", "99 (foo (bar) baz) Z 1 99 99 0 -1", 1, true},
		{"running child of pid 1", "42 (postgres) S 1 42 42 0 -1", 1, false},
		{"zombie of different parent", "42 (worker) Z 17 42 42 0 -1", 1, false},
		{"malformed stat", "42 no-parens", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isZombieChildStat([]byte(tc.raw), tc.self); got != tc.want {
				t.Fatalf("isZombieChildStat(%q, %d) = %v, want %v", tc.raw, tc.self, got, tc.want)
			}
		})
	}
}
