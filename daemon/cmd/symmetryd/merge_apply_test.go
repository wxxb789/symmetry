package main

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const mergeBase = "{\"local\":true,\"model\":\"personal\"}\n"

// mergeFixture is one consented mixed-config proposal against a managed file.
type mergeFixture struct {
	*plane
	rt       *daemonRuntime
	proposal state.Proposal
	target   string
}

func newMergeFixture(t *testing.T) *mergeFixture {
	t.Helper()
	p := newPlane(t)
	f := &mergeFixture{plane: p, rt: p.newRuntime("member")}
	revision := cacheSealedBundle(t, f.rt.store, harnesssync.Artifact{
		ID: "codex-settings", Kind: harnesssync.ArtifactProfile, Scope: "team", TargetPath: ".codex/settings.json",
		MixedConfig: true, ManagedKeys: []string{"model"},
		Files: []harnesssync.ArtifactFile{{Path: "settings.json", Mode: 0o600, Content: []byte(`{"model":"team-v1"}`)}},
	})
	engine, err := harnessEngine(testContext(t), f.rt.store, f.rt.enrollment, utcNow)
	if err != nil {
		t.Fatal(err)
	}
	f.target = filepath.Join(engine.ManagedRoot, ".codex", "settings.json")
	f.write(t, mergeBase)
	plan, err := engine.Plan(revision, harnesssync.NewManagedState())
	if err != nil || len(plan.Actions) != 1 || plan.Actions[0].Merge == nil {
		t.Fatalf("plan = %+v %v", plan, err)
	}
	merge := plan.Actions[0].Merge
	f.proposal = state.Proposal{
		ProposalID: newUUID(), ArtifactID: merge.ArtifactID, TargetPath: merge.TargetPath,
		BundleRevisionID: merge.BundleRevisionID, ManifestSHA256: merge.ManifestSHA256, ContentSHA256: merge.ContentSHA256,
		BaseContentSHA256: merge.BaseContentSHA256, UnifiedDiff: merge.UnifiedDiff, ManagedKeys: merge.ManagedKeys,
		ManagedPatch: merge.ManagedPatch, PreviewSHA256: sha256Hex([]byte("preview A")), State: "consented",
	}
	f.save(t)
	for _, suffix := range []string{"/release-admission", "/applied"} {
		status := map[string]string{"/release-admission": "consented", "/applied": "applied"}[suffix]
		f.Handle("POST", f.route()+suffix, "", func(contractfake.Request) (int, []byte) { return reply(f.ack(status)) })
	}
	f.admit("consented")
	return f
}

func (f *mergeFixture) route() string {
	return "/api/v2/instances/" + f.instance + "/harness/merge-proposals/" + f.proposal.ProposalID
}

func (f *mergeFixture) ack(status string) map[string]any {
	return map[string]any{"schema_version": "symmetry.v2.harness_merge_proposal_ack", "proposal_id": f.proposal.ProposalID,
		"artifact_id": f.proposal.ArtifactID, "state": status, "preview_sha256": f.proposal.PreviewSHA256,
		"updated_at": "2026-12-09T10:00:00Z"}
}

func (f *mergeFixture) admit(status string) {
	ack := f.ack(status)
	f.Handle("GET", f.route(), "", func(contractfake.Request) (int, []byte) { return reply(ack) })
}

func (f *mergeFixture) save(t testing.TB) {
	t.Helper()
	if err := f.rt.store.SaveProposal(context.Background(), f.proposal); err != nil {
		t.Fatal(err)
	}
}

func (f *mergeFixture) write(t testing.TB, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *mergeFixture) apply(t *testing.T) error {
	t.Helper()
	return applyMerge(testContext(t), f.rt, f.proposal.ProposalID, io.Discard)
}

func (f *mergeFixture) intent(t testing.TB) state.MergeApplyIntent {
	t.Helper()
	var intent state.MergeApplyIntent
	_, read := f.rt.store.Pools()
	if err := read.QueryRow(`SELECT attempt_id, outcome, in_flight FROM harness_merge_apply_intents WHERE proposal_id = ?`,
		f.proposal.ProposalID).Scan(&intent.AttemptID, &intent.Outcome, &intent.InFlight); err != nil {
		t.Fatal(err)
	}
	return intent
}

// query returns one query value of every call whose path ends with suffix.
func (f *mergeFixture) query(suffix, key string) []string {
	var values []string
	for _, call := range f.Calls(f.route()) {
		if strings.HasSuffix(call.Path, suffix) {
			query, _ := url.ParseQuery(call.Header.Get(queryHeader))
			values = append(values, query.Get(key))
		}
	}
	return values
}

func (f *mergeFixture) applied(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(f.target)
	if err != nil || !strings.Contains(string(raw), "team-v1") {
		t.Fatalf("target = %s %v", raw, err)
	}
}

func TestConcurrentApplyCannotTouchTheOwnersAttempt(t *testing.T) {
	t.Parallel()
	f := newMergeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock) // a failed assertion must not leave the handler blocked
	ack := f.ack("consented")
	f.Handle("GET", f.route(), "", func(contractfake.Request) (int, []byte) {
		close(entered)
		<-release
		return reply(ack)
	})
	owner := make(chan error, 1)
	ctx := testContext(t)
	go func() { owner <- applyMerge(ctx, f.rt, f.proposal.ProposalID, io.Discard) }()
	select {
	case <-entered:
	case err := <-owner:
		t.Fatalf("the owning apply returned before admission: %v", err)
	}
	attempt := f.intent(t).AttemptID

	err := f.apply(t)
	during := f.intent(t)
	unblock()
	if !errors.Is(err, state.ErrMergeApplyInFlight) || during.AttemptID != attempt || !during.InFlight {
		t.Fatalf("second apply: %v, intent %+v", err, during)
	}
	if err := <-owner; err != nil {
		t.Fatal(err)
	}
	if got := f.query("/"+f.proposal.ProposalID, "attempt_id"); len(got) != 1 || got[0] != attempt {
		t.Fatalf("admit attempts = %v", got)
	}
	if got := f.query("/applied", "attempt_id"); len(got) != 1 || got[0] != attempt || len(f.query("/release-admission", "attempt_id")) != 0 {
		t.Fatalf("applied attempts = %v", got)
	}
	// The guard is free again.
	f.admit("applied")
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
}

func TestLostAdmissionAckIsReleasedWithThePersistedAttemptOnceTheTargetMoved(t *testing.T) {
	t.Parallel()
	f := newMergeFixture(t)
	f.Handle("GET", f.route(), "", func(contractfake.Request) (int, []byte) { return 502, nil })
	if err := f.apply(t); control.HTTPStatus(err) != 502 {
		t.Fatalf("lost admission = %v, want the 502", err)
	}
	attempt := f.intent(t).AttemptID
	f.write(t, "{\"model\":\"edited by someone else\"}\n")

	err := f.apply(t)

	if !errors.Is(err, harnesssync.ErrStaleMergeProposal) {
		t.Fatalf("err = %v", err)
	}
	if got := f.query("/release-admission", "attempt_id"); len(got) != 1 || got[0] != attempt {
		t.Fatalf("released attempts = %v, want %s", got, attempt)
	}
	if intent := f.intent(t); intent.Outcome != "released" || intent.InFlight {
		t.Fatalf("intent = %+v", intent)
	}
}

func TestUnconsentedPreviewDoesNotBlockItsReplacement(t *testing.T) {
	t.Parallel()
	f := newMergeFixture(t)
	f.admit("pending")
	if err := f.apply(t); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("unconsented apply = %v", err)
	}
	if intent := f.intent(t); intent.Outcome != "released" {
		t.Fatalf("intent = %+v", intent)
	}
	f.proposal.PreviewSHA256 = sha256Hex([]byte("preview B"))
	f.save(t)
	f.admit("consented")

	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	f.applied(t)
}

func TestStaleJournalOfAnotherPreviewClearsOnlyAfterReadback(t *testing.T) {
	t.Parallel()
	for name, readable := range map[string]bool{"readback confirms": true, "readback unavailable": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMergeFixture(t)
			dead := state.MergeApplyIntent{ProposalID: f.proposal.ProposalID, PreviewSHA256: f.proposal.PreviewSHA256, AttemptID: "dead-attempt"}
			if _, _, err := f.rt.store.AcquireMergeApplyIntent(testContext(t), dead, "dead-owner", nil); err != nil {
				t.Fatal(err)
			}
			f.proposal.PreviewSHA256 = sha256Hex([]byte("preview B"))
			f.save(t)
			f.admit("consented")
			if !readable {
				f.Handle("GET", f.route(), "", func(contractfake.Request) (int, []byte) { return 503, nil })
			}

			err := f.apply(t)

			if got := f.query("/"+f.proposal.ProposalID, "admit"); len(got) == 0 || got[0] != "false" {
				t.Fatalf("first call admit = %v, want a read-only readback", got)
			}
			if !readable {
				if !errors.Is(err, state.ErrMergeApplyInFlight) || f.intent(t).AttemptID != "dead-attempt" {
					t.Fatalf("err = %v, intent = %+v", err, f.intent(t))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f.applied(t)
		})
	}
}
