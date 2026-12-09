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

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// TerminalKindPrefix names a durable terminal receipt effect. The run and transition
// identities live in the kind so the payload stays the exact persisted body bytes.
const TerminalKindPrefix = "terminal_transition"

// TerminalKind builds the outbox kind for one terminal receipt.
func TerminalKind(runID, transitionID string) string {
	return TerminalKindPrefix + ":" + runID + ":" + transitionID
}

// ParseTerminalKind splits a terminal receipt kind.
func ParseTerminalKind(kind string) (runID, transitionID string, ok bool) {
	parts := strings.SplitN(kind, ":", 3)
	if len(parts) != 3 || parts[0] != TerminalKindPrefix || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// TerminalClient is the Control surface a replay needs.
type TerminalClient interface {
	SubmitTerminal(ctx context.Context, instanceToken, runID, transitionID string, body []byte) (*control.TerminalReceipt, error)
}

// Result reports how much of the durable queue was acknowledged.
type Result struct {
	Replayed       int
	Acknowledged   int
	Pending        int
	CheckpointBusy bool
}

// Runner replays persisted receipts byte-identically and acknowledges only after Control
// confirms them.
type Runner struct {
	Store   *state.Store
	Secrets secrets.Store
	Client  TerminalClient
	Out     io.Writer
	Limit   int
}

// Run drains the pending effects for the single durable enrollment.
func (r *Runner) Run(ctx context.Context) (Result, error) {
	var result Result

	if r.Store == nil || r.Secrets == nil || r.Client == nil {
		return result, errors.New("replay runner is missing a store, secret store, or client")
	}

	token, err := r.instanceToken(ctx)
	if err != nil {
		return result, err
	}

	limit := r.Limit
	if limit <= 0 {
		limit = 100
	}

	items, err := r.Store.PendingOutbox(ctx, limit)
	if err != nil {
		return result, fmt.Errorf("read pending outbox: %w", err)
	}

	for _, item := range items {
		runID, transitionID, ok := ParseTerminalKind(item.Kind)
		if !ok {
			return result, fmt.Errorf("unsupported outbox effect kind %q", item.Kind)
		}

		body, err := r.receiptBody(ctx, item, runID, transitionID)
		if err != nil {
			return result, err
		}

		receipt, err := r.Client.SubmitTerminal(ctx, token, runID, transitionID, body)
		if err != nil {
			result.Pending = len(items) - result.Acknowledged
			_ = r.Store.RecordDeliveryAttempt(ctx, item.ID)
			return result, fmt.Errorf("replay %s: %w", item.ID, err)
		}

		if err := r.Store.AckOutbox(ctx, item.ID); err != nil {
			return result, fmt.Errorf("ack %s: %w", item.ID, err)
		}

		result.Acknowledged++
		if receipt.Replayed {
			result.Replayed++
		}
		r.report(item.ID, runID, transitionID, receipt)
	}

	result.Pending = len(items) - result.Acknowledged

	if _, err := r.Store.Checkpoint(ctx); err != nil {
		if errors.Is(err, state.ErrCheckpointBusy) {
			result.CheckpointBusy = true
		} else {
			return result, fmt.Errorf("checkpoint after replay: %w", err)
		}
	}

	return result, nil
}

func (r *Runner) instanceToken(ctx context.Context) (string, error) {
	enrollment, err := r.Store.Enrollment(ctx)
	if err != nil {
		return "", fmt.Errorf("read enrollment: %w", err)
	}
	if enrollment == nil {
		return "", errors.New("daemon is not enrolled")
	}
	if enrollment.SecretRef == "" {
		return "", errors.New("enrollment predates the keychain; re-run symmetryd enroll")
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
	if enrollment.InstanceID == "" {
		return "", errors.New("enrollment has no instance identity")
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
