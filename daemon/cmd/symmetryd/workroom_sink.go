package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// workroomTimelineSink records durable room events, handles live redaction tombstones,
// buffers tentative chunks with explicit invalidation (`InvalidatedChunkSink`), and routes
// supervisory commands strictly to registered live control consumers (P1-01, P1-06, P1-08, P2-03, P2-05).
type workroomTimelineSink struct {
	mu            sync.Mutex
	out           io.Writer
	events        map[int64]workroom.Event
	order         []int64
	active        map[string]workroom.Turn
	chunks        map[string][]string
	chunkIncs     map[string]int64
	consumers     map[string]*liveControlConsumer
	fences        map[string]runFence
	runTokens     map[string]string
	seedArtifacts map[string]trackedSeedArtifact
	evictionErr   error
}

type runFence struct {
	claimID      string
	generation   int64
	runtimeEpoch int64
}

func newWorkroomTimelineSink(out io.Writer) *workroomTimelineSink {
	return &workroomTimelineSink{
		out:           out,
		events:        map[int64]workroom.Event{},
		active:        map[string]workroom.Turn{},
		chunks:        map[string][]string{},
		chunkIncs:     map[string]int64{},
		consumers:     map[string]*liveControlConsumer{},
		fences:        map[string]runFence{},
		runTokens:     map[string]string{},
		seedArtifacts: map[string]trackedSeedArtifact{},
	}
}

func (s *workroomTimelineSink) RegisterRunFence(runID, claimID string, generation, runtimeEpoch int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fences[runID] = runFence{claimID: claimID, generation: generation, runtimeEpoch: runtimeEpoch}
}

func (s *workroomTimelineSink) UnregisterRunFence(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fences, runID)
	delete(s.runTokens, runID)
}

func (s *workroomTimelineSink) RunFence(runID string) (string, int64, int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.fences[runID]
	return f.claimID, f.generation, f.runtimeEpoch, ok
}

// RegisterRunToken binds the live run token used for HTTP steer settlement.
func (s *workroomTimelineSink) RegisterRunToken(runID, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token != "" {
		s.runTokens[runID] = token
	}
}

// RunToken returns the live run token bound to runID when present.
func (s *workroomTimelineSink) RunToken(runID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.runTokens[runID]
	return token, ok && token != ""
}

func (s *workroomTimelineSink) Reset(_ context.Context, _ int64, _ int64, active []workroom.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = map[int64]workroom.Event{}
	s.order = nil
	s.active = map[string]workroom.Turn{}
	s.chunks = map[string][]string{}
	s.chunkIncs = map[string]int64{}
	for _, t := range active {
		s.active[t.RunID+":"+t.TurnID] = t
	}
}

func (s *workroomTimelineSink) Event(_ context.Context, event workroom.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.events[event.Seq]; !exists {
		s.order = append(s.order, event.Seq)
	}
	s.events[event.Seq] = event
	if (event.Kind == "message" || event.Kind == "held_draft" || event.Kind == "system_notice") &&
		event.SourceRunID != "" && event.SourceTurn != "" {
		key := event.SourceRunID + ":" + event.SourceTurn
		delete(s.chunks, key)
		delete(s.chunkIncs, key)
	}
}

func (s *workroomTimelineSink) Tombstone(_ context.Context, seq int64, redactedID string) {
	s.mu.Lock()
	delete(s.events, seq)
	s.mu.Unlock()
	if err := s.EvictQuarantinedArtifacts(seq, redactedID); err != nil {
		s.mu.Lock()
		s.evictionErr = errors.Join(s.evictionErr, err)
		s.mu.Unlock()
	}
}

// QuarantineEvictionErr returns any failed disk eviction error observed on live quarantine (P1-06).
func (s *workroomTimelineSink) QuarantineEvictionErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictionErr
}

// TrackSeedArtifact registers a materialized `seed.json` or `SYMMETRY_SEED.md` file for
// automatic quarantine eviction if any covered room sequence or event ID is redacted (P1-06).
func (s *workroomTimelineSink) TrackSeedArtifact(path string, maxSeq int64, eventIDs []string) {
	if path == "" {
		return
	}
	idSet := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		if id != "" {
			idSet[id] = struct{}{}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seedArtifacts[path] = trackedSeedArtifact{path: path, maxSeq: maxSeq, eventIDs: idSet}
}

// EvictQuarantinedArtifacts removes any tracked materialized seed file (`seed.json`,
// `SYMMETRY_SEED.md`) covering a quarantined sequence or event ID and propagates any
// removal error instead of silently forgetting the tracked path (P1-06).
func (s *workroomTimelineSink) EvictQuarantinedArtifacts(seq int64, redactedID string) error {
	s.mu.Lock()
	var toRemove []string
	for path, art := range s.seedArtifacts {
		hitSeq := seq > 0 && (art.maxSeq == 0 || seq <= art.maxSeq)
		_, hitID := art.eventIDs[redactedID]
		if hitSeq || (redactedID != "" && hitID) {
			toRemove = append(toRemove, path)
		}
	}
	s.mu.Unlock()
	var errs []error
	for _, p := range toRemove {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		// P1-06: Only remove from tracked map AFTER disk eviction actually succeeded!
		s.mu.Lock()
		delete(s.seedArtifacts, p)
		s.mu.Unlock()
	}
	return errors.Join(errs...)
}

func (s *workroomTimelineSink) Chunk(_ context.Context, runID, turnID string, _ int64, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + turnID
	s.chunks[key] = append(s.chunks[key], text)
}

// ChunkWithMeta receives live token deltas along with server-owned incarnation & reset metadata (P2-03).
func (s *workroomTimelineSink) ChunkWithMeta(_ context.Context, runID, turnID string, _ int64, text string, incarnation int64, reset bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + turnID
	if reset || (incarnation > 0 && s.chunkIncs[key] > 0 && incarnation > s.chunkIncs[key]) {
		s.chunks[key] = nil
	}
	if incarnation > 0 {
		s.chunkIncs[key] = incarnation
	}
	s.chunks[key] = append(s.chunks[key], text)
}

// InvalidateTurnChunks implements `workroom.InvalidatedChunkSink` so late/invalidated
// tentative chunks are immediately purged from the live timeline buffer (P2-03).
func (s *workroomTimelineSink) InvalidateTurnChunks(_ context.Context, runID, turnID string, incarnation int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + turnID
	if incarnation > 0 && s.chunkIncs[key] > 0 && incarnation < s.chunkIncs[key] {
		return
	}
	delete(s.chunks, key)
	delete(s.chunkIncs, key)
}

// BufferedChunks returns a snapshot copy of currently buffered tentative chunks for `(runID, turnID)`.
func (s *workroomTimelineSink) BufferedChunks(runID, turnID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.chunks[runID+":"+turnID]...)
}

// OwnsLiveRun reports whether THIS process currently owns an active supervised session for runID (P1-01).
func (s *workroomTimelineSink) OwnsLiveRun(runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.consumers[runID]
	return ok && c != nil && !c.closed
}

func (s *workroomTimelineSink) TurnStarted(_ context.Context, runID, turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[runID+":"+turnID] = workroom.Turn{RunID: runID, TurnID: turnID}
}

// TurnEnded drops the settled turn and its tentative chunk buffer immediately.
func (s *workroomTimelineSink) TurnEnded(_ context.Context, runID, turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + turnID
	delete(s.active, key)
	delete(s.chunks, key)
	delete(s.chunkIncs, key)
}

func (s *workroomTimelineSink) ActiveTurns(_ context.Context, active []workroom.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = map[string]workroom.Turn{}
	for _, t := range active {
		s.active[t.RunID+":"+t.TurnID] = t
	}
	// P2-03: Prune tentative chunks & incarnation marks for any turn no longer present
	// in Control's authoritative active set (e.g. after silent NO_REPLY settlement)!
	for key := range s.chunks {
		if _, ok := s.active[key]; !ok {
			delete(s.chunks, key)
			delete(s.chunkIncs, key)
		}
	}
	for key := range s.chunkIncs {
		if _, ok := s.active[key]; !ok {
			delete(s.chunkIncs, key)
		}
	}
}

func (s *workroomTimelineSink) RegisterSessionControl(runID, turnID string, tree *proc.Tree) chan workroom.Command {
	return s.RegisterSessionControlWithSteer(runID, turnID, tree, nil)
}

// RegisterSessionControlWithSteer registers one live supervised process tree along with
// its real native steer delivery callback so `steer` only marks `applied` after the child
// actually drains and confirms it (P1-01, P1-03, P1-08).
func (s *workroomTimelineSink) RegisterSessionControlWithSteer(
	runID, turnID string,
	tree *proc.Tree,
	steerDeliver func(ctx context.Context, cmd workroom.Command) error,
) chan workroom.Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan workroom.Command, 16)
	s.consumers[runID] = &liveControlConsumer{
		turnID:           turnID,
		tree:             tree,
		ch:               ch,
		done:             make(chan struct{}),
		steerDeliver:     steerDeliver,
		pendingApprovals: map[string]chan string{},
		approvalAcks:     map[string]chan error{},
	}
	return ch
}

// RegisterPendingApproval registers an active native tool approval prompt keyed by exact
// Control `approval_request_id` UUID and returns `(decisionCh, ackCh)` (P1-08).
func (s *workroomTimelineSink) RegisterPendingApproval(runID, approvalRequestID string) (chan string, chan error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	consumer, ok := s.consumers[runID]
	if !ok || consumer == nil {
		return nil, nil, fmt.Errorf("no live supervised control consumer registered for run %s", runID)
	}
	decisionCh := make(chan string, 1)
	ackCh := make(chan error, 1)
	consumer.pendingApprovals[approvalRequestID] = decisionCh
	consumer.approvalAcks[approvalRequestID] = ackCh
	return decisionCh, ackCh, nil
}

// UnregisterPendingApproval removes a settled/expired pending approval prompt (P1-08).
func (s *workroomTimelineSink) UnregisterPendingApproval(runID, approvalRequestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.consumers[runID]; ok {
		delete(c.pendingApprovals, approvalRequestID)
		delete(c.approvalAcks, approvalRequestID)
	}
}

func (s *workroomTimelineSink) UnregisterSessionControl(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.consumers[runID]; ok {
		if !c.closed {
			c.closed = true
			close(c.done)
		}
		for id, ackCh := range c.approvalAcks {
			select {
			case ackCh <- errors.New("session ended before approval prompt answered"):
			default:
			}
			delete(c.approvalAcks, id)
		}
		delete(s.consumers, runID)
	}
}

// DeliverCommand routes supervisory commands (`abort`, `steer`, `approve_tool`) strictly
// to a registered live supervised consumer (P1-01, P1-03, P1-06, P1-08).
func (s *workroomTimelineSink) DeliverCommand(ctx context.Context, cmd workroom.Command) (string, error) {
	var payloadMap map[string]any
	if len(cmd.Payload) > 0 {
		_ = json.Unmarshal(cmd.Payload, &payloadMap)
	}

	s.mu.Lock()
	consumer, ok := s.consumers[cmd.RunID]
	if !ok || consumer == nil || consumer.closed {
		s.mu.Unlock()
		return "", fmt.Errorf("no live supervised control consumer registered for run %s", cmd.RunID)
	}
	turnID := consumer.turnID
	tree := consumer.tree
	steerDeliver := consumer.steerDeliver
	doneCh := consumer.done
	s.mu.Unlock()

	switch cmd.Kind {
	case "abort":
		if tree == nil {
			return "", fmt.Errorf("run %s has no supervised process tree to abort", cmd.RunID)
		}
		if err := tree.Stop(ctx, launchStopGrace); err != nil {
			return "", fmt.Errorf("terminate supervised process tree for run %s: %w", cmd.RunID, err)
		}
		s.mu.Lock()
		if !consumer.closed {
			select {
			case consumer.ch <- cmd:
			default:
			}
		}
		s.mu.Unlock()
		return turnID, nil

	case "approve_tool":
		if targetTurn, _ := payloadMap["target_turn_id"].(string); targetTurn != "" && targetTurn != turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, targetTurn, turnID)
		}
		if pTurnID, _ := payloadMap["turn_id"].(string); pTurnID != "" && pTurnID != turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, pTurnID, turnID)
		}
		approvalID, _ := payloadMap["approval_request_id"].(string)
		decision, _ := payloadMap["decision"].(string)
		if approvalID == "" || (decision != "approved" && decision != "rejected") {
			return "", fmt.Errorf("approve_tool command %s missing valid approval_request_id or decision", cmd.ID)
		}
		s.mu.Lock()
		if consumer.closed {
			s.mu.Unlock()
			return "", fmt.Errorf("session %s closed before approval %q delivered", cmd.RunID, approvalID)
		}
		decisionCh, hasPrompt := consumer.pendingApprovals[approvalID]
		ackCh := consumer.approvalAcks[approvalID]
		s.mu.Unlock()
		if !hasPrompt || decisionCh == nil || ackCh == nil {
			return "", fmt.Errorf("no active pending approval prompt %q on run %s", approvalID, cmd.RunID)
		}
		select {
		case decisionCh <- decision:
		case <-doneCh:
			return "", fmt.Errorf("session %s closed while delivering approval %q", cmd.RunID, approvalID)
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case ackErr := <-ackCh:
			if ackErr != nil {
				return "", fmt.Errorf("native approval prompt %q delivery failed: %w", approvalID, ackErr)
			}
			return turnID, nil
		case <-doneCh:
			return "", fmt.Errorf("session %s closed awaiting approval %q confirmation", cmd.RunID, approvalID)
		case <-ctx.Done():
			return "", ctx.Err()
		}

	case "steer":
		targetTurn, _ := payloadMap["target_turn_id"].(string)
		if targetTurn == "" {
			return "", fmt.Errorf("steer command %s missing target_turn_id", cmd.ID)
		}
		if targetTurn != turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, targetTurn, turnID)
		}
		if steerDeliver == nil {
			return "", fmt.Errorf("run %s has no live native steer consumer", cmd.RunID)
		}
		if err := steerDeliver(ctx, cmd); err != nil {
			return "", fmt.Errorf("native steer delivery on run %s turn %s failed: %w", cmd.RunID, turnID, err)
		}
		return turnID, nil

	default:
		return "", fmt.Errorf("unsupported command kind %q", cmd.Kind)
	}
}

// TailTurns returns the last N scrubbed non-quarantined room turns for switch fallback seeding (P2-05).
func (s *workroomTimelineSink) TailTurns(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := len(s.order) - 1; i >= 0 && len(out) < n; i-- {
		ev, ok := s.events[s.order[i]]
		if !ok || ev.Kind == "quarantined_tombstone" {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		if body, ok := p["body"].(string); ok && strings.TrimSpace(body) != "" {
			out = append(out, fmt.Sprintf("[seq %d %s] %s", ev.Seq, ev.Kind, body))
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
