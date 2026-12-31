package agentswitch

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// importInto imports a bundle without a recovery journal and settles it.
func importInto(t *testing.T, destination gitrepo.Repo, bundle, oid, manifest string) (RelayCandidate, error) {
	t.Helper()
	imported, _, cleanup, err := ImportCandidateBundleRecoverable(context.Background(),
		destination.Dir, bundle, oid, manifest, "transfer-1", nil, t.TempDir())
	if err == nil {
		cleanup()
	}
	return imported, err
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func TestRelayImportYieldsExactlyTheConsentedTree(t *testing.T) {
	t.Parallel()
	for name, newRepo := range map[string]func(testing.TB) gitrepo.Repo{"sha1": gitrepo.New, "sha256": gitrepo.NewSHA256} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := newRepo(t)
			source.Write(t, "README.md", "consented\n")
			source.Write(t, "nested/new.txt", "added\r\n")
			candidate, bundle := relayBundle(t, source, RelayStageOptions{})

			destination := newRepo(t)
			destination.Write(t, "extra/untracked.txt", "not consented\n")
			imported, err := importInto(t, destination, bundle, candidate.CandidateOID, candidate.ManifestSHA256)
			if err != nil {
				t.Fatal(err)
			}
			if imported.CandidateOID != candidate.CandidateOID || imported.ManifestSHA256 != candidate.ManifestSHA256 ||
				!reflect.DeepEqual(imported.Entries, candidate.Entries) || imported.TotalBytes != candidate.TotalBytes {
				t.Fatalf("imported %+v, consented %+v", imported, candidate)
			}
			requireFile(t, filepath.Join(destination.Dir, "README.md"), "consented\n")
			requireFile(t, filepath.Join(destination.Dir, "nested", "new.txt"), "added\r\n")
			if _, err := os.Lstat(filepath.Join(destination.Dir, "extra", "untracked.txt")); !os.IsNotExist(err) {
				t.Fatalf("extra file survived: %v", err)
			}
		})
	}
}

func TestRelayImportRefusesUnsafeDestinations(t *testing.T) {
	t.Parallel()
	source := gitrepo.New(t)
	source.Write(t, "README.md", "consented\n")
	candidate, bundle := relayBundle(t, source, RelayStageOptions{})

	t.Run("a different manifest digest changes nothing", func(t *testing.T) {
		t.Parallel()
		destination := gitrepo.New(t)
		_, err := importInto(t, destination, bundle, candidate.CandidateOID, strings.Repeat("0", 64))
		if err == nil {
			t.Fatal("imported an unconsented manifest")
		}
		requireFile(t, filepath.Join(destination.Dir, "README.md"), "template\n")
	})

	t.Run("a hard link is replaced, not written through", func(t *testing.T) {
		t.Parallel()
		destination := gitrepo.New(t)
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.Link(filepath.Join(destination.Dir, "README.md"), outside); err != nil {
			t.Fatal(err)
		}
		if _, err := importInto(t, destination, bundle, candidate.CandidateOID, candidate.ManifestSHA256); err != nil {
			t.Fatal(err)
		}
		requireFile(t, outside, "template\n")
		requireFile(t, filepath.Join(destination.Dir, "README.md"), "consented\n")
	})

	t.Run("a symlink is refused", func(t *testing.T) {
		t.Parallel()
		destination := gitrepo.New(t)
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(outside, []byte("private\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(destination.Dir, "README.md")
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, target); err != nil {
			t.Skipf("symlinks unavailable on this host: %v", err)
		}
		if _, err := importInto(t, destination, bundle, candidate.CandidateOID, candidate.ManifestSHA256); err == nil {
			t.Fatal("followed a destination symlink")
		}
		requireFile(t, outside, "private\n")
	})
}
