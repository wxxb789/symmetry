package collector

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestTurnAssemblyRequiresAScrubber(t *testing.T) {
	t.Parallel()
	if _, _, _, _, err := buildTurnsWithWatermarks(SourceRef{}, SourceCursor{}, ParseDelta{}, nil); !errors.Is(err, ErrScrubberRequired) {
		t.Fatalf("err = %v", err)
	}
}

func TestEveryProjectionIsScrubbedAndCapped(t *testing.T) {
	t.Parallel()
	const secret = "CANARY-SECRET"
	scrubber := &secretScrubber{secrets: []string{secret}}
	long := secret + strings.Repeat("x", MaxContentTextBytes*2)
	delta := ParseDelta{Turns: []TurnDraft{
		{Role: RoleToolCall, NativeEntryID: long, ParentEntryID: long, Model: long, ToolName: long,
			FilesTouched: []string{"dir/" + long}, Content: long, StructuredPayload: []byte(`{"arg":"` + secret + `"}`)},
		// Without text content the body is the already scrubbed payload.
		{Role: RoleToolResult, StructuredPayload: []byte(`{"out":"` + secret + `"}`)},
		// An oversized payload is replaced by an omission marker.
		{Role: RoleToolResult, StructuredPayload: []byte(`{"out":"` + long + `"}`)},
	}}
	turns, _, _ := build(t, SourceRef{}, SourceCursor{}, delta, scrubber)
	for _, turn := range turns {
		all := jsonLine(t, turn)
		if strings.Contains(all, secret) {
			t.Fatalf("secret survived in %.200s", all)
		}
	}
	first := turns[0]
	if len(first.NativeEntryID) > MaxEntryIDBytes || len(first.ParentEntryID) > MaxEntryIDBytes ||
		len(first.Model) > MaxModelBytes || len(first.ToolName) > MaxToolNameBytes ||
		len(first.FilesTouched[0]) > MaxPathBytes || len(first.ContentText) > MaxContentTextBytes {
		t.Fatal("a projection exceeds its cap")
	}
	if !strings.Contains(first.FilesTouchedText, "[REDACTED]") {
		t.Fatalf("search text: %.80s", first.FilesTouchedText)
	}
	if turns[1].ContentText != `{"out":"[REDACTED]"}` {
		t.Fatalf("payload text = %q", turns[1].ContentText)
	}
	session, err := mergeSession(nil, &CollectedSession{Title: long, GitBranch: long, HarnessVersion: long},
		SourceRef{GitBranch: secret, HarnessVersion: secret}, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(jsonLine(t, session), secret) || len(session.Title) > MaxTitleBytes ||
		len(session.GitBranch) > MaxGitBranchBytes || len(session.HarnessVersion) > MaxHarnessVersionBytes {
		t.Fatalf("session: %+v", session)
	}
	omitted, _ := mergeSession(nil, &CollectedSession{Title: "poison"}, SourceRef{}, &secretScrubber{poison: "poison"})
	if omitted.Title != OmittedScrubField {
		t.Fatalf("unscrubbable title = %q", omitted.Title)
	}
}

func TestDeterministicScrubFailureQuarantinesOnlyThatDraft(t *testing.T) {
	t.Parallel()
	for name, poisoned := range map[string]TurnDraft{
		"content":  {Role: RoleUser, Content: "POISON"},
		"payload":  {Role: RoleUser, Content: "x", StructuredPayload: []byte(`{"a":"POISON"}`)},
		"metadata": {Role: RoleUser, Content: "x", Model: "POISON"},
	} {
		delta := ParseDelta{NextOffset: 9, Turns: []TurnDraft{poisoned, {Role: RoleUser, Content: "kept"}}}
		turns, state, receipts := build(t, SourceRef{}, SourceCursor{}, delta, &secretScrubber{poison: "POISON"})
		if len(turns) != 1 || turns[0].ContentText != "kept" || turns[0].TurnSeq != 1 || len(receipts) != 1 || state.CommittedOffset != 9 {
			t.Errorf("%s: turns %+v receipts %d", name, turns, len(receipts))
		}
	}
}

func TestTransientScrubFailureHaltsWithoutProgress(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		line    line
		session string
	}{
		"content":    {line: user("FLAKY")},
		"tool name":  {line: line{Role: RoleToolCall, Content: "x", Tool: "FLAKY"}},
		"title":      {line: line{Role: RoleUser, Content: "x", Title: "FLAKY"}},
		"session id": {line: user("x"), session: "FLAKY"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s", tc.line)
			if tc.session != "" {
				ref.NativeSessionID = tc.session
			}
			r := newRig(t, ref)
			err := r.engine(func(o *EngineOptions) { o.Scrubber = &secretScrubber{flaky: "FLAKY"} }).Sync(context.Background())
			if !errors.Is(err, ErrScrubTransient) {
				t.Fatalf("err = %v", err)
			}
			_, saved := r.cursor(ref.SourceID)
			_, pending := r.stage(ref.SourceID)
			receipts, _ := r.store.ListPendingQuarantineReceipts(context.Background())
			if saved || pending || len(receipts) != 0 || r.uploader.attemptCount() != 0 {
				t.Fatalf("progress despite the halt: saved=%v pending=%v receipts=%d", saved, pending, len(receipts))
			}
		})
	}
}
