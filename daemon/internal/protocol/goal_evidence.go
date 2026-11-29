package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// EvidenceKind identifies the normalized source of one receipt.
type EvidenceKind string

const (
	EvidenceCheck       EvidenceKind = "check"
	EvidenceArtifact    EvidenceKind = "artifact"
	EvidenceReview      EvidenceKind = "review"
	EvidenceObservation EvidenceKind = "observation"
)

// EvidenceVerdict is intentionally separate from TaskResultKind. Unknown and
// not_applicable are explicit outcomes, not omitted values.
type EvidenceVerdict string

const (
	EvidencePassed        EvidenceVerdict = "passed"
	EvidenceFailed        EvidenceVerdict = "failed"
	EvidenceUnknown       EvidenceVerdict = "unknown"
	EvidenceNotApplicable EvidenceVerdict = "not_applicable"
)

// SourceRef identifies the authenticated source of an evidence receipt.
type SourceRef struct {
	Kind             EvidenceKind `json:"kind"`
	Ref              string       `json:"ref"`
	ValidatorProfile *string      `json:"validator_profile,omitempty"`
	SubjectHash      *string      `json:"subject_hash,omitempty"`
	ResourceID       *string      `json:"resource_id,omitempty"`
	Commit           *string      `json:"commit,omitempty"`
	Path             *string      `json:"path,omitempty"`
	ReviewTaskID     *string      `json:"review_task_id,omitempty"`
	ExternalRef      *string      `json:"external_ref,omitempty"`
	present          map[string]json.RawMessage
}

func (source SourceRef) Validate() error {
	switch source.Kind {
	case EvidenceCheck, EvidenceArtifact, EvidenceReview, EvidenceObservation:
	default:
		return fmt.Errorf("source_ref.kind %q is invalid", source.Kind)
	}
	if err := validateShortIdentifier(source.Ref, "source_ref.ref"); err != nil {
		return err
	}
	if source.ResourceID != nil {
		if err := validateUUID(*source.ResourceID, "source_ref.resource_id"); err != nil {
			return err
		}
	}
	if source.hasNullField("resource_id") || source.hasNullField("commit") {
		return fmt.Errorf("source_ref optional identity fields must be strings when present")
	}
	if source.Commit != nil {
		if err := validateGitObjectID(*source.Commit); err != nil {
			return fmt.Errorf("source_ref.commit: %w", err)
		}
	}
	if source.ValidatorProfile != nil {
		if err := validateShortIdentifier(*source.ValidatorProfile, "source_ref.validator_profile"); err != nil {
			return err
		}
	}
	if source.SubjectHash != nil {
		if err := validateSHA256(*source.SubjectHash, "source_ref.subject_hash"); err != nil {
			return err
		}
	}
	if source.Path != nil {
		if err := validateCommitPath(*source.Path); err != nil {
			return err
		}
	}
	if source.ReviewTaskID != nil {
		if err := validateUUID(*source.ReviewTaskID, "source_ref.review_task_id"); err != nil {
			return err
		}
	}
	if source.ExternalRef != nil {
		if err := validateLongText(*source.ExternalRef, "source_ref.external_ref"); err != nil {
			return err
		}
	}
	return nil
}

func (source *SourceRef) UnmarshalJSON(data []byte) error {
	var decoded sourceRefWire
	if err := decodeStrictObject(data, &decoded, "kind", "ref"); err != nil {
		return err
	}
	value := SourceRef(decoded)
	fields, err := objectFields(data)
	if err != nil {
		return err
	}
	value.present = fields
	if err := value.Validate(); err != nil {
		return err
	}
	*source = value
	return nil
}

type sourceRefWire SourceRef

func (source SourceRef) hasNullField(name string) bool {
	if _, present := source.present[name]; !present {
		return false
	}
	return string(bytes.TrimSpace(source.present[name])) == "null"
}

func (source SourceRef) hasField(name string) bool {
	_, present := source.present[name]
	return present
}

// OutputRef points at bounded inline output or a durable artifact reference.
type OutputRef struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

func (output OutputRef) Validate() error {
	if output.Kind != "inline" && output.Kind != "artifact" {
		return fmt.Errorf("output_ref.kind %q is invalid", output.Kind)
	}
	return validateLongText(output.Value, "output_ref.value")
}

func (output *OutputRef) UnmarshalJSON(data []byte) error {
	var decoded outputRefWire
	if err := decodeStrictObject(data, &decoded, "kind", "value"); err != nil {
		return err
	}
	value := OutputRef(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*output = value
	return nil
}

type outputRefWire OutputRef

// ReviewFinding is one bounded independent-review finding.
type ReviewFinding struct {
	Severity string  `json:"severity"`
	Code     *string `json:"code,omitempty"`
	Summary  string  `json:"summary"`
	Detail   *string `json:"detail,omitempty"`
	present  map[string]json.RawMessage
}

func (finding ReviewFinding) Validate() error {
	switch finding.Severity {
	case "info", "low", "medium", "high", "critical":
	default:
		return fmt.Errorf("review finding severity %q is invalid", finding.Severity)
	}
	if err := validateLongText(finding.Summary, "review finding summary"); err != nil {
		return err
	}
	if finding.Code != nil {
		if err := validateShortIdentifier(*finding.Code, "review finding code"); err != nil {
			return err
		}
	}
	if finding.hasNullField("code") || finding.hasNullField("detail") {
		return fmt.Errorf("review finding optional fields must be strings when present")
	}
	if finding.Detail != nil {
		if err := validateLongText(*finding.Detail, "review finding detail"); err != nil {
			return err
		}
	}
	return nil
}

func (finding *ReviewFinding) UnmarshalJSON(data []byte) error {
	var decoded reviewFindingWire
	if err := decodeStrictObject(data, &decoded, "severity", "summary"); err != nil {
		return err
	}
	value := ReviewFinding(decoded)
	fields, err := objectFields(data)
	if err != nil {
		return err
	}
	value.present = fields
	if err := value.Validate(); err != nil {
		return err
	}
	*finding = value
	return nil
}

type reviewFindingWire ReviewFinding

func (finding ReviewFinding) hasNullField(name string) bool {
	value, present := finding.present[name]
	return present && string(bytes.TrimSpace(value)) == "null"
}

// Receipt contains the union of the four schema-defined evidence receipt
// shapes. Evidence.Validate checks only the fields allowed for its kind.
type Receipt struct {
	PredicateID       *string          `json:"predicate_id,omitempty"`
	Subject           *Subject         `json:"subject,omitempty"`
	ProfileDigest     *string          `json:"profile_digest,omitempty"`
	CommandArgvDigest *string          `json:"command_argv_digest,omitempty"`
	ExitCode          *int64           `json:"exit_code,omitempty"`
	SubjectHash       *string          `json:"subject_hash,omitempty"`
	StartedAt         *string          `json:"started_at,omitempty"`
	FinishedAt        *string          `json:"finished_at,omitempty"`
	OutputRef         *OutputRef       `json:"output_ref,omitempty"`
	ResourceID        *string          `json:"resource_id,omitempty"`
	Commit            *string          `json:"commit,omitempty"`
	Path              *string          `json:"path,omitempty"`
	ContentDigest     *string          `json:"content_digest,omitempty"`
	ReviewTaskID      *string          `json:"review_task_id,omitempty"`
	Findings          []ReviewFinding  `json:"findings,omitempty"`
	Verdict           *EvidenceVerdict `json:"verdict,omitempty"`
	ExternalRef       *string          `json:"external_ref,omitempty"`
	ObservedAt        *string          `json:"observed_at,omitempty"`
	Note              *string          `json:"note,omitempty"`
	present           map[string]json.RawMessage
}

func (receipt *Receipt) UnmarshalJSON(data []byte) error {
	var decoded receiptWire
	if err := decodeStrictObject(data, &decoded); err != nil {
		return err
	}
	value := Receipt(decoded)
	fields, err := objectFields(data)
	if err != nil {
		return err
	}
	value.present = fields
	*receipt = value
	return nil
}

type receiptWire Receipt

func (receipt Receipt) validateForKind(kind EvidenceKind) error {
	allowed := map[EvidenceKind]map[string]struct{}{
		EvidenceCheck: {
			"predicate_id": {}, "subject": {}, "subject_hash": {},
			"profile_digest": {}, "command_argv_digest": {}, "exit_code": {},
			"started_at": {}, "finished_at": {}, "output_ref": {},
		},
		EvidenceArtifact: {
			"predicate_id": {}, "subject": {}, "subject_hash": {},
			"resource_id": {}, "commit": {}, "path": {}, "content_digest": {},
		},
		EvidenceReview: {
			"predicate_id": {}, "subject": {}, "subject_hash": {},
			"review_task_id": {}, "findings": {}, "verdict": {},
		},
		EvidenceObservation: {
			"predicate_id": {}, "subject": {}, "subject_hash": {},
			"external_ref": {}, "observed_at": {}, "note": {},
		},
	}
	for field := range receipt.present {
		if _, known := allowed[kind][field]; !known {
			return fmt.Errorf("payload field %q is not allowed for kind %q", field, kind)
		}
	}
	if receipt.PredicateID == nil {
		return fmt.Errorf("payload.predicate_id is required")
	}
	if err := validateShortIdentifier(*receipt.PredicateID, "payload.predicate_id"); err != nil {
		return err
	}
	if receipt.Subject == nil || receipt.SubjectHash == nil {
		return fmt.Errorf("payload subject and subject_hash are required")
	}
	if err := receipt.Subject.Validate(); err != nil {
		return fmt.Errorf("payload.subject: %w", err)
	}
	if err := validateSHA256(*receipt.SubjectHash, "payload.subject_hash"); err != nil {
		return err
	}
	switch kind {
	case EvidenceCheck:
		if receipt.ProfileDigest == nil || receipt.CommandArgvDigest == nil || receipt.ExitCode == nil || receipt.StartedAt == nil || receipt.FinishedAt == nil || receipt.OutputRef == nil {
			return fmt.Errorf("check payload is missing a required field")
		}
		if err := validateSHA256(*receipt.ProfileDigest, "payload.profile_digest"); err != nil {
			return err
		}
		if err := validateSHA256(*receipt.CommandArgvDigest, "payload.command_argv_digest"); err != nil {
			return err
		}
		if *receipt.ExitCode < 0 || *receipt.ExitCode > 255 {
			return fmt.Errorf("payload.exit_code must be between 0 and 255")
		}
		if err := validateUTCTimestamp(*receipt.StartedAt, "payload.started_at"); err != nil {
			return err
		}
		if err := validateUTCTimestamp(*receipt.FinishedAt, "payload.finished_at"); err != nil {
			return err
		}
		return receipt.OutputRef.Validate()
	case EvidenceArtifact:
		if receipt.ResourceID == nil || receipt.Commit == nil || receipt.Path == nil || receipt.ContentDigest == nil {
			return fmt.Errorf("artifact payload is missing a required field")
		}
		if err := validateUUID(*receipt.ResourceID, "payload.resource_id"); err != nil {
			return err
		}
		if err := validateGitObjectID(*receipt.Commit); err != nil {
			return err
		}
		if err := validateCommitPath(*receipt.Path); err != nil {
			return err
		}
		return validateSHA256(*receipt.ContentDigest, "payload.content_digest")
	case EvidenceReview:
		if receipt.ReviewTaskID == nil || receipt.Verdict == nil || receipt.Findings == nil || !receipt.hasField("findings") {
			return fmt.Errorf("review payload is missing a required field")
		}
		if err := validateUUID(*receipt.ReviewTaskID, "payload.review_task_id"); err != nil {
			return err
		}
		if err := validateEvidenceVerdict(*receipt.Verdict, "payload.verdict"); err != nil {
			return err
		}
		if len(receipt.Findings) > 512 {
			return fmt.Errorf("payload.findings must contain at most 512 items")
		}
		for index := range receipt.Findings {
			if err := receipt.Findings[index].Validate(); err != nil {
				return fmt.Errorf("payload.findings[%d]: %w", index, err)
			}
		}
		return nil
	case EvidenceObservation:
		if receipt.ExternalRef == nil || receipt.ObservedAt == nil || receipt.Note == nil {
			return fmt.Errorf("observation payload is missing a required field")
		}
		if err := validateLongText(*receipt.ExternalRef, "payload.external_ref"); err != nil {
			return err
		}
		if err := validateUTCTimestamp(*receipt.ObservedAt, "payload.observed_at"); err != nil {
			return err
		}
		return validateLongText(*receipt.Note, "payload.note")
	default:
		return fmt.Errorf("kind %q is invalid", kind)
	}
}

func (receipt Receipt) hasField(name string) bool {
	_, present := receipt.present[name]
	return present
}

// Evidence is a normalized validator receipt bound to one run and subject.
type Evidence struct {
	SchemaVersion    string          `json:"schema_version"`
	EvidenceID       string          `json:"evidence_id"`
	RunID            string          `json:"run_id"`
	EvidenceKey      string          `json:"evidence_key"`
	Kind             EvidenceKind    `json:"kind"`
	Subject          Subject         `json:"subject"`
	SubjectHash      string          `json:"subject_hash"`
	SourceRef        SourceRef       `json:"source_ref"`
	SourceRevision   string          `json:"source_revision"`
	ValidatorProfile *string         `json:"validator_profile"`
	Verdict          EvidenceVerdict `json:"verdict"`
	Payload          Receipt         `json:"payload"`
	ObservedAt       string          `json:"observed_at"`
}

func (evidence Evidence) Validate() error {
	if evidence.SchemaVersion != EvidenceSchemaVersion {
		return fmt.Errorf("schema_version must be %q", EvidenceSchemaVersion)
	}
	if err := validateUUID(evidence.EvidenceID, "evidence_id"); err != nil {
		return err
	}
	if err := validateUUID(evidence.RunID, "run_id"); err != nil {
		return err
	}
	if err := validateShortIdentifier(evidence.EvidenceKey, "evidence_key"); err != nil {
		return err
	}
	switch evidence.Kind {
	case EvidenceCheck, EvidenceArtifact, EvidenceReview, EvidenceObservation:
	default:
		return fmt.Errorf("kind %q is invalid", evidence.Kind)
	}
	if err := validateSHA256(evidence.SubjectHash, "subject_hash"); err != nil {
		return err
	}
	if err := evidence.Subject.Validate(); err != nil {
		return fmt.Errorf("subject: %w", err)
	}
	computedSubjectHash, err := evidence.Subject.Hash()
	if err != nil {
		return err
	}
	if computedSubjectHash != evidence.SubjectHash {
		return fmt.Errorf("subject_hash does not match canonical subject")
	}
	if err := evidence.SourceRef.Validate(); err != nil {
		return err
	}
	if evidence.SourceRef.Kind != evidence.Kind {
		return fmt.Errorf("source_ref.kind %q does not match evidence kind %q", evidence.SourceRef.Kind, evidence.Kind)
	}
	if evidence.SourceRef.SubjectHash == nil || *evidence.SourceRef.SubjectHash != evidence.SubjectHash {
		return fmt.Errorf("source_ref.subject_hash must match evidence.subject_hash")
	}
	if evidence.Kind == EvidenceCheck || evidence.Kind == EvidenceArtifact || evidence.Kind == EvidenceReview {
		if evidence.ValidatorProfile == nil {
			return fmt.Errorf("validator_profile is required for %s evidence", evidence.Kind)
		}
	}
	if evidence.ValidatorProfile != nil {
		if err := validateShortIdentifier(*evidence.ValidatorProfile, "validator_profile"); err != nil {
			return err
		}
	}
	if evidence.SourceRef.ValidatorProfile != nil && evidence.ValidatorProfile != nil && *evidence.SourceRef.ValidatorProfile != *evidence.ValidatorProfile {
		return fmt.Errorf("source_ref.validator_profile must match validator_profile")
	}
	if evidence.Kind == EvidenceCheck && evidence.SourceRef.ValidatorProfile == nil {
		return fmt.Errorf("check source_ref.validator_profile is required")
	}
	switch evidence.Kind {
	case EvidenceCheck:
		if evidence.SourceRef.ValidatorProfile == nil {
			return fmt.Errorf("check source_ref.validator_profile is required")
		}
		if evidence.SourceRef.hasArtifactIdentity() || evidence.SourceRef.hasReviewIdentity() || evidence.SourceRef.hasObservationIdentity() {
			return fmt.Errorf("source_ref identity fields are not valid for check evidence")
		}
	case EvidenceArtifact:
		if evidence.SourceRef.ResourceID == nil || evidence.SourceRef.Commit == nil || evidence.SourceRef.Path == nil {
			return fmt.Errorf("artifact source_ref requires resource_id, commit, and path")
		}
		if evidence.SourceRef.hasField("validator_profile") || evidence.SourceRef.hasReviewIdentity() || evidence.SourceRef.hasObservationIdentity() {
			return fmt.Errorf("source_ref identity fields are not valid for artifact evidence")
		}
	case EvidenceReview:
		if evidence.SourceRef.ReviewTaskID == nil {
			return fmt.Errorf("review source_ref.review_task_id is required")
		}
		if evidence.SourceRef.hasField("validator_profile") || evidence.SourceRef.hasArtifactIdentity() || evidence.SourceRef.hasObservationIdentity() {
			return fmt.Errorf("source_ref identity fields are not valid for review evidence")
		}
	case EvidenceObservation:
		if evidence.SourceRef.ExternalRef == nil {
			return fmt.Errorf("observation source_ref.external_ref is required")
		}
		if evidence.SourceRef.hasField("validator_profile") || evidence.SourceRef.hasArtifactIdentity() || evidence.SourceRef.hasReviewIdentity() {
			return fmt.Errorf("source_ref identity fields are not valid for observation evidence")
		}
	}
	if err := validateShortIdentifier(evidence.SourceRevision, "source_revision"); err != nil {
		return err
	}
	if evidence.ValidatorProfile != nil {
		if err := validateShortIdentifier(*evidence.ValidatorProfile, "validator_profile"); err != nil {
			return err
		}
	}
	if err := validateEvidenceVerdict(evidence.Verdict, "verdict"); err != nil {
		return err
	}
	if err := evidence.Payload.validateForKind(evidence.Kind); err != nil {
		return err
	}
	if evidence.Kind == EvidenceReview && evidence.Payload.Verdict != nil && *evidence.Payload.Verdict != evidence.Verdict {
		return fmt.Errorf("payload.verdict must match evidence.verdict for review evidence")
	}
	if evidence.Payload.Subject == nil || *evidence.Payload.Subject != evidence.Subject || evidence.Payload.SubjectHash == nil || *evidence.Payload.SubjectHash != evidence.SubjectHash {
		return fmt.Errorf("payload subject and hashes must match evidence subject")
	}
	switch evidence.Kind {
	case EvidenceArtifact:
		if evidence.SourceRef.ResourceID == nil || evidence.Payload.ResourceID == nil || *evidence.SourceRef.ResourceID != *evidence.Payload.ResourceID ||
			evidence.SourceRef.Commit == nil || evidence.Payload.Commit == nil || *evidence.SourceRef.Commit != *evidence.Payload.Commit ||
			evidence.SourceRef.Path == nil || evidence.Payload.Path == nil || *evidence.SourceRef.Path != *evidence.Payload.Path {
			return fmt.Errorf("artifact source_ref and payload identity must match")
		}
		if *evidence.Payload.ResourceID != evidence.Subject.ResourceID {
			return fmt.Errorf("artifact payload.resource_id must match evidence.subject.resource_id")
		}
		if *evidence.Payload.Commit != evidence.Subject.Commit {
			return fmt.Errorf("artifact payload.commit must match evidence.subject.commit")
		}
	case EvidenceReview:
		if evidence.SourceRef.ReviewTaskID == nil || evidence.Payload.ReviewTaskID == nil || *evidence.SourceRef.ReviewTaskID != *evidence.Payload.ReviewTaskID {
			return fmt.Errorf("review source_ref and payload identity must match")
		}
	case EvidenceObservation:
		if evidence.SourceRef.ExternalRef == nil || evidence.Payload.ExternalRef == nil || *evidence.SourceRef.ExternalRef != *evidence.Payload.ExternalRef {
			return fmt.Errorf("observation source_ref and payload identity must match")
		}
	}
	if evidence.Kind == EvidenceCheck || evidence.Kind == EvidenceReview {
		if evidence.Payload.SubjectHash == nil || *evidence.Payload.SubjectHash != evidence.SubjectHash {
			return fmt.Errorf("payload.subject_hash must match evidence.subject_hash")
		}
	}
	return validateUTCTimestamp(evidence.ObservedAt, "observed_at")
}

func (source SourceRef) hasArtifactIdentity() bool {
	return source.ResourceID != nil || source.Commit != nil || source.Path != nil ||
		source.hasField("resource_id") || source.hasField("commit") || source.hasField("path")
}

func (source SourceRef) hasReviewIdentity() bool {
	return source.ReviewTaskID != nil || source.hasField("review_task_id")
}

func (source SourceRef) hasObservationIdentity() bool {
	return source.ExternalRef != nil || source.hasField("external_ref")
}

func (evidence *Evidence) UnmarshalJSON(data []byte) error {
	var decoded evidenceWire
	if err := decodeStrictObject(data, &decoded,
		"schema_version", "evidence_id", "run_id", "evidence_key", "kind", "subject", "subject_hash",
		"source_ref", "source_revision", "validator_profile", "verdict", "payload", "observed_at"); err != nil {
		return err
	}
	value := Evidence(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*evidence = value
	return nil
}

type evidenceWire Evidence
