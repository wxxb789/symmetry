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

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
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
	TurnStartKindPrefix        = "turn_start"
	TurnPublishKindPrefix      = "turn_publish"
	TurnHoldKindPrefix         = "turn_hold"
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

// TurnStartKind builds the outbox kind for one immutable StartTurn receipt.
func TurnStartKind(runID, turnID string) string {
	return TurnStartKindPrefix + ":" + runID + ":" + turnID
}

// TurnPublishKind builds the outbox kind for one immutable Publish receipt.
func TurnPublishKind(runID, turnID string) string {
	return TurnPublishKindPrefix + ":" + runID + ":" + turnID
}

// TurnHoldKind builds the outbox kind for one immutable Hold receipt.
func TurnHoldKind(runID, turnID string) string {
	return TurnHoldKindPrefix + ":" + runID + ":" + turnID
}

// ParseTurnKind splits a turn Start/Publish/Hold receipt kind.
func ParseTurnKind(kind string) (prefix, runID, turnID string, ok bool) {
	parts := strings.SplitN(kind, ":", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	switch parts[0] {
	case TurnStartKindPrefix, TurnPublishKindPrefix, TurnHoldKindPrefix:
		return parts[0], parts[1], parts[2], true
	default:
		return "", "", "", false
	}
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

// TurnReplayClient is implemented by Control clients that can replay the exact
// persisted Start, Publish and Hold bodies with the owning instance token.
type TurnReplayClient interface {
	StartTurnBodyWithReceipt(ctx context.Context, token, runID string, body []byte) (*control.StartTurnReceipt, error)
	PublishRoomMessageBody(ctx context.Context, token, runID string, body []byte) (*control.RoomMessageAck, error)
	HoldStaleReplyBody(ctx context.Context, token, runID string, body []byte) error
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

// EffectDispositionHook is invoked after an external_effect receipt receives a definitive
// outcome (2xx acceptance or permanent 4xx rejection) and BEFORE the outbox row is
// acknowledged/retired. If it returns an error, Runner MUST NOT acknowledge the row so a
// subsequent recovery retries until any dependent terminal transition is durably persisted.
type EffectDispositionHook func(ctx context.Context, actionKey string, accepted bool) error

// ReceiptAcceptedHook is invoked after a non-effect recovery receipt (such as
// `stop_proof` or `switch_completion`) receives durable 2xx Control acceptance and
// BEFORE its outbox row is acknowledged. Returning an error keeps the outbox row
// pending so subsequent recovery retries local settlement (for example, acknowledging
// the matching local `worktree_releases` row after a switch stop-proof lands).
type ReceiptAcceptedHook func(ctx context.Context, kind, id string, body []byte) error

// IsRefreshableAuthRejection reports whether err is a pre-controller credential or policy
// revalidation denial (`401`, or `403` with `group_revalidation_required`,
// `credential_expired`, or `revalidation_required`) that remains deliverable after
// credential refresh/revalidation on the same enrolled instance.
func IsRefreshableAuthRejection(err error) bool {
	return control.IsRefreshableAuthRejection(err)
}

// IsPermanentClientRejection reports whether err is a definitive business/schema HTTP 4xx
// rejection from Control that cannot succeed on retry after credential refresh or backoff.
func IsPermanentClientRejection(err error) bool {
	return control.IsPermanentRejection(err)
}

// IsTerminalGraceExpired reports whether err is Control's definitive `409 terminal_grace_expired`
// rejection for a run terminal transition whose lease grace window has elapsed.
func IsTerminalGraceExpired(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "terminal_grace_expired"
}

// IsTerminalAlreadySettled reports whether Control already committed a different
// terminal transition for this Run (`409 terminal_already_settled`). The pending
// terminal row is resolved: a later switch-stop End owns the Run, so replay must
// acknowledge this row instead of blocking the rest of the outbox.
func IsTerminalAlreadySettled(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "terminal_already_settled"
}

// IsTurnClosed reports Control's definitive `409 turn_closed` refusal for a Start
// replay after the turn already closed. The persisted Start row is obsolete and
// must not block later outbox rows.
func IsTurnClosed(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "turn_closed"
}

// TurnRowRetired reports whether a persisted turn row is obsolete and must be
// removed instead of blocking later outbox rows. Only a known, permanently
// refused body may retire; refresh, reconcile and ambiguous responses stay durable.
func TurnRowRetired(err error, prefix string) bool {
	if IsTurnClosed(err) {
		return true
	}
	var apiErr *control.APIError
	if !IsDefinitiveTurnRefusal(err) || !errors.As(err, &apiErr) {
		return false
	}
	code := gen.ErrorCode(apiErr.Code)
	// A lost Publish/Hold receipt is unreconciled evidence, not successful
	// delivery: Control may have previously committed it before losing the ACK.
	if code == gen.ErrorTurnNotActive && prefix != TurnStartKindPrefix {
		return false
	}
	if code == gen.ErrorRunNotActive {
		return prefix == TurnStartKindPrefix
	}
	// A conflicting immutable turn receipt cannot be fixed by resending this body.
	return code == gen.ErrorIdempotencyConflict || gen.ErrorRetry[code] == gen.RetryNever
}

// IsDefinitiveTurnRefusal reports a non-ambiguous 4xx Control refusal for a
// persisted turn row. A known refreshable business rejection stays pending
// and does not prevent recovery from attempting later rows in sequence.
func IsDefinitiveTurnRefusal(err error) bool {
	var apiErr *control.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status < 400 || apiErr.Status >= 500 || apiErr.Status == 408 ||
		apiErr.Status == 425 || apiErr.Status == 429 || apiErr.Refreshable() {
		return false
	}
	if apiErr.BodyReadErr != nil || apiErr.AmbiguousResponse {
		return false
	}
	return true
}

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
	Expired        int
	CheckpointBusy bool
}

// OutboxStore is the durable storage subset required by Runner (implemented by *state.Store).
type OutboxStore interface {
	Enrollment(ctx context.Context) (*state.Enrollment, error)
	PendingOutboxAfter(ctx context.Context, afterSeq int64, limit int) ([]state.OutboxItem, error)
	PendingOutboxCount(ctx context.Context) (int, error)
	RecoveryReceipt(ctx context.Context, runID, transitionID string) ([]byte, error)
	RecordDeliveryAttempt(ctx context.Context, id string) error
	AckOutbox(ctx context.Context, id string) error
	Checkpoint(ctx context.Context) (state.CheckpointResult, error)
}

// Runner replays persisted receipts byte-identically and acknowledges only after Control
// confirms them.
type Runner struct {
	Store                OutboxStore
	Secrets              secrets.Store
	Client               TerminalClient
	ControlURL           string
	ReceiptSubmit        ReceiptHandler
	OnEffectDisposition  EffectDispositionHook
	OnEffectAcknowledged EffectDispositionHook
	OnReceiptAccepted    ReceiptAcceptedHook
	Out                  io.Writer
	Limit                int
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
		cursor         int64
		deferredErrors []error
	)

	for {
		items, err := r.Store.PendingOutboxAfter(ctx, cursor, limit)
		if err != nil {
			return result, joinDeferredErrors(deferredErrors, fmt.Errorf("read pending outbox: %w", err))
		}
		if len(items) == 0 {
			break
		}

		for _, item := range items {
			cursor = item.Seq

			if err := r.processItem(ctx, token, item, &result, &deferredErrors); err != nil {
				count, countErr := r.Store.PendingOutboxCount(ctx)
				if countErr == nil {
					result.Pending = count
				}
				return result, joinDeferredErrors(deferredErrors, err, wrapPendingCountErr(countErr))
			}
		}
	}

	count, countErr := r.Store.PendingOutboxCount(ctx)
	if countErr != nil {
		return result, joinDeferredErrors(deferredErrors, fmt.Errorf("count pending outbox: %w", countErr))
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
	if prefix, runID, turnID, ok := ParseTurnKind(item.Kind); ok {
		return r.processTurnItem(ctx, token, item, prefix, runID, turnID, result, deferredErrors)
	}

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
			if IsTerminalGraceExpired(err) {
				result.Deferred++
				result.Expired++
				*deferredErrors = append(*deferredErrors, fmt.Errorf("unresolved expired terminal %s: %w", item.ID, err))
				return nil
			}
			if IsTerminalAlreadySettled(err) {
				if ackErr := r.Store.AckOutbox(ctx, item.ID); ackErr != nil {
					return fmt.Errorf("ack %s: %w", item.ID, ackErr)
				}
				result.Acknowledged++
				r.report(item.ID, runID, transitionID, &control.TerminalReceipt{
					RunID: runID, TransitionID: transitionID, Replayed: false, Outcome: "terminal_already_settled",
				})
				return nil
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
			if prefix == EffectKindPrefix && IsPermanentClientRejection(err) {
				if r.OnEffectDisposition != nil {
					if hookErr := r.OnEffectDisposition(ctx, id, false); hookErr != nil {
						return errors.Join(fmt.Errorf("replay %s: %w", item.ID, err), hookErr)
					}
				}
				if ackErr := r.Store.AckOutbox(ctx, item.ID); ackErr != nil {
					return errors.Join(fmt.Errorf("replay %s: %w", item.ID, err), fmt.Errorf("ack %s: %w", item.ID, ackErr))
				}
				if r.OnEffectAcknowledged != nil {
					_ = r.OnEffectAcknowledged(ctx, id, false)
				}
				*deferredErrors = append(*deferredErrors, fmt.Errorf("retired permanently rejected %s: %w", item.ID, err))
				return nil
			}
			return fmt.Errorf("replay %s: %w", item.ID, err)
		}
		if prefix == EffectKindPrefix && r.OnEffectDisposition != nil {
			if hookErr := r.OnEffectDisposition(ctx, id, true); hookErr != nil {
				return fmt.Errorf("settle effect %s before ack: %w", item.ID, hookErr)
			}
		}
		if prefix != EffectKindPrefix && r.OnReceiptAccepted != nil {
			if hookErr := r.OnReceiptAccepted(ctx, prefix, id, item.Payload); hookErr != nil {
				return fmt.Errorf("settle receipt %s before ack: %w", item.ID, hookErr)
			}
		}
		if err := r.Store.AckOutbox(ctx, item.ID); err != nil {
			return fmt.Errorf("ack %s: %w", item.ID, err)
		}
		if prefix == EffectKindPrefix && r.OnEffectAcknowledged != nil {
			_ = r.OnEffectAcknowledged(ctx, id, true)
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

func (r *Runner) processTurnItem(
	ctx context.Context,
	token string,
	item state.OutboxItem,
	prefix, runID, turnID string,
	result *Result,
	deferredErrors *[]error,
) error {
	client, ok := r.Client.(TurnReplayClient)
	if !ok {
		return fmt.Errorf("replay %s: client does not support %s", item.ID, prefix)
	}

	replayed, err := SubmitTurnOutboxItem(ctx, client, token, item, prefix, runID, turnID)
	if err != nil {
		if attemptErr := r.Store.RecordDeliveryAttempt(ctx, item.ID); attemptErr != nil {
			return errors.Join(
				fmt.Errorf("replay %s: %w", item.ID, err),
				fmt.Errorf("record delivery attempt %s: %w", item.ID, attemptErr),
			)
		}
		if TurnRowRetired(err, prefix) {
			if ackErr := r.Store.AckOutbox(ctx, item.ID); ackErr != nil {
				return fmt.Errorf("ack retired turn %s: %w", item.ID, ackErr)
			}
			result.Acknowledged++
			return nil
		}
		if IsDefinitiveTurnRefusal(err) {
			result.Deferred++
			*deferredErrors = append(*deferredErrors, fmt.Errorf("unresolved turn receipt %s: %w", item.ID, err))
			return nil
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

// SubmitTurnOutboxItem sends one persisted Start/Publish/Hold outbox row with
// the exact immutable payload bytes and validates the Control receipt identity.
func SubmitTurnOutboxItem(
	ctx context.Context,
	client TurnReplayClient,
	token string,
	item state.OutboxItem,
	prefix, runID, turnID string,
) (bool, error) {
	if client == nil {
		return false, fmt.Errorf("replay %s: client does not support %s", item.ID, prefix)
	}

	switch prefix {
	case TurnStartKindPrefix:
		startReceipt, err := client.StartTurnBodyWithReceipt(ctx, token, runID, item.Payload)
		if err != nil {
			return false, err
		}
		if startReceipt == nil || startReceipt.RunID != runID || startReceipt.TurnID != turnID {
			return false, fmt.Errorf("replay %s: control turn-start receipt identity mismatch", item.ID)
		}
		return startReceipt.Replayed, nil
	case TurnPublishKindPrefix:
		ack, err := client.PublishRoomMessageBody(ctx, token, runID, item.Payload)
		if err != nil {
			return false, err
		}
		if ack == nil {
			return false, fmt.Errorf("replay %s: control publish receipt missing", item.ID)
		}
		return false, nil
	case TurnHoldKindPrefix:
		if err := client.HoldStaleReplyBody(ctx, token, runID, item.Payload); err != nil {
			return false, err
		}
		return false, nil
	default:
		return false, fmt.Errorf("replay %s: unsupported turn kind %q", item.ID, item.Kind)
	}
}

func wrapPendingCountErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("count pending outbox: %w", err)
}

func joinDeferredErrors(deferred []error, errs ...error) error {
	combined := make([]error, 0, len(deferred)+len(errs))
	combined = append(combined, deferred...)
	combined = append(combined, errs...)
	return errors.Join(combined...)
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
	verb := "replayed"
	outcome := "accepted"
	if receipt.Replayed {
		outcome = "replayed"
	}
	if receipt.Outcome == "terminal_already_settled" {
		verb = "settled"
		outcome = "settled"
	}
	_, _ = fmt.Fprintf(r.Out, "%s %s (%s %s) as %s\n", verb, id, runID, transitionID, outcome)
}
