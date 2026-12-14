package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrQuarantinedRecord reports that one poisoned native draft was skipped and
// its watermark advanced so a single bad record can never deadlock a session.
var ErrQuarantinedRecord = errors.New("collector: record quarantined")

// QuarantineRequest is the plaintext-free archive quarantine evidence emitted
// for one scrubbed record that could not be reported. It mirrors the closed
// archive-quarantine-request `turns` variant; the session UUID is a stable
// digest of the native harness identity because Control assigns the durable
// session UUID at ingest.
type QuarantineRequest struct {
	SchemaVersion   string                 `json:"schema_version"`
	Reason          string                 `json:"reason,omitempty"`
	CredentialNames []string               `json:"credential_names,omitempty"`
	Turns           []QuarantineTurnTarget `json:"turns"`
}

// QuarantineTurnTarget identifies one quarantined turn coordinate.
type QuarantineTurnTarget struct {
	SessionID      string `json:"session_id"`
	IncarnationSeq int    `json:"incarnation_seq,omitempty"`
	TurnSeq        int    `json:"turn_seq"`
}

// ArchiveQuarantineRequestSchemaVersion is the closed wire schema version of a
// quarantine request.
const ArchiveQuarantineRequestSchemaVersion = "symmetry.v2.archive_quarantine_request"

const quarantineReasonBytes = 512

// newQuarantineRequest builds one plaintext-free receipt for a quarantined
// draft. The draft's content, payload, paths, and native entry id never appear.
func newQuarantineRequest(ref SourceRef, draft TurnDraft, incarnation, turnSeq int, reason string) QuarantineRequest {
	if len(reason) > quarantineReasonBytes {
		reason = reason[:quarantineReasonBytes]
	}
	return QuarantineRequest{
		SchemaVersion: ArchiveQuarantineRequestSchemaVersion,
		Reason:        reason,
		Turns: []QuarantineTurnTarget{{
			SessionID:      quarantineSessionID(ref.Kind, ref.NativeSessionID),
			IncarnationSeq: incarnation,
			TurnSeq:        turnSeq,
		}},
	}
}

// quarantineSessionID derives a stable UUID-shaped key from the native source
// identity so the receipt stays closed-schema while carrying no plaintext.
func quarantineSessionID(kind, nativeSessionID string) string {
	sum := sha256.Sum256([]byte("quarantine-session\x00" + kind + "\x00" + nativeSessionID))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(sum[:16])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

// quarantineError is the typed diagnostic reported through Engine OnError.
func quarantineError(request QuarantineRequest) error {
	if len(request.Turns) == 0 {
		return fmt.Errorf("%w: %s", ErrQuarantinedRecord, request.Reason)
	}
	return fmt.Errorf("%w: session %s turn %d: %s", ErrQuarantinedRecord,
		request.Turns[0].SessionID, request.Turns[0].TurnSeq, request.Reason)
}
