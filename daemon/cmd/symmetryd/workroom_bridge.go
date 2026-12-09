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
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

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
	trustedProvider    bool
	nativeSeedBound    bool
	seedRoomSeq        int64
	seedSHA256         string
	turnReadyCh        chan struct{}
	turnReadyOnce      sync.Once
	seedConsumedCh     chan struct{}
	seedConsumedOnce   sync.Once
	seedConsumed       bool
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
	claudeAssistantOut bool
	mutatingTools      []string
	approvalConfirmChs map[string]chan error
	steerConfirmChs    map[string]chan error
	approvalErrs       []error
	closed             bool
}

var validObservedSessionRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func isValidObservedNativeSessionID(s string) bool {
	return validObservedSessionRE.MatchString(s)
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
	return &supervisedTurnBridge{
		runID:              runID,
		turnID:             turnID,
		workroomID:         workroomID,
		runToken:           runToken,
		expectedAdapter:    strings.TrimSpace(expectedAdapter),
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
	}, nil
}

// BindExpectedSeed registers the authoritative `(seed_room_seq, seed_sha256)` expected on
// adapter/child consumption acknowledgement before StartTurn (P1-03).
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

// tryHandleProviderStreamEvent parses native JSON event streams from the SELECTED trusted
// Goal 0012 provider CLI (`codex` vs `claude` vs `pi`/`omp`/`opencode`) directly in the
// daemon's own parser, requiring provider-matching framing + correlated turn identity,
// classifying mutating tools daemon-side, and preserving agent-message reply content
// through the streaming scrubber so native JSON replies are NEVER silently dropped before
// `NO_REPLY` evaluation (P1-03, P1-11).
func (b *supervisedTurnBridge) tryHandleProviderStreamEvent(trimmed []byte) bool {
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return false
	}
	evType, _ := raw["type"].(string)
	if evType == "" {
		return false
	}
	// Reject provider frames carrying a conflicting run_id / turn_id correlation field.
	if r, ok := raw["run_id"].(string); ok && strings.TrimSpace(r) != "" && strings.TrimSpace(r) != b.runID {
		return true
	}
	if t, ok := raw["turn_id"].(string); ok && strings.TrimSpace(t) != "" && strings.TrimSpace(t) != b.turnID {
		return true
	}
	adapter := strings.ToLower(strings.TrimSpace(b.expectedAdapter))
	isCodex := adapter == "codex"
	isClaude := adapter == "claude" || adapter == "claude-code" || adapter == "claude_code"

	switch evType {
	case "thread.started":
		if !isCodex {
			return false
		}
		tid, _ := raw["thread_id"].(string)
		tid = strings.TrimSpace(tid)
		b.mu.Lock()
		// P1-11 & P1-R10-01: Require a strictly validated provider thread_id before
		// binding the native session and setting adapterIdentified!
		if b.trustedProvider && b.knownAdapter && isValidObservedNativeSessionID(tid) && b.observedSessionID == "" {
			b.observedSessionID = tid
			b.adapterIdentified = true
		}
		b.mu.Unlock()
		return true

	case "turn.started":
		if !isCodex {
			return false
		}
		b.mu.Lock()
		// P1-03 & P1-11: Real `codex-cli 0.175.0` emits `{"type":"turn.started"}` with NO
		// `seed_sha256` field. Require `thread.started` (valid observedSessionID + adapterIdentified)
		// BEFORE opening the native turn window. When the daemon itself delivered the verified
		// canonical seed bytes directly to the resolved trusted provider binary (`nativeSeedBound`),
		// observing `thread.started` + `turn.started` proves real native turn start.
		if b.trustedProvider && b.knownAdapter && b.adapterIdentified && b.observedSessionID != "" {
			tid, _ := raw["thread_id"].(string)
			tid = strings.TrimSpace(tid)
			if tid != "" && tid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			if sha, ok := raw["seed_sha256"].(string); ok && strings.TrimSpace(sha) != "" {
				if b.seedSHA256 == "" || !strings.EqualFold(strings.TrimSpace(sha), b.seedSHA256) {
					b.mu.Unlock()
					return true
				}
			}
			b.streamStarted = true
			if b.nativeSeedBound && b.seedSHA256 != "" {
				b.markSeedConsumedLocked()
			}
		}
		b.mu.Unlock()
		return true

	case "system":
		if !isClaude {
			return false
		}
		if sub, ok := raw["subtype"].(string); ok && strings.TrimSpace(sub) != "" && strings.TrimSpace(sub) != "init" {
			return true
		}
		sid, _ := raw["session_id"].(string)
		sid = strings.TrimSpace(sid)
		b.mu.Lock()
		// P1-03 & P1-R10-01: Real Claude Code 2.1.340 emits `{"type":"system","subtype":"init","session_id":...}`
		// with NO `seed_sha256` field. Validate `session_id` strictly, open the telemetry window,
		// and on native daemon-bound delivery mark canonical seed consumption once `system/init` arrives.
		if b.trustedProvider && b.knownAdapter && isValidObservedNativeSessionID(sid) && b.observedSessionID == "" {
			if sha, ok := raw["seed_sha256"].(string); ok && strings.TrimSpace(sha) != "" &&
				(b.seedSHA256 == "" || !strings.EqualFold(strings.TrimSpace(sha), b.seedSHA256)) {
				b.mu.Unlock()
				return true
			}
			b.streamStarted = true
			b.adapterIdentified = true
			b.observedSessionID = sid
			if b.nativeSeedBound && b.seedSHA256 != "" {
				b.markSeedConsumedLocked()
			}
		}
		b.mu.Unlock()
		return true

	case "item.started", "item.completed":
		if !isCodex {
			return false
		}
		var replyText string
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && !b.streamCompleted {
			tid, _ := raw["thread_id"].(string)
			if tid = strings.TrimSpace(tid); tid != "" && tid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			b.recordMutatingToolsLocked(extractProviderToolNames(raw))
			if evType == "item.completed" {
				replyText = extractProviderAgentMessage(raw)
			}
		}
		b.mu.Unlock()
		if replyText != "" {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	case "assistant":
		if !isClaude {
			return false
		}
		replyText := extractProviderAgentMessage(raw)
		emitText := false
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && !b.streamCompleted {
			sid, _ := raw["session_id"].(string)
			if sid = strings.TrimSpace(sid); sid != "" && sid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			b.recordMutatingToolsLocked(extractProviderToolNames(raw))
			if strings.TrimSpace(replyText) != "" {
				b.claudeAssistantOut = true
				emitText = true
			}
		}
		b.mu.Unlock()
		if emitText {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	case "turn.completed":
		if !isCodex {
			return false
		}
		tid, _ := raw["thread_id"].(string)
		tid = strings.TrimSpace(tid)
		b.mu.Lock()
		// P1-11: Real `codex-cli 0.175.0` emits `{"type":"turn.completed","usage":{...}}`
		// with NO `thread_id` field. Correlate it to the single active stream's opened
		// `thread_id` from `thread.started`, rejecting if `thread.started` was never seen
		// OR if an explicit mismatched `thread_id` is present!
		if b.trustedProvider && b.knownAdapter && b.streamStarted && b.adapterIdentified &&
			b.observedSessionID != "" && (tid == "" || tid == b.observedSessionID) {
			b.streamCompleted = true
		}
		b.mu.Unlock()
		return true

	case "result":
		if !isClaude {
			return false
		}
		sid, _ := raw["session_id"].(string)
		sid = strings.TrimSpace(sid)
		replyText, _ := raw["result"].(string)
		emitResultText := false
		b.mu.Lock()
		// P1-11: Require exact matching `session_id` on Claude `result`, and NEVER append
		// duplicate terminal `result` text when `assistant` already emitted reply prose
		// (preventing `NO_REPLY` from doubling into `"NO_REPLY\nNO_REPLY"`!).
		if b.trustedProvider && b.knownAdapter && b.streamStarted && b.adapterIdentified &&
			b.observedSessionID != "" && sid != "" && sid == b.observedSessionID {
			b.streamCompleted = true
			if !b.claudeAssistantOut && strings.TrimSpace(replyText) != "" {
				emitResultText = true
			}
		}
		b.mu.Unlock()
		if emitResultText {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	default:
		return false
	}
}

// extractProviderAgentMessage extracts human-visible assistant reply text from
// Codex `item.completed` (`item.type == "agent_message"`) and Claude `assistant` frames
// so native JSON replies are preserved for `NO_REPLY` evaluation (P1-11).
func extractProviderAgentMessage(raw map[string]any) string {
	if item, ok := raw["item"].(map[string]any); ok {
		itType, _ := item["type"].(string)
		if itType == "agent_message" || itType == "message" || itType == "assistant_message" {
			if txt, ok := item["text"].(string); ok && strings.TrimSpace(txt) != "" {
				return txt
			}
			if content, ok := item["content"].([]any); ok {
				var parts []string
				for _, c := range content {
					if m, ok := c.(map[string]any); ok {
						if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
							parts = append(parts, txt)
						}
					}
				}
				return strings.Join(parts, "\n")
			}
		}
	}
	if msg, ok := raw["message"].(map[string]any); ok {
		if content, ok := msg["content"].([]any); ok {
			var parts []string
			for _, c := range content {
				if m, ok := c.(map[string]any); ok {
					if t, _ := m["type"].(string); t == "text" {
						if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
							parts = append(parts, txt)
						}
					}
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}
func extractProviderToolNames(raw map[string]any) []string {
	var out []string
	if t, ok := raw["tool"].(string); ok && t != "" {
		out = append(out, strings.TrimSpace(t))
	}
	if name, ok := raw["name"].(string); ok && name != "" {
		out = append(out, strings.TrimSpace(name))
	}
	if item, ok := raw["item"].(map[string]any); ok {
		if itType, _ := item["type"].(string); itType == "command_execution" || itType == "file_change" || itType == "patch_apply" {
			out = append(out, "bash")
		} else if name, ok := item["name"].(string); ok && name != "" {
			out = append(out, strings.TrimSpace(name))
		}
	}
	if msg, ok := raw["message"].(map[string]any); ok {
		if content, ok := msg["content"].([]any); ok {
			for _, c := range content {
				if m, ok := c.(map[string]any); ok && m["type"] == "tool_use" {
					if name, ok := m["name"].(string); ok && strings.TrimSpace(name) != "" {
						out = append(out, strings.TrimSpace(name))
					}
				}
			}
		}
	}
	return out
}

func (b *supervisedTurnBridge) recordMutatingToolsLocked(names []string) {
	for _, toolName := range names {
		if toolName == "" || !knownMutatingTools[strings.ToLower(toolName)] {
			continue
		}
		if b.rt != nil {
			if cleaned, err := b.rt.scrubText([]byte(toolName)); err == nil {
				toolName = strings.TrimSpace(string(cleaned))
			}
		}
		b.mutatingTools = append(b.mutatingTools, toolName)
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
		// P1-08: On an ambiguous approval POST error (network timeout / EOF / 5xx where Control
		// may have already committed the prompt and emitted `approval_state`), reconcile against
		// Control by retrying the idempotent POST with the exact same `controlApprovalID` (or
		// awaiting a live WS decision) before ever treating the prompt as rejected!
		if reqErr != nil && isAmbiguousApprovalRequestErr(reqErr) {
			for attempt := 0; attempt < 2 && reqErr != nil && isAmbiguousApprovalRequestErr(reqErr); attempt++ {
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
					WorkroomID: b.workroomID,
					TurnID:     b.turnID,
					ApprovalID: controlApprovalID,
					Payload:    promptPayload,
				})
			}
			if reqErr != nil && isAmbiguousApprovalRequestErr(reqErr) {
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
			if isAmbiguousApprovalRequestErr(reqErr) {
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

func isAmbiguousApprovalRequestErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *control.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= http.StatusInternalServerError || apiErr.Status == http.StatusRequestTimeout || apiErr.Status == http.StatusTooManyRequests
	}
	return true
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

// ObservedToolEvidence returns daemon-observed mutating tools strictly from the supervised
// adapter event stream. Returns `(&[]string{}, "observed")` ONLY when the daemon observed
// a complete KNOWN native harness adapter turn lifecycle (`turn_stream_ready` with adapter
// + clean `turn_complete` on stdout); any arbitrary/unrecognized/incomplete stream returns
// `(nil, "unknown")` so Control never accepts self-attested silent NO_REPLY (P1-11).
func (b *supervisedTurnBridge) ObservedToolEvidence() (*[]string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
		return nil, "unknown"
	}
	out := append([]string{}, b.mutatingTools...)
	return &out, "observed"
}

// ObservedNativeSessionID returns the adapter-observed native session ID from the turn stream (P2-05).
func (b *supervisedTurnBridge) ObservedNativeSessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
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
