package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	uploadResponseLimit = 64 << 10
	uploadContentType   = "application/json"
	defaultIngestPath   = "/api/v2/archive/ingest"
)

var (
	// ErrUploadRejected marks a control-side rejection. Permanent record
	// rejections wrap PermanentRejectError; auth rejections are distinct so a
	// runner can refresh credentials instead of dropping durable batches.
	ErrUploadRejected     = errors.New("collector: control rejected archive batch")
	ErrUploadUnauthorized = errors.New("collector: archive ingest credential rejected")
)

// UploadRejection is one non-2xx control response.
type UploadRejection struct {
	Status int
	Code   string
	Detail string
}

func (e *UploadRejection) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: status %d code %s", ErrUploadRejected, e.Status, e.Code)
	}
	return fmt.Sprintf("%s: status %d", ErrUploadRejected, e.Status)
}

func (e *UploadRejection) Is(target error) bool { return target == ErrUploadRejected }

// HTTPUploader posts compressed ArchiveIngestRequest batches.
type HTTPUploader struct {
	endpoint      *url.URL
	instanceToken string
	client        *http.Client
}

// HTTPUploaderOptions configures the control ingest endpoint.
type HTTPUploaderOptions struct {
	BaseURL       string
	InstanceToken string
	Path          string
	Client        *http.Client
}

// NewHTTPUploader validates the control URL and builds a redirect-free client.
func NewHTTPUploader(options HTTPUploaderOptions) (*HTTPUploader, error) {
	parsed, err := url.Parse(options.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("collector: parse control URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("collector: control URL must use http or https")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return nil, errors.New("collector: control URL must use https outside loopback")
	}
	if options.InstanceToken == "" {
		return nil, errors.New("collector: instance token is required")
	}
	path := options.Path
	if path == "" {
		path = defaultIngestPath
	}
	endpoint := *parsed
	endpoint.Path = strings.TrimRight(parsed.Path, "/") + path
	endpoint.RawQuery = ""

	client := options.Client
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	return &HTTPUploader{endpoint: &endpoint, instanceToken: options.InstanceToken, client: client}, nil
}

// Upload validates the wire caps locally and returns nil only after control
// durably acknowledged the exact batch id.
func (u *HTTPUploader) Upload(ctx context.Context, batch EncodedBatch) error {
	rawRequest, err := validateEncodedBatch(batch)
	if err != nil {
		return err
	}
	expectedReq, err := decodeExpectedRequestForAck(rawRequest, batch)
	if err != nil {
		return err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.endpoint.String(), bytes.NewReader(batch.Payload))
	if err != nil {
		return err
	}
	request.Header.Set("content-type", uploadContentType)
	request.Header.Set("content-encoding", "gzip")
	request.Header.Set("accept", "application/json")
	request.Header.Set("authorization", "Bearer "+u.instanceToken)

	response, err := u.client.Do(request)
	if err != nil {
		return fmt.Errorf("collector: upload batch %s: %w: %w", batch.BatchID, ErrUploadOutcomeUncertain, err)
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, uploadResponseLimit+1))
	if readErr != nil {
		return fmt.Errorf("collector: read ingest response for batch %s: %w: %w", batch.BatchID, ErrUploadOutcomeUncertain, readErr)
	}
	if len(body) > uploadResponseLimit {
		return fmt.Errorf("collector: ingest response for batch %s exceeds %d bytes: %w", batch.BatchID, uploadResponseLimit, ErrUploadOutcomeUncertain)
	}

	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		if err := validateIngestResponseBody(body, batch.BatchID, expectedReq); err != nil {
			return fmt.Errorf("%w: %w", ErrUploadOutcomeUncertain, err)
		}
		return nil
	}

	rejection := &UploadRejection{Status: response.StatusCode, Code: errorCode(body), Detail: strings.TrimSpace(string(body))}
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %w", ErrUploadUnauthorized, rejection)
	case permanentRejectionStatus(response.StatusCode):
		return &PermanentRejectError{Reason: "control rejected archive batch", Err: rejection}
	default:
		return rejection
	}
}

// IsTransientUploadError reports whether retrying the same durable stage can
// eventually succeed without operator action.
func IsTransientUploadError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrDiskFull) {
		return true
	}
	if IsTerminalReject(err) {
		return false
	}
	var rejection *UploadRejection
	if errors.As(err, &rejection) {
		return rejection.Status == http.StatusRequestTimeout ||
			rejection.Status == http.StatusTooManyRequests ||
			rejection.Status >= 500
	}
	return true
}

func permanentRejectionStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
		http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func validateEncodedBatch(batch EncodedBatch) ([]byte, error) {
	if batch.BatchID == "" {
		return nil, fmt.Errorf("%w: missing batch id", ErrInvalidBatch)
	}
	if batch.TurnCount > MaxTurnsPerBatch {
		return nil, ErrBatchTurnLimit
	}
	if len(batch.Payload) > MaxBatchCompressedBytes {
		return nil, ErrCompressedBatchTooLarge
	}
	if batch.DecompressedBytes > MaxBatchDecompressedBytes {
		return nil, ErrDecompressedBatchTooLarge
	}
	if len(batch.Payload) < 2 || batch.Payload[0] != 0x1f || batch.Payload[1] != 0x8b {
		return nil, fmt.Errorf("%w: payload is not gzip", ErrInvalidBatch)
	}
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip payload", ErrInvalidBatch)
	}
	defer reader.Close()
	limited := io.LimitReader(reader, int64(MaxBatchDecompressedBytes)+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: decompress payload: %v", ErrInvalidBatch, err)
	}
	if len(raw) > MaxBatchDecompressedBytes {
		return nil, ErrDecompressedBatchTooLarge
	}
	return raw, nil
}

func errorCode(body []byte) string {
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	if payload.Error != "" {
		return payload.Error
	}
	return payload.Code
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

type archiveIngestResponse struct {
	SchemaVersion string                         `json:"schema_version"`
	BatchID       string                         `json:"batch_id"`
	Replayed      bool                           `json:"replayed"`
	Sessions      []archiveIngestResponseSession `json:"sessions"`
}

type archiveIngestResponseSession struct {
	SessionID       string                      `json:"session_id"`
	HarnessKind     string                      `json:"harness_kind"`
	NativeSessionID string                      `json:"native_session_id"`
	IncarnationSeq  int                         `json:"incarnation_seq"`
	Turns           []archiveIngestResponseTurn `json:"turns"`
}

type archiveIngestResponseTurn struct {
	TurnID               string `json:"turn_id"`
	SourceIncarnationSeq int    `json:"source_incarnation_seq"`
	IncarnationSeq       int    `json:"incarnation_seq"`
	TurnSeq              int    `json:"turn_seq"`
	Replayed             bool   `json:"replayed"`
}

type expectedAckTurn struct {
	incarnationSeq int
	turnSeq        int
}

type expectedAckSessionKey struct {
	harnessKind     string
	nativeSessionID string
}

type expectedAckSession struct {
	harnessKind     string
	nativeSessionID string
	turns           []expectedAckTurn
}

type expectedAckRequest struct {
	sessions []expectedAckSession
}

func decodeExpectedRequestForAck(raw []byte, batch EncodedBatch) (*expectedAckRequest, error) {
	var req struct {
		SchemaVersion string `json:"schema_version"`
		BatchID       string `json:"batch_id"`
		Sessions      []struct {
			HarnessKind     string `json:"harness_kind"`
			NativeSessionID string `json:"native_session_id"`
			Turns           []struct {
				IncarnationSeq int `json:"incarnation_seq"`
				TurnSeq        int `json:"turn_seq"`
			} `json:"turns"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("%w: parse encoded batch json: %v", ErrInvalidBatch, err)
	}
	if req.SchemaVersion != ArchiveIngestSchemaVersion {
		return nil, fmt.Errorf("%w: encoded batch schema_version %q does not match %q", ErrInvalidBatch, req.SchemaVersion, ArchiveIngestSchemaVersion)
	}
	if !isLowerUUID(req.BatchID) || req.BatchID != batch.BatchID {
		return nil, fmt.Errorf("%w: encoded batch_id %q does not match metadata %q", ErrInvalidBatch, req.BatchID, batch.BatchID)
	}
	if len(req.Sessions) == 0 {
		return nil, fmt.Errorf("%w: encoded batch has no sessions", ErrInvalidBatch)
	}
	out := &expectedAckRequest{
		sessions: make([]expectedAckSession, 0, len(req.Sessions)),
	}
	seenSessionKeys := make(map[expectedAckSessionKey]struct{}, len(req.Sessions))
	totalTurns := 0
	for _, s := range req.Sessions {
		if !IsValidWireHarnessKind(s.HarnessKind) || len(s.NativeSessionID) < 1 || len(s.NativeSessionID) > MaxNativeSessionIDBytes {
			return nil, fmt.Errorf("%w: encoded batch session has invalid harness_kind or native_session_id", ErrInvalidBatch)
		}
		sk := expectedAckSessionKey{harnessKind: s.HarnessKind, nativeSessionID: s.NativeSessionID}
		if _, dup := seenSessionKeys[sk]; dup {
			return nil, fmt.Errorf("%w: duplicate session (%s, %s) in encoded batch", ErrInvalidBatch, s.HarnessKind, s.NativeSessionID)
		}
		seenSessionKeys[sk] = struct{}{}
		expSess := expectedAckSession{
			harnessKind:     s.HarnessKind,
			nativeSessionID: s.NativeSessionID,
			turns:           make([]expectedAckTurn, 0, len(s.Turns)),
		}
		seenSrcCoords := make(map[expectedAckTurn]struct{}, len(s.Turns))
		for _, t := range s.Turns {
			if !isSafeWireSeq(t.IncarnationSeq) || !isSafeWireSeq(t.TurnSeq) {
				return nil, fmt.Errorf("%w: encoded batch turn has invalid coordinates", ErrInvalidBatch)
			}
			coord := expectedAckTurn{incarnationSeq: t.IncarnationSeq, turnSeq: t.TurnSeq}
			if _, dup := seenSrcCoords[coord]; dup {
				return nil, fmt.Errorf("%w: duplicate turn coordinate (%d,%d) in encoded batch", ErrInvalidBatch, t.IncarnationSeq, t.TurnSeq)
			}
			seenSrcCoords[coord] = struct{}{}
			expSess.turns = append(expSess.turns, expectedAckTurn{
				incarnationSeq: t.IncarnationSeq,
				turnSeq:        t.TurnSeq,
			})
			totalTurns++
		}
		out.sessions = append(out.sessions, expSess)
	}
	if batch.TurnCount > 0 && totalTurns != batch.TurnCount {
		return nil, fmt.Errorf("%w: encoded turn count %d does not match metadata %d", ErrInvalidBatch, totalTurns, batch.TurnCount)
	}
	return out, nil
}

func validateIngestResponseBody(body []byte, expectedBatchID string, expected *expectedAckRequest) error {
	if len(body) == 0 {
		return fmt.Errorf("collector: empty ingest ack for batch %s", expectedBatchID)
	}
	if !utf8.Valid(body) {
		return fmt.Errorf("collector: non-UTF-8 ingest ack for batch %s", expectedBatchID)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	ack, err := decodeStrictIngestResponse(dec)
	if err != nil {
		return fmt.Errorf("collector: invalid ingest ack for batch %s: %w", expectedBatchID, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("collector: trailing data in ingest ack for batch %s", expectedBatchID)
	}
	if ack.SchemaVersion != "symmetry.v2.archive_ingest_response" {
		return fmt.Errorf("collector: unexpected ingest ack schema_version %q for batch %s", ack.SchemaVersion, expectedBatchID)
	}
	if !isLowerUUID(ack.BatchID) || ack.BatchID != expectedBatchID {
		return fmt.Errorf("collector: ingest ack batch_id %q does not match sent batch %s", ack.BatchID, expectedBatchID)
	}
	seenTurnIDs := make(map[string]struct{})
	for _, sess := range ack.Sessions {
		if !isLowerUUID(sess.SessionID) || !isSafeWireSeq(sess.IncarnationSeq) {
			return fmt.Errorf("collector: invalid session entry in ingest ack for batch %s", expectedBatchID)
		}
		if !IsValidWireHarnessKind(sess.HarnessKind) || len(sess.NativeSessionID) < 1 || len(sess.NativeSessionID) > MaxNativeSessionIDBytes {
			return fmt.Errorf("collector: invalid session identity in ingest ack for batch %s", expectedBatchID)
		}
		for _, turn := range sess.Turns {
			if !isLowerUUID(turn.TurnID) || !isSafeWireSeq(turn.SourceIncarnationSeq) || !isSafeWireSeq(turn.IncarnationSeq) || !isSafeWireSeq(turn.TurnSeq) {
				return fmt.Errorf("collector: invalid turn entry in ingest ack for batch %s", expectedBatchID)
			}
			if _, dup := seenTurnIDs[turn.TurnID]; dup {
				return fmt.Errorf("collector: duplicate turn_id %s in ingest ack for batch %s", turn.TurnID, expectedBatchID)
			}
			seenTurnIDs[turn.TurnID] = struct{}{}
		}
	}
	if expected == nil {
		return nil
	}
	if len(ack.Sessions) != len(expected.sessions) {
		return fmt.Errorf("collector: ingest ack session count %d does not cover sent sessions %d for batch %s",
			len(ack.Sessions), len(expected.sessions), expectedBatchID)
	}
	seenSessionIDs := make(map[string]struct{}, len(ack.Sessions))
	for i, expSess := range expected.sessions {
		gotSess := ack.Sessions[i]
		if gotSess.HarnessKind != expSess.harnessKind || gotSess.NativeSessionID != expSess.nativeSessionID {
			return fmt.Errorf("collector: ingest ack session[%d] identity (%s,%s) does not match sent (%s,%s) for batch %s",
				i, gotSess.HarnessKind, gotSess.NativeSessionID, expSess.harnessKind, expSess.nativeSessionID, expectedBatchID)
		}
		if _, dup := seenSessionIDs[gotSess.SessionID]; dup {
			return fmt.Errorf("collector: duplicate session_id %s in ingest ack for batch %s", gotSess.SessionID, expectedBatchID)
		}
		seenSessionIDs[gotSess.SessionID] = struct{}{}
		if len(gotSess.Turns) != len(expSess.turns) {
			return fmt.Errorf("collector: ingest ack session[%d] turn count %d does not cover sent turns %d for batch %s",
				i, len(gotSess.Turns), len(expSess.turns), expectedBatchID)
		}
		// Verify exact (harness_kind, native_session_id, source_incarnation_seq, turn_seq)
		// coverage per session separately from Control-coordinate uniqueness and
		// source<->Control incarnation bijection. Swapping two turns with different
		// source_incarnation_seq values (e.g. (1,1) vs (2,1)) is rejected because
		// each ACK turn explicitly carries its source_incarnation_seq.
		expTurnSet := make(map[expectedAckTurn]struct{}, len(expSess.turns))
		for _, expTurn := range expSess.turns {
			expTurnSet[expTurn] = struct{}{}
		}
		srcToCtrlInc := make(map[int]int)
		ctrlToSrcInc := make(map[int]int)
		seenSrcCoords := make(map[expectedAckTurn]struct{}, len(gotSess.Turns))
		seenCtrlCoords := make(map[expectedAckTurn]struct{}, len(gotSess.Turns))
		for j, expTurn := range expSess.turns {
			gotTurn := gotSess.Turns[j]
			if gotTurn.SourceIncarnationSeq != expTurn.incarnationSeq {
				return fmt.Errorf("collector: ingest ack session[%d] turn[%d] source_incarnation_seq %d does not match sent %d for batch %s",
					i, j, gotTurn.SourceIncarnationSeq, expTurn.incarnationSeq, expectedBatchID)
			}
			if gotTurn.IncarnationSeq < expTurn.incarnationSeq {
				return fmt.Errorf("collector: ingest ack session[%d] turn[%d] incarnation_seq %d is below sent %d for batch %s",
					i, j, gotTurn.IncarnationSeq, expTurn.incarnationSeq, expectedBatchID)
			}
			if gotTurn.TurnSeq != expTurn.turnSeq {
				return fmt.Errorf("collector: ingest ack session[%d] turn[%d] turn_seq %d does not match sent %d for batch %s",
					i, j, gotTurn.TurnSeq, expTurn.turnSeq, expectedBatchID)
			}
			srcCoord := expectedAckTurn{incarnationSeq: gotTurn.SourceIncarnationSeq, turnSeq: gotTurn.TurnSeq}
			if _, ok := expTurnSet[srcCoord]; !ok {
				return fmt.Errorf("collector: ingest ack session[%d] unexpected source turn coordinate (%d,%d) for batch %s",
					i, srcCoord.incarnationSeq, srcCoord.turnSeq, expectedBatchID)
			}
			if _, dup := seenSrcCoords[srcCoord]; dup {
				return fmt.Errorf("collector: ingest ack session[%d] duplicate source turn coordinate (%d,%d) for batch %s",
					i, srcCoord.incarnationSeq, srcCoord.turnSeq, expectedBatchID)
			}
			seenSrcCoords[srcCoord] = struct{}{}
			if prevCtrl, ok := srcToCtrlInc[gotTurn.SourceIncarnationSeq]; ok {
				if prevCtrl != gotTurn.IncarnationSeq {
					return fmt.Errorf("collector: ingest ack session[%d] inconsistent incarnation mapping for source incarnation %d in batch %s",
						i, gotTurn.SourceIncarnationSeq, expectedBatchID)
				}
			} else {
				if prevSrc, used := ctrlToSrcInc[gotTurn.IncarnationSeq]; used && prevSrc != gotTurn.SourceIncarnationSeq {
					return fmt.Errorf("collector: ingest ack session[%d] control incarnation %d claimed by multiple source incarnations (%d and %d) in batch %s",
						i, gotTurn.IncarnationSeq, prevSrc, gotTurn.SourceIncarnationSeq, expectedBatchID)
				}
				srcToCtrlInc[gotTurn.SourceIncarnationSeq] = gotTurn.IncarnationSeq
				ctrlToSrcInc[gotTurn.IncarnationSeq] = gotTurn.SourceIncarnationSeq
			}
			ctrlCoord := expectedAckTurn{incarnationSeq: gotTurn.IncarnationSeq, turnSeq: gotTurn.TurnSeq}
			if _, dup := seenCtrlCoords[ctrlCoord]; dup {
				return fmt.Errorf("collector: ingest ack session[%d] duplicate turn coordinate (%d,%d) for batch %s",
					i, ctrlCoord.incarnationSeq, ctrlCoord.turnSeq, expectedBatchID)
			}
			seenCtrlCoords[ctrlCoord] = struct{}{}
		}
	}
	return nil
}

func decodeStrictIngestResponse(dec *json.Decoder) (archiveIngestResponse, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return archiveIngestResponse{}, err
	}
	var resp archiveIngestResponse
	var seen [4]bool
	for dec.More() {
		key, err := readObjectKey(dec)
		if err != nil {
			return archiveIngestResponse{}, err
		}
		switch key {
		case "schema_version":
			if err := markSeen(&seen[0], key); err != nil {
				return archiveIngestResponse{}, err
			}
			if resp.SchemaVersion, err = readStrictString(dec, key); err != nil {
				return archiveIngestResponse{}, err
			}
		case "batch_id":
			if err := markSeen(&seen[1], key); err != nil {
				return archiveIngestResponse{}, err
			}
			if resp.BatchID, err = readStrictString(dec, key); err != nil {
				return archiveIngestResponse{}, err
			}
		case "replayed":
			if err := markSeen(&seen[2], key); err != nil {
				return archiveIngestResponse{}, err
			}
			if resp.Replayed, err = readStrictBool(dec, key); err != nil {
				return archiveIngestResponse{}, err
			}
		case "sessions":
			if err := markSeen(&seen[3], key); err != nil {
				return archiveIngestResponse{}, err
			}
			if resp.Sessions, err = decodeStrictIngestResponseSessions(dec); err != nil {
				return archiveIngestResponse{}, err
			}
		default:
			return archiveIngestResponse{}, fmt.Errorf("unknown field %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return archiveIngestResponse{}, err
	}
	if !seen[0] || !seen[1] || !seen[3] {
		return archiveIngestResponse{}, errors.New("missing required ingest response field")
	}
	return resp, nil
}

func decodeStrictIngestResponseSessions(dec *json.Decoder) ([]archiveIngestResponseSession, error) {
	if err := expectDelim(dec, '['); err != nil {
		return nil, err
	}
	out := make([]archiveIngestResponseSession, 0)
	for dec.More() {
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var s archiveIngestResponseSession
		var seen [5]bool
		for dec.More() {
			key, err := readObjectKey(dec)
			if err != nil {
				return nil, err
			}
			switch key {
			case "session_id":
				if err := markSeen(&seen[0], key); err != nil {
					return nil, err
				}
				if s.SessionID, err = readStrictString(dec, key); err != nil {
					return nil, err
				}
			case "harness_kind":
				if err := markSeen(&seen[3], key); err != nil {
					return nil, err
				}
				if s.HarnessKind, err = readStrictString(dec, key); err != nil {
					return nil, err
				}
			case "native_session_id":
				if err := markSeen(&seen[4], key); err != nil {
					return nil, err
				}
				if s.NativeSessionID, err = readStrictString(dec, key); err != nil {
					return nil, err
				}
			case "incarnation_seq":
				if err := markSeen(&seen[1], key); err != nil {
					return nil, err
				}
				if s.IncarnationSeq, err = readStrictInt(dec, key); err != nil {
					return nil, err
				}
			case "turns":
				if err := markSeen(&seen[2], key); err != nil {
					return nil, err
				}
				if s.Turns, err = decodeStrictIngestResponseTurns(dec); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unknown session field %q", key)
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		if !seen[0] || !seen[1] || !seen[2] || !seen[3] || !seen[4] {
			return nil, errors.New("missing required session field")
		}
		out = append(out, s)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeStrictIngestResponseTurns(dec *json.Decoder) ([]archiveIngestResponseTurn, error) {
	if err := expectDelim(dec, '['); err != nil {
		return nil, err
	}
	out := make([]archiveIngestResponseTurn, 0)
	for dec.More() {
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var t archiveIngestResponseTurn
		var seen [5]bool
		for dec.More() {
			key, err := readObjectKey(dec)
			if err != nil {
				return nil, err
			}
			switch key {
			case "turn_id":
				if err := markSeen(&seen[0], key); err != nil {
					return nil, err
				}
				if t.TurnID, err = readStrictString(dec, key); err != nil {
					return nil, err
				}
			case "source_incarnation_seq":
				if err := markSeen(&seen[4], key); err != nil {
					return nil, err
				}
				if t.SourceIncarnationSeq, err = readStrictInt(dec, key); err != nil {
					return nil, err
				}
			case "incarnation_seq":
				if err := markSeen(&seen[1], key); err != nil {
					return nil, err
				}
				if t.IncarnationSeq, err = readStrictInt(dec, key); err != nil {
					return nil, err
				}
			case "turn_seq":
				if err := markSeen(&seen[2], key); err != nil {
					return nil, err
				}
				if t.TurnSeq, err = readStrictInt(dec, key); err != nil {
					return nil, err
				}
			case "replayed":
				if err := markSeen(&seen[3], key); err != nil {
					return nil, err
				}
				if t.Replayed, err = readStrictBool(dec, key); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unknown turn field %q", key)
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		if !seen[0] || !seen[1] || !seen[2] || !seen[3] || !seen[4] {
			return nil, errors.New("missing required turn field")
		}
		out = append(out, t)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}
