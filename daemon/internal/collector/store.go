package collector

import (
	"context"
	"maps"
	"sync"
)

// CursorStore is the single-writer durable cursor seam; Goal 0011's SQLite
// store plugs in here.
type CursorStore interface {
	Load(ctx context.Context, sourceID string) (SourceCursor, bool, error)
	Save(ctx context.Context, cursor SourceCursor) error
}

// Uploader accepts compressed ingest batches and returns nil only after the
// batch is durably acknowledged.
type Uploader interface {
	Upload(ctx context.Context, batch EncodedBatch) error
}

type MemoryCursorStore struct {
	mu      sync.Mutex
	cursors map[string]SourceCursor
}

func NewMemoryCursorStore() *MemoryCursorStore {
	return &MemoryCursorStore{cursors: make(map[string]SourceCursor)}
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

func (s *MemoryCursorStore) Save(_ context.Context, cursor SourceCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor.RowDigests = maps.Clone(cursor.RowDigests)
	s.cursors[cursor.SourceID] = cursor
	return nil
}
