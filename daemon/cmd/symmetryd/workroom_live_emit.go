package main

import (
	"context"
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
	seq        int64
	projection gen.DiffProjectionRequest
}

// liveWorkroomEmitter publishes Goal 0027's typed live channel events. Each
// producer call only enqueues onto a bounded channel drained by one background
// goroutine, so a not-yet-joined relay or a stalled socket drops frames instead
// of blocking the child's stdout drain or failing a turn. Control's durable room
// state remains the only business truth.
type liveWorkroomEmitter struct {
	resolve func() (livePublish, error)

	queue  chan liveEmit
	quit   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	mu        sync.Mutex
	seq       int64
	closed    bool
}

// newLiveWorkroomEmitter wires the emitter to a joined workroom client.
func newLiveWorkroomEmitter(client *workroom.Client) *liveWorkroomEmitter {
	if client == nil {
		return nil
	}
	return newLiveEmitter(func() (livePublish, error) {
		sender, err := client.Sender()
		if err != nil {
			return nil, err
		}
		return sender, nil
	})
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

// Chunk enqueues one scrubbed `run:chunk` delta. `chunk_seq` advances only for
// chunks the queue accepted, so delivered sequences stay strictly increasing
// and gap-free even while frames are dropped under backpressure.
func (emitter *liveWorkroomEmitter) Chunk(runID, turnID, text string) {
	if emitter == nil || text == "" {
		return
	}
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	event := liveEmit{kind: liveEmitChunk, runID: runID, turnID: turnID, text: text, seq: emitter.seq + 1}
	if emitter.enqueueLocked(event) {
		emitter.seq = event.seq
	}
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
		_ = target.TurnStarted(ctx, gen.RunTurnStarted{RunId: event.runID, TurnId: event.turnID})
	case liveEmitChunk:
		_ = target.RunChunk(ctx, gen.RunChunk{RunId: event.runID, TurnId: event.turnID, ChunkSeq: event.seq, Text: event.text})
	case liveEmitDiff:
		_ = target.DiffUpdated(ctx, event.projection)
	}
}
