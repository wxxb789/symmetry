// Package replay drains durable daemon receipts after a restart or ACK loss.
package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// TerminalKindPrefix names a durable terminal receipt effect. The run and transition
// identities live in the kind so the payload stays the exact persisted body bytes.
const (
	TerminalKindPrefix         = "terminal_transition"
	StopProofKindPrefix        = "stop_proof"
	EffectKindPrefix           = "external_effect"
	SwitchCompletionKindPrefix = "switch_completion"
	SwitchResumedKindPrefix    = "switch_resumed"
)

// TerminalKind builds the outbox kind for one terminal receipt.
func TerminalKind(runID, transitionID string) string {
	return TerminalKindPrefix + ":" + runID + ":" + transitionID
}

// StopProofKind builds the outbox kind for one switch/stop proof receipt.
func StopProofKind(switchID string) string {
	return StopProofKindPrefix + ":" + switchID
}

// EffectKind builds the outbox kind for one external-effect (GDD stage) receipt.
func EffectKind(actionKey string) string {
	return EffectKindPrefix + ":" + actionKey
}

// SwitchCompletionKind builds the outbox kind for one final switch completion receipt (P1-09).
func SwitchCompletionKind(switchID string) string {
	return SwitchCompletionKindPrefix + ":" + switchID
}

// SwitchResumedKind builds the outbox kind for one post-launch native resume projection (P2-05).
func SwitchResumedKind(switchID string) string {
	return SwitchResumedKindPrefix + ":" + switchID
}

// ParseTerminalKind splits a terminal receipt kind.
func ParseTerminalKind(kind string) (runID, transitionID string, ok bool) {
	parts := strings.SplitN(kind, ":", 3)
	if len(parts) != 3 || parts[0] != TerminalKindPrefix || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// ParseReceiptKind classifies stop_proof and external_effect outbox kinds.
func ParseReceiptKind(kind string) (prefix, id string, ok bool) {
	parts := strings.SplitN(kind, ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return "", "", false
	}
	if parts[0] == StopProofKindPrefix || parts[0] == EffectKindPrefix ||
		parts[0] == SwitchCompletionKindPrefix || parts[0] == SwitchResumedKindPrefix {
		return parts[0], parts[1], true
	}
	return "", "", false
}

// TerminalClient is the Control surface a replay needs.
type TerminalClient interface {
	SubmitTerminal(ctx context.Context, instanceToken, runID, transitionID string, body []byte) (*control.TerminalReceipt, error)
}

// ReceiptClient is implemented by Control clients that also accept stop-proof and
// external-effect recovery receipts.
type ReceiptClient interface {
	SubmitReceipt(ctx context.Context, instanceToken, kind, id string, body []byte) (*control.ReceiptAck, error)
}

// SwitchCompletionClient is implemented by Control clients that accept final switch completion receipts.
type SwitchCompletionClient interface {
	SubmitSwitchCompletion(ctx context.Context, instanceToken, switchID string, body []byte) (*control.SwitchCompletionAck, error)
}

// SwitchResumedClient is implemented by Control clients that accept post-launch switch resume projections (P2-05).
type SwitchResumedClient interface {
	SubmitSwitchResumedBody(ctx context.Context, instanceToken, switchID string, body []byte) error
}

// ReceiptHandler handles non-terminal recovery receipts (stop proofs, external effects).
type ReceiptHandler func(ctx context.Context, instanceToken, kind, id string, body []byte) (replayed bool, err error)

// BoundURLClient is an optional interface implemented by clients that expose their bound Control URL.
type BoundURLClient interface {
	BaseURL() string
}

// Result reports how much of the durable queue was acknowledged.
type Result struct {
	Replayed       int
	Acknowledged   int
	Pending        int
	Deferred       int
	CheckpointBusy bool
}

// OutboxStore is the durable storage subset required by Runner (implemented by *state.Store).
type OutboxStore interface {
	Enrollment(ctx context.Context) (*state.Enrollment, error)
	PendingOutboxAfter(ctx context.Context, afterCreatedAt time.Time, afterID string, limit int) ([]state.OutboxItem, error)
	PendingOutboxCount(ctx context.Context) (int, error)
	RecoveryReceipt(ctx context.Context, runID, transitionID string) ([]byte, error)
	RecordDeliveryAttempt(ctx context.Context, id string) error
	AckOutbox(ctx context.Context, id string) error
	Checkpoint(ctx context.Context) (state.CheckpointResult, error)
}

// Runner replays persisted receipts byte-identically and acknowledges only after Control
// confirms them.
type Runner struct {
	Store         OutboxStore
	Secrets       secrets.Store
	Client        TerminalClient
	ControlURL    string
	ReceiptSubmit ReceiptHandler
	Out           io.Writer
	Limit         int
}

// Run drains the pending effects for the single durable enrollment.
func (r *Runner) Run(ctx context.Context) (Result, error) {
	var result Result

	if r.Store == nil || r.Secrets == nil || r.Client == nil {
		return result, errors.New("replay runner is missing a store, secret store, or client")
	}

	token, err := r.boundInstanceToken(ctx)
	if err != nil {
		return result, err
	}

	limit := r.Limit
	if limit <= 0 {
		limit = 100
	}

	var (
		cursorTime     = time.Time{}
		cursorID       string
		deferredErrors []error
	)

	for {
		items, err := r.Store.PendingOutboxAfter(ctx, cursorTime, cursorID, limit)
		if err != nil {
			return result, fmt.Errorf("read pending outbox: %w", err)
		}
		if len(items) == 0 {
			break
		}

		for _, item := range items {
			cursorTime = item.CreatedAt
			cursorID = item.ID

			if err := r.processItem(ctx, token, item, &result, &deferredErrors); err != nil {
				count, countErr := r.Store.PendingOutboxCount(ctx)
				if countErr == nil {
					result.Pending = count
				}
				return result, errors.Join(err, wrapPendingCountErr(countErr))
			}
		}
	}

	count, countErr := r.Store.PendingOutboxCount(ctx)
	if countErr != nil {
		return result, fmt.Errorf("count pending outbox: %w", countErr)
	}
	result.Pending = count

	var finishErrors []error
	finishErrors = append(finishErrors, deferredErrors...)

	if _, err := r.Store.Checkpoint(ctx); err != nil {
		if errors.Is(err, state.ErrCheckpointBusy) {
			result.CheckpointBusy = true
			finishErrors = append(finishErrors, fmt.Errorf("checkpoint after replay: %w", err))
		} else {
			finishErrors = append(finishErrors, fmt.Errorf("checkpoint after replay: %w", err))
		}
	}

	if len(finishErrors) > 0 {
		return result, errors.Join(finishErrors...)
	}
	return result, nil
}

func (r *Runner) processItem(
	ctx context.Context,
	token string,
	item state.OutboxItem,
	result *Result,
	deferredErrors *[]error,
) error {
	if runID, transitionID, ok := ParseTerminalKind(item.Kind); ok {
		body, err := r.receiptBody(ctx, item, runID, transitionID)
		if err != nil {
			return err
		}

		receipt, err := r.Client.SubmitTerminal(ctx, token, runID, transitionID, body)
		if err != nil {
			if attemptErr := r.Store.RecordDeliveryAttempt(ctx, item.ID); attemptErr != nil {
				return errors.Join(fmt.Errorf("replay %s: %w", item.ID, err), fmt.Errorf("record delivery attempt %s: %w", item.ID, attemptErr))
			}
			return fmt.Errorf("replay %s: %w", item.ID, err)
		}
		if receipt == nil || receipt.RunID != runID || receipt.TransitionID != transitionID {
			return fmt.Errorf("replay %s: control receipt identity mismatch", item.ID)
		}
		if err := r.Store.AckOutbox(ctx, item.ID); err != nil {
			return fmt.Errorf("ack %s: %w", item.ID, err)
		}

		result.Acknowledged++
		if receipt.Replayed {
			result.Replayed++
		}
		r.report(item.ID, runID, transitionID, receipt)
		return nil
	}

	if prefix, id, ok := ParseReceiptKind(item.Kind); ok {
		submit := r.ReceiptSubmit
		if submit == nil {
			if prefix == SwitchResumedKindPrefix {
				if sr, ok := r.Client.(SwitchResumedClient); ok {
					submit = func(ctx context.Context, instanceToken, _kind, id string, body []byte) (bool, error) {
						return false, sr.SubmitSwitchResumedBody(ctx, instanceToken, id, body)
					}
				}
			} else if prefix == SwitchCompletionKindPrefix {
				if sc, ok := r.Client.(SwitchCompletionClient); ok {
					submit = func(ctx context.Context, instanceToken, _kind, id string, body []byte) (bool, error) {
						ack, err := sc.SubmitSwitchCompletion(ctx, instanceToken, id, body)
						if err != nil {
							return false, err
						}
						return ack.Replayed, nil
					}
				}
			} else if rc, ok := r.Client.(ReceiptClient); ok {
				submit = func(ctx context.Context, instanceToken, kind, id string, body []byte) (bool, error) {
					ack, err := rc.SubmitReceipt(ctx, instanceToken, kind, id, body)
					if err != nil {
						return false, err
					}
					return ack.Replayed, nil
				}
			}
		}
		if submit == nil {
			result.Deferred++
			*deferredErrors = append(*deferredErrors, fmt.Errorf("deferred %s (%s): no %s recovery handler configured", item.ID, item.Kind, prefix))
			return nil
		}
		replayed, err := submit(ctx, token, prefix, id, item.Payload)
		if err != nil {
			if attemptErr := r.Store.RecordDeliveryAttempt(ctx, item.ID); attemptErr != nil {
				return errors.Join(fmt.Errorf("replay %s: %w", item.ID, err), fmt.Errorf("record delivery attempt %s: %w", item.ID, attemptErr))
			}
			return fmt.Errorf("replay %s: %w", item.ID, err)
		}
		if err := r.Store.AckOutbox(ctx, item.ID); err != nil {
			return fmt.Errorf("ack %s: %w", item.ID, err)
		}
		result.Acknowledged++
		if replayed {
			result.Replayed++
		}
		return nil
	}

	// Classify unknown effect kinds as deferred errors without blocking eligible later rows.
	result.Deferred++
	*deferredErrors = append(*deferredErrors, fmt.Errorf("unsupported outbox effect kind %q (item %s)", item.Kind, item.ID))
	return nil
}

func wrapPendingCountErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("count pending outbox: %w", err)
}

func (r *Runner) boundInstanceToken(ctx context.Context) (string, error) {
	enrollment, err := r.Store.Enrollment(ctx)
	if err != nil {
		return "", fmt.Errorf("read enrollment: %w", err)
	}
	if enrollment == nil {
		return "", errors.New("daemon is not enrolled")
	}
	if enrollment.InstanceID == "" {
		return "", errors.New("enrollment has no instance identity")
	}
	if enrollment.ControlURL == "" {
		return "", errors.New("enrollment has no control URL")
	}

	// Verify the client destination matches the persisted enrolled Control URL BEFORE reading the secret.
	enrolledURL := strings.TrimRight(enrollment.ControlURL, "/")
	targetURL := strings.TrimRight(r.ControlURL, "/")
	if targetURL == "" {
		if bound, ok := r.Client.(BoundURLClient); ok {
			targetURL = strings.TrimRight(bound.BaseURL(), "/")
		}
	}
	if targetURL != "" && targetURL != enrolledURL {
		return "", fmt.Errorf("recovery destination %q does not match enrolled control URL %q", targetURL, enrolledURL)
	}

	if enrollment.SecretRef == "" {
		return "", errors.New("enrollment predates the keychain; re-run symmetryd enroll")
	}
	expectedRef := secrets.Ref(enrollment.ControlURL, enrollment.InstanceID)
	if enrollment.SecretRef != expectedRef {
		return "", fmt.Errorf("enrollment secret ref %q does not match bound ref for %q", enrollment.SecretRef, enrollment.ControlURL)
	}

	token, found, err := r.Secrets.Get(ctx, enrollment.SecretRef)
	if err != nil {
		return "", fmt.Errorf("read instance credential: %w", err)
	}
	if !found {
		return "", errors.New("instance credential is missing from the OS credential store; re-run symmetryd enroll")
	}

	digest := sha256.Sum256([]byte(token))
	if !bytes.Equal(digest[:], enrollment.TokenSHA256) {
		return "", errors.New("instance credential does not match the enrolled identity")
	}
	return token, nil
}

func (r *Runner) receiptBody(ctx context.Context, item state.OutboxItem, runID, transitionID string) ([]byte, error) {
	stored, err := r.Store.RecoveryReceipt(ctx, runID, transitionID)
	if err != nil {
		return nil, fmt.Errorf("read recovery receipt %s: %w", item.ID, err)
	}
	if stored == nil {
		return item.Payload, nil
	}
	if !bytes.Equal(stored, item.Payload) {
		return nil, errors.New("persisted outbox payload and recovery receipt disagree")
	}
	return stored, nil
}

func (r *Runner) report(id, runID, transitionID string, receipt *control.TerminalReceipt) {
	if r.Out == nil {
		return
	}
	outcome := "accepted"
	if receipt.Replayed {
		outcome = "replayed"
	}
	_, _ = fmt.Fprintf(r.Out, "replayed %s (%s %s) as %s\n", id, runID, transitionID, outcome)
}
