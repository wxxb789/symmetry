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
	if err := validateEncodedBatch(batch); err != nil {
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
		return fmt.Errorf("collector: upload batch %s: %w", batch.BatchID, err)
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, uploadResponseLimit+1))
	if readErr != nil {
		return fmt.Errorf("collector: read ingest response for batch %s: %w", batch.BatchID, readErr)
	}
	if len(body) > uploadResponseLimit {
		return fmt.Errorf("collector: ingest response for batch %s exceeds %d bytes", batch.BatchID, uploadResponseLimit)
	}

	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		return validateIngestResponseBody(body, batch.BatchID)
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

func validateEncodedBatch(batch EncodedBatch) error {
	if batch.BatchID == "" {
		return fmt.Errorf("%w: missing batch id", ErrInvalidBatch)
	}
	if batch.TurnCount > MaxTurnsPerBatch {
		return ErrBatchTurnLimit
	}
	if len(batch.Payload) > MaxBatchCompressedBytes {
		return ErrCompressedBatchTooLarge
	}
	if batch.DecompressedBytes > MaxBatchDecompressedBytes {
		return ErrDecompressedBatchTooLarge
	}
	if len(batch.Payload) < 2 || batch.Payload[0] != 0x1f || batch.Payload[1] != 0x8b {
		return fmt.Errorf("%w: payload is not gzip", ErrInvalidBatch)
	}
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		return fmt.Errorf("%w: invalid gzip payload", ErrInvalidBatch)
	}
	defer reader.Close()
	limited := io.LimitReader(reader, int64(MaxBatchDecompressedBytes)+1)
	n, err := io.Copy(io.Discard, limited)
	if err != nil {
		return fmt.Errorf("%w: decompress payload: %v", ErrInvalidBatch, err)
	}
	if n > MaxBatchDecompressedBytes {
		return ErrDecompressedBatchTooLarge
	}
	return nil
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
	SessionID      string                      `json:"session_id"`
	IncarnationSeq int                         `json:"incarnation_seq"`
	Turns          []archiveIngestResponseTurn `json:"turns"`
}

type archiveIngestResponseTurn struct {
	TurnID         string `json:"turn_id"`
	IncarnationSeq int    `json:"incarnation_seq"`
	TurnSeq        int    `json:"turn_seq"`
	Replayed       bool   `json:"replayed"`
}

func validateIngestResponseBody(body []byte, expectedBatchID string) error {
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
	for _, sess := range ack.Sessions {
		if !isLowerUUID(sess.SessionID) || !isSafeWireSeq(sess.IncarnationSeq) {
			return fmt.Errorf("collector: invalid session entry in ingest ack for batch %s", expectedBatchID)
		}
		for _, turn := range sess.Turns {
			if !isLowerUUID(turn.TurnID) || !isSafeWireSeq(turn.IncarnationSeq) || !isSafeWireSeq(turn.TurnSeq) {
				return fmt.Errorf("collector: invalid turn entry in ingest ack for batch %s", expectedBatchID)
			}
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
		var seen [3]bool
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
		if !seen[0] || !seen[1] || !seen[2] {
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
		var seen [4]bool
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
		if !seen[0] || !seen[1] || !seen[2] || !seen[3] {
			return nil, errors.New("missing required turn field")
		}
		out = append(out, t)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}
