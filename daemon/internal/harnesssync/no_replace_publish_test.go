package harnesssync

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
)

// The primitives behind every install must refuse a destination that appeared
// after inspection, and pick exactly one winner among concurrent publishers.
func TestExclusivePublishNeverReplaces(t *testing.T) {
	t.Parallel()
	const publishers = 8
	for name, publish := range map[string]func(root *os.Root, index int) error{
		"file": func(root *os.Root, index int) error {
			return writeFileAtomically(root, "target", []byte(fmt.Sprint(index)), 0o600, true)
		},
		"directory": func(root *os.Root, index int) error {
			staged := fmt.Sprintf("staged-%d", index)
			if err := root.Mkdir(staged, 0o700); err != nil {
				return err
			}
			if err := root.WriteFile(staged+"/owner", []byte(fmt.Sprint(index)), 0o600); err != nil {
				return err
			}
			return renameNoReplaceDir(root, staged, "target")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			start := make(chan struct{})
			results := make([]error, publishers)
			var group sync.WaitGroup
			for index := range publishers {
				group.Go(func() {
					<-start
					results[index] = publish(root, index)
				})
			}
			close(start)
			group.Wait()
			winner := -1
			for index, err := range results {
				switch {
				case err == nil && winner < 0:
					winner = index
				case !errors.Is(err, ErrUnmanagedCollision):
					t.Fatalf("publisher %d error = %v (winner %d)", index, err, winner)
				}
			}
			published := "target"
			if name == "directory" {
				published = "target/owner"
			}
			content, err := root.ReadFile(published)
			if err != nil || string(content) != fmt.Sprint(winner) {
				t.Fatalf("published %q, %v; want the winner %d", content, err, winner)
			}
		})
	}
	t.Run("empty directory", func(t *testing.T) {
		t.Parallel()
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for _, name := range []string{"staged", "target"} {
			if err := root.Mkdir(name, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := renameNoReplaceDir(root, "staged", "target"); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("error = %v, want ErrUnmanagedCollision", err)
		}
		if _, err := root.Lstat("staged"); err != nil {
			t.Fatalf("staged directory was consumed: %v", err)
		}
	})
}
