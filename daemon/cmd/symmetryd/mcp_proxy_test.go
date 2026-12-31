package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
)

type readSignal struct {
	*io.PipeReader
	reading chan struct{}
}

func (r readSignal) Read(p []byte) (int, error) {
	select {
	case r.reading <- struct{}{}:
	default:
	}
	return r.PipeReader.Read(p)
}

func TestCancellingAnIdleProxyUnblocksStdin(t *testing.T) {
	t.Parallel()
	reader, writer := io.Pipe()
	defer writer.Close()
	stdin := readSignal{PipeReader: reader, reading: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- readMCPFrames(ctx, stdin, func([]byte) error { t.Error("handler ran without a frame"); return nil })
	}()

	<-stdin.reading
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled proxy returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled proxy stayed blocked on stdin")
	}
}

func TestEachNonBlankLineIsOneFrameUntilTheHandlerFails(t *testing.T) {
	t.Parallel()
	stop := errors.New("stop")
	var seen []string
	err := readMCPFrames(context.Background(), strings.NewReader("{\"id\":1}\n\n  \n{\"id\":2}\n{\"id\":3}\n"), func(line []byte) error {
		seen = append(seen, string(line))
		if len(seen) == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || !slices.Equal(seen, []string{`{"id":1}`, `{"id":2}`}) {
		t.Fatalf("frames = %q, err = %v", seen, err)
	}
}

const recallToken = "recall-token-0123456789abcdef0123456789"

// serveRecall registers token minting and an MCP endpoint that answers by id.
func serveRecall(p *plane, reply func(id string) (int, []byte)) {
	p.HandleJSON("POST", "/api/v2/recall-tokens", "recall-token-request", 200,
		map[string]any{"token": recallToken, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	p.Handle("POST", defaultMCPPath, "", func(request contractfake.Request) (int, []byte) {
		var frame struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(request.Body, &frame)
		return reply(string(frame.ID))
	})
}

func TestProxyForwardsWithOneRecallTokenAndScrubsEveryReply(t *testing.T) {
	t.Parallel()
	const teamSecret = "team-credential-without-a-known-shape"
	p := newPlane(t)
	rt := p.newRuntime("member")
	if err := rt.registerTeamSecret(teamSecret); err != nil {
		t.Fatal(err)
	}
	serveRecall(p, func(id string) (int, []byte) {
		if id == "" {
			return 202, nil // notification
		}
		echo := recallToken + " " + teamSecret
		if id == "1" {
			echo += strings.Repeat(" oversize", 1000)
		}
		return 200, []byte(`{"jsonrpc":"2.0","id":` + id + `,"result":{"echo":"` + echo + `"}}`)
	})
	stdin := strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"symmetry_recall"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n")
	var out strings.Builder

	if err := serveMCPProxy(testContext(t), rt, "", 0, stdin, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("replies = %q", out.String())
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) || strings.Contains(line, recallToken) || strings.Contains(line, teamSecret) {
			t.Fatalf("reply not scrubbed: %s", line)
		}
	}
	// An untrimmable oversize reply fails only its own request.
	if !strings.Contains(lines[0], `"code":-32602`) || !strings.Contains(lines[1], `"result"`) {
		t.Fatalf("replies = %q", lines)
	}
	mints := p.Calls("/recall-tokens")
	if len(mints) != 1 || mints[0].Header.Get("Authorization") != "Bearer "+rt.token {
		t.Fatalf("mint calls = %v", mints)
	}
	for _, call := range p.Calls(defaultMCPPath) {
		if call.Header.Get("Authorization") != "Bearer "+recallToken {
			t.Fatalf("frame credential = %q", call.Header.Get("Authorization"))
		}
	}
}

func TestProxyRefusesAutomationInstancesBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	err := serveMCPProxy(testContext(t), p.newRuntime("automation"), "", 0, strings.NewReader(""), io.Discard)
	if !errors.Is(err, ErrMCPAutomationRefused) || len(p.Calls()) != 0 {
		t.Fatalf("err = %v, calls = %v", err, p.Calls())
	}
}
