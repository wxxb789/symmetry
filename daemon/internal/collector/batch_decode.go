package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
)

// decodeStrictArchiveIngestRequest performs a single-pass, case-sensitive,
// presence-aware decode of contracts/generated/schemas/archive-ingest-request.schema.json.
// Unlike encoding/json struct decoding, it rejects case-folded property names
// (additionalProperties: false), duplicate keys, explicit JSON null on any
// non-nullable property, malformed UTF-8, empty present pattern-constrained
// optional strings, non-integer numbers, and trailing content.
func decodeStrictArchiveIngestRequest(raw []byte) (ArchiveIngestRequest, error) {
	if !utf8.Valid(raw) {
		return ArchiveIngestRequest{}, fmt.Errorf("%w: invalid UTF-8", ErrInvalidBatch)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	req, err := decodeArchiveIngestRequestObject(dec)
	if err != nil {
		if errors.Is(err, ErrBatchTurnLimit) {
			return ArchiveIngestRequest{}, err
		}
		return ArchiveIngestRequest{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ArchiveIngestRequest{}, fmt.Errorf("%w: trailing JSON content", ErrInvalidBatch)
	}
	return req, nil
}

func decodeArchiveIngestRequestObject(dec *json.Decoder) (ArchiveIngestRequest, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return ArchiveIngestRequest{}, err
	}
	var req ArchiveIngestRequest
	var seenSchema, seenBatchID, seenInstance, seenSessions bool
	for dec.More() {
		key, err := readObjectKey(dec)
		if err != nil {
			return ArchiveIngestRequest{}, err
		}
		switch key {
		case "schema_version":
			if seenSchema {
				return ArchiveIngestRequest{}, fmt.Errorf("duplicate field %q", key)
			}
			seenSchema = true
			if req.SchemaVersion, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestRequest{}, err
			}
		case "batch_id":
			if seenBatchID {
				return ArchiveIngestRequest{}, fmt.Errorf("duplicate field %q", key)
			}
			seenBatchID = true
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestRequest{}, err
			}
			if v == "" {
				return ArchiveIngestRequest{}, errors.New("batch_id must not be empty")
			}
			req.BatchID = v
		case "instance_id":
			if seenInstance {
				return ArchiveIngestRequest{}, fmt.Errorf("duplicate field %q", key)
			}
			seenInstance = true
			if req.InstanceID, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestRequest{}, err
			}
		case "sessions":
			if seenSessions {
				return ArchiveIngestRequest{}, fmt.Errorf("duplicate field %q", key)
			}
			seenSessions = true
			if req.Sessions, err = decodeArchiveIngestSessions(dec); err != nil {
				return ArchiveIngestRequest{}, err
			}
		default:
			return ArchiveIngestRequest{}, fmt.Errorf("unknown field %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return ArchiveIngestRequest{}, err
	}
	if !seenSchema || !seenBatchID || !seenInstance || !seenSessions {
		return ArchiveIngestRequest{}, errors.New("missing required archive ingest field")
	}
	return req, nil
}

func decodeArchiveIngestSessions(dec *json.Decoder) ([]ArchiveIngestSession, error) {
	if err := expectDelim(dec, '['); err != nil {
		return nil, err
	}
	sessions := make([]ArchiveIngestSession, 0, 1)
	for dec.More() {
		if len(sessions) >= 32 {
			return nil, errors.New("sessions count exceeds 32")
		}
		sess, err := decodeArchiveIngestSession(dec)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return sessions, nil
}

func decodeArchiveIngestSession(dec *json.Decoder) (ArchiveIngestSession, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return ArchiveIngestSession{}, err
	}
	var s ArchiveIngestSession
	var seen [15]bool
	for dec.More() {
		key, err := readObjectKey(dec)
		if err != nil {
			return ArchiveIngestSession{}, err
		}
		switch key {
		case "native_session_id":
			if err := markSeen(&seen[0], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.NativeSessionID, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "harness_kind":
			if err := markSeen(&seen[1], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.HarnessKind, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "origin":
			if err := markSeen(&seen[2], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestSession{}, err
			}
			s.Origin = Origin(v)
		case "repository_slug":
			if err := markSeen(&seen[11], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.RepositorySlug, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "run_id":
			if err := markSeen(&seen[12], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.RunID, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "git_branch":
			if err := markSeen(&seen[3], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.GitBranch, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "head_oid":
			if err := markSeen(&seen[4], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestSession{}, err
			}
			if v == "" {
				return ArchiveIngestSession{}, errors.New("head_oid must not be empty")
			}
			s.HeadOID = v
		case "started_at":
			if err := markSeen(&seen[5], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.StartedAt, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "last_activity_at":
			if err := markSeen(&seen[6], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.LastActivityAt, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "outcome":
			if err := markSeen(&seen[13], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.Outcome, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "seeded_from_session_id":
			if err := markSeen(&seen[7], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestSession{}, err
			}
			if len(v) < 1 {
				return ArchiveIngestSession{}, errors.New("seeded_from_session_id must not be empty")
			}
			s.SeededFromSessionID = v
		case "seeded_from_harness_kind":
			if err := markSeen(&seen[14], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.SeededFromHarnessKind, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestSession{}, err
			}
		case "seeded_from_incarnation_seq":
			if err := markSeen(&seen[8], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			v, err := readStrictInt(dec, key)
			if err != nil {
				return ArchiveIngestSession{}, err
			}
			s.SeededFromIncarnationSeq = &v
		case "seeded_up_to_turn_seq":
			if err := markSeen(&seen[9], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			v, err := readStrictInt(dec, key)
			if err != nil {
				return ArchiveIngestSession{}, err
			}
			s.SeededUpToTurnSeq = &v
		case "turns":
			if err := markSeen(&seen[10], key); err != nil {
				return ArchiveIngestSession{}, err
			}
			if s.Turns, err = decodeArchiveIngestTurns(dec); err != nil {
				return ArchiveIngestSession{}, err
			}
		default:
			return ArchiveIngestSession{}, fmt.Errorf("unknown field %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return ArchiveIngestSession{}, err
	}
	if !seen[0] || !seen[1] || !seen[2] || !seen[5] || !seen[6] || !seen[10] {
		return ArchiveIngestSession{}, errors.New("missing required session field")
	}
	return s, nil
}

func decodeArchiveIngestTurns(dec *json.Decoder) ([]ArchiveIngestTurn, error) {
	if err := expectDelim(dec, '['); err != nil {
		return nil, err
	}
	turns := make([]ArchiveIngestTurn, 0, 8)
	for dec.More() {
		if len(turns) >= MaxTurnsPerBatch {
			return nil, ErrBatchTurnLimit
		}
		turn, err := decodeArchiveIngestTurn(dec)
		if err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return turns, nil
}

func decodeArchiveIngestTurn(dec *json.Decoder) (ArchiveIngestTurn, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return ArchiveIngestTurn{}, err
	}
	var t ArchiveIngestTurn
	var seen [18]bool
	for dec.More() {
		key, err := readObjectKey(dec)
		if err != nil {
			return ArchiveIngestTurn{}, err
		}
		switch key {
		case "incarnation_seq":
			if err := markSeen(&seen[0], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.IncarnationSeq, err = readStrictInt(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "turn_seq":
			if err := markSeen(&seen[1], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.TurnSeq, err = readStrictInt(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "native_entry_id":
			if err := markSeen(&seen[2], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.NativeEntryID, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "parent_entry_id":
			if err := markSeen(&seen[10], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.ParentEntryID, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "role":
			if err := markSeen(&seen[3], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestTurn{}, err
			}
			t.Role = Role(v)
		case "model":
			if err := markSeen(&seen[11], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.Model, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "tool_name":
			if err := markSeen(&seen[4], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.ToolName, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "files_touched":
			if err := markSeen(&seen[5], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.FilesTouched, err = readStrictStringArray(dec, key, MaxFilesTouched); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "content_text":
			if err := markSeen(&seen[6], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.ContentText, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "content_sha256":
			if err := markSeen(&seen[7], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.ContentSHA256, err = readStrictString(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "structured_payload":
			if err := markSeen(&seen[12], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.StructuredPayload, err = readStrictObjectRaw(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "content_truncated":
			if err := markSeen(&seen[13], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.ContentTruncated, err = readStrictBool(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "omitted_bytes":
			if err := markSeen(&seen[14], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.OmittedBytes, err = readStrictInt(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "input_tokens":
			if err := markSeen(&seen[15], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.InputTokens, err = readStrictInt64(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "output_tokens":
			if err := markSeen(&seen[16], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.OutputTokens, err = readStrictInt64(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "cost_microusd":
			if err := markSeen(&seen[17], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.CostMicroUSD, err = readStrictInt64(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "is_imported_seed":
			if err := markSeen(&seen[8], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			if t.IsImportedSeed, err = readStrictBool(dec, key); err != nil {
				return ArchiveIngestTurn{}, err
			}
		case "occurred_at":
			if err := markSeen(&seen[9], key); err != nil {
				return ArchiveIngestTurn{}, err
			}
			v, err := readStrictString(dec, key)
			if err != nil {
				return ArchiveIngestTurn{}, err
			}
			if v == "" {
				return ArchiveIngestTurn{}, errors.New("occurred_at must not be empty")
			}
			t.OccurredAt = v
		default:
			return ArchiveIngestTurn{}, fmt.Errorf("unknown field %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return ArchiveIngestTurn{}, err
	}
	if !seen[0] || !seen[1] || !seen[3] || !seen[6] || !seen[7] {
		return ArchiveIngestTurn{}, errors.New("missing required turn field")
	}
	return t, nil
}

func markSeen(slot *bool, key string) error {
	if *slot {
		return fmt.Errorf("duplicate field %q", key)
	}
	*slot = true
	return nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != want {
		return fmt.Errorf("expected %q, got %v", want, tok)
	}
	return nil
}

func readObjectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("expected string key, got %T", tok)
	}
	return s, nil
}

func readStrictString(dec *json.Decoder, field string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("%s must be string", field)
	}
	return s, nil
}

func readStrictBool(dec *json.Decoder, field string) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	b, ok := tok.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be boolean", field)
	}
	return b, nil
}

func readStrictInt(dec *json.Decoder, field string) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	v, err := strconv.ParseInt(string(num), 10, 64)
	if err != nil || v < math.MinInt || v > math.MaxInt {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	return int(v), nil
}

func readStrictInt64(dec *json.Decoder, field string) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	v, err := strconv.ParseInt(string(num), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	return v, nil
}

func readStrictObjectRaw(dec *json.Decoder, field string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%s must be JSON object: %w", field, err)
	}
	compacted, ok := compactJSON(raw)
	if !ok || !isJSONObject(compacted) {
		return nil, fmt.Errorf("%s must be JSON object", field)
	}
	return compacted, nil
}

func readStrictStringArray(dec *json.Decoder, field string, maxItems int) ([]string, error) {
	if err := expectDelim(dec, '['); err != nil {
		return nil, fmt.Errorf("%s must be array", field)
	}
	out := make([]string, 0)
	for dec.More() {
		if len(out) >= maxItems {
			return nil, fmt.Errorf("%s exceeds %d items", field, maxItems)
		}
		s, err := readStrictString(dec, field)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}
