package collector

import (
	"context"
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

var (
	rejected422  = &PermanentRejectError{Err: &control.ProtocolError{Status: 422, Code: "invalid_request"}}
	rejected409  = errors.Join(ErrUploadRejected, &control.ProtocolError{Status: 409, Code: "invalid_request"})
	forbidden403 = errors.Join(ErrUploadUnauthorized, &control.ProtocolError{Status: 403, Code: "user_disabled"})
	unavailable  = &control.ProtocolError{Status: 503}
)

func TestRejectedStageIsBlockedUntilAnExplicitFlushIsAcknowledged(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err    error
		kind   string
		status int
		code   string
	}{
		"terminal rejection":            {rejected422, "terminal_reject", 422, "invalid_request"},
		"credential rejection":          {forbidden403, "auth_rejected", 403, "user_disabled"},
		"other non-transient rejection": {rejected409, "terminal_reject", 409, "invalid_request"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			ref := newSource(t, "s", user("one"))
			r := newRig(t, ref)
			r.uploader.fail = failWith(tc.err)
			if err := r.engine().Sync(ctx); err == nil {
				t.Fatal("rejection not surfaced")
			}
			stage, _ := r.stage(ref.SourceID)
			if b := stage.Blocked; b == nil || b.Kind != tc.kind || b.Status != tc.status || b.Code != tc.code {
				t.Fatalf("block = %+v", stage.Blocked)
			}
			r.sync()
			if n := r.uploader.attemptCount(); n != 1 {
				t.Fatalf("periodic Sync resent a blocked stage: %d attempts", n)
			}
			// Recovery that does not end in a valid ACK keeps the block.
			for _, again := range []error{unavailable, ErrUploadOutcomeUncertain} {
				r.uploader.fail = failWith(again)
				if err := r.engine().Flush(ctx); err == nil {
					t.Fatal("flush failure not surfaced")
				}
				if stage, ok := r.stage(ref.SourceID); !ok || stage.Blocked == nil {
					t.Fatalf("block lost after %v", again)
				}
			}
			r.uploader.fail = nil
			if err := r.engine().Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.stage(ref.SourceID); ok {
				t.Fatal("acknowledged stage not settled")
			}
		})
	}
}

func TestInFlightMarkerIsKeptWhileAcceptanceIsUnknown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		kept bool
	}{
		"timeout":                 {context.DeadlineExceeded, true},
		"uncertain ACK":           {ErrUploadOutcomeUncertain, true},
		"server failure":          {unavailable, true},
		"unauthorized":            {ErrUploadUnauthorized, true},
		"forbidden":               {forbidden403, true},
		"definitive rejection":    {rejected422, false},
		"rejected before sending": {ErrInvalidBatch, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s", user("one"))
			r := newRig(t, ref)
			r.uploader.fail = func(int, EncodedBatch) error {
				if stage, _ := r.stage(ref.SourceID); stage.InFlightBatch == nil {
					t.Error("marker not durable before the upload")
				}
				return tc.err
			}
			_ = r.engine().Sync(context.Background())
			stage, ok := r.stage(ref.SourceID)
			if !ok || (stage.InFlightBatch != nil) != tc.kept {
				t.Fatalf("marker = %+v (stage present %v), want kept=%v", stage.InFlightBatch, ok, tc.kept)
			}
		})
	}
}

// advancedMeanwhile stands for a stage whose ACK count moved between the
// engine's read and its discard.
type advancedMeanwhile struct{ *SQLiteCursorStore }

func (advancedMeanwhile) DiscardOutboxIfAcked(context.Context, string, string, int, *SourceCursor) error {
	return ErrOutboxStageMismatch
}

func TestRefusedDiscardPreservesTheStage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ref := newSource(t, "s", user("one"))
	r := newRig(t, ref)
	if err := r.engine().DiscoverAndStage(ctx); err != nil {
		t.Fatal(err)
	}
	r.auth.revoke()
	r.sync(func(o *EngineOptions) { o.Cursors = advancedMeanwhile{r.store} })
	if _, pending := r.stage(ref.SourceID); !pending || r.uploader.attemptCount() != 0 {
		t.Fatalf("pending=%v uploads=%d", pending, r.uploader.attemptCount())
	}
}

type settleFails struct{ *SQLiteCursorStore }

func (settleFails) SettleOutbox(context.Context, OutboxStage) error { return errors.New("disk gone") }

func TestUnresolvedUploadOfARevokedStageIsNeitherResentNorDiscarded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		upload error
		retry  error // a later attempt before revocation
		edit   func(*rig) func(*EngineOptions)
	}{
		"lost ACK": {upload: ErrUploadOutcomeUncertain},
		"settlement failed after ACK": {edit: func(r *rig) func(*EngineOptions) {
			return func(o *EngineOptions) { o.Cursors = settleFails{r.store} }
		}},
		// Retiring here would drop a batch Control may already hold.
		"later terminal rejection of an oversized record": {
			upload: ErrUploadOutcomeUncertain, retry: rejected422,
			edit: func(r *rig) func(*EngineOptions) {
				r.provider.parse = oversizedDelta(ownDrafts(1)...)
				return func(*EngineOptions) {}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			ref := newSource(t, "s", user("one"))
			r := newRig(t, ref)
			r.uploader.fail = failWith(tc.upload)
			var edits []func(*EngineOptions)
			if tc.edit != nil {
				edits = append(edits, tc.edit(r))
			}
			if err := r.engine(edits...).Sync(ctx); err == nil {
				t.Fatal("expected a failed pass")
			}
			if tc.retry != nil {
				r.uploader.fail = failWith(tc.retry)
				if err := r.engine().Sync(ctx); err == nil {
					t.Fatal("expected a failed retry")
				}
				if stage, ok := r.stage(ref.SourceID); !ok || stage.InFlightBatch == nil {
					t.Fatalf("a later rejection retired an unresolved stage: %+v", stage)
				}
			}
			sent := r.uploader.attemptCount()
			r.auth.revoke()
			r.uploader.fail = nil
			for range 2 { // the second pass is a restart over the recorded block
				r.sync()
				if err := r.engine().Flush(ctx); err != nil {
					t.Fatal(err)
				}
			}
			stage, ok := r.stage(ref.SourceID)
			if !ok || stage.Blocked == nil || stage.Blocked.Kind != "unresolved_in_flight_revoked" {
				t.Fatalf("stage = %+v %v", stage.Blocked, ok)
			}
			if r.uploader.attemptCount() != sent {
				t.Fatal("a revoked stage was resent")
			}
		})
	}
}
