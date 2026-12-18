package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// scrubStreamWriter pipes child stdout/stderr through Goal 0012's streaming scrubber
// purely in memory — NEVER writing unscrubbed raw bytes to disk (P1-06).
type scrubStreamWriter struct {
	mu     sync.Mutex
	stream *egress.Stream
	buf    bytes.Buffer
	err    error
	// onEmit receives each scrubbed delta outside the writer lock.
	onEmit func([]byte)
}

func newScrubStreamWriter(boundary *egress.Boundary) (*scrubStreamWriter, error) {
	stream, err := boundary.NewStream()
	if err != nil {
		return nil, err
	}
	return &scrubStreamWriter{stream: stream}, nil
}

func (w *scrubStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.err != nil {
		w.mu.Unlock()
		return 0, w.err
	}
	emitted, _, err := w.stream.Delta(p)
	if err != nil {
		w.err = err
		w.mu.Unlock()
		return 0, err
	}
	var emittedCopy []byte
	if len(emitted) > 0 {
		_, _ = w.buf.Write(emitted)
		emittedCopy = append([]byte(nil), emitted...)
	}
	onEmit := w.onEmit
	w.mu.Unlock()
	if len(emittedCopy) > 0 && onEmit != nil {
		onEmit(emittedCopy)
	}
	return len(p), nil
}

func (w *scrubStreamWriter) Finish() ([]byte, error) {
	w.mu.Lock()
	if w.err != nil {
		w.mu.Unlock()
		return nil, w.err
	}
	tail, _, err := w.stream.Close(false)
	if err != nil {
		w.mu.Unlock()
		return nil, err
	}
	var tailCopy []byte
	if len(tail) > 0 {
		_, _ = w.buf.Write(tail)
		tailCopy = append([]byte(nil), tail...)
	}
	output := append([]byte(nil), w.buf.Bytes()...)
	onEmit := w.onEmit
	w.mu.Unlock()
	if len(tailCopy) > 0 && onEmit != nil {
		onEmit(tailCopy)
	}
	return output, nil
}

// supervisedTurnBridge parses the daemon's own supervised child stdout/NDJSON stream directly:
//   - Streams all human/reply lines strictly through Goal 0012's in-memory streaming scrubber (P1-06),
//   - Captures adapter-observed mutating tool invocations ONLY for KNOWN native harness adapters
//     with verified start+end turn framing and daemon-side mutating-tool classification (P1-11),
//   - Bridges native approval prompts with pre-registered deterministic client UUIDs gated behind
//     `turnReadyCh` so startup/registration races NEVER drop decisions (P1-08),
//   - Delivers canonical seed frames and turn-bound steer frames over child stdin (P1-03).
type supervisedTurnBridge struct {
	mu                   sync.Mutex
	runID                string
	turnID               string
	workroomID           string
	runToken             string
	claimID              string
	generation           int64
	runtimeEpoch         int64
	streamAdapter        harness.Adapter
	knownAdapter         bool
	trustedProvider      bool
	nativeSeedBound      bool
	seedRoomSeq          int64
	seedSHA256           string
	turnReadyCh          chan struct{}
	turnReadyOnce        sync.Once
	seedConsumedCh       chan struct{}
	live                 *liveWorkroomEmitter
	seedConsumedOnce     sync.Once
	seedConsumed         bool
	seedDelivered        bool
	sink                 *workroomTimelineSink
	rt                   *daemonRuntime
	stdin                *os.File
	stdinMu              sync.Mutex
	scrubWriter          *scrubStreamWriter
	stderrWriter         *scrubStreamWriter
	streamStarted        bool
	streamCompleted      bool
	streamFailed         bool
	unknownToolEffect    bool
	adapterIdentified    bool
	observedSessionID    string
	assistantTextEmitted bool
	mutatingTools        []string
	approvalConfirmChs   map[string]chan error
	steerConfirmChs      map[string]chan error
	nativeApprovalIDs    map[string]string
	approvalErrs         []error
	closed               bool
}

var validObservedSessionRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func isValidObservedNativeSessionID(s string) bool {
	return validObservedSessionRE.MatchString(s)
}

func newSupervisedTurnBridge(
	runID, turnID, workroomID, runToken, expectedAdapter string,
	knownAdapter bool,
	trustedProvider bool,
	nativeSeedBound bool,
	sink *workroomTimelineSink,
	rt *daemonRuntime,
	boundary *egress.Boundary,
	stdin *os.File,
) (*supervisedTurnBridge, error) {
	sw, err := newScrubStreamWriter(boundary)
	if err != nil {
		return nil, err
	}
	errW, err := newScrubStreamWriter(boundary)
	if err != nil {
		return nil, err
	}
	var streamAdapter harness.Adapter
	if adapter, ok := registry.Default().Adapter(harness.Kind(strings.ToLower(strings.TrimSpace(expectedAdapter)))); ok {
		streamAdapter = adapter
	}
	return &supervisedTurnBridge{
		runID:              runID,
		turnID:             turnID,
		workroomID:         workroomID,
		runToken:           runToken,
		streamAdapter:      streamAdapter,
		knownAdapter:       knownAdapter,
		trustedProvider:    trustedProvider,
		nativeSeedBound:    nativeSeedBound,
		turnReadyCh:        make(chan struct{}),
		seedConsumedCh:     make(chan struct{}),
		sink:               sink,
		rt:                 rt,
		stdin:              stdin,
		scrubWriter:        sw,
		stderrWriter:       errW,
		mutatingTools:      []string{},
		approvalConfirmChs: map[string]chan error{},
		steerConfirmChs:    map[string]chan error{},
		nativeApprovalIDs:  map[string]string{},
	}, nil
}

// BindExpectedSeed registers the authoritative `(seed_room_seq, seed_sha256)` expected on
// adapter/child consumption acknowledgement before StartTurn (P1-03).
func (b *supervisedTurnBridge) BindFence(claimID string, generation, runtimeEpoch int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.claimID = claimID
	b.generation = generation
	b.runtimeEpoch = runtimeEpoch
}

func (b *supervisedTurnBridge) BindExpectedSeed(seedRoomSeq int64, seedSHA string) {
	b.mu.Lock()
	b.seedRoomSeq = seedRoomSeq
	b.seedSHA256 = strings.TrimSpace(seedSHA)
	b.mu.Unlock()
}

func (b *supervisedTurnBridge) markSeedConsumedLocked() {
	b.seedConsumed = true
	b.seedConsumedOnce.Do(func() {
		close(b.seedConsumedCh)
	})
}

// WaitSeedConsumed blocks until the launched adapter/child emits verified consumption
// evidence for the exact `(run_id, turn_id, seed_sha256)` or exits/times out (P1-03).
func (b *supervisedTurnBridge) WaitSeedConsumed(ctx context.Context, timeout time.Duration) error {
	waitCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	select {
	case <-b.seedConsumedCh:
		return nil
	case <-waitCtx.Done():
		return fmt.Errorf("turn seed consumption unverified (child did not acknowledge canonical seed for run %s turn %s): %w", b.runID, b.turnID, waitCtx.Err())
	}
}

// SignalTurnReady unblocks pending approval registrations once StartTurn has committed
// active_turn_id on Control and the live prompt consumer is registered (P1-08).
func (b *supervisedTurnBridge) SignalTurnReady() {
	b.turnReadyOnce.Do(func() {
		close(b.turnReadyCh)
	})
}

// DeliverCanonicalSeed writes the verified canonical seed frame directly into the child's
// stdin control pipe so native adapters receive the exact admitted cut over their input
// stream (P1-03).
func (b *supervisedTurnBridge) DeliverCanonicalSeed(seedRoomSeq int64, seedSHA string, canonicalBytes []byte) error {
	b.BindExpectedSeed(seedRoomSeq, seedSHA)
	err := b.writeControlFrame(map[string]any{
		"symmetry_control": "seed",
		"run_id":           b.runID,
		"turn_id":          b.turnID,
		"seed_room_seq":    seedRoomSeq,
		"seed_sha256":      seedSHA,
		"seed":             json.RawMessage(canonicalBytes),
	})
	if err == nil {
		b.mu.Lock()
		b.seedDelivered = true
		b.mu.Unlock()
	}
	return err
}

// ApprovalErrors returns any Control approval registration errors observed during the turn (P1-08).
func (b *supervisedTurnBridge) ApprovalErrors() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return errors.Join(b.approvalErrs...)
}

// DrainStderr scrubs child stderr separately so untrusted stderr lines can NEVER inject
// adapter NDJSON protocol frames or spoof tool/approval evidence (P1-11).
func (b *supervisedTurnBridge) DrainStderr(_ context.Context, r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if _, err := b.stderrWriter.Write(append(append([]byte(nil), line...), '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// Drain reads the child's stdout pipe line-by-line until EOF. Structured Symmetry adapter
// NDJSON frames (`{"symmetry_event": ...}`) drive native tool observation, prompt approval
// confirmation, and steer confirmation; all regular output passes through the streaming scrubber.
func (b *supervisedTurnBridge) Drain(ctx context.Context, r io.Reader) error {
	// Approval work is spawned per `approval_request` line and waits for the
	// turn-ready handshake. Derive a stream lifecycle context so that work stops
	// as soon as this stream ends (or the run cancels), even when the child never
	// reaches SignalTurnReady; otherwise the wait goroutine outlives the pipe.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	defer b.failPendingConfirmations(fmt.Errorf("%w: supervised turn stream ended before ack", workroom.ErrTransportUncertain))
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if b.tryHandleAdapterEvent(streamCtx, line) {
			continue
		}
		if _, err := b.scrubWriter.Write(append(append([]byte(nil), line...), '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (b *supervisedTurnBridge) tryHandleAdapterEvent(ctx context.Context, line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	if b.trustedProvider && !bytes.Contains(trimmed, []byte(`"symmetry_event"`)) {
		if b.tryHandleProviderStreamEvent(trimmed) {
			return true
		}
	}
	if !bytes.Contains(trimmed, []byte(`"symmetry_event"`)) {
		return false
	}
	var ev struct {
		Kind              string         `json:"symmetry_event"`
		RunID             string         `json:"run_id"`
		TurnID            string         `json:"turn_id"`
		SeedSHA256        string         `json:"seed_sha256"`
		SeedRoomSeq       *int64         `json:"seed_room_seq"`
		Adapter           string         `json:"adapter"`
		NativeSessionID   string         `json:"native_session_id"`
		Tool              string         `json:"tool"`
		Mutating          *bool          `json:"mutating"`
		ApprovalRequestID string         `json:"approval_request_id"`
		Payload           map[string]any `json:"payload"`
		CommandID         string         `json:"command_id"`
		Accepted          *bool          `json:"accepted"`
		Error             string         `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &ev); err != nil || ev.Kind == "" {
		return false
	}
	evRunID := strings.TrimSpace(ev.RunID)
	evTurnID := strings.TrimSpace(ev.TurnID)
	// P1-11: Reject any symmetry_event carrying a mismatched run_id or turn_id!
	if (evRunID != "" && evRunID != b.runID) || (evTurnID != "" && evTurnID != b.turnID) {
		return true
	}
	switch ev.Kind {
	case "seed_ack":
		// P1-03: On the native provider route (`nativeSeedBound == true`), private
		// `symmetry_event` digest frames MUST NOT satisfy native seed consumption!
		if b.nativeSeedBound {
			return true
		}
		b.mu.Lock()
		shaMatch := b.seedSHA256 != "" && strings.EqualFold(strings.TrimSpace(ev.SeedSHA256), b.seedSHA256)
		seqMatch := ev.SeedRoomSeq == nil || *ev.SeedRoomSeq == b.seedRoomSeq
		if evRunID == b.runID && evTurnID == b.turnID && shaMatch && seqMatch {
			b.markSeedConsumedLocked()
		}
		b.mu.Unlock()
		return true

	case "turn_stream_ready":
		// P1-03 & P1-11: Private `symmetry_event` `turn_stream_ready` frames MUST NOT masquerade
		// as provider-native telemetry (`streamStarted` / `adapterIdentified`) and MUST NOT
		// satisfy native seed consumption when `nativeSeedBound == true`!
		if b.nativeSeedBound {
			return true
		}
		b.mu.Lock()
		identityVerified := evRunID == b.runID && evTurnID == b.turnID
		if identityVerified && ev.SeedSHA256 != "" &&
			(b.seedSHA256 != "" && strings.EqualFold(strings.TrimSpace(ev.SeedSHA256), b.seedSHA256)) {
			b.markSeedConsumedLocked()
		}
		b.mu.Unlock()
		return true

	case "turn_complete":
		// P1-11: Private `symmetry_event` `turn_complete` frames NEVER qualify provider-native
		// telemetry (`streamCompleted` / `observedSessionID` come solely from the provider stream parser).
		return true

	case "tool_use":
		// P1-11: Private `symmetry_event` `tool_use` frames NEVER supply or mutate the
		// authoritative provider tool telemetry list inside a native provider window!
		return true

	case "approval_request":
		if ev.ApprovalRequestID == "" || b.sink == nil {
			return true
		}
		nativeID := ev.ApprovalRequestID
		// P1-08: Pre-register a deterministic client-generated UUID BEFORE the HTTP POST
		// and gate registration on turnReadyCh so startup and immediate broadcast races
		// NEVER drop or reject a driver decision!
		controlApprovalID := newDeterministicApprovalUUID()
		b.mu.Lock()
		b.nativeApprovalIDs[nativeID] = controlApprovalID
		b.mu.Unlock()
		go b.registerAndBridgeApproval(ctx, controlApprovalID, nativeID, ev.Tool, ev.Payload)
		return true

	case "approval_ack":
		b.mu.Lock()
		ch := b.approvalConfirmChs[ev.ApprovalRequestID]
		delete(b.approvalConfirmChs, ev.ApprovalRequestID)
		b.mu.Unlock()
		if ch != nil {
			if ev.Error != "" || (ev.Accepted != nil && !*ev.Accepted) {
				ch <- fmt.Errorf("child rejected approval %s: %s", ev.ApprovalRequestID, ev.Error)
			} else {
				ch <- nil
			}
		}
		return true

	case "steer_ack":
		b.mu.Lock()
		ch := b.steerConfirmChs[ev.CommandID]
		delete(b.steerConfirmChs, ev.CommandID)
		b.mu.Unlock()
		if ch != nil {
			if ev.Error != "" || (ev.Accepted != nil && !*ev.Accepted) {
				ch <- fmt.Errorf("child rejected steer %s: %s", ev.CommandID, ev.Error)
			} else {
				ch <- nil
			}
		}
		return true

	default:
		return false
	}
}

func (b *supervisedTurnBridge) registerAndBridgeApproval(
	ctx context.Context,
	controlApprovalID string,
	nativeID string,
	tool string,
	payload map[string]any,
) {
	defer b.clearNativeApproval(nativeID)
	// The drain goroutine may be scheduled only after its stream has ended;
	// check the lifecycle context before the handshake select so that late
	// scheduling can never register a prompt for a finished turn.
	if ctx.Err() != nil {
		return
	}
	select {
	case <-b.turnReadyCh:
	case <-ctx.Done():
		return
	}

	decisionCh, ackCh, regErr := b.sink.RegisterPendingApproval(b.runID, controlApprovalID)
	if regErr != nil {
		b.mu.Lock()
		b.approvalErrs = append(b.approvalErrs, fmt.Errorf("pre-register approval %s: %w", nativeID, regErr))
		b.mu.Unlock()
		return
	}
	confirmCh := make(chan error, 1)
	b.mu.Lock()
	b.approvalConfirmChs[nativeID] = confirmCh
	b.mu.Unlock()

	if b.rt != nil && b.rt.client != nil && b.runToken != "" {
		promptPayload := boundedApprovalPayload(tool, payload)
		rawP, mErr := json.Marshal(promptPayload)
		if mErr != nil {
			b.failApprovalRegistration(nativeID, controlApprovalID, confirmCh, ackCh, fmt.Errorf("encode approval payload: %w", mErr))
			return
		}
		scrubbedP, sErr := b.rt.scrubStructured(rawP)
		if sErr != nil {
			b.failApprovalRegistration(nativeID, controlApprovalID, confirmCh, ackCh, fmt.Errorf("scrub approval payload: %w", sErr))
			return
		}
		var cleanPayload control.ApprovalPayload
		if uErr := json.Unmarshal(scrubbedP, &cleanPayload); uErr != nil {
			b.failApprovalRegistration(nativeID, controlApprovalID, confirmCh, ackCh, fmt.Errorf("decode scrubbed approval payload: %w", uErr))
			return
		}
		promptPayload = boundedApprovalPayload("", map[string]any{
			"tool_name": cleanPayload.ToolName,
			"tool":      cleanPayload.Tool,
			"command":   cleanPayload.Command,
			"summary":   cleanPayload.Summary,
		})
		receipt, reqErr := b.rt.client.RequestApproval(ctx, b.runToken, b.runID, control.ApprovalRequestBody{
			ClaimID:      b.claimID,
			Generation:   b.generation,
			RuntimeEpoch: b.runtimeEpoch,
			WorkroomID:   b.workroomID,
			TurnID:       b.turnID,
			ApprovalID:   controlApprovalID,
			Payload:      promptPayload,
		})
		// P1-08: On an ambiguous approval POST error (network timeout / EOF / 5xx where Control
		// may have already committed the prompt and emitted `approval_state`), reconcile against
		// Control by retrying the idempotent POST with the exact same `controlApprovalID` (or
		// awaiting a live WS decision) before ever treating the prompt as rejected!
		if reqErr != nil && control.IsAmbiguous(reqErr) {
			for attempt := 0; attempt < 2 && reqErr != nil && control.IsAmbiguous(reqErr); attempt++ {
				select {
				case decision := <-decisionCh:
					// Control already committed the prompt and the driver already resolved it over WS!
					b.deliverApprovalDecisionToChild(ctx, controlApprovalID, nativeID, decision, ackCh, confirmCh)
					return
				case <-time.After(40 * time.Millisecond):
				case <-ctx.Done():
					b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
					return
				}
				receipt, reqErr = b.rt.client.RequestApproval(ctx, b.runToken, b.runID, control.ApprovalRequestBody{
					ClaimID:      b.claimID,
					Generation:   b.generation,
					RuntimeEpoch: b.runtimeEpoch,
					WorkroomID:   b.workroomID,
					TurnID:       b.turnID,
					ApprovalID:   controlApprovalID,
					Payload:      promptPayload,
				})
			}
			if reqErr != nil && control.IsAmbiguous(reqErr) {
				// Give any in-flight WS decision a brief window before failing closed.
				select {
				case decision := <-decisionCh:
					b.deliverApprovalDecisionToChild(ctx, controlApprovalID, nativeID, decision, ackCh, confirmCh)
					return
				case <-time.After(75 * time.Millisecond):
				case <-ctx.Done():
				}
			}
		}
		if reqErr != nil {
			if control.IsAmbiguous(reqErr) {
				// P1-08: On sustained ambiguous transport loss, Control may still hold a live
				// prompt! Keep the pre-registered WS listener active and preserve unresolved
				// status instead of unilaterally fabricating a driver rejection!
				b.mu.Lock()
				b.approvalErrs = append(b.approvalErrs, fmt.Errorf("approval %s registration transport uncertain (preserving unresolved): %w", nativeID, reqErr))
				b.mu.Unlock()
				b.bridgeApprovalDecision(ctx, controlApprovalID, nativeID, decisionCh, ackCh, confirmCh)
				return
			}
			// Definite Control 4xx rejection: prompt was NOT created on Control.
			b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
			b.mu.Lock()
			delete(b.approvalConfirmChs, nativeID)
			b.approvalErrs = append(b.approvalErrs, fmt.Errorf("register approval %s on Control: %w", nativeID, reqErr))
			b.mu.Unlock()
			_ = b.writeControlFrame(map[string]any{
				"symmetry_control":    "approve_tool",
				"approval_request_id": nativeID,
				"control_approval_id": controlApprovalID,
				"decision":            "rejected",
				"error":               reqErr.Error(),
			})
			return
		}
		// P1-08: If an idempotent retry returns an already-resolved decision (`approved` / `rejected`)
		// or `expired`, immediately apply that authoritative Control outcome to the child!
		resolvedStatus := receipt.Status
		if resolvedStatus == "" {
			resolvedStatus = receipt.State
		}
		if receipt.Decision == "approved" || receipt.Decision == "rejected" || resolvedStatus == "approved" || resolvedStatus == "rejected" {
			decision := receipt.Decision
			if decision == "" {
				decision = resolvedStatus
			}
			b.deliverApprovalDecisionToChild(ctx, controlApprovalID, nativeID, decision, ackCh, confirmCh)
			return
		}
		if resolvedStatus == "expired" {
			b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
			b.mu.Lock()
			delete(b.approvalConfirmChs, nativeID)
			b.mu.Unlock()
			_ = b.writeControlFrame(map[string]any{
				"symmetry_control":    "approve_tool",
				"approval_request_id": nativeID,
				"control_approval_id": controlApprovalID,
				"decision":            "rejected",
				"error":               "approval_expired",
			})
			return
		}
		if receipt.ApprovalID != "" && receipt.ApprovalID != controlApprovalID {
			b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
			controlApprovalID = receipt.ApprovalID
			var rErr error
			decisionCh, ackCh, rErr = b.sink.RegisterPendingApproval(b.runID, controlApprovalID)
			if rErr != nil {
				b.mu.Lock()
				delete(b.approvalConfirmChs, nativeID)
				b.approvalErrs = append(b.approvalErrs, fmt.Errorf("re-register approval %s: %w", nativeID, rErr))
				b.mu.Unlock()
				return
			}
		}
	}

	b.bridgeApprovalDecision(ctx, controlApprovalID, nativeID, decisionCh, ackCh, confirmCh)
}

func (b *supervisedTurnBridge) clearNativeApproval(nativeID string) {
	b.mu.Lock()
	delete(b.nativeApprovalIDs, nativeID)
	b.mu.Unlock()
}

func (b *supervisedTurnBridge) failApprovalRegistration(nativeID, controlApprovalID string, confirmCh chan error, ackCh chan error, cause error) {
	b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
	b.mu.Lock()
	delete(b.approvalConfirmChs, nativeID)
	b.approvalErrs = append(b.approvalErrs, cause)
	b.mu.Unlock()
	_ = b.writeControlFrame(map[string]any{
		"symmetry_control":    "approve_tool",
		"approval_request_id": nativeID,
		"control_approval_id": controlApprovalID,
		"decision":            "rejected",
		"error":               cause.Error(),
	})
	select {
	case ackCh <- cause:
	default:
	}
	select {
	case confirmCh <- cause:
	default:
	}
}

// boundedApprovalPayload projects raw native harness metadata onto the closed ApprovalPayload
// schema: native_prompt_id and unknown harness keys never leave the daemon.
func boundedApprovalPayload(tool string, raw map[string]any) control.ApprovalPayload {
	var payload control.ApprovalPayload
	if raw != nil {
		if value, ok := raw["tool_name"].(string); ok {
			payload.ToolName = truncateRunes(strings.TrimSpace(value), 128)
		}
		if value, ok := raw["tool"].(string); ok {
			payload.Tool = truncateRunes(strings.TrimSpace(value), 128)
		}
		if value, ok := raw["command"].(string); ok {
			payload.Command = truncateRunes(strings.TrimSpace(value), 512)
		}
		if value, ok := raw["summary"].(string); ok {
			payload.Summary = truncateRunes(strings.TrimSpace(value), 512)
		}
	}
	if payload.Tool == "" && strings.TrimSpace(tool) != "" {
		payload.Tool = truncateRunes(strings.TrimSpace(tool), 128)
	}
	return payload
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

// newDeterministicApprovalUUID generates a genuine RFC 4122 v4 UUID (`xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx`)
// that passes `Ecto.UUID.cast` on Control (P1-08).
func newDeterministicApprovalUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := uint64(time.Now().UTC().UnixNano())
		for i := range 8 {
			b[i] = byte(now >> (i * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122
	hexStr := hex.EncodeToString(b[:])
	return hexStr[0:8] + "-" + hexStr[8:12] + "-" + hexStr[12:16] + "-" + hexStr[16:20] + "-" + hexStr[20:32]
}

func (b *supervisedTurnBridge) bridgeApprovalDecision(
	ctx context.Context,
	controlApprovalID string,
	nativePromptID string,
	decisionCh <-chan string,
	ackCh chan<- error,
	confirmCh <-chan error,
) {
	defer b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
	select {
	case decision := <-decisionCh:
		b.deliverApprovalDecisionToChild(ctx, controlApprovalID, nativePromptID, decision, ackCh, confirmCh)
	case <-ctx.Done():
		ackCh <- ctx.Err()
	}
}

func (b *supervisedTurnBridge) deliverApprovalDecisionToChild(
	ctx context.Context,
	controlApprovalID string,
	nativePromptID string,
	decision string,
	ackCh chan<- error,
	confirmCh <-chan error,
) {
	defer b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
	if err := b.writeControlFrame(map[string]any{
		"symmetry_control":    "approve_tool",
		"approval_request_id": nativePromptID,
		"control_approval_id": controlApprovalID,
		"decision":            decision,
	}); err != nil {
		ackCh <- err
		return
	}
	select {
	case err := <-confirmCh:
		ackCh <- err
	case <-ctx.Done():
		ackCh <- ctx.Err()
	}
}

// DeliverSteer writes one steer frame over the child's stdin control pipe and awaits
// the child's explicit `steer_ack` confirmation before allowing Relay to mark `applied` (P1-03).
func (b *supervisedTurnBridge) DeliverSteer(ctx context.Context, cmd workroom.Command) error {
	confirmCh := make(chan error, 1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("supervised turn bridge closed")
	}
	b.steerConfirmChs[cmd.ID] = confirmCh
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.steerConfirmChs, cmd.ID)
		b.mu.Unlock()
	}()
	if err := b.writeControlFrame(map[string]any{
		"symmetry_control": "steer",
		"command_id":       cmd.ID,
		"command_seq":      cmd.CommandSeq,
		"payload":          json.RawMessage(cmd.Payload),
	}); err != nil {
		return err
	}
	select {
	case err := <-confirmCh:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", workroom.ErrTransportUncertain, ctx.Err())
	}
}

func (b *supervisedTurnBridge) writeControlFrame(frame map[string]any) error {
	if b.stdin == nil {
		return errors.New("child stdin control pipe is not connected")
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	b.stdinMu.Lock()
	defer b.stdinMu.Unlock()
	_, err = b.stdin.Write(encoded)
	return err
}

func (b *supervisedTurnBridge) failPendingConfirmations(err error) {
	b.mu.Lock()
	b.closed = true
	for id, ch := range b.approvalConfirmChs {
		select {
		case ch <- err:
		default:
		}
		delete(b.approvalConfirmChs, id)
	}
	for id, ch := range b.steerConfirmChs {
		select {
		case ch <- err:
		default:
		}
		delete(b.steerConfirmChs, id)
	}
	b.mu.Unlock()
}

// MarkStreamFailed marks the supervised provider stream as failed/unobserved so
// non-zero process exit or provider error frames NEVER report observed zero-effect telemetry (P1-11).
func (b *supervisedTurnBridge) MarkStreamFailed() {
	b.mu.Lock()
	b.streamFailed = true
	b.streamCompleted = false
	b.mu.Unlock()
}

// IsStreamFailed reports whether the provider stream or child process ended in failure (P1-11).
func (b *supervisedTurnBridge) IsStreamFailed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.streamFailed
}

// ObservedToolEvidence returns daemon-observed mutating tools strictly from the supervised
// adapter event stream. Returns `(&[]string{}, "observed")` ONLY when the daemon observed
// a complete KNOWN native harness adapter turn lifecycle without errors or unknown-effect
// tools; any failed/incomplete stream returns `(nil, "unknown")` so Control never accepts
// self-attested silent NO_REPLY (P1-11).
func (b *supervisedTurnBridge) ObservedToolEvidence() (*[]string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted || b.streamFailed {
		return nil, "unknown"
	}
	if b.unknownToolEffect && len(b.mutatingTools) == 0 {
		return nil, "unknown"
	}
	out := append([]string{}, b.mutatingTools...)
	return &out, "observed"
}

// ObservedNativeSessionID returns the adapter-observed native session ID from the turn stream (P2-05).
func (b *supervisedTurnBridge) ObservedNativeSessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted || b.streamFailed {
		return ""
	}
	if !isValidObservedNativeSessionID(b.observedSessionID) {
		return ""
	}
	return b.observedSessionID
}

func (b *supervisedTurnBridge) FinishOutput() ([]byte, error) {
	return b.scrubWriter.Finish()
}

// SetLiveEmitter wires scrubbed stdout deltas onto the typed live channel.
func (b *supervisedTurnBridge) SetLiveEmitter(emitter *liveWorkroomEmitter) {
	b.live = emitter
	if b.scrubWriter != nil {
		b.scrubWriter.onEmit = func(chunk []byte) {
			if b.live != nil {
				b.live.Chunk(b.runID, b.turnID, string(chunk))
			}
		}
	}
}
