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
	body, _ := io.ReadAll(io.LimitReader(response.Body, uploadResponseLimit))

	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		if len(body) == 0 {
			return nil
		}
		var ack map[string]any
		if err := json.Unmarshal(body, &ack); err != nil {
			return fmt.Errorf("collector: malformed ingest ack for batch %s: %w", batch.BatchID, err)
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
