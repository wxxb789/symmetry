package collector

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

const (
	ingestPath  = "/api/v2/archive/ingest"
	ingestToken = "secret-instance-token"
)

func uploaderFor(t testing.TB, handler contractfake.Handler) (*HTTPUploader, *controltest.Control) {
	t.Helper()
	fake := controltest.New(t)
	fake.Handle(http.MethodPost, ingestPath, "", handler)
	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: fake.URL(), InstanceToken: ingestToken})
	if err != nil {
		t.Fatal(err)
	}
	return uploader, fake
}

// ackFor builds the valid acknowledgement of an ingest request.
func ackFor(req ArchiveIngestRequest) archiveIngestResponse {
	ack := archiveIngestResponse{SchemaVersion: "symmetry.v2.archive_ingest_response", BatchID: req.BatchID}
	for _, session := range req.Sessions {
		out := archiveIngestResponseSession{
			SessionID: uuid.NewString(), HarnessKind: session.HarnessKind,
			NativeSessionID: session.NativeSessionID, IncarnationSeq: 1,
		}
		for _, turn := range session.Turns {
			out.Turns = append(out.Turns, archiveIngestResponseTurn{
				TurnID: uuid.NewString(), SourceIncarnationSeq: turn.IncarnationSeq,
				IncarnationSeq: turn.IncarnationSeq, TurnSeq: turn.TurnSeq,
			})
		}
		ack.Sessions = append(ack.Sessions, out)
	}
	return ack
}

func acknowledge(t testing.TB) contractfake.Handler {
	return func(observed contractfake.Request) (int, []byte) {
		reply := controltest.JSON(http.StatusOK, ackFor(request(t, EncodedBatch{Payload: observed.Body})))
		return reply.Status, reply.Body
	}
}

func testSource() BatchSource {
	return BatchSource{HarnessKind: "claude_code", NativeSessionID: "native", Origin: OriginLocalAdhoc, StartedAt: testTime}
}

func testTurns(n int, content func(int) string) []CollectedTurn {
	turns := make([]CollectedTurn, n)
	for i := range turns {
		text := content(i)
		turns[i] = CollectedTurn{
			IncarnationSeq: 1, TurnSeq: i + 1, Role: RoleUser,
			ContentText: text, ContentSHA256: hashHex([]byte(text)),
		}
	}
	return turns
}

func oneBatch(t testing.TB, turns []CollectedTurn) EncodedBatch {
	t.Helper()
	batches, err := EncodeIngestBatch(testSource(), 1, turns)
	if err != nil || len(batches) != 1 {
		t.Fatalf("encode: %d batches, %v", len(batches), err)
	}
	return batches[0]
}

func small(t testing.TB) EncodedBatch {
	return oneBatch(t, testTurns(1, func(int) string { return "hello" }))
}

func TestUploadPostsTheStagedGzipBytesOnce(t *testing.T) {
	t.Parallel()
	uploader, fake := uploaderFor(t, acknowledge(t))
	batch := small(t)
	if err := uploader.Upload(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	requests := fake.Requests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	got := requests[0]
	if got.Method != http.MethodPost || got.Path != ingestPath ||
		got.Header.Get("authorization") != "Bearer "+ingestToken ||
		got.Header.Get("content-encoding") != "gzip" || string(got.Body) != string(batch.Payload) {
		t.Fatalf("request = %s %s %v", got.Method, got.Path, got.Header)
	}
}

// A valid batch may decompress to anything up to the 2 MiB archive cap, which is
// above the generic 1 MiB wire-JSON scanner cap.
func TestUploadAcceptsABatchUpToTheArchiveCap(t *testing.T) {
	t.Parallel()
	batch := oneBatch(t, testTurns(40, func(i int) string { return strings.Repeat("x", 30<<10) }))
	if batch.DecompressedBytes <= 1<<20 {
		t.Fatalf("fixture too small: %d", batch.DecompressedBytes)
	}
	uploader, _ := uploaderFor(t, acknowledge(t))
	if err := uploader.Upload(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
}

func TestUploadOutcomeClassification(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply                             controltest.Reply
		is                                error
		terminal, transient, ambiguousAck bool
	}{
		"422":             {reply: controltest.Error(422, gen.ErrorInvalidRequest), terminal: true},
		"413":             {reply: controltest.Error(413, gen.ErrorPayloadTooLarge), terminal: true},
		"401":             {reply: controltest.Error(401, gen.ErrorUnauthorized), is: ErrUploadUnauthorized},
		"403":             {reply: controltest.Error(403, gen.ErrorUserDisabled), is: ErrUploadUnauthorized},
		"503":             {reply: controltest.Reply{Status: 503}, is: ErrUploadRejected, transient: true},
		"lost response":   {reply: controltest.Drop(), is: ErrUploadOutcomeUncertain, transient: true, ambiguousAck: true},
		"2xx without ACK": {reply: controltest.Reply{Status: 200}, is: ErrUploadOutcomeUncertain, transient: true, ambiguousAck: true},
		"oversized ACK": {
			reply: controltest.Reply{Status: 200, Body: []byte(strings.Repeat(" ", uploadResponseLimit+1))},
			is:    ErrUploadOutcomeUncertain, transient: true, ambiguousAck: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			uploader, _ := uploaderFor(t, controltest.Script(tc.reply))
			err := uploader.Upload(context.Background(), small(t))
			if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("err = %v, want %v", err, tc.is)
			}
			if IsTerminalReject(err) != tc.terminal {
				t.Errorf("terminal = %v: %v", !tc.terminal, err)
			}
			if tc.transient && !IsTransientUploadError(err) {
				t.Errorf("not transient: %v", err)
			}
			if tc.terminal && IsTransientUploadError(err) {
				t.Errorf("terminal rejection marked transient: %v", err)
			}
			if tc.ambiguousAck && !isAmbiguousUploadOutcome(err) {
				t.Errorf("acceptance not treated as unknown: %v", err)
			}
			if strings.Contains(err.Error(), ingestToken) {
				t.Errorf("error leaks the token: %v", err)
			}
		})
	}
}

// A 403 rejects the credential, not the record: even an isolated oversized
// stage stays durable and is delivered once the credential recovers.
func TestForbiddenNeverRetiresAnOversizedStage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ref := newSource(t, "s")
	r := newRig(t, ref)
	r.provider.parse = oversizedDelta(ownDrafts(1)...)
	forbidden := true
	uploader, _ := uploaderFor(t, func(observed contractfake.Request) (int, []byte) {
		if forbidden {
			return 403, controltest.Error(403, gen.ErrorUserDisabled).Body
		}
		return acknowledge(t)(observed)
	})
	engine := r.engine(func(o *EngineOptions) { o.Uploader = uploader })
	if err := engine.Sync(ctx); !errors.Is(err, ErrUploadUnauthorized) {
		t.Fatalf("Sync: %v", err)
	}
	if _, pending := r.stage(ref.SourceID); !pending {
		t.Fatal("stage retired")
	}
	if _, saved := r.cursor(ref.SourceID); saved {
		t.Fatal("cursor advanced")
	}
	forbidden = false
	if err := engine.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if cursor, _ := r.cursor(ref.SourceID); cursor.CommittedOffset != 100 || cursor.LastTurnSeq != 1 {
		t.Fatalf("cursor after recovery: %+v", cursor)
	}
}

func TestUploadRefusesInvalidBatchesBeforeTheNetwork(t *testing.T) {
	t.Parallel()
	uploader, fake := uploaderFor(t, acknowledge(t))
	gzipped := func(raw []byte) []byte {
		out, err := compressPayload(raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, tc := range map[string]struct {
		edit func(*EncodedBatch)
		want error
	}{
		"missing batch id":      {func(b *EncodedBatch) { b.BatchID = "" }, ErrInvalidBatch},
		"over 100 turns":        {func(b *EncodedBatch) { b.TurnCount = 101 }, ErrBatchTurnLimit},
		"over compressed cap":   {func(b *EncodedBatch) { b.Payload = make([]byte, MaxBatchCompressedBytes+1) }, ErrCompressedBatchTooLarge},
		"over decompressed cap": {func(b *EncodedBatch) { b.DecompressedBytes = MaxBatchDecompressedBytes + 1 }, ErrDecompressedBatchTooLarge},
		"gzip bomb":             {func(b *EncodedBatch) { b.Payload = gzipped(make([]byte, MaxBatchDecompressedBytes+1)) }, ErrDecompressedBatchTooLarge},
		"not gzip":              {func(b *EncodedBatch) { b.Payload = []byte(`{}`) }, ErrInvalidBatch},
		"schema invalid":        {func(b *EncodedBatch) { b.Payload = gzipped([]byte(`{"schema_version":"nope"}`)) }, ErrInvalidBatch},
		"other batch's payload": {func(b *EncodedBatch) { b.BatchID = uuid.NewString() }, ErrInvalidBatch},
	} {
		batch := small(t)
		tc.edit(&batch)
		if err := uploader.Upload(context.Background(), batch); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d invalid batches reached the network", n)
	}
}
