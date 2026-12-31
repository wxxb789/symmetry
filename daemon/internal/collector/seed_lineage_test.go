package collector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var markerSHA = strings.Repeat("b", 64)

type receipts struct{ receipt SwitchReceipt }

func (r receipts) LookupSwitchReceipt(ctx context.Context, switchID string) (SwitchReceipt, bool, error) {
	return r.receipt, switchID == r.receipt.SwitchID, ctx.Err()
}

func trustedReceipt() SwitchReceipt {
	return SwitchReceipt{
		SwitchID: "sw1", SeededTargetSessionID: "s", MarkerSHA256: markerSHA,
		SourceSessionID: "origin", SourceHarnessKind: "codex", SourceIncarnationSeq: 2, TargetUpToTurnSeq: 1,
	}
}

func trustedMarker() *SwitchMarker {
	return &SwitchMarker{SwitchID: "sw1", SeededTargetSessionID: "s", SHA256: markerSHA}
}

func TestSeedLineageRequiresAnAuthenticatedReceipt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		marker  func(*SwitchMarker)
		receipt func(*SwitchReceipt)
		granted bool
		err     error
	}{
		"matching":                 {granted: true},
		"digest boundary":          {receipt: func(r *SwitchReceipt) { r.TargetUpToTurnSeq, r.EntryDigests = 0, []string{markerSHA} }, granted: true},
		"unknown switch":           {marker: func(m *SwitchMarker) { m.SwitchID = "sw2" }},
		"other target in marker":   {marker: func(m *SwitchMarker) { m.SeededTargetSessionID = "t" }},
		"other target in receipt":  {receipt: func(r *SwitchReceipt) { r.SeededTargetSessionID = "t" }},
		"other digest":             {marker: func(m *SwitchMarker) { m.SHA256 = strings.Repeat("c", 64) }},
		"short digest":             {marker: func(m *SwitchMarker) { m.SHA256 = "bb" }, receipt: func(r *SwitchReceipt) { r.MarkerSHA256 = "bb" }},
		"no source session":        {receipt: func(r *SwitchReceipt) { r.SourceSessionID = "" }},
		"no source incarnation":    {receipt: func(r *SwitchReceipt) { r.SourceIncarnationSeq = 0 }},
		"later target incarnation": {receipt: func(r *SwitchReceipt) { r.TargetIncarnationSeq = 2 }},
		"no boundary":              {receipt: func(r *SwitchReceipt) { r.TargetUpToTurnSeq = 0 }},
		"too many digests": {receipt: func(r *SwitchReceipt) {
			r.EntryDigests = make([]string, MaxSeedEntryDigests+1)
		}, err: ErrInvalidReceipt},
		"invalid digest": {receipt: func(r *SwitchReceipt) { r.EntryDigests = []string{markerSHA, "x"} }, err: ErrInvalidReceipt},
	} {
		marker, receipt := trustedMarker(), trustedReceipt()
		if tc.marker != nil {
			tc.marker(marker)
		}
		if tc.receipt != nil {
			tc.receipt(&receipt)
		}
		lineage, ok, err := VerifySwitchMarker(context.Background(), marker, "s", receipts{receipt})
		if ok != tc.granted || (lineage != nil) != tc.granted || !errors.Is(err, tc.err) {
			t.Errorf("%s: granted=%v err=%v", name, ok, err)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := VerifySwitchMarker(cancelled, trustedMarker(), "s", receipts{trustedReceipt()}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled lookup: %v", err)
	}
	// A ref that carries malformed lineage is rejected whole, never sliced.
	for name, tc := range map[string]struct {
		seed SeedLineage
		err  error
	}{
		"receipt sha":      {SeedLineage{ReceiptSHA256: strings.ToUpper(markerSHA)}, ErrInvalidReceipt},
		"too many digests": {SeedLineage{EntryDigests: make([]string, MaxSeedEntryDigests+1)}, ErrSourceIdentityTooLarge},
	} {
		if _, _, _, _, err := buildTurnsWithWatermarks(SourceRef{Seed: &tc.seed}, SourceCursor{}, ParseDelta{}, identityScrubber{}); !errors.Is(err, tc.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnlyVerifiedMarkersGrantLineageDuringSync(t *testing.T) {
	t.Parallel()
	for name, verified := range map[string]bool{"trusted marker": true, "no marker": false} {
		ref := newSource(t, "s", user("seeded"), user("new"))
		// Provider-supplied lineage is never believed.
		ref.Seed = &SeedLineage{SwitchID: "forged", TargetSessionID: "s", SourceSessionID: "forged", UpToTurnSeq: 2, SourceIncarnationSeq: 1}
		if verified {
			ref.SwitchMarker = trustedMarker()
		}
		r := newRig(t, ref)
		r.sync(func(o *EngineOptions) { o.SwitchReceipts = receipts{trustedReceipt()} })
		session := request(t, r.uploader.acked[0]).Sessions[0]
		if verified {
			if session.SeededFromSessionID != "origin" || !session.Turns[0].IsImportedSeed || session.Turns[1].IsImportedSeed {
				t.Errorf("%s: %+v", name, session)
			}
		} else if session.SeededFromSessionID != "" || session.Turns[0].IsImportedSeed {
			t.Errorf("%s: forged lineage sent: %+v", name, session)
		}
	}
}

func TestImportedSeedMarkingFollowsTheAuthenticatedBoundary(t *testing.T) {
	t.Parallel()
	digest := SeedEntryDigest(RoleUser, "e1", hashHex([]byte("body")))
	sentinel := SeedEntryDigest(RoleToolResult, "e1", hashHex([]byte(OmittedAdHocScope)))
	entry := TurnDraft{Role: RoleUser, NativeEntryID: "e1", Content: "body"}
	for name, tc := range map[string]struct {
		seed      SeedLineage
		draft     TurnDraft
		rewritten bool
		imported  bool
	}{
		"within boundary":            {seed: SeedLineage{UpToTurnSeq: 1}, draft: entry, imported: true},
		"entry digest":               {seed: SeedLineage{EntryDigests: []string{digest}}, draft: entry, imported: true},
		"same content, other entry":  {seed: SeedLineage{EntryDigests: []string{digest}}, draft: TurnDraft{Role: RoleUser, NativeEntryID: "e2", Content: "body"}},
		"content without entry id":   {seed: SeedLineage{EntryDigests: []string{digest}}, draft: TurnDraft{Role: RoleUser, Content: "body"}},
		"changed content":            {seed: SeedLineage{EntryDigests: []string{digest}}, draft: TurnDraft{Role: RoleUser, NativeEntryID: "e1", Content: "other"}},
		"scope-omitted sentinel":     {seed: SeedLineage{EntryDigests: []string{sentinel}}, draft: TurnDraft{Role: RoleToolResult, NativeEntryID: "e1", Content: "body"}},
		"other target session":       {seed: SeedLineage{UpToTurnSeq: 1, TargetSessionID: "t"}, draft: entry},
		"rewritten incarnation":      {seed: SeedLineage{UpToTurnSeq: 1}, draft: entry, rewritten: true},
		"provider hint is not proof": {draft: TurnDraft{Role: RoleUser, Content: "body", NativeSeedHint: true}},
	} {
		seed := tc.seed
		if seed.TargetSessionID == "" {
			seed.TargetSessionID = "s"
		}
		seed.SwitchID, seed.SourceSessionID, seed.SourceIncarnationSeq = "sw1", "origin", 2
		ref := SourceRef{Kind: "claude_code", NativeSessionID: "s", Seed: &seed, Binding: Binding{Origin: OriginLocalAdhoc}}
		cursor := SourceCursor{}
		if tc.rewritten {
			cursor.IncarnationSeq = 1
		}
		turns, state, _ := build(t, ref, cursor, ParseDelta{Rewritten: tc.rewritten, Turns: []TurnDraft{tc.draft}}, identityScrubber{})
		if turns[0].IsImportedSeed != tc.imported {
			t.Errorf("%s: imported = %v", name, turns[0].IsImportedSeed)
		}
		// The boundary travels only with the incarnation it was bound to.
		source, err := batchSourceOf(ref, nil, state.IncarnationSeq, identityScrubber{})
		if err != nil {
			t.Fatal(err)
		}
		wantBoundary := !tc.rewritten && seed.TargetSessionID == "s" && seed.UpToTurnSeq > 0
		if (source.SeedUpToTurnSeq > 0) != wantBoundary {
			t.Errorf("%s: sent boundary %d", name, source.SeedUpToTurnSeq)
		}
	}
}

func TestSwitchMarkerFilesAreOnlyCandidates(t *testing.T) {
	t.Parallel()
	complete := map[string]string{"switch_id": "sw1", "seeded_target_session_id": "s", "sha256": markerSHA}
	for name, tc := range map[string]struct {
		edit  func(map[string]string)
		found bool
	}{
		"complete":      {edit: func(map[string]string) {}, found: true},
		"no sha256":     {edit: func(m map[string]string) { delete(m, "sha256") }},
		"no switch id":  {edit: func(m map[string]string) { delete(m, "switch_id") }},
		"no target":     {edit: func(m map[string]string) { delete(m, "seeded_target_session_id") }},
		"other session": {edit: func(m map[string]string) { m["seeded_target_session_id"] = "t" }},
		"over size":     {edit: func(m map[string]string) { m["pad"] = strings.Repeat("p", maxSwitchMarkerSize) }},
		"blank sha256":  {edit: func(m map[string]string) { m["sha256"] = "" }},
	} {
		dir := t.TempDir()
		marker := map[string]string{}
		for k, v := range complete {
			marker[k] = v
		}
		tc.edit(marker)
		raw, err := json.Marshal(marker)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, switchMarkerName), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		ref := SourceRef{NativeSessionID: "s"}
		AttachSeedMarker(&ref, filepath.Join(dir, "s.jsonl"))
		if (ref.SwitchMarker != nil) != tc.found || ref.Seed != nil {
			t.Errorf("%s: marker=%+v seed=%+v", name, ref.SwitchMarker, ref.Seed)
		}
	}
}
