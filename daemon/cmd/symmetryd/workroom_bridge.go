package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// scrubStreamWriter pipes child stdout/stderr through Goal 0012's streaming scrubber
// purely in memory — NEVER writing unscrubbed raw bytes to disk (P1-06).
type scrubStreamWriter struct {
	mu     sync.Mutex
	stream *egress.Stream
	buf    bytes.Buffer
	err    error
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
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	emitted, _, err := w.stream.Delta(p)
	if err != nil {
		w.err = err
		return 0, err
	}
	if len(emitted) > 0 {
		_, _ = w.buf.Write(emitted)
	}
	return len(p), nil
}

func (w *scrubStreamWriter) Finish() ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return nil, w.err
	}
	tail, _, err := w.stream.Close(false)
	if err != nil {
		return nil, err
	}
	if len(tail) > 0 {
		_, _ = w.buf.Write(tail)
	}
	return append([]byte(nil), w.buf.Bytes()...), nil
}

// supervisedTurnBridge parses the daemon's own supervised child stdout/NDJSON stream directly:
//   - Streams all human/reply lines strictly through Goal 0012's in-memory streaming scrubber (P1-06),
//   - Captures adapter-observed mutating tool invocations ONLY for KNOWN native harness adapters
//     with verified start+end turn framing and daemon-side mutating-tool classification (P1-11),
//   - Bridges native approval prompts with pre-registered deterministic client UUIDs gated behind
//     `turnReadyCh` so startup/registration races NEVER drop decisions (P1-08),
//   - Delivers canonical seed frames and turn-bound steer frames over child stdin (P1-03).
type supervisedTurnBridge struct {
	mu                 sync.Mutex
	runID              string
	turnID             string
	workroomID         string
	runToken           string
	expectedAdapter    string
	knownAdapter       bool
	turnReadyCh        chan struct{}
	turnReadyOnce      sync.Once
	seedDelivered      bool
	sink               *workroomTimelineSink
	rt                 *daemonRuntime
	stdin              *os.File
	stdinMu            sync.Mutex
	scrubWriter        *scrubStreamWriter
	stderrWriter       *scrubStreamWriter
	streamStarted      bool
	streamCompleted    bool
	adapterIdentified  bool
	observedSessionID  string
	mutatingTools      []string
	approvalConfirmChs map[string]chan error
	steerConfirmChs    map[string]chan error
	approvalErrs       []error
	closed             bool
}

var knownMutatingTools = map[string]bool{
	"edit": true, "write": true, "apply_patch": true, "bash": true, "shell": true,
	"sh": true, "pwsh": true, "powershell": true, "cmd": true,
	"ast_edit": true, "delete": true, "rm": true, "mv": true, "create_file": true,
	"write_file": true, "run_command": true, "exec": true, "patch": true,
}

func newSupervisedTurnBridge(
	runID, turnID, workroomID, runToken, expectedAdapter string,
	knownAdapter bool,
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
	return &supervisedTurnBridge{
		runID:              runID,
		turnID:             turnID,
		workroomID:         workroomID,
		runToken:           runToken,
		expectedAdapter:    strings.TrimSpace(expectedAdapter),
		knownAdapter:       knownAdapter,
		turnReadyCh:        make(chan struct{}),
		sink:               sink,
		rt:                 rt,
		stdin:              stdin,
		scrubWriter:        sw,
		stderrWriter:       errW,
		mutatingTools:      []string{},
		approvalConfirmChs: map[string]chan error{},
		steerConfirmChs:    map[string]chan error{},
	}, nil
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
	defer b.failPendingConfirmations(fmt.Errorf("%w: supervised turn stream ended before ack", workroom.ErrTransportUncertain))
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if b.tryHandleAdapterEvent(ctx, line) {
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
	if len(trimmed) < 2 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte(`"symmetry_event"`)) {
		return false
	}
	var ev struct {
		Kind              string         `json:"symmetry_event"`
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
	switch ev.Kind {
	case "turn_stream_ready":
		adapterName := strings.TrimSpace(ev.Adapter)
		b.mu.Lock()
		// P1-11: Only mark tool telemetry stream as verified when the daemon launched a
		// KNOWN native harness adapter matching the declared adapter frame!
		if b.knownAdapter && adapterName != "" && (b.expectedAdapter == "" || strings.EqualFold(adapterName, b.expectedAdapter)) {
			b.streamStarted = true
			b.adapterIdentified = true
		}
		if s := strings.TrimSpace(ev.NativeSessionID); s != "" {
			b.observedSessionID = s
		}
		b.mu.Unlock()
		return true

	case "turn_complete":
		adapterName := strings.TrimSpace(ev.Adapter)
		b.mu.Lock()
		if b.knownAdapter && b.streamStarted && b.adapterIdentified && (adapterName == "" || b.expectedAdapter == "" || strings.EqualFold(adapterName, b.expectedAdapter)) {
			b.streamCompleted = true
		}
		if s := strings.TrimSpace(ev.NativeSessionID); s != "" {
			b.observedSessionID = s
		}
		b.mu.Unlock()
		return true

	case "tool_use":
		b.mu.Lock()
		toolName := strings.TrimSpace(ev.Tool)
		// P1-11: Classify mutating tools strictly daemon-side from knownMutatingTools!
		// NEVER allow a child event's `mutating: false` to override a known mutating tool!
		isMut := knownMutatingTools[strings.ToLower(toolName)]
		if !isMut && ev.Mutating != nil && *ev.Mutating {
			isMut = true
		}
		if isMut && toolName != "" {
			if b.rt != nil {
				if cleaned, err := b.rt.scrubText([]byte(toolName)); err == nil {
					toolName = strings.TrimSpace(string(cleaned))
				}
			}
			b.mutatingTools = append(b.mutatingTools, toolName)
		}
		b.mu.Unlock()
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
		promptPayload := map[string]any{"native_prompt_id": nativeID}
		if tool != "" {
			promptPayload["tool"] = tool
		}
		for k, v := range payload {
			promptPayload[k] = v
		}
		if rawP, mErr := json.Marshal(promptPayload); mErr == nil {
			if scrubbedP, sErr := b.rt.scrubStructured(rawP); sErr == nil {
				var cleanMap map[string]any
				if json.Unmarshal(scrubbedP, &cleanMap) == nil {
					promptPayload = cleanMap
				}
			}
		}
		receipt, reqErr := b.rt.client.RequestApproval(ctx, b.runToken, b.runID, control.ApprovalRequestBody{
			WorkroomID: b.workroomID,
			TurnID:     b.turnID,
			ApprovalID: controlApprovalID,
			Payload:    promptPayload,
		})
		if reqErr != nil {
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

func newDeterministicApprovalUUID() string {
	raw := newLaunchIncarnationID()
	if len(raw) < 32 {
		raw = raw + strings.Repeat("0", 32-len(raw))
	}
	return raw[0:8] + "-" + raw[8:12] + "-4" + raw[13:16] + "-8" + raw[17:20] + "-" + raw[20:32]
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

// ObservedToolEvidence returns daemon-observed mutating tools strictly from the supervised
// adapter event stream. Returns `(&[]string{}, "observed")` ONLY when the daemon observed
// a complete KNOWN native harness adapter turn lifecycle (`turn_stream_ready` with adapter
// + clean `turn_complete` on stdout); any arbitrary/unrecognized/incomplete stream returns
// `(nil, "unknown")` so Control never accepts self-attested silent NO_REPLY (P1-11).
func (b *supervisedTurnBridge) ObservedToolEvidence() (*[]string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
		return nil, "unknown"
	}
	out := append([]string{}, b.mutatingTools...)
	return &out, "observed"
}

// ObservedNativeSessionID returns the adapter-observed native session ID from the turn stream (P2-05).
func (b *supervisedTurnBridge) ObservedNativeSessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
		return ""
	}
	return b.observedSessionID
}

func (b *supervisedTurnBridge) FinishOutput() ([]byte, error) {
	return b.scrubWriter.Finish()
}
