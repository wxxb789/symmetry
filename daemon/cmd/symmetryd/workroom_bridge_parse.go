package main

import (
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// tryHandleProviderStreamEvent parses native JSON event streams through the
// SELECTED trusted adapter, requiring provider-matching framing + correlated
// turn/session identity, classifying mutating and unknown tools daemon-side, and
// preserving agent-message reply content through the streaming scrubber so
// native JSON replies are NEVER silently dropped before `NO_REPLY` evaluation
// (P1-03, P1-11). Adapter framing knowledge lives in internal/harness; this
// state machine is CLI-agnostic.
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
	adapter := b.streamAdapter
	if adapter == nil {
		return false
	}
	event, recognized := adapter.ParseStreamEvent(raw)
	if !recognized {
		return false
	}
	switch event.Kind {
	case harness.StreamEventNone:
	case harness.StreamEventSessionStarted:
		b.handleSessionStarted(event)
	case harness.StreamEventTurnStarted:
		b.handleTurnStarted(event)
	case harness.StreamEventItem:
		b.handleTurnItem(event)
	case harness.StreamEventTurnFailed:
		b.handleTurnFailed(event)
	case harness.StreamEventTurnCompleted:
		b.handleTurnCompleted(event)
	case harness.StreamEventResult:
		b.handleResult(event)
	}
	return true
}

// handleSessionStarted binds the native session (and, when the adapter says so,
// the open turn window) behind a strictly validated provider session id.
func (b *supervisedTurnBridge) handleSessionStarted(event harness.StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter {
		return
	}
	// P1-11 & P1-R10-01: Require a strictly validated provider session id before
	// binding the native session and setting adapterIdentified!
	if !isValidObservedNativeSessionID(event.SessionID) || b.observedSessionID != "" {
		return
	}
	if b.seedAttestationMismatchLocked(event) {
		return
	}
	b.observedSessionID = event.SessionID
	b.adapterIdentified = true
	if event.OpenTurn {
		b.streamStarted = true
		b.consumeSeedLocked()
	}
}

// handleTurnStarted opens the native turn window for an already bound session.
// P1-03 & P1-11: a bare turn start with no proven session stays unverified, and
// the daemon itself delivered the canonical seed bytes on the native route.
func (b *supervisedTurnBridge) handleTurnStarted(event harness.StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.adapterIdentified || b.observedSessionID == "" {
		return
	}
	if event.SessionID != "" && event.SessionID != b.observedSessionID {
		return
	}
	if b.seedAttestationMismatchLocked(event) {
		return
	}
	b.streamStarted = true
	b.consumeSeedLocked()
}

// handleTurnItem records tool evidence and assistant text from one open-turn item.
func (b *supervisedTurnBridge) handleTurnItem(event harness.StreamEvent) {
	b.mu.Lock()
	emit := false
	if b.trustedProvider && b.knownAdapter && b.streamStarted && !b.streamCompleted && !b.streamFailed {
		if event.SessionRequired && event.SessionID == "" {
			// P1-11: an in-window tool-bearing frame with no session correlation is
			// uncorrelatable and MUST invalidate completeness, never pass as clean.
			if len(event.ToolNames) > 0 || event.UnknownToolEffect || event.ToolUse {
				b.unknownToolEffect = true
				b.streamFailed = true
				b.streamCompleted = false
			}
		} else if event.SessionID == "" || event.SessionID == b.observedSessionID {
			if event.UnknownToolEffect {
				b.unknownToolEffect = true
			}
			b.recordMutatingToolsLocked(event.ToolNames)
			if event.ReplyText != "" {
				b.assistantTextEmitted = true
				emit = true
			}
		}
	}
	b.mu.Unlock()
	if emit {
		_, _ = b.scrubWriter.Write([]byte(event.ReplyText + "\n"))
	}
}

// handleTurnFailed marks the observed stream failed inside the open window.
func (b *supervisedTurnBridge) handleTurnFailed(event harness.StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.trustedProvider || !b.knownAdapter || !b.streamStarted {
		return
	}
	if event.SessionID == "" || event.SessionID == b.observedSessionID {
		b.streamFailed = true
		b.streamCompleted = false
	}
}

// handleTurnCompleted marks the observed stream complete only on a correlated
// turn end that carries the provider's usage object (P1-11).
func (b *supervisedTurnBridge) handleTurnCompleted(event harness.StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !event.HasUsage {
		return
	}
	if !b.trustedProvider || !b.knownAdapter || !b.streamStarted || !b.adapterIdentified || b.streamFailed {
		return
	}
	if b.observedSessionID == "" {
		return
	}
	if event.SessionID != "" && event.SessionID != b.observedSessionID {
		return
	}
	b.streamCompleted = true
}

// handleResult applies a terminal result frame: only an explicit success against
// the bound session completes the stream (P1-11), and its text is emitted solely
// when no assistant text was already observed.
func (b *supervisedTurnBridge) handleResult(event harness.StreamEvent) {
	b.mu.Lock()
	emit := false
	if b.trustedProvider && b.knownAdapter && b.streamStarted && b.adapterIdentified &&
		b.observedSessionID != "" && event.SessionID != "" && event.SessionID == b.observedSessionID {
		if !event.Succeeded {
			b.streamFailed = true
			b.streamCompleted = false
		} else if !b.streamFailed {
			b.streamCompleted = true
			if !b.assistantTextEmitted && event.ReplyText != "" {
				emit = true
			}
		}
	}
	b.mu.Unlock()
	if emit {
		_, _ = b.scrubWriter.Write([]byte(event.ReplyText + "\n"))
	}
}

// seedAttestationMismatchLocked reports whether an optional frame attestation
// contradicts the seed digest the daemon bound to this turn.
func (b *supervisedTurnBridge) seedAttestationMismatchLocked(event harness.StreamEvent) bool {
	if !event.HasSeedSHA256 {
		return false
	}
	return b.seedSHA256 == "" || !strings.EqualFold(event.SeedSHA256, b.seedSHA256)
}

// consumeSeedLocked records verified native seed consumption for this turn.
func (b *supervisedTurnBridge) consumeSeedLocked() {
	if b.nativeSeedBound && b.seedSHA256 != "" {
		b.markSeedConsumedLocked()
	}
}

// recordMutatingToolsLocked scrubs and records daemon-observed tool identities.
func (b *supervisedTurnBridge) recordMutatingToolsLocked(names []string) {
	for _, toolName := range names {
		toolName = strings.TrimSpace(toolName)
		if toolName == "" {
			continue
		}
		if b.rt != nil {
			if cleaned, err := b.rt.scrubText([]byte(toolName)); err == nil {
				toolName = strings.TrimSpace(string(cleaned))
			}
		}
		if toolName != "" {
			b.mutatingTools = append(b.mutatingTools, toolName)
		}
	}
}
