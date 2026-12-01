package pi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

func TestProviderBridgeDiagnosticsContextAndHTTPDecisions(t *testing.T) {
	for _, name := range []string{"ordinary", "provider_action"} {
		t.Run(name, func(t *testing.T) {
			enabled := name == "provider_action"
			ctx := context.Background()
			if enabled {
				ctx = WithProviderBridgeDiagnostics(ctx, "private-fixture-run", 2)
			}
			log := captureProviderBridgeStderr(t)
			calls := make(chan bool, 1)
			bridge := newTestProviderBridge(t, func(ctx context.Context, _ string, _ ProviderBridgeRequest) (ProviderBridgeResponse, error) {
				calls <- ProviderBridgeDiagnosticsEnabled(ctx)
				return ProviderBridgeResponse{Outcome: ProviderBridgeOutcomeSucceeded}, nil
			})
			endpoint, err := bridge.Start(ctx)
			if err != nil {
				t.Fatal(err)
			}
			body := `{"resource_id":"` + testProviderResourceID + `","operation":"resource.sync","action_key":"private-action-key","input":{}}`
			for _, tc := range []struct {
				name, method, path, nonce, body string
				status                          int
			}{
				{"wrong method", http.MethodGet, "", endpoint.Nonce, body, http.StatusMethodNotAllowed},
				{"wrong path", http.MethodPost, "/private-path", endpoint.Nonce, body, http.StatusNotFound},
				{"wrong nonce", http.MethodPost, "", "private-wrong-nonce", body, http.StatusUnauthorized},
				{"bad payload", http.MethodPost, "", endpoint.Nonce, `{"private-field":true}`, http.StatusBadRequest},
				{"success", http.MethodPost, "", endpoint.Nonce, body, http.StatusOK},
				{"replay", http.MethodPost, "", endpoint.Nonce, body, http.StatusOK},
			} {
				request := newProviderBridgeRequest(t, endpoint, tc.method, endpoint.URL+tc.path, []byte(tc.body))
				request.Header.Set(providerBridgeNonceHeader, tc.nonce)
				response := doProviderBridgeRequest(t, request)
				closeResponseBody(t, response)
				if response.StatusCode != tc.status {
					t.Fatalf("%s: status = %d, want %d", tc.name, response.StatusCode, tc.status)
				}
			}
			select {
			case executorEnabled := <-calls:
				if executorEnabled != enabled || len(calls) != 0 {
					t.Fatal("executor did not inherit exactly one launch diagnostic decision")
				}
			default:
				t.Fatal("executor did not run")
			}
			if err := bridge.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			printed := log()
			if !enabled {
				if printed != "" {
					t.Fatalf("ordinary launch printed diagnostics: %q", printed)
				}
				return
			}
			for _, step := range []string{"http_received", "http_method_not_allowed", "http_route_not_found", "http_nonce_rejected",
				"request_unknown_field", "http_request_validated", "dispatch_replayed_terminal"} {
				if !strings.Contains(printed, "Pi provider bridge: "+step+" run_id_sha256=") {
					t.Errorf("missing decision %s", step)
				}
			}
			if strings.Contains(printed, "private-") || strings.Contains(printed, endpoint.Nonce) || strings.Contains(printed, endpoint.URL) {
				t.Fatal("diagnostics emitted private fixture data")
			}
			t.Logf("%s", printed)
		})
	}
}

func TestProviderBridgeDiagnosticsExtensionValidationAndStderr(t *testing.T) {
	quiet := context.Background()
	tracing := WithProviderBridgeDiagnostics(quiet, "extension-probe", 3)
	grants := testProviderGrants()
	normal, err := providerBridgeExtensionSource(grants, quiet)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := providerBridgeExtensionSource(grants)
	if err != nil || !bytes.Equal(normal, baseline) || bytes.Contains(normal, []byte("traceProviderBridge")) {
		t.Fatal("ordinary extension configuration changed")
	}
	log := captureProviderBridgeStderr(t)
	bridge := newTestProviderBridge(t, func(context.Context, string, ProviderBridgeRequest) (ProviderBridgeResponse, error) {
		t.Error("no action should be sent during extension validation")
		return ProviderBridgeResponse{}, nil
	})
	endpoint := startTestProviderBridge(t, bridge)
	extension, err := MaterializeProviderBridgeExtension(t.TempDir(), grants, tracing)
	if err != nil {
		t.Fatal(err)
	}
	launch := &harness.ProviderBridgeLaunch{
		URL: endpoint.URL, Nonce: endpoint.Nonce, Lifecycle: bridge,
		ExtensionPath: extension.Path, ExtensionSHA256: extension.SHA256,
	}
	access := &protocol.ProviderAccess{Path: "/api/v1/provider-actions", Token: "private-token", Grants: grants}
	if _, err := validateProviderBridgeLaunch(access, launch, quiet); err == nil {
		t.Fatal("diagnostic extension was admitted without the witness gate")
	}
	if _, err := validateProviderBridgeLaunch(access, launch, tracing); err != nil {
		t.Fatal(err)
	}
	bad := *launch
	bad.Nonce = "private-malformed-nonce"
	if _, err := validateProviderBridgeLaunch(access, &bad, tracing); err == nil {
		t.Fatal("diagnostic launch accepted a malformed nonce")
	}
	steps := []string{"extension_initializing", "extension_config_valid", "extension_sync_not_granted", "extension_sync_registered",
		"extension_tool_entered", "extension_fetch_started", "extension_fetch_failed", "extension_http_accepted", "extension_http_rejected"}
	source, err := os.ReadFile(extension.Path)
	if err != nil {
		t.Fatal(err)
	}
	var parser providerBridgeStderr
	parser.observe(tracing, []byte(strings.Repeat("x", 256)+"symmetry-pi-bridge extension_initializing\n"))
	parser.observe(tracing, []byte("symmetry-pi-bridge private-child-marker\n"))
	for _, step := range steps {
		if !bytes.Contains(source, []byte(`"`+step+`"`)) {
			t.Errorf("diagnostic source omitted %s", step)
		}
		parser.observe(tracing, []byte("symmetry-pi-bri"))
		parser.observe(tracing, []byte("dge "+step+"\n"))
	}
	printed := log()
	for _, step := range append(steps, "adapter_bridge_launch_validated", "adapter_bridge_nonce_length_or_case_invalid") {
		if strings.Count(printed, "Pi provider bridge: "+step+" run_id_sha256=") != 1 {
			t.Errorf("want exactly one decision %s", step)
		}
	}
	if strings.Contains(printed, "private-") || strings.Contains(printed, "digest_mismatch") {
		t.Fatal("ungated or private data escaped into diagnostics")
	}
	t.Logf("%s", printed)
}

func captureProviderBridgeStderr(t *testing.T) func() string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "pi-stderr")
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = previous
		_ = file.Close()
	})
	return func() string {
		t.Helper()
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}
