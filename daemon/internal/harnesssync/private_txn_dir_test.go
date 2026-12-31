package harnesssync

import (
	"errors"
	"os"
	"testing"
)

// A pre-existing transaction directory that others can reach is never trusted.
// An ordinary directory is 0755 on POSIX and inherits its ACL on Windows.
func TestSharedTransactionDirectoryIsRejected(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	if err := os.Mkdir(engine.path(txnNamespaceDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(engine.path(txnNamespaceDir), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, artifact := range map[string]Artifact{
		"directory artifact": skillArtifact("body"),
		"file artifact":      textArtifact("style", ArtifactRule, "style.md", "rule"),
	} {
		revision := sealed(t, "rev-1", 1, artifact)
		plan, err := engine.Plan(revision, NewManagedState())
		if err == nil {
			_, err = engine.Apply(revision, plan, NewManagedState())
		}
		if !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%s: error = %v, want ErrUnsafePath", name, err)
		}
		assertAbsent(t, engine.path(artifact.TargetPath))
	}
}
