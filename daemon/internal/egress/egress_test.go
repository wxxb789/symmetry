package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const (
	anthropicCanary = "sk-ant-canary-0123456789abcdef"
	openaiCanary    = "sk-proj-canary-0123456789abcdef"
	awsCanary       = "AKIAIOSFODNN7EXAMPLE"
)

type captureOutbox struct {
	payloads map[string][]byte
	failWith error
}

func (c *captureOutbox) EnqueueOutbox(_ context.Context, id, _ string, payload []byte) error {
	if c.failWith != nil {
		return c.failWith
	}
	if c.payloads == nil {
		c.payloads = map[string][]byte{}
	}
	c.payloads[id] = append([]byte(nil), payload...)
	return nil
}

func TestOutboxPayloadIsScrubbedBeforePersistence(t *testing.T) {
	boundary := New(scrubber.NewRegistry())
	outbox := &captureOutbox{}

	payload := []byte(`{"tool":"bash","argv":["echo","` + anthropicCanary + `"],"stdout":"ok"}`)
	if err := boundary.EnqueueOutbox(context.Background(), outbox, "effect-1", "terminal_transition", payload); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	stored := outbox.payloads["effect-1"]
	if bytes.Contains(stored, []byte(anthropicCanary)) {
		t.Fatalf("stored payload leaked the canary: %s", stored)
	}
	if !json.Valid(stored) {
		t.Fatalf("stored payload is not valid JSON: %s", stored)
	}
}

func TestStructuredPayloadWithholdsOversizedAndUnparseableFields(t *testing.T) {
	boundary := New(scrubber.NewRegistry())

	oversized := strings.Repeat("a", scrubber.MaxStructuredFieldBytes+1)
	payload := []byte(`{"nested":{"tool_output":"` + anthropicCanary + `"},"oversized":"` + oversized + `"}`)

	scrubbed, stats, err := boundary.StructuredPayload(payload)
	if err != nil {
		t.Fatalf("structured payload: %v", err)
	}
	if bytes.Contains(scrubbed, []byte(anthropicCanary)) {
		t.Fatalf("nested canary survived: %s", scrubbed)
	}
	if bytes.Contains(scrubbed, []byte(oversized)) {
		t.Fatal("oversized field survived")
	}
	if stats.OmittedFields == 0 {
		t.Fatalf("stats did not report the omitted field: %+v", stats)
	}
	if !json.Valid(scrubbed) {
		t.Fatalf("scrubbed payload is not valid JSON: %s", scrubbed)
	}
}

func TestUnparseablePayloadIsNotPersistedRaw(t *testing.T) {
	boundary := New(scrubber.NewRegistry())
	outbox := &captureOutbox{}

	broken := []byte(`{"stdout":"` + openaiCanary)
	if err := boundary.EnqueueOutbox(context.Background(), outbox, "effect-2", "terminal_transition", broken); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if bytes.Contains(outbox.payloads["effect-2"], []byte(openaiCanary)) {
		t.Fatalf("unparseable payload leaked the canary: %s", outbox.payloads["effect-2"])
	}
}

func TestStreamRedactsCanarySplitAcrossChunks(t *testing.T) {
	boundary := New(scrubber.NewRegistry())
	stream, err := boundary.NewStream()
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}

	chunks := []string{
		"the tool printed sk-",
		"ant-canary-0123",
		"456789abcdef and then stopped",
	}

	var emitted bytes.Buffer
	for _, chunk := range chunks {
		clean, _, deltaErr := stream.Delta([]byte(chunk))
		if deltaErr != nil {
			t.Fatalf("delta: %v", deltaErr)
		}
		if bytes.Contains(clean, []byte("sk-ant")) {
			t.Fatalf("delta emitted a partial canary: %q", clean)
		}
		emitted.Write(clean)
	}
	tail, _, closeErr := stream.Close(false)
	if closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}
	emitted.Write(tail)

	if strings.Contains(emitted.String(), anthropicCanary) {
		t.Fatalf("stream leaked the canary: %s", emitted.String())
	}
	if stream.Pending() != 0 {
		t.Fatalf("pending bytes after close: %d", stream.Pending())
	}
}

func TestStreamCloseOnShutdownWithholdsUnresolvedSpan(t *testing.T) {
	boundary := New(scrubber.NewRegistry())

	stream, err := boundary.NewStream()
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	if _, stats, _ := stream.Delta([]byte(`-----BEGIN OPENSSH PRIVATE KEY-----`)); stats.WithheldSpans > 0 {
		t.Fatalf("unexpected early withhold: %+v", stats)
	}
	tail, stats, err := stream.Close(true)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if stats.WithheldSpans == 0 {
		t.Fatalf("shutdown did not withhold the unresolved span: %+v", stats)
	}
	if !bytes.Contains(tail, []byte(scrubber.WithheldSpanPlaceholder)) {
		t.Fatalf("shutdown tail = %q, want the withheld placeholder", tail)
	}
}

func TestTextScrubRedactsActiveCredentialValue(t *testing.T) {
	registry := scrubber.NewRegistry()
	if err := registry.Replace([]string{"team-credential-value-123"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	boundary := New(registry)

	clean, stats, err := boundary.Text([]byte("token=team-credential-value-123\n"))
	if err != nil {
		t.Fatalf("text: %v", err)
	}
	if strings.Contains(string(clean), "team-credential-value-123") {
		t.Fatalf("active credential value survived: %q", clean)
	}
	if stats.RedactedCount == 0 {
		t.Fatalf("redaction not counted: %+v", stats)
	}
}

func TestOutboxFailureIsReported(t *testing.T) {
	boundary := New(scrubber.NewRegistry())
	outbox := &captureOutbox{failWith: errors.New("disk full")}

	err := boundary.EnqueueOutbox(context.Background(), outbox, "effect-3", "kind", []byte(`{"ok":true}`))
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("outbox error = %v", err)
	}
}

func TestEmptyRegistryStillScrubsRules(t *testing.T) {
	boundary := New(scrubber.NewRegistry())
	scrubbed, _, err := boundary.StructuredPayload([]byte(`{"aws":"` + awsCanary + `"}`))
	if err != nil {
		t.Fatalf("structured payload: %v", err)
	}
	if bytes.Contains(scrubbed, []byte(awsCanary)) {
		t.Fatalf("rule-based scrubbing skipped: %s", scrubbed)
	}
}

// A boundary that was never constructed must never emit raw bytes: every entry
// point fails closed instead of returning the payload unchanged.
func TestMissingBoundaryFailsClosed(t *testing.T) {
	var boundary *Boundary

	if _, _, err := boundary.StructuredPayload([]byte(`{"aws":"` + awsCanary + `"}`)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("StructuredPayload error = %v, want ErrUnavailable", err)
	}
	if _, _, err := boundary.Text([]byte(awsCanary)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Text error = %v, want ErrUnavailable", err)
	}
	if _, err := boundary.NewStream(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NewStream error = %v, want ErrUnavailable", err)
	}
	if err := boundary.Register([]string{"value"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Register error = %v, want ErrUnavailable", err)
	}

	outbox := &captureOutbox{}
	err := boundary.EnqueueOutbox(context.Background(), outbox, "effect-4", "kind", []byte(`{"ok":true}`))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("EnqueueOutbox error = %v, want ErrUnavailable", err)
	}
	if len(outbox.payloads) != 0 {
		t.Fatalf("outbox persisted %d payloads without a boundary", len(outbox.payloads))
	}
}
