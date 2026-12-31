package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

type publishFunc func(ctx context.Context, chunk gen.RunChunk) error

func (publish publishFunc) RunChunk(ctx context.Context, chunk gen.RunChunk) error {
	return publish(ctx, chunk)
}

func TestLiveChunksNeverBlockTheChildOnAStalledTransport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		published := 0
		emitter := newLiveEmitter(func() (livePublish, error) {
			return publishFunc(func(ctx context.Context, _ gen.RunChunk) error {
				published++
				<-ctx.Done()
				return ctx.Err()
			}), nil
		})
		// Would deadlock the bubble if intake could block.
		for range 10 * liveEmitQueueCap {
			emitter.Chunk("run", "turn", "x")
		}
		emitter.Close(liveEmitCloseGrace)
		emitter.Chunk("run", "turn", "late")
		synctest.Wait()
		if published == 0 || published > liveEmitQueueCap+1 {
			t.Fatalf("published %d chunks", published)
		}
		select {
		case <-emitter.done:
		default:
			t.Fatal("worker survived Close")
		}
	})
}

func TestLiveChunkSequenceStaysGapFree(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outcomes := []error{
			nil,
			errors.New("socket down"),               // the sequence is reused
			&workroom.ChunkSeqGapError{Expected: 7}, // Control is ahead: adopt it
			nil,
			nil,
		}
		var sent []int64
		emitter := newLiveEmitter(func() (livePublish, error) {
			return publishFunc(func(_ context.Context, chunk gen.RunChunk) error {
				sent = append(sent, chunk.ChunkSeq)
				outcome := outcomes[0]
				outcomes = outcomes[1:]
				return outcome
			}), nil
		})
		for range 5 {
			emitter.Chunk("run", "turn", "x")
		}
		emitter.Close(liveEmitCloseGrace)
		if want := []int64{1, 2, 2, 7, 8}; !slices.Equal(sent, want) {
			t.Fatalf("chunk_seq = %v, want %v", sent, want)
		}
	})
}
