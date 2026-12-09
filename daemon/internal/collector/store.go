package collector

import (
	"context"
	"maps"
	"sync"
)

// OutboxStage is the durable pre-send state of one source: the proposed cursor
// plus the exact encoded batches. Staging it before the first send makes an
// ACK-loss replay byte-identical even when the native source changed since.
type OutboxStage struct {
	SourceID string         `json:"source_id"`
	Revision uint64         `json:"revision"`
	Cursor   SourceCursor   `json:"cursor"`
	Batches  []EncodedBatch `json:"batches"`
	Acked    int            `json:"acked"`
}

// CursorStore is the single-writer durable cursor persistence interface. Save
// is a compare-and-swap on the revision so a stale pass cannot commit over a
// newer one; staging the outbox and the proposed cursor must be atomic.
type CursorStore interface {
	Load(ctx context.Context, sourceID string) (SourceCursor, bool, error)
	Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64) error
	LoadOutbox(ctx context.Context, sourceID string) (OutboxStage, bool, error)
	SaveOutbox(ctx context.Context, stage OutboxStage) error
	ClearOutbox(ctx context.Context, sourceID string) error
}

// Uploader accepts compressed ingest batches and returns nil only after the
// batch is durably acknowledged.
type Uploader interface {
	Upload(ctx context.Context, batch EncodedBatch) error
}

type MemoryCursorStore struct {
	mu      sync.Mutex
	cursors map[string]SourceCursor
	outbox  map[string]OutboxStage
}

func NewMemoryCursorStore() *MemoryCursorStore {
	return &MemoryCursorStore{
		cursors: make(map[string]SourceCursor),
		outbox:  make(map[string]OutboxStage),
	}
}

func (s *MemoryCursorStore) Load(_ context.Context, sourceID string) (SourceCursor, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor, ok := s.cursors[sourceID]
	if !ok {
		return SourceCursor{}, false, nil
	}
	cursor.RowDigests = maps.Clone(cursor.RowDigests)
	return cursor, true, nil
}

func (s *MemoryCursorStore) Save(_ context.Context, cursor SourceCursor, expectedRevision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.cursors[cursor.SourceID]
	if expectedRevision == 0 {
		if ok && current.Revision != 0 {
			return ErrCursorConflict
		}
	} else if !ok || current.Revision != expectedRevision {
		return ErrCursorConflict
	}
	cursor.Revision = expectedRevision + 1
	cursor.RowDigests = maps.Clone(cursor.RowDigests)
	s.cursors[cursor.SourceID] = cursor
	return nil
}

func (s *MemoryCursorStore) LoadOutbox(_ context.Context, sourceID string) (OutboxStage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok {
		return OutboxStage{}, false, nil
	}
	stage.Batches = append([]EncodedBatch(nil), stage.Batches...)
	stage.Cursor.RowDigests = maps.Clone(stage.Cursor.RowDigests)
	return stage, true, nil
}

func (s *MemoryCursorStore) SaveOutbox(_ context.Context, stage OutboxStage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage.Batches = append([]EncodedBatch(nil), stage.Batches...)
	stage.Cursor.RowDigests = maps.Clone(stage.Cursor.RowDigests)
	s.outbox[stage.SourceID] = stage
	return nil
}

func (s *MemoryCursorStore) ClearOutbox(_ context.Context, sourceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.outbox, sourceID)
	return nil
}
