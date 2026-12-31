package main

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// cacheSealedBundle stores a sealed one-artifact revision as a previous
// `harness sync` would have.
func cacheSealedBundle(t testing.TB, store *state.Store, artifact harnesssync.Artifact) harnesssync.BundleRevision {
	t.Helper()
	revision := harnesssync.BundleRevision{ID: newUUID(), Revision: 1, Artifacts: []harnesssync.Artifact{artifact}}
	if err := harnesssync.SealBundle(&revision); err != nil {
		t.Fatal(err)
	}
	sealed := revision.Artifacts[0]
	var files []control.HarnessBundleFile
	for _, file := range sealed.Files {
		files = append(files, control.HarnessBundleFile{
			Path: file.Path, Mode: uint32(file.Mode), ContentBase64: base64.StdEncoding.EncodeToString(file.Content),
		})
	}
	wire := control.HarnessBundleRevision{
		RevisionID: revision.ID, Revision: revision.Revision, ManifestSHA256: revision.ManifestSHA256,
		Artifacts: []control.HarnessBundleArtifact{{
			ID: sealed.ID, Kind: string(sealed.Kind), Scope: sealed.Scope, TargetPath: sealed.TargetPath,
			Transport: sealed.Transport, MixedConfig: sealed.MixedConfig, ManagedKeys: sealed.ManagedKeys,
			ContentSHA256: sealed.ContentSHA256, Files: files,
		}},
	}
	if err := cacheBundle(context.Background(), store, &control.HarnessBundleResponse{Bundle: &wire}); err != nil {
		t.Fatal(err)
	}
	return revision
}
