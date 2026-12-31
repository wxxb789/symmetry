package gdd

import "testing"

func TestBranchNamesCannotEscapeTheRefNamespace(t *testing.T) {
	t.Parallel()
	for _, branch := range []string{"main", "symmetry/task-1", "release/1.2.x"} {
		if err := ValidateBranch(branch); err != nil {
			t.Errorf("%q: %v", branch, err)
		}
	}
	for _, branch := range []string{"", "..", "a/../b", "a//b", "a@{1}", "-f", "topic/", "topic.lock", "topic."} {
		if ValidateBranch(branch) == nil {
			t.Errorf("%q was accepted", branch)
		}
	}
}
