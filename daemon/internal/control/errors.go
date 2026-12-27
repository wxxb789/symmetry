package control

import (
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
)

// ProtocolError is the single control-wire error type. Disposition derives the
// retry class from an unreadable 2xx response, Control's declared code, the
// server's `retry` field, or the HTTP status, in that order.
type ProtocolError struct {
	Status      int
	Code        string
	Retry       gen.RetryDisposition
	Detail      string
	BodyReadErr error
	// AmbiguousResponse marks a 2xx response Control accepted but that could not
	// be read or decoded, so the mutation may already be committed even though
	// no usable response was observed.
	AmbiguousResponse bool
	Cause             error
}

// APIError is retained as the established name for a control-wire response failure.
type APIError = ProtocolError

type requestValidationError struct{ error }

func (e requestValidationError) Unwrap() error { return e.error }

// IsRequestValidationFailure identifies a local schema refusal before sending
// any bytes, not an ambiguous response that failed receipt validation.
func IsRequestValidationFailure(err error) bool {
	var invalid requestValidationError
	return errors.As(err, &invalid)
}

func (e *ProtocolError) Error() string {
	if e == nil {
		return ""
	}
	if e.AmbiguousResponse {
		switch {
		case e.BodyReadErr != nil:
			return fmt.Sprintf("control accepted request but its %d response was unreadable: %v", e.Status, e.BodyReadErr)
		case e.Cause != nil:
			return fmt.Sprintf("control accepted request but its %d response was unusable: %v", e.Status, e.Cause)
		default:
			return fmt.Sprintf("control accepted request but its %d response was unusable", e.Status)
		}
	}
	if e.Status != 0 {
		if e.Code != "" {
			return fmt.Sprintf("control rejected request (%d %s)", e.Status, e.Code)
		}
		if e.BodyReadErr != nil {
			return fmt.Sprintf("control rejected request (%d): %v", e.Status, e.BodyReadErr)
		}
		return fmt.Sprintf("control rejected request (%d)", e.Status)
	}
	if e.Cause != nil {
		return fmt.Sprintf("control request failed: %v", e.Cause)
	}
	if e.Code != "" {
		if e.Detail != "" {
			return fmt.Sprintf("control request failed (%s): %s", e.Code, e.Detail)
		}
		return fmt.Sprintf("control request failed (%s)", e.Code)
	}
	if e.Detail != "" {
		return fmt.Sprintf("control request failed: %s", e.Detail)
	}
	return "control request failed"
}

// Unwrap exposes the body-read or transport cause for errors.Is/As.
func (e *ProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.BodyReadErr != nil {
		return e.BodyReadErr
	}
	return e.Cause
}

// Disposition reports the single retry decision for this error.
func (e *ProtocolError) Disposition() gen.RetryDisposition {
	if e == nil {
		return gen.RetryNever
	}
	if e.AmbiguousResponse {
		return gen.RetryBackoff
	}
	if e.Code != "" {
		if disposition, ok := gen.ErrorRetry[gen.ErrorCode(e.Code)]; ok {
			return disposition
		}
	}
	if validRetry(e.Retry) {
		return e.Retry
	}
	switch {
	case e.Status == 0, e.Status == 408, e.Status == 425, e.Status == 429, e.Status >= 500:
		return gen.RetryBackoff
	default:
		return gen.RetryNever
	}
}

// validRetry accepts only the four closed wire retry dispositions; anything
// else is corrupt wire data and must not steer retry policy.
func validRetry(retry gen.RetryDisposition) bool {
	switch retry {
	case gen.RetryNever, gen.RetryAfterRefresh, gen.RetryBackoff, gen.RetryReconcile:
		return true
	default:
		return false
	}
}

// Refreshable reports a credential or policy denial that a refreshed credential
// can retry on the same enrolled instance.
func (e *ProtocolError) Refreshable() bool {
	if e == nil {
		return false
	}
	if e.Status == 401 {
		return true
	}
	if e.Status != 403 {
		return false
	}
	switch e.Code {
	case "group_revalidation_required", "credential_expired", "revalidation_required":
		return true
	default:
		return false
	}
}

// IsPermanentRejection reports a definitive business/schema 4xx rejection that
// cannot succeed on retry. Refreshable auth denials and 408/429 are excluded.
func IsPermanentRejection(err error) bool {
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) {
		return false
	}
	if protocolErr.Status < 400 || protocolErr.Status >= 500 {
		return false
	}
	if protocolErr.Status == 408 || protocolErr.Status == 429 {
		return false
	}
	if protocolErr.Refreshable() {
		return false
	}
	if protocolErr.Status == 403 && protocolErr.BodyReadErr != nil {
		return false
	}
	switch protocolErr.Disposition() {
	case gen.RetryNever, gen.RetryReconcile:
		return true
	default:
		return false
	}
}

// IsRefreshableAuthRejection reports a 401 or a refreshable 403 revalidation denial.
func IsRefreshableAuthRejection(err error) bool {
	var protocolErr *ProtocolError
	return errors.As(err, &protocolErr) && protocolErr.Refreshable()
}

// IsClientRejection reports any HTTP 4xx response, including auth denials.
func IsClientRejection(err error) bool {
	var protocolErr *ProtocolError
	return errors.As(err, &protocolErr) && protocolErr.Status >= 400 && protocolErr.Status < 500
}

// IsRetryable reports whether repeating the identical request without
// reconciliation can eventually succeed.
func IsRetryable(err error) bool {
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) {
		return false
	}
	switch protocolErr.Disposition() {
	case gen.RetryBackoff, gen.RetryAfterRefresh:
		return true
	default:
		return false
	}
}

// IsAmbiguous reports an outcome Control may already have committed: transport
// failure, timeout, throttling, 5xx, or a 2xx response that could not be read or
// decoded.
func IsAmbiguous(err error) bool {
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) {
		return false
	}
	if protocolErr.AmbiguousResponse {
		return true
	}
	switch protocolErr.Status {
	case 0:
		// Only a failed transport leaves the outcome unknown; a pre-send
		// validation or credential failure never reached Control.
		return protocolErr.Cause != nil
	case 408, 425, 429:
		return true
	}
	return protocolErr.Status >= 500
}

// IsUnauthorized reports a 401 response so a caller can refresh its credential.
func IsUnauthorized(err error) bool {
	return HTTPStatus(err) == 401
}

// HTTPStatus returns the observed HTTP status, or 0 for transport failures.
func HTTPStatus(err error) int {
	var protocolErr *ProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr.Status
	}
	return 0
}
