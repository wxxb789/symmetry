package control_test

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestRawTransportsSendTheBytesAsGiven(t *testing.T) {
	t.Parallel()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write([]byte(`{"records":[]}`))
	must(t, err)
	must(t, writer.Close())
	frame := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

	fake := controltest.New(t)
	fake.HandleJSON(http.MethodPost, "/api/v2/archive/ingest", "", 200, map[string]any{})
	fake.HandleJSON(http.MethodPost, "/mcp/recall", "", 200, map[string]any{})
	client, err := control.New(fake.URL())
	must(t, err)

	_, err = client.ArchiveIngest(ctx, instanceToken, compressed.Bytes())
	must(t, err)
	_, err = client.MCPCall(ctx, "mcp-token", "/mcp/recall", frame)
	must(t, err)

	// controltest fails the test if the protocol version header is missing.
	ingest, mcp := fake.Requests()[0], fake.Requests()[1]
	if !bytes.Equal(ingest.Body, compressed.Bytes()) || ingest.Header.Get("content-encoding") != "gzip" {
		t.Errorf("ingest: encoding %q, %d bytes", ingest.Header.Get("content-encoding"), len(ingest.Body))
	}
	if !bytes.Equal(mcp.Body, frame) || mcp.Header.Get("authorization") != "Bearer mcp-token" {
		t.Errorf("mcp: authorization %q body %s", mcp.Header.Get("authorization"), mcp.Body)
	}
}
