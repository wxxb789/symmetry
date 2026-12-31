package collector

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// sentSessions is a two-session request: one with two incarnations and one with one.
func sentSessions() (string, *expectedAckRequest, ArchiveIngestRequest) {
	req := ArchiveIngestRequest{BatchID: uuid.NewString(), Sessions: []ArchiveIngestSession{
		{HarnessKind: "claude_code", NativeSessionID: "one", Turns: []ArchiveIngestTurn{{IncarnationSeq: 1, TurnSeq: 1}, {IncarnationSeq: 2, TurnSeq: 1}}},
		{HarnessKind: "codex", NativeSessionID: "two", Turns: []ArchiveIngestTurn{{IncarnationSeq: 1, TurnSeq: 2}}},
	}}
	expected := &expectedAckRequest{}
	for _, s := range req.Sessions {
		session := expectedAckSession{harnessKind: s.HarnessKind, nativeSessionID: s.NativeSessionID}
		for _, turn := range s.Turns {
			session.turns = append(session.turns, expectedAckTurn{turn.IncarnationSeq, turn.TurnSeq})
		}
		expected.sessions = append(expected.sessions, session)
	}
	return req.BatchID, expected, req
}

func TestAckMustMatchTheSentTurnsExactly(t *testing.T) {
	t.Parallel()
	type ack = archiveIngestResponse
	for name, tc := range map[string]struct {
		edit func(*ack)
		ok   bool
	}{
		"exact": {edit: func(*ack) {}, ok: true},
		"consistently bumped incarnations": {edit: func(a *ack) {
			a.Sessions[0].Turns[0].IncarnationSeq, a.Sessions[0].Turns[1].IncarnationSeq = 4, 5
		}, ok: true},
		"wrong batch id":   {edit: func(a *ack) { a.BatchID = uuid.NewString() }},
		"wrong schema":     {edit: func(a *ack) { a.SchemaVersion = "v1" }},
		"empty sessions":   {edit: func(a *ack) { a.Sessions = []archiveIngestResponseSession{} }},
		"partial turns":    {edit: func(a *ack) { a.Sessions[0].Turns = a.Sessions[0].Turns[:1] }},
		"swapped sessions": {edit: func(a *ack) { a.Sessions[0], a.Sessions[1] = a.Sessions[1], a.Sessions[0] }},
		"swapped incarnations": {edit: func(a *ack) {
			turns := a.Sessions[0].Turns
			turns[0].SourceIncarnationSeq, turns[1].SourceIncarnationSeq = 2, 1
		}},
		"two sources mapped to one incarnation": {edit: func(a *ack) { a.Sessions[0].Turns[0].IncarnationSeq = 2 }},
		"incarnation below the source":          {edit: func(a *ack) { a.Sessions[0].Turns[1].IncarnationSeq = 1 }},
		"other turn_seq":                        {edit: func(a *ack) { a.Sessions[1].Turns[0].TurnSeq = 3 }},
		"duplicate turn id":                     {edit: func(a *ack) { a.Sessions[1].Turns[0].TurnID = a.Sessions[0].Turns[0].TurnID }},
		"duplicate session id":                  {edit: func(a *ack) { a.Sessions[1].SessionID = a.Sessions[0].SessionID }},
		"invalid session id":                    {edit: func(a *ack) { a.Sessions[0].SessionID = "x" }},
	} {
		batchID, expected, req := sentSessions()
		response := ackFor(req)
		tc.edit(&response)
		body, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateIngestResponseBody(body, batchID, expected); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAckEnvelopeIsDecodedStrictly(t *testing.T) {
	t.Parallel()
	batchID, expected, req := sentSessions()
	raw, err := json.Marshal(ackFor(req))
	if err != nil {
		t.Fatal(err)
	}
	valid := string(raw)
	replace := func(old, new string) string { return strings.Replace(valid, old, new, 1) }
	for name, body := range map[string]string{
		"empty":             "",
		"truncated":         valid[:len(valid)/2],
		"trailing data":     valid + "{}",
		"non UTF-8":         replace("claude_code", "claude_\xff"),
		"unknown field":     replace(`{`, `{"extra":1,`),
		"duplicate field":   replace(`{`, `{"replayed":false,`),
		"missing batch id":  replace(`"batch_id":"`+batchID+`",`, ""),
		"wrong type":        replace(`"turn_seq":1`, `"turn_seq":"1"`),
		"fractional number": replace(`"turn_seq":1`, `"turn_seq":1.5`),
		"missing replayed":  replace(`,"replayed":false}`, `}`),
	} {
		if body == valid {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if err := validateIngestResponseBody([]byte(body), batchID, expected); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
