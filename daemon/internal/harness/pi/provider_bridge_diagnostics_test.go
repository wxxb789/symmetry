package pi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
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
				if executorEnabled || len(calls) != 0 {
					t.Fatal("HTTP request leaked launch diagnostics into the executor context or executed a replay")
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

func TestProviderBridgeDiagnosticsPeerRefusal(t *testing.T) {
	const runID = "private-fixture-run"
	const runReceipt = " run_id_sha256=1a8b4b14f6779b11933d096b2c4819dc8add59fb7ecc410a2fd210f0a5354ae2 generation=2\n"
	const privateStartTime = "184467440737095516159"
	const privateNonce = "private-nonce/12345"
	const privateBody = `{"private-body":"/private-path/67890"}`

	for _, test := range []struct {
		name, decision string
		disconnect     bool
	}{
		{name: "binding", decision: "http_peer_not_authorized peer_stage=binding peer_reason=vanished"},
		{name: "connection", decision: "http_peer_not_authorized peer_stage=connection peer_reason=vanished", disconnect: true},
		{name: "capability", decision: "http_peer_not_authorized peer_stage=capability peer_reason=unsupported"},
		{name: "typed verifier failure", decision: "http_peer_not_authorized peer_stage=strict_identity peer_reason=malformed"},
		{name: "untyped verifier failure", decision: "http_peer_not_authorized peer_stage=unknown peer_reason=unknown"},
		{name: "ordinary launch", decision: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if runtime.GOOS != "linux" && (test.name == "capability" || test.name == "typed verifier failure") {
				t.Skip("requires Linux v2 verification")
			}
			if runtime.GOOS == "linux" && test.name == "untyped verifier failure" {
				t.Skip("requires the non-Linux verifier")
			}
			output := captureProviderBridgeStderr(t)
			bridge := newTestProviderBridge(t, func(context.Context, string, ProviderBridgeRequest) (ProviderBridgeResponse, error) {
				t.Fatal("peer refusal dispatched an action")
				return ProviderBridgeResponse{}, nil
			})
			// Use the HTTP handler and a connection context directly: no listener or process capability is needed.
			bridge.started, bridge.nonce = true, privateNonce
			bridge.requirePeerIdentity, bridge.peerPID, bridge.peerIdentity = true, 1, "private-bound-identity"
			if test.decision != "" {
				bridge.diagnostics = providerBridgeDiagnosticsFromContext(WithProviderBridgeDiagnostics(context.Background(), runID, 2))
			}
			bridge.peerClosed = test.name == "binding" || test.name == "ordinary launch"
			if test.name == "typed verifier failure" {
				file, err := os.CreateTemp(t.TempDir(), "not-a-pidfd")
				if err != nil {
					t.Fatal(err)
				}
				bridge.linuxV2Peer = &execution.LinuxV2Peer{
					PID: 1, PIDFD: file, UserNamespace: platform.LinuxUserNamespaceIdentity{Device: 1, Inode: 1},
					Identity: "linux:v2:00000000-0000-0000-0000-000000000001:1:1:" + privateStartTime,
				}
			}

			request := httptest.NewRequest(http.MethodPost, providerBridgePath, strings.NewReader(privateBody))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(providerBridgeNonceHeader, privateNonce)
			if !test.disconnect {
				conn, other := net.Pipe()
				defer conn.Close()
				defer other.Close()
				request = request.WithContext(context.WithValue(request.Context(), providerBridgeConnectionContextKey{}, conn))
			}
			response := httptest.NewRecorder()
			bridge.serveHTTP(response, request)
			if response.Code != http.StatusForbidden || response.Body.String() != "{\"error\":{\"code\":\"bridge_peer_not_authorized\"}}\n" {
				t.Fatalf("peer refusal status/body = %d / %q", response.Code, response.Body.String())
			}
			printed := output()
			if test.decision == "" {
				if printed != "" {
					t.Fatalf("ordinary launch emitted diagnostics: %q", printed)
				}
				return
			}
			want := "Pi provider bridge: http_received" + runReceipt + "Pi provider bridge: " + test.decision + runReceipt
			if printed != want {
				t.Fatalf("peer refusal log = %q, want %q", printed, want)
			}
			if strings.ContainsAny(strings.ReplaceAll(printed, runReceipt, "\n"), "0123456789/") || strings.Contains(printed, "value out of range") {
				t.Fatalf("peer refusal diagnostics leaked request or verifier details: %q", printed)
			}
		})
	}
}

// Flag any accidental request-path lookup, even if it would return nil.
type noProviderBridgeDiagnosticLookup struct{ context.Context }

func (ctx noProviderBridgeDiagnosticLookup) Value(key any) any {
	if _, ok := key.(providerBridgeDiagnosticsKey); ok {
		panic("ordinary request looked up the launch-only diagnostic gate")
	}
	return ctx.Context.Value(key)
}

func TestProviderBridgeDiagnosticsOrdinaryHTTPDoesNotLookUpGate(t *testing.T) {
	bridge := newTestProviderBridge(t, func(context.Context, string, ProviderBridgeRequest) (ProviderBridgeResponse, error) {
		return ProviderBridgeResponse{Outcome: ProviderBridgeOutcomeSucceeded}, nil
	})
	endpoint := startTestProviderBridge(t, bridge)
	for _, nonce := range []string{endpoint.Nonce, "wrong"} {
		body := []byte(`{"resource_id":"` + testProviderResourceID + `","operation":"resource.sync","action_key":"fixture","input":{}}`)
		request := newProviderBridgeRequest(t, endpoint, http.MethodPost, endpoint.URL, body)
		request.Header.Set(providerBridgeNonceHeader, nonce)
		response := httptest.NewRecorder()
		bridge.serveHTTP(response, request.WithContext(noProviderBridgeDiagnosticLookup{request.Context()}))
		want := http.StatusOK
		if nonce != endpoint.Nonce {
			want = http.StatusUnauthorized
		}
		if response.Code != want {
			t.Fatalf("ordinary response status = %d, want %d", response.Code, want)
		}
	}
}

func TestProviderBridgeDiagnosticsExtensionValidationAndStderr(t *testing.T) {
	quiet := context.Background()
	tracing := WithProviderBridgeDiagnostics(quiet, "extension-probe", 3)
	diagnostic := providerBridgeDiagnosticsFromContext(tracing)
	grants := testProviderGrants()
	normal, err := providerBridgeExtensionSource(grants, nil)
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
	if _, err := validateProviderBridgeLaunch(access, launch, nil); err == nil {
		t.Fatal("diagnostic extension was admitted without the witness gate")
	}
	if _, err := validateProviderBridgeLaunch(access, launch, diagnostic); err != nil {
		t.Fatal(err)
	}
	bad := *launch
	bad.Nonce = "private-malformed-nonce"
	if _, err := validateProviderBridgeLaunch(access, &bad, diagnostic); err == nil {
		t.Fatal("diagnostic launch accepted a malformed nonce")
	}
	steps := []string{"extension_initializing", "extension_config_valid", "extension_sync_not_granted", "extension_sync_registered",
		"extension_tool_entered", "extension_fetch_started", "extension_fetch_failed", "extension_http_accepted", "extension_http_rejected"}
	source, err := os.ReadFile(extension.Path)
	if err != nil {
		t.Fatal(err)
	}
	parser := newProviderBridgeStderr(diagnostic, launch.ExtensionPath)
	parser.observe([]byte(strings.Repeat("x", 256) + "symmetry-pi-bridge extension_initializing\n"))
	parser.observe([]byte("symmetry-pi-bridge private-child-marker\n"))
	for _, step := range steps {
		if !bytes.Contains(source, []byte(`"`+step+`"`)) {
			t.Errorf("diagnostic source omitted %s", step)
		}
		parser.observe([]byte("symmetry-pi-bri"))
		parser.observe([]byte("dge " + step + "\n"))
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

func TestProviderBridgeDiagnosticsAdapterToolAndLoaderDecisions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "ordinary"
		if enabled {
			name = "provider_action"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if enabled {
				ctx = WithProviderBridgeDiagnostics(ctx, "adapter-fixture", 1)
			}
			output := captureProviderBridgeStderr(t)
			process := newFakeNativeProcess()
			adapter := &Adapter{executable: "pi-fixture", startProcess: func(_ context.Context, _ execution.Invocation, sink execution.Sink) (nativeProcess, error) {
				process.sink = sink
				return process, nil
			}}
			started, err := adapter.Start(ctx, harness.StartRequest{Workspace: t.TempDir()}, &recordingHarnessSink{})
			if err != nil {
				t.Fatal(err)
			}
			frames := []string{
				`{"type":"tool_execution_start","toolName":"symmetry_resource_sync","toolCallId":"private-id","args":{"private-argument":42}}`,
				`{"type":"tool_execution_end","toolName":"symmetry_resource_sync","isError":true,"result":{"private-result":42}}`,
				`{"type":"tool_execution_end","toolName":"symmetry_resource_sync","isError":true,"durationMs":0}`,
				`{"type":"tool_execution_end","toolName":"symmetry_resource_sync","isError":false}`,
				`{"type":"tool_execution_end","toolName":"symmetry_resource_sync"}`,
				`{"type":"tool_execution_start","toolName":"symmetry_resource_sync_lookalike"}`,
				`{"type":"tool_execution_end","toolName":"symmetry_resource_sync_lookalike","isError":true}`,
			}
			for _, frame := range frames {
				if err := process.sink.Handle(ctx, execution.Event{Stream: execution.Stdout, Data: []byte(frame + "\n")}); err != nil {
					t.Fatal(err)
				}
			}
			process.finish(execution.Result{PID: 42, ExitCode: 0})
			if _, err := started.Wait(ctx); err != nil {
				t.Fatal(err)
			}

			launchFailure := errors.New("fixture runner refused startup")
			bridge := newTestProviderBridge(t, func(context.Context, string, ProviderBridgeRequest) (ProviderBridgeResponse, error) {
				return ProviderBridgeResponse{}, errors.New("fixture must not execute a provider action")
			})
			endpoint, err := bridge.Start(ctx)
			if err != nil {
				t.Fatal(err)
			}
			grants := testProviderGrants()
			extension, err := MaterializeProviderBridgeExtension(t.TempDir(), grants, ctx)
			if err != nil {
				t.Fatal(err)
			}
			adapter.startProcess = func(ctx context.Context, _ execution.Invocation, sink execution.Sink) (nativeProcess, error) {
				prefix := `Error: Failed to load extension "`
				chunks := []string{
					"trailing text " + prefix + extension.Path + `": private-unanchored` + "\n",
					prefix + `/different.ts": private-unrelated` + "\n",
					piLoaderErrorColor + prefix[:12],
					prefix[12:] + extension.Path + `": private-loader-error ` + strings.Repeat("x", 4096) + "\x1b[39m\n",
				}
				for _, chunk := range chunks {
					if err := sink.Handle(ctx, execution.Event{Stream: execution.Stderr, Data: []byte(chunk)}); err != nil {
						t.Fatal(err)
					}
				}
				return nil, launchFailure
			}
			_, err = adapter.Start(ctx, harness.StartRequest{
				Workspace:      t.TempDir(),
				ProviderAccess: &protocol.ProviderAccess{Path: "/api/v1/provider-actions", Token: "private-token", Grants: grants},
				ProviderBridge: &harness.ProviderBridgeLaunch{URL: endpoint.URL, Nonce: endpoint.Nonce, Lifecycle: bridge, ExtensionPath: extension.Path, ExtensionSHA256: extension.SHA256},
			}, &recordingHarnessSink{})
			if !errors.Is(err, launchFailure) {
				t.Fatalf("startup diagnostics changed launch failure: %v", err)
			}
			printed := output()
			if !enabled {
				if printed != "" {
					t.Fatal("ordinary launch emitted diagnostics")
				}
				return
			}
			for _, step := range []string{"adapter_sync_tool_attempted", "adapter_sync_tool_refused_before_execution", "adapter_native_extension_load_failed"} {
				if strings.Count(printed, "Pi provider bridge: "+step+" run_id_sha256=") != 1 {
					t.Errorf("want exactly one %s decision", step)
				}
			}
			if strings.Contains(printed, "private-") || strings.Contains(printed, extension.Path) || strings.Contains(printed, endpoint.URL) || strings.Contains(printed, endpoint.Nonce) {
				t.Fatal("adapter diagnostics leaked fixture data")
			}
			t.Logf("%s", printed)
		})
	}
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
