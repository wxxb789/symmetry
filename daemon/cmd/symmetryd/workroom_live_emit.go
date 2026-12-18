package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

const (
	// liveEmitQueueCap bounds pending live-channel events so a stalled socket
	// never backpressures the child's stdout drain.
	liveEmitQueueCap = 64
	// liveEmitPushTimeout bounds one live frame publish.
	liveEmitPushTimeout = 250 * time.Millisecond
	// liveEmitCloseGrace bounds the final drain when a run completes.
	liveEmitCloseGrace = 500 * time.Millisecond
	// liveEmitWorkerExit bounds Close's wait for the worker after cancellation.
	liveEmitWorkerExit = 250 * time.Millisecond
)

// livePublish is the joined-transport surface the emitter publishes on;
// *workroom.Sender implements it.
type livePublish interface {
	TurnStarted(ctx context.Context, started gen.RunTurnStarted) error
	RunChunk(ctx context.Context, chunk gen.RunChunk) error
	DiffUpdated(ctx context.Context, projection gen.DiffProjectionRequest) error
}

type liveEmitKind uint8

const (
	liveEmitTurnStarted liveEmitKind = iota
	liveEmitChunk
	liveEmitDiff
)

type liveEmit struct {
	kind       liveEmitKind
	runID      string
	turnID     string
	text       string
	projection gen.DiffProjectionRequest
}

// liveWorkroomEmitter publishes Goal 0027's typed live channel events. Each
// producer call only enqueues onto a bounded channel drained by one background
// goroutine, so a not-yet-joined relay or a stalled socket drops frames instead
// of blocking the child's stdout drain or failing a turn. Control's durable room
// state remains the only business truth.
type liveWorkroomEmitter struct {
	resolve      func() (livePublish, error)
	claimID      string
	generation   int64
	runtimeEpoch int64

	queue  chan liveEmit
	quit   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	mu        sync.Mutex
	closed    bool
	// nextChunkSeq is owned by the single worker goroutine: a chunk sequence is
	// assigned immediately before publishing and advances only after Control
	// accepted the frame, so a failed or dropped publish never leaves a
	// permanent `chunk_seq_gap` for the rest of the turn.
	nextChunkSeq int64
}

// newLiveWorkroomEmitter wires the emitter to a joined workroom client.
func newLiveWorkroomEmitter(client *workroom.Client, claimID string, generation, runtimeEpoch int64) *liveWorkroomEmitter {
	if client == nil {
		return nil
	}
	emitter := newLiveEmitter(func() (livePublish, error) {
		sender, err := client.Sender()
		if err != nil {
			return nil, err
		}
		return sender, nil
	})
	emitter.claimID = claimID
	emitter.generation = generation
	emitter.runtimeEpoch = runtimeEpoch
	return emitter
}

func newLiveEmitter(resolve func() (livePublish, error)) *liveWorkroomEmitter {
	ctx, cancel := context.WithCancel(context.Background())
	emitter := &liveWorkroomEmitter{
		resolve: resolve,
		queue:   make(chan liveEmit, liveEmitQueueCap),
		quit:    make(chan struct{}),
		done:    make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
	go emitter.run()
	return emitter
}

// TurnStarted enqueues `run:turn_started`.
func (emitter *liveWorkroomEmitter) TurnStarted(runID, turnID string) {
	if emitter == nil {
		return
	}
	emitter.enqueue(liveEmit{kind: liveEmitTurnStarted, runID: runID, turnID: turnID})
}

// Chunk enqueues one scrubbed `run:chunk` delta. The worker assigns `chunk_seq`
// at publish time and advances it only when Control accepts the frame, so
// delivered sequences stay contiguous even while frames are dropped under
// backpressure or a publish fails.
func (emitter *liveWorkroomEmitter) Chunk(runID, turnID, text string) {
	if emitter == nil || text == "" {
		return
	}
	emitter.enqueue(liveEmit{kind: liveEmitChunk, runID: runID, turnID: turnID, text: text})
}

// DiffUpdated enqueues one scrubbed `run:diff_update` projection.
func (emitter *liveWorkroomEmitter) DiffUpdated(projection gen.DiffProjectionRequest) {
	if emitter == nil {
		return
	}
	emitter.enqueue(liveEmit{kind: liveEmitDiff, projection: projection})
}

// Close stops accepting events, drains what was already accepted for at most
// grace, then cancels in-flight publishes and waits a bounded time for the
// worker to exit. It is idempotent and never blocks longer than
// grace + liveEmitWorkerExit.
func (emitter *liveWorkroomEmitter) Close(grace time.Duration) {
	if emitter == nil {
		return
	}
	emitter.closeOnce.Do(func() {
		emitter.mu.Lock()
		emitter.closed = true
		close(emitter.queue)
		emitter.mu.Unlock()

		if grace <= 0 {
			grace = liveEmitCloseGrace
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-emitter.done:
			return
		case <-timer.C:
		}
		close(emitter.quit)
		emitter.cancel()
		select {
		case <-emitter.done:
		case <-time.After(liveEmitWorkerExit):
		}
	})
}

func (emitter *liveWorkroomEmitter) enqueue(event liveEmit) {
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	_ = emitter.enqueueLocked(event)
}

// enqueueLocked drops instead of blocking when the queue is full or closed.
// Callers hold emitter.mu, which also guards close(queue).
func (emitter *liveWorkroomEmitter) enqueueLocked(event liveEmit) bool {
	if emitter.closed {
		return false
	}
	select {
	case emitter.queue <- event:
		return true
	default:
		return false
	}
}

func (emitter *liveWorkroomEmitter) run() {
	defer close(emitter.done)
	for {
		select {
		case event, ok := <-emitter.queue:
			if !ok {
				return
			}
			emitter.publish(event)
		case <-emitter.quit:
			return
		}
	}
}

func (emitter *liveWorkroomEmitter) publish(event liveEmit) {
	target, err := emitter.resolve()
	if err != nil || target == nil {
		return
	}
	ctx, cancel := context.WithTimeout(emitter.ctx, liveEmitPushTimeout)
	defer cancel()
	switch event.kind {
	case liveEmitTurnStarted:
		_ = target.TurnStarted(ctx, gen.RunTurnStarted{
			ClaimId:      emitter.claimID,
			Generation:   emitter.generation,
			RuntimeEpoch: emitter.runtimeEpoch,
			RunId:        event.runID,
			TurnId:       event.turnID,
		})
	case liveEmitChunk:
		seq := emitter.nextChunkSeq + 1
		pushErr := target.RunChunk(ctx, gen.RunChunk{
			ClaimId:      emitter.claimID,
			Generation:   emitter.generation,
			RuntimeEpoch: emitter.runtimeEpoch,
			RunId:        event.runID,
			TurnId:       event.turnID,
			ChunkSeq:     seq,
			Text:         event.text,
		})
		if pushErr == nil {
			emitter.nextChunkSeq = seq
			return
		}
		// Control may have accepted the frame even though its reply was lost to a
		// timeout or disconnect. Adopt Control's watermark so the next chunk
		// continues contiguously instead of replaying a sequence it already passed.
		var gap *workroom.ChunkSeqGapError
		if errors.As(pushErr, &gap) && gap.Expected > seq {
			emitter.nextChunkSeq = gap.Expected - 1
		}
	case liveEmitDiff:
		_ = target.DiffUpdated(ctx, event.projection)
	}
}
