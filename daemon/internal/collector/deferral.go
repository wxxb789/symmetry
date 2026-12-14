package collector

import "encoding/json"

// cloneDeferred deep-copies one engine-owned deferred queue so per-draft
// checkpoint snapshots never alias live queue mutations.
func cloneDeferred(queue []DeferredSegment) []DeferredSegment {
	if len(queue) == 0 {
		return nil
	}
	cloned := make([]DeferredSegment, len(queue))
	for i, segment := range queue {
		cloned[i] = segment
		if len(segment.Payload) > 0 {
			cloned[i].Payload = append(json.RawMessage(nil), segment.Payload...)
		}
	}
	return cloned
}

func deferredSize(queue []DeferredSegment) int {
	total := 0
	for _, segment := range queue {
		total += len(segment.Key) + len(segment.Group) + len(segment.Payload) + 64
	}
	return total
}

func deferredEquals(a, b []DeferredSegment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Group != b[i].Group ||
			a[i].Offset != b[i].Offset || a[i].EndOffset != b[i].EndOffset ||
			a[i].SHA256 != b[i].SHA256 || string(a[i].Payload) != string(b[i].Payload) {
			return false
		}
	}
	return true
}

func deferredHasKey(queue []DeferredSegment, key string) bool {
	for _, segment := range queue {
		if segment.Key == key {
			return true
		}
	}
	return false
}

func deferredCountGroup(queue []DeferredSegment, group string) int {
	count := 0
	for _, segment := range queue {
		if segment.Group == group {
			count++
		}
	}
	return count
}

// deferredView is the live read-only projection handed to decoders.
type deferredView struct {
	queue *[]DeferredSegment
}

func (v deferredView) Total() int { return len(*v.queue) }

func (v deferredView) Count(group string) int { return deferredCountGroup(*v.queue, group) }

func (v deferredView) Has(key string) bool { return deferredHasKey(*v.queue, key) }

// removeDeferredKeys drops the first queued segment for each key.
func removeDeferredKeys(queue []DeferredSegment, keys []string) []DeferredSegment {
	if len(queue) == 0 || len(keys) == 0 {
		return queue
	}
	drop := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key != "" {
			drop[key] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return queue
	}
	retained := queue[:0]
	for _, segment := range queue {
		if _, ok := drop[segment.Key]; ok {
			delete(drop, segment.Key)
			continue
		}
		retained = append(retained, segment)
	}
	return retained
}

// nextFlushCandidate returns the first queued segment selected by req.
func nextFlushCandidate(queue []DeferredSegment, req FlushRequest) (DeferredSegment, bool) {
	for _, segment := range queue {
		if segmentMatchesFlush(segment, req) {
			return segment, true
		}
	}
	return DeferredSegment{}, false
}

func segmentMatchesFlush(segment DeferredSegment, req FlushRequest) bool {
	return req.All || segment.Group != req.Group
}

// removeDeferredIdentity drops the exact queued segment identified by id.
func removeDeferredIdentity(queue []DeferredSegment, id deferredIdentity) []DeferredSegment {
	for i, segment := range queue {
		if deferredIdentityOf(segment) == id {
			return append(queue[:i], queue[i+1:]...)
		}
	}
	return queue
}

// appendDeferred adds engine-stamped segments within the durable bounds.
func appendDeferred(queue []DeferredSegment, segments []DeferredSegment) ([]DeferredSegment, error) {
	for _, segment := range segments {
		if segment.Key == "" || segment.SHA256 == "" {
			return nil, ErrDeferredBudgetExceeded
		}
		queue = append(queue, segment)
		if len(queue) > maxDeferredSegments || deferredSize(queue) > maxDeferredBytes {
			return nil, ErrDeferredBudgetExceeded
		}
	}
	return queue, nil
}

// reconcileDeferredSnapshots removes emitted carried segments from every
// recorded draft's deferred checkpoint snapshot by exact native provenance so
// partial-ACK resumption cannot replay them or drop a later same-key segment.
func reconcileDeferredSnapshots(marks []turnSourceMark, ids map[deferredIdentity]struct{}) {
	if len(ids) == 0 {
		return
	}
	for i := range marks {
		if len(marks[i].deferredQueue) == 0 {
			continue
		}
		retained := marks[i].deferredQueue[:0]
		for _, segment := range marks[i].deferredQueue {
			if _, emitted := ids[deferredIdentityOf(segment)]; emitted {
				continue
			}
			retained = append(retained, segment)
		}
		marks[i].deferredQueue = retained
	}
}

// deferredIdentity binds a queue entry's decoder key to its exact native record
// provenance so a later entry with the same pairing key is never mistaken for a
// carried-over entry from an earlier scan.
type deferredIdentity struct {
	Key    string
	Offset int64
	SHA256 string
}

func deferredIdentities(queue []DeferredSegment) map[deferredIdentity]struct{} {
	if len(queue) == 0 {
		return nil
	}
	out := make(map[deferredIdentity]struct{}, len(queue))
	for _, segment := range queue {
		out[deferredIdentityOf(segment)] = struct{}{}
	}
	return out
}

func deferredIdentityOf(segment DeferredSegment) deferredIdentity {
	return deferredIdentity{Key: segment.Key, Offset: segment.Offset, SHA256: segment.SHA256}
}
