package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func validIngestAckForRequest(req ArchiveIngestRequest) []byte {
	sessions := make([]map[string]any, 0, len(req.Sessions))
	for si, s := range req.Sessions {
		turns := make([]map[string]any, 0, len(s.Turns))
		maxInc := 1
		for ti, tr := range s.Turns {
			if tr.IncarnationSeq > maxInc {
				maxInc = tr.IncarnationSeq
			}
			turns = append(turns, map[string]any{
				"turn_id":                fmt.Sprintf("00000000-0000-4000-8000-%04x%08x", si+1, ti+1),
				"source_incarnation_seq": tr.IncarnationSeq,
				"incarnation_seq":        tr.IncarnationSeq,
				"turn_seq":               tr.TurnSeq,
				"replayed":               false,
			})
		}
		sessions = append(sessions, map[string]any{
			"session_id":        fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012x", si+1),
			"harness_kind":      s.HarnessKind,
			"native_session_id": s.NativeSessionID,
			"incarnation_seq":   maxInc,
			"turns":             turns,
		})
	}
	raw, _ := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.archive_ingest_response",
		"batch_id":       req.BatchID,
		"replayed":       false,
		"sessions":       sessions,
	})
	return raw
}

func encodedTestBatch(t *testing.T, payload []byte) EncodedBatch {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(payload); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return EncodedBatch{
		BatchID:           "11111111-1111-4111-8111-111111111111",
		TurnCount:         1,
		FirstTurnSeq:      1,
		LastTurnSeq:       1,
		DecompressedBytes: len(payload),
		CompressedBytes:   compressed.Len(),
		Payload:           compressed.Bytes(),
	}
}

func testArchiveRequestJSON(batchID string) []byte {
	return []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"native_session_id":"sess-1","harness_kind":"claude_code","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)
}

func TestHTTPUploaderPostsCompressedInstanceAuthenticatedBatch(t *testing.T) {
	var calls atomic.Int32
	wantPayload := testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/archive/ingest" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("authorization") != "Bearer sym_inst_test" {
			t.Errorf("missing bearer: %q", r.Header.Get("authorization"))
		}
		if r.Header.Get("content-encoding") != "gzip" {
			t.Errorf("missing gzip encoding: %q", r.Header.Get("content-encoding"))
		}
		reader, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("body not gzip: %v", err)
			return
		}
		defer reader.Close()
		body, _ := io.ReadAll(reader)
		if !bytes.Equal(body, wantPayload) {
			t.Errorf("unexpected body: %s", body)
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"11111111-1111-4111-8111-111111111111","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-1","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":1,"turn_seq":1,"replayed":false}]}]}`))
	}))
	defer server.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatalf("uploader: %v", err)
	}
	if err := uploader.Upload(context.Background(), encodedTestBatch(t, wantPayload)); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one call, got %d", calls.Load())
	}
}

func TestHTTPUploaderClassifiesTerminalAndTransientFailures(t *testing.T) {
	cases := []struct {
		status     int
		terminal   bool
		authFailed bool
		transient  bool
	}{
		{status: 422, terminal: true, transient: false},
		{status: 413, terminal: true, transient: false},
		{status: 401, authFailed: true, transient: false},
		{status: 503, transient: true},
	}

	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"record_rejected_or_transient"}`))
			}))
			defer server.Close()

			uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
			if err != nil {
				t.Fatalf("uploader: %v", err)
			}
			err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
			if err == nil {
				t.Fatal("expected error")
			}
			if IsTerminalReject(err) != tc.terminal {
				t.Fatalf("terminal mismatch: got %v want %v (%v)", IsTerminalReject(err), tc.terminal, err)
			}
			if errors.Is(err, ErrUploadUnauthorized) != tc.authFailed {
				t.Fatalf("auth mismatch: got %v want %v (%v)", errors.Is(err, ErrUploadUnauthorized), tc.authFailed, err)
			}
			if IsTransientUploadError(err) != tc.transient {
				t.Fatalf("transient mismatch: got %v want %v (%v)", IsTransientUploadError(err), tc.transient, err)
			}
		})
	}
}

func TestHTTPUploaderRejectsInvalidBatchesBeforeNetwork(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatalf("uploader: %v", err)
	}

	batch := encodedTestBatch(t, []byte(`{"x":1}`))
	batch.TurnCount = 101
	if err := uploader.Upload(context.Background(), batch); !errors.Is(err, ErrBatchTurnLimit) {
		t.Fatalf("turn limit: %v", err)
	}

	batch = encodedTestBatch(t, []byte(`{"x":1}`))
	batch.Payload = make([]byte, MaxBatchCompressedBytes+1)
	if err := uploader.Upload(context.Background(), batch); !errors.Is(err, ErrCompressedBatchTooLarge) {
		t.Fatalf("compressed cap: %v", err)
	}

	bomb := encodedTestBatch(t, bytes.Repeat([]byte("a"), MaxBatchDecompressedBytes+1024))
	if err := uploader.Upload(context.Background(), bomb); !errors.Is(err, ErrDecompressedBatchTooLarge) {
		t.Fatalf("decompressed cap: %v", err)
	}

	if calls.Load() != 0 {
		t.Fatalf("invalid batches reached network: %d", calls.Load())
	}
}

func TestHTTPUploaderNetworkFailureIsTransient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: url, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatalf("uploader: %v", err)
	}
	err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
	if err == nil || !IsTransientUploadError(err) || IsTerminalReject(err) {
		t.Fatalf("network error must be transient: %v", err)
	}
	if strings.Contains(err.Error(), "sym_inst_test") {
		t.Fatal("token leaked into error")
	}
}

type errBodyTransport struct{}

func (errBodyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(errReader{}),
	}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("simulated body read failure") }

func TestHTTPUploaderRejectsInvalid2xxAcks(t *testing.T) {
	t.Run("empty_2xx_body_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
		if err == nil || !IsTransientUploadError(err) {
			t.Fatalf("empty 2xx must fail transiently without settling outbox, got %v", err)
		}
	})

	t.Run("mismatched_batch_id_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"22222222-2222-4222-8222-222222222222","sessions":[]}`))
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
		if err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("mismatched batch_id must be rejected, got %v", err)
		}
	})

	t.Run("missing_batch_id_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","sessions":[]}`))
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
		if err == nil {
			t.Fatal("missing batch_id in 2xx ack must be rejected")
		}
	})

	t.Run("read_error_on_2xx_rejected", func(t *testing.T) {
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{
			BaseURL:       "http://127.0.0.1:4000",
			InstanceToken: "sym_inst_test",
			Client:        &http.Client{Transport: errBodyTransport{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
		if err == nil || !strings.Contains(err.Error(), "simulated body read failure") {
			t.Fatalf("body read error must not settle outbox, got %v", err)
		}
	})

	t.Run("empty_sessions_for_nonempty_batch_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"11111111-1111-4111-8111-111111111111","replayed":false,"sessions":[]}`))
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		err = uploader.Upload(context.Background(), encodedTestBatch(t, testArchiveRequestJSON("11111111-1111-4111-8111-111111111111")))
		if err == nil || !strings.Contains(err.Error(), "does not cover sent sessions") {
			t.Fatalf("empty sessions ack must be rejected for non-empty batch, got %v", err)
		}
	})

	t.Run("missing_turn_coordinate_in_ack_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"11111111-1111-4111-8111-111111111111","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-1","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":1,"turn_seq":1,"replayed":false}]}]}`))
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		batch := encodedTestBatch(t, []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"11111111-1111-4111-8111-111111111111","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-1","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"},{"incarnation_seq":1,"turn_seq":2,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`))
		batch.TurnCount = 2
		err = uploader.Upload(context.Background(), batch)
		if err == nil || !strings.Contains(err.Error(), "does not cover sent turns") {
			t.Fatalf("partial turn ack must be rejected, got %v", err)
		}
	})

	t.Run("bumped_control_incarnation_seq_accepted_when_consistent", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"11111111-1111-4111-8111-111111111111","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-1","incarnation_seq":3,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":3,"turn_seq":1,"replayed":false},{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","source_incarnation_seq":1,"incarnation_seq":3,"turn_seq":2,"replayed":false}]}]}`))
		}))
		defer server.Close()
		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		batch := encodedTestBatch(t, []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"11111111-1111-4111-8111-111111111111","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-1","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"},{"incarnation_seq":1,"turn_seq":2,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`))
		batch.TurnCount = 2
		if err := uploader.Upload(context.Background(), batch); err != nil {
			t.Fatalf("consistent bumped incarnation_seq should be accepted, got %v", err)
		}
	})
}
