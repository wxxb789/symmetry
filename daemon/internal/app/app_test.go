package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/app/apptest"
	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/notification"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

func TestActiveRunCanRenewAllowsStartingButRejectsClosedStates(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*runningRun)
		want   bool
	}{
		{name: "starting", mutate: func(active *runningRun) { active.starting = true }, want: true},
		{name: "stale", mutate: func(active *runningRun) { active.stale = true }, want: false},
		{name: "terminal", mutate: func(active *runningRun) { active.terminal = true }, want: false},
		{name: "renewal closed", mutate: func(active *runningRun) { active.leaseRenewalClosed = true }, want: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			active := &runningRun{process: &fakeProcess{}}
			test.mutate(active)
			if got := activeRunCanRenew(active); got != test.want {
				t.Fatalf("activeRunCanRenew() = %t, want %t for %s", got, test.want, test.name)
			}
		})
	}
}

func TestRunEnrollsOnceAndReusesPersistedIdentity(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("SYMMETRY_ENROLLMENT_TOKEN", "enrollment-token")
	control := &fakeControl{}
	enrollment := &fakeEnrollment{}
	value := testConfig(t)
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithCancel(context.Background())
		control.cancel = cancel
		if err := Run(ctx, value, withStore(store), withControl(control), withEnrollment(enrollment), withWorkspace(&fakeWorkspace{}), withStartProcess(failStart)); err != nil {
			t.Fatalf("Run() attempt %d: %v", attempt, err)
		}
	}
	if enrollment.calls != 1 {
		t.Fatalf("Enroll calls = %d, want 1", enrollment.calls)
	}
	if control.registerCalls != 2 {
		t.Fatalf("RegisterSession calls = %d, want 2", control.registerCalls)
	}
	if control.machineIDs[0] != "machine-1" || control.machineIDs[1] != "machine-1" {
		t.Fatalf("RegisterSession machine IDs = %#v", control.machineIDs)
	}
	identity, err := store.LoadIdentity()
	if err != nil || identity.MachineID != "machine-1" {
		t.Fatalf("LoadIdentity() = %#v, %v", identity, err)
	}
}

func TestRunAdvertisesConfiguredCapabilities(t *testing.T) {
	tests := []struct {
		name                string
		mode                config.InputMode
		providerAccess      bool
		wantStructuredInput bool
		wantProviderAccess  bool
	}{
		{name: "goal", mode: config.InputModeGoal},
		{name: "json without provider access", mode: config.InputModeJSON, wantStructuredInput: true},
		{name: "json with provider access", mode: config.InputModeJSON, providerAccess: true, wantStructuredInput: true, wantProviderAccess: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, err := state.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			control := &fakeControl{cancel: cancel}
			value := testConfig(t)
			profile := value.AgentProfiles[value.Runtime.AgentProfile]
			profile.InputMode = test.mode
			profile.ProviderAccess = test.providerAccess
			value.AgentProfiles[value.Runtime.AgentProfile] = profile
			if err := Run(ctx, value, withStore(store), withControl(control), withWorkspace(&fakeWorkspace{}), withStartProcess(failStart)); err != nil {
				t.Fatal(err)
			}
			if len(control.registrations) != 1 || len(control.registrations[0].Runtimes) != 1 {
				t.Fatalf("registrations = %#v", control.registrations)
			}
			capabilities := control.registrations[0].Runtimes[0].Capabilities
			if capabilities.StructuredInput != test.wantStructuredInput || capabilities.ProviderAccess != test.wantProviderAccess {
				t.Fatalf("capabilities = %#v", capabilities)
			}
		})
	}
}

func TestEnrollmentIntentSurvivesUnknownOutcomeAndRestart(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("SYMMETRY_ENROLLMENT_TOKEN", "enrollment-token")
	enrollment := &replayEnrollment{requests: make(chan enrollmentCall, 2)}
	firstContext, cancelFirst := context.WithCancel(context.Background())
	enrollment.fail = func() error {
		cancelFirst()
		return transportError("response lost")
	}
	first := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:           store,
			control:         &fakeControl{},
			enrollment:      enrollment,
			workspace:       &fakeWorkspace{},
			start:           failStart,
			clock:           time.Now,
			newID:           ids(),
			newMachineToken: func() (string, error) { return "persisted-machine-token", nil },
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := first.initialize(firstContext); err == nil {
		t.Fatal("first initialize succeeded after unknown enrollment outcome")
	}
	firstCall := <-enrollment.requests

	enrollment.fail = nil
	second := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:           store,
			control:         &fakeControl{},
			enrollment:      enrollment,
			workspace:       &fakeWorkspace{},
			start:           failStart,
			clock:           time.Now,
			newID:           ids(),
			newMachineToken: func() (string, error) { return "different-token", nil },
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := second.initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	secondCall := <-enrollment.requests
	if firstCall.idempotencyKey != secondCall.idempotencyKey || firstCall.request != secondCall.request {
		t.Fatalf("enrollment replay changed request: first=%#v second=%#v", firstCall, secondCall)
	}
	identity, err := store.LoadIdentity()
	if err != nil || identity.MachineToken != "persisted-machine-token" {
		t.Fatalf("identity = %#v, error = %v", identity, err)
	}
	if _, err := store.LoadEnrollmentIntent(); !state.IsNotFound(err) {
		t.Fatalf("enrollment intent error = %v, want deleted", err)
	}
}

func TestEnrollmentTokenMismatchKeepsIntentAndDoesNotPersistIdentity(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("SYMMETRY_ENROLLMENT_TOKEN", "enrollment-token")
	daemon := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:           store,
			control:         &fakeControl{},
			enrollment:      &fakeEnrollment{responseToken: "different-token"},
			workspace:       &fakeWorkspace{},
			start:           failStart,
			clock:           time.Now,
			newID:           ids(),
			newMachineToken: func() (string, error) { return "persisted-machine-token", nil },
		},
		running: make(map[state.RunKey]*runningRun),
	}
	err = daemon.initialize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "machine token does not match request") {
		t.Fatalf("initialize error = %v, want token mismatch", err)
	}
	if _, err := store.LoadIdentity(); !state.IsNotFound(err) {
		t.Fatalf("identity error = %v, want not found", err)
	}
	if _, err := store.LoadEnrollmentIntent(); err != nil {
		t.Fatalf("enrollment intent error = %v, want retained", err)
	}
}

func TestEnrollmentIntentCleanupFailureDoesNotBlockPersistedIdentity(t *testing.T) {
	dir := t.TempDir()
	store, err := state.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("SYMMETRY_ENROLLMENT_TOKEN", "enrollment-token")
	enrollment := &fakeEnrollment{beforeReturn: func() {
		path := filepath.Join(dir, "enrollment.json")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "block"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}}
	daemon := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:           store,
			control:         &fakeControl{},
			enrollment:      enrollment,
			workspace:       &fakeWorkspace{},
			start:           failStart,
			clock:           time.Now,
			newID:           ids(),
			newMachineToken: func() (string, error) { return "persisted-machine-token", nil },
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := daemon.initialize(context.Background()); err != nil {
		t.Fatalf("initialize after persisted identity = %v", err)
	}
	identity, err := store.LoadIdentity()
	if err != nil || identity.MachineID != "machine-1" || identity.MachineToken != "persisted-machine-token" {
		t.Fatalf("identity = %#v, error = %v", identity, err)
	}
}

func TestRunRejectsRegistrationLeaseBelowSafetyMinimum(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	control := &shortLeaseRegistrationControl{leaseDurationMS: 29_999}
	err = Run(context.Background(), testConfig(t), withStore(store), withControl(control), withWorkspace(&fakeWorkspace{}), withStartProcess(failStart))
	if err == nil || !strings.Contains(err.Error(), "lease duration must be at least 30000ms") {
		t.Fatalf("Run() error = %v, want minimum lease rejection", err)
	}
}

func TestRunPersistsClaimIntentBeforeClaimAndHandlesNotification(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	control := &fakeControl{
		assignment: protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "work"}},
		providerAccess: &protocol.ProviderAccess{
			Path: "/api/v1/provider-actions", Token: "provider-token",
			Grants: []protocol.ProviderGrant{{ResourceID: "resource-1", Provider: "github", Kind: "repository", Operations: []string{"resource.sync"}}},
		},
		beforeClaim: func() {
			journals, listErr := store.ListJournals()
			if listErr != nil || len(journals) != 1 || journals[0].LocalState != "claiming" {
				t.Errorf("journal before Claim = %#v, err = %v", journals, listErr)
			}
		},
		cancel: cancel,
	}
	workEnabled := make(chan struct{})
	control.workEnabled = workEnabled
	notifier := fakeNotifier{before: func() { close(workEnabled) }, hints: []notification.Hint{{Type: "work_available", RuntimeID: "runtime-1"}}}
	started := make(chan execution.Invocation, 1)
	start := func(_ context.Context, invocation execution.Invocation, sink execution.Sink) (Process, error) {
		started <- invocation
		if err := sink.Handle(context.Background(), execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("agent output")}); err != nil {
			return nil, err
		}
		return fakeProcess{result: execution.Result{ExitCode: 0, FinishedAt: time.Now().UTC()}}, nil
	}
	value := testConfig(t)
	profile := value.AgentProfiles[value.Runtime.AgentProfile]
	profile.InputMode = config.InputModeJSON
	profile.ProviderAccess = true
	value.AgentProfiles[value.Runtime.AgentProfile] = profile
	var logs bytes.Buffer
	err = Run(ctx, value, withStore(store), withControl(control), withWorkspace(&fakeWorkspace{}), withStartProcess(start), WithNotificationClient(notifier), WithLogWriter(&logs))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	select {
	case invocation := <-started:
		if invocation.Program != "agent" || invocation.Dir == "" {
			t.Fatalf("Invocation = %#v", invocation)
		}
		var input protocol.AgentInputRecord
		if err := json.Unmarshal(invocation.InitialInput, &input); err != nil {
			t.Fatal(err)
		}
		if input.ProviderAccess == nil || input.ProviderAccess.Path != "https://control.example.test/api/v1/provider-actions" || input.ProviderAccess.Token != "provider-token" {
			t.Fatalf("provider access input = %s", invocation.InitialInput)
		}
		if strings.Contains(strings.Join(invocation.Args, "\x00"), "provider-token") || strings.Contains(strings.Join(invocation.Env, "\x00"), "provider-token") {
			t.Fatalf("provider token leaked outside stdin: %#v", invocation)
		}
	default:
		t.Fatal("notification did not trigger assignment processing")
	}
	if control.claimCalls != 1 {
		t.Fatalf("Claim calls = %d, want 1", control.claimCalls)
	}
	if control.eventCalls != 1 {
		t.Fatalf("terminal run event calls = %d, want 1", control.eventCalls)
	}
	if strings.Contains(logs.String(), "provider-token") {
		t.Fatal("provider token was written to daemon logs")
	}
}

func TestJSONLWaitingInputTransitionsAndAcknowledges(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	_, err = store.SaveClaimIntent(state.ClaimIntent{Key: key, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-1", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveClaimGrant(key, protocol.ClaimResponse{RunID: "run-1", Generation: 1, ClaimID: "claim-1", LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}})
	if err != nil {
		t.Fatal(err)
	}
	process := &recordingProcess{}
	daemon := &daemon{store: store, config: testConfig(t), options: options{newID: ids(), clock: time.Now}, control: &fakeControl{}, running: map[state.RunKey]*runningRun{key: {process: process}}, slots: make(chan struct{}, 1)}
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("{\"type\":\"waiting_for_input\"}\n")}); err != nil {
		t.Fatal(err)
	}
	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "command-1", RunID: "run-1", Generation: 1, Kind: "provide_input", Payload: []byte(`{"answer":"yes"}`)})
	if got := string(process.input); got != "{\"type\":\"provide_input\",\"goal\":\"g\",\"input\":{\"answer\":\"yes\"}}\n" {
		t.Fatalf("input = %q", got)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "running" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "applied" || len(journal.PendingTransitions) != 2 || journal.PendingTransitions[0].State != "waiting_for_input" || journal.PendingTransitions[1].State != "running" {
		t.Fatalf("journal = %#v", journal)
	}
}

func TestWaitingInputDrainsThroughRunningAndTerminal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	api := &orderingControl{recordEvents: true}
	daemon := &daemon{
		store:     store,
		control:   api,
		workspace: &fakeWorkspace{},
		options:   options{newID: ids()},
		running:   map[state.RunKey]*runningRun{key: {process: process}},
	}
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("{\"type\":\"waiting_for_input\",\"question\":\"continue?\"}\n")}); err != nil {
		t.Fatal(err)
	}
	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: []byte(`{"answer":"yes"}`)})
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("{\"type\":\"progress\",\"message\":\"input_received\"}\n")}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}

	daemon.mu.Lock()
	delete(daemon.running, key)
	daemon.mu.Unlock()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatalf("flushRun() error = %v", err)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want deleted after terminal drain", err)
	}
	if got, want := api.calls, []string{"event:waiting_for_input", "transition:running", "ack:input-1", "event:progress", "transition:completed"}; !sameStrings(got, want) {
		t.Fatalf("flush calls = %#v, want %#v", got, want)
	}
}

func TestTerminalFlushDeliversQueuedEventsBeforeCompletion(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	persistWorkspacePath(t, store, key, "C:\\workspace")
	now := time.Now().UTC()
	nextID := ids()
	for index, kind := range []string{"summary", "finding"} {
		eventID, err := nextID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.QueueEvent(key, protocol.RunEvent{
			EventID:    eventID,
			Sequence:   int64(index + 1),
			Kind:       kind,
			OccurredAt: now.Add(time.Duration(index) * time.Millisecond),
			Payload:    json.RawMessage(`{"schema_version":1}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{
		TransitionID: "completed-1",
		State:        "completed",
		Payload:      json.RawMessage(`{"exit_code":0}`),
	}); err != nil {
		t.Fatal(err)
	}

	api := &orderingControl{recordEvents: true}
	daemon := &daemon{
		store:     store,
		control:   api,
		workspace: &fakeWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if got, want := api.calls, []string{"event:summary", "event:finding", "transition:completed"}; !sameStrings(got, want) {
		t.Fatalf("flush calls = %#v, want %#v", got, want)
	}
}

func TestTerminalEventTransientFailureBlocksTerminalAndSurvivesRestart(t *testing.T) {
	directory := t.TempDir()
	store, key := claimedStoreAt(t, directory)
	persistWorkspacePath(t, store, key, "C:\\workspace")
	now := time.Now().UTC()
	if _, err := store.QueueEvent(key, protocol.RunEvent{
		EventID:    "event-stable",
		Sequence:   1,
		Kind:       "summary",
		OccurredAt: now,
		Payload:    json.RawMessage(`{"summary":"durable"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{
		TransitionID: "terminal-stable",
		State:        "completed",
		Payload:      json.RawMessage(`{"exit_code":0}`),
	}); err != nil {
		t.Fatal(err)
	}

	api := &terminalEventRetryControl{failOnce: true}
	first := &daemon{
		store:     store,
		control:   api,
		workspace: &fakeWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite transient event delivery failure")
	}
	if api.terminalCalls != 0 {
		t.Fatalf("terminal calls = %d, want 0 while events remain pending", api.terminalCalls)
	}
	pending, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.PendingEvents) != 1 || pending.PendingEvents[0].EventID != "event-stable" {
		t.Fatalf("pending events = %#v, want stable event", pending.PendingEvents)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	restartedStore, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer restartedStore.Close()
	restarted := &daemon{
		store:     restartedStore,
		control:   api,
		workspace: &fakeWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	journal, err = restartedStore.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if got, want := api.eventIDs, [][]string{{"event-stable"}, {"event-stable"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("event IDs = %#v, want %#v", got, want)
	}
	if api.terminalCalls != 1 {
		t.Fatalf("terminal calls = %d, want 1 after event delivery", api.terminalCalls)
	}
}

func TestQueueWaitingForInputUsesOneIDAcrossLifecycleStates(t *testing.T) {
	for _, test := range []struct {
		name        string
		prepare     func(*testing.T, *state.Store, state.RunKey)
		transitions int
		localState  string
		wantEventID string
		wantQueueID bool
	}{
		{
			name: "running queues shared event and transition ID",
			prepare: func(t *testing.T, store *state.Store, key state.RunKey) {
				t.Helper()
				if _, err := store.SetLocalState(key, "running"); err != nil {
					t.Fatal(err)
				}
			},
			transitions: 1,
			localState:  "waiting_for_input",
			wantEventID: "waiting-id",
			wantQueueID: true,
		},
		{
			name: "terminal keeps telemetry when a second ID would fail",
			prepare: func(t *testing.T, store *state.Store, key state.RunKey) {
				t.Helper()
				if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
			},
			transitions: 1,
			localState:  "terminal_pending",
			wantEventID: "waiting-id",
		},
		{
			name: "delivered keeps telemetry when a second ID would fail",
			prepare: func(t *testing.T, store *state.Store, key state.RunKey) {
				t.Helper()
				if _, err := store.SetLocalState(key, "waiting_for_input"); err != nil {
					t.Fatal(err)
				}
			},
			localState:  "waiting_for_input",
			wantEventID: "waiting-id",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			if test.prepare != nil {
				test.prepare(t, store, key)
			}
			calls := 0
			daemon := &daemon{store: store, options: options{newID: func() (string, error) {
				calls++
				if calls > 1 {
					return "", errors.New("unexpected second ID allocation")
				}
				return "waiting-id", nil
			}}}
			if err := daemon.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input"}`), time.Now().UTC()); err != nil {
				t.Fatalf("queueWaitingForInput() error = %v", err)
			}
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || journal.LocalState != test.localState || len(journal.PendingEvents) != 1 || journal.PendingEvents[0].EventID != test.wantEventID || len(journal.PendingTransitions) != test.transitions {
				t.Fatalf("journal = %#v, ID calls = %d", journal, calls)
			}
			if test.wantQueueID && journal.PendingTransitions[0].TransitionID != journal.PendingEvents[0].EventID {
				t.Fatalf("event ID = %q, transition ID = %q", journal.PendingEvents[0].EventID, journal.PendingTransitions[0].TransitionID)
			}
		})
	}
}

func TestMarkRunningRejectsTerminalPendingJournal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	terminal, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}}
	if err := daemon.markRunning(key); err == nil {
		t.Fatal("markRunning() succeeded after terminal transition")
	}
	loaded, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LocalState != terminal.LocalState || len(loaded.PendingTransitions) != 1 || len(terminal.PendingTransitions) != 1 || loaded.PendingTransitions[0].TransitionID != terminal.PendingTransitions[0].TransitionID || loaded.PendingTransitions[0].State != terminal.PendingTransitions[0].State || string(loaded.PendingTransitions[0].Payload) != string(terminal.PendingTransitions[0].Payload) {
		t.Fatalf("terminal journal mutated by markRunning(): %#v", loaded)
	}
}

func TestJSONLUnknownTypeIsStoredAsAgentEvent(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	_, err = store.SaveClaimIntent(state.ClaimIntent{Key: key, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-1", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveClaimGrant(key, protocol.ClaimResponse{RunID: "run-1", Generation: 1, ClaimID: "claim-1", LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}})
	if err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}}
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("{\"type\":\"custom\"}\n")}); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 1 || journal.PendingEvents[0].Kind != "agent_event" {
		t.Fatalf("events = %#v", journal.PendingEvents)
	}
}

func TestClaimRetryReusesPersistedClaimID(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	control := &fakeControl{claimErr: &control.APIError{Code: control.StateConflict}}
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   control,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace: &fakeWorkspace{},
		start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			return fakeProcess{result: execution.Result{}}, nil
		},
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	assignment := protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}}
	daemon.startAssignment(context.Background(), assignment)
	daemon.workers.Wait()
	control.claimErr = nil
	daemon.startAssignment(context.Background(), assignment)
	daemon.workers.Wait()
	if len(control.claimIDs) != 2 || control.claimIDs[0] != control.claimIDs[1] {
		t.Fatalf("claim IDs = %#v, want a stable retry ID", control.claimIDs)
	}
}

func TestLegacyClaimExpiryRejectsProcessBeforeWorkspaceOrProcessStart(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 9, 15, 1, 2, 3, 0, time.UTC)
	workspaceService := &countingWorkspace{}
	startCalls := 0
	control := &fixedClaimControl{
		fakeControl: &fakeControl{},
		response: protocol.ClaimResponse{
			LeaseExpiresAt: now.Add(leaseSafetyMargin),
			Work:           protocol.Work{Goal: "work"},
		},
	}
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   control,
		workspace: workspaceService,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			startCalls++
			return fakeProcess{result: execution.Result{}}, nil
		},
		options: options{
			newID:      ids(),
			clock:      func() time.Time { return now },
			localClock: func() time.Time { return now },
		},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}

	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: control.response.Work})
	daemon.workers.Wait()

	if workspaceService.prepareCalls != 0 || startCalls != 0 {
		t.Fatalf("unsafe legacy claim caused side effects: workspace prepares=%d process starts=%d", workspaceService.prepareCalls, startCalls)
	}
	journal, err := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || len(journal.PendingTransitions) == 0 || journal.PendingTransitions[len(journal.PendingTransitions)-1].State != "failed" {
		t.Fatalf("journal = %#v, want a durable failed transition", journal)
	}
}

func TestClaimAdmissionInputFailsClosedBeforeWorkspaceOrProcessStart(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	providerAccess := claimAdmissionProviderAccess()

	for _, test := range []struct {
		name    string
		input   json.RawMessage
		restart bool
	}{
		{name: "mixed null marker survives replay and restart", input: json.RawMessage(`{"admission_id":"legacy","goal_admission":null}`), restart: true},
		{name: "mixed object marker", input: json.RawMessage(`{"admission_id":"legacy","goal_admission":{}}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			storeDirectory := filepath.Join(root, "store")
			stateDirectory := filepath.Join(root, "daemon")
			store, err := state.New(storeDirectory)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			work := protocol.Work{Goal: "work", AgentProfile: "local", Workspace: "local", Input: test.input}
			client, requests, transitions := claimAdmissionControlClient(t, now, protocol.ClaimResponse{Work: work, ProviderAccess: providerAccess})
			workspaceService := &countingWorkspace{}
			startCalls := 0
			app := claimAdmissionDaemon(t, now, store, client, stateDirectory, workspaceService, &startCalls)

			journal := startClaimAdmissionRun(t, app, work)
			wantFence := protocol.Fence{RuntimeID: "runtime-1", RuntimeEpoch: 1, Generation: 1, ClaimID: "id-1", LeaseToken: "lease-1"}
			if journal.Fence() != wantFence || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].Fence != wantFence {
				t.Fatalf("invalid admission journal/fence = %#v, want exactly one transition with %#v", journal, wantFence)
			}
			if journal.LocalState != "terminal_pending" || journal.Work.AgentProfile != "local" || journal.Work.Workspace != "local" || !bytes.Equal(journal.Work.Input, test.input) {
				t.Fatalf("invalid admission was not classified from the durable claim grant: %#v", journal)
			}
			var failure map[string]any
			if err := json.Unmarshal(journal.PendingTransitions[0].Payload, &failure); err != nil {
				t.Fatal(err)
			}
			if journal.TerminalState != "failed" || failure["stage"] != "invalid_admission" {
				t.Fatalf("mixed admission failure = %#v, journal=%#v", failure, journal)
			}
			assertClaimAdmissionNoEffects(t, store, journal, workspaceService, startCalls, stateDirectory)
			if got := len(requests); got != 1 {
				t.Fatalf("control requests = %d, want claim only", got)
			}

			app.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: work})
			app.workers.Wait()
			if got := len(requests); got != 1 {
				t.Fatalf("same-process replay repeated claim: %d requests", got)
			}
			if replayed, err := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1}); err != nil || len(replayed.PendingTransitions) != 1 {
				t.Fatalf("same-process replay journal = %#v, error=%v", replayed, err)
			}

			if test.restart {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := state.New(storeDirectory)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				restarted := claimAdmissionDaemon(t, now, reopened, client, stateDirectory, workspaceService, &startCalls)
				restarted.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: work})
				restarted.workers.Wait()
				replayed, err := reopened.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
				if err != nil || len(replayed.PendingTransitions) != 1 || replayed.Fence() != wantFence || len(requests) != 1 {
					t.Fatalf("restart replay journal=%#v requests=%d error=%v", replayed, len(requests), err)
				}
				assertClaimAdmissionNoEffects(t, reopened, replayed, workspaceService, startCalls, stateDirectory)
				key := state.RunKey{RunID: "run-1", Generation: 1}
				restarted.running[key] = &runningRun{cleanupBlocked: true}
				if err := restarted.flushRun(context.Background(), replayed); err != nil {
					t.Fatalf("flush durable invalid admission: %v", err)
				}
				delivered, err := reopened.LoadJournal(key)
				if err != nil {
					t.Fatal(err)
				}
				if len(delivered.PendingTransitions) != 0 || delivered.TerminalVerdict != state.TerminalVerdictAccepted || len(requests) != 2 || len(transitions) != 1 {
					t.Fatalf("delivered invalid admission journal=%#v requests=%d transitions=%d", delivered, len(requests), len(transitions))
				}
				transition := <-transitions
				if transition.TransitionID != replayed.PendingTransitions[0].TransitionID || transition.Fence != wantFence || !bytes.Equal(transition.Payload, replayed.PendingTransitions[0].Payload) {
					t.Fatalf("replayed transition=%#v want=%#v", transition, replayed.PendingTransitions[0])
				}
				if err := restarted.flushRun(context.Background(), delivered); err != nil || len(requests) != 2 {
					t.Fatalf("delivered replay repeated transition: requests=%d error=%v", len(requests), err)
				}
			}
		})
	}

	t.Run("claim grant write failure stops before parsing and effects", func(t *testing.T) {
		root := t.TempDir()
		store, err := state.New(filepath.Join(root, "store"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		work := protocol.Work{Goal: "work", AgentProfile: "local", Workspace: "local", Input: json.RawMessage(`{"admission_id":"legacy","goal_admission":null}`)}
		if _, err := store.SaveClaimIntent(state.ClaimIntent{
			Key: state.RunKey{RunID: "run-1", Generation: 1}, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1,
			ClaimID: "claim-fixed", LocalState: "claiming", Work: work, WorkspaceBindingKey: "local",
		}); err != nil {
			t.Fatal(err)
		}
		client, requests, _ := claimAdmissionControlClient(t, now, protocol.ClaimResponse{Work: work, ProviderAccess: providerAccess})
		workspaceService := &countingWorkspace{}
		startCalls := 0
		writeAttempts := 0
		restore := store.SetAtomicWriterForTesting(func(string, []byte) error {
			writeAttempts++
			return errors.New("injected claim grant write failure")
		})
		app := claimAdmissionDaemon(t, now, store, client, filepath.Join(root, "daemon"), workspaceService, &startCalls)
		app.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: work})
		app.workers.Wait()
		restore()
		journal, err := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
		if err != nil {
			t.Fatal(err)
		}
		if writeAttempts != 1 || journal.LocalState != "claiming" || journal.LeaseToken != "" || len(journal.PendingTransitions) != 0 {
			t.Fatalf("claim grant failure journal=%#v write attempts=%d", journal, writeAttempts)
		}
		if workspaceService.prepareCalls != 0 || startCalls != 0 || len(requests) != 1 {
			t.Fatalf("claim grant failure effects: prepares=%d starts=%d requests=%d", workspaceService.prepareCalls, startCalls, len(requests))
		}
	})

	t.Run("bad resume reservation fails before deterministic validation", func(t *testing.T) {
		admission, present, err := parseAdmissionInput(validAdmissionInput())
		if err != nil || !present {
			t.Fatalf("parse admission: present=%t error=%v", present, err)
		}
		validationTaskID := "00000000-0000-4000-8000-000000000006"
		requestedSessionID := "00000000-0000-4000-8000-000000000007"
		reservedSessionID := "00000000-0000-4000-8000-000000000008"
		bindingID := "00000000-0000-4000-8000-000000000009"
		admission.Purpose = protocol.AdmissionPurposeValidate
		admission.ValidationOfTaskID = &validationTaskID
		admission.SessionMode = protocol.SessionModeResume
		admission.RequestedSessionID = &requestedSessionID
		input, err := json.Marshal(admission)
		if err != nil {
			t.Fatal(err)
		}
		work := protocol.Work{Goal: "validate", AgentProfile: "local", Workspace: "local", Input: input}
		client, requests, _ := claimAdmissionControlClient(t, now, protocol.ClaimResponse{Work: work, HarnessSessionID: &reservedSessionID, HarnessBindingID: &bindingID})
		root := t.TempDir()
		store, err := state.New(filepath.Join(root, "store"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		workspaceService := &countingWorkspace{}
		startCalls := 0
		app := claimAdmissionDaemon(t, now, store, client, filepath.Join(root, "daemon"), workspaceService, &startCalls)
		journal := startClaimAdmissionRun(t, app, work)
		if len(journal.PendingTransitions) != 1 {
			t.Fatalf("bad reservation transitions = %#v", journal.PendingTransitions)
		}
		var failure map[string]string
		if err := json.Unmarshal(journal.PendingTransitions[0].Payload, &failure); err != nil {
			t.Fatal(err)
		}
		if failure["stage"] != "goal_admission" || failure["reason"] != string(protocol.TaskResultReasonResumeRejected) || !strings.Contains(failure["error"], "same harness session") || strings.Contains(failure["error"], "deterministic artifact validation") {
			t.Fatalf("bad reservation failure = %#v", failure)
		}
		if workspaceService.prepareCalls != 0 || startCalls != 0 || len(requests) != 1 {
			t.Fatalf("bad reservation effects: prepares=%d starts=%d requests=%d", workspaceService.prepareCalls, startCalls, len(requests))
		}
	})

	t.Run("legacy marker keeps legacy process path", func(t *testing.T) {
		work := protocol.Work{Goal: "legacy", AgentProfile: "local", Workspace: "local", Input: json.RawMessage(`{"goal_admission":["legacy"]}`)}
		client, requests, _ := claimAdmissionControlClient(t, now, protocol.ClaimResponse{Work: work})
		root := t.TempDir()
		store, err := state.New(filepath.Join(root, "store"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		workspaceService := &countingWorkspace{}
		startCalls := 0
		app := claimAdmissionDaemon(t, now, store, client, filepath.Join(root, "daemon"), workspaceService, &startCalls)
		journal := startClaimAdmissionRun(t, app, work)
		if workspaceService.prepareCalls != 1 || startCalls != 1 || len(requests) != 1 {
			t.Fatalf("legacy path effects: prepares=%d starts=%d requests=%d", workspaceService.prepareCalls, startCalls, len(requests))
		}
		for _, transition := range journal.PendingTransitions {
			if strings.Contains(string(transition.Payload), `"stage":"invalid_admission"`) {
				t.Fatalf("legacy marker was rejected as admission: %#v", journal)
			}
		}
	})
}

func claimAdmissionControlClient(t *testing.T, now time.Time, template protocol.ClaimResponse) (*control.Client, <-chan string, <-chan protocol.StateTransitionRequest) {
	t.Helper()
	requests := make(chan string, 16)
	transitions := make(chan protocol.StateTransitionRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- request.URL.Path
		if request.Method != http.MethodPut {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(request.URL.Path, "/api/v1/runs/run-1/claims/"):
			claimID := request.URL.Path[strings.LastIndexByte(request.URL.Path, '/')+1:]
			response := template
			response.RunID = "run-1"
			response.TaskID = "task-1"
			response.Generation = 1
			response.ClaimID = claimID
			response.LeaseToken = "lease-1"
			response.LeaseExpiresAt = now.Add(time.Minute)
			response.LeaseRemainingMS = 60_000
			if err := json.NewEncoder(writer).Encode(response); err != nil {
				t.Errorf("encode claim response: %v", err)
			}
		case strings.HasPrefix(request.URL.Path, "/api/v1/runs/run-1/transitions/"):
			var body struct {
				protocol.Fence
				State   string          `json:"state"`
				Payload json.RawMessage `json:"payload"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			transition := protocol.StateTransitionRequest{
				Fence:        body.Fence,
				TransitionID: request.URL.Path[strings.LastIndexByte(request.URL.Path, '/')+1:],
				State:        body.State,
				Payload:      body.Payload,
			}
			transitions <- transition
			response := protocol.Run{
				RunID: "run-1", TaskID: "task-1", RuntimeID: body.RuntimeID, Generation: body.Generation,
				State: body.State, ClaimID: body.ClaimID, LeaseToken: body.LeaseToken, LeaseExpiresAt: now.Add(time.Minute),
				Result: json.RawMessage(`null`), Failure: body.Payload,
			}
			if err := json.NewEncoder(writer).Encode(response); err != nil {
				t.Errorf("encode transition response: %v", err)
			}
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, requests, transitions
}

func claimAdmissionDaemon(t *testing.T, now time.Time, store *state.Store, client ControlAPI, stateDirectory string, workspaceService *countingWorkspace, startCalls *int) *daemon {
	t.Helper()
	value := testConfig(t)
	value.StateDir = stateDirectory
	value.Runtime.RepositoryResourceID = "00000000-0000-4000-8000-000000000005"
	return &daemon{
		config:    value,
		store:     store,
		control:   client,
		workspace: workspaceService,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			(*startCalls)++
			return fakeProcess{result: execution.Result{}}, nil
		},
		options: options{
			newID:      ids(),
			clock:      func() time.Time { return now },
			localClock: func() time.Time { return now },
		},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
}

func startClaimAdmissionRun(t *testing.T, daemon *daemon, work protocol.Work) state.RunJournal {
	t.Helper()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: work})
	daemon.workers.Wait()
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

func assertClaimAdmissionNoEffects(t *testing.T, store *state.Store, journal state.RunJournal, workspaceService *countingWorkspace, startCalls int, stateDirectory string) {
	t.Helper()
	if workspaceService.prepareCalls != 0 || startCalls != 0 {
		t.Fatalf("admission boundary caused side effects: workspace prepares=%d process starts=%d", workspaceService.prepareCalls, startCalls)
	}
	if journal.WorkspaceRecoveryRequired || journal.WorkspacePath != "" || journal.PID != 0 || journal.ProcessIdentity != "" {
		t.Fatalf("admission boundary persisted workspace/process ownership: %#v", journal)
	}
	if sessions, err := store.ListGoalSessions(); err != nil || len(sessions) != 0 {
		t.Fatalf("admission boundary persisted native sessions: %#v, error=%v", sessions, err)
	}
	if _, err := os.Stat(filepath.Join(stateDirectory, "generated")); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("admission boundary materialized provider bridge files: %v", err)
	}
}

func claimAdmissionProviderAccess() *protocol.ProviderAccess {
	return &protocol.ProviderAccess{
		Path: "/api/v1/provider-actions", Token: "provider-token",
		Grants: []protocol.ProviderGrant{{
			ResourceID: "00000000-0000-4000-8000-000000000005",
			Provider:   "github", Kind: "repository", Operations: []string{"resource.sync"},
		}},
	}
}

func TestCommandAcknowledgementIsIdempotentAndUsesAllowedOutcomes(t *testing.T) {
	store, key := claimedStore(t)
	if _, err := store.SetLocalState(key, "waiting_for_input"); err != nil {
		t.Fatal(err)
	}
	process := &recordingProcess{}
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	t.Cleanup(func() { _ = store.Close() })
	command := protocol.Command{CommandID: "command-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: []byte(`{"answer":"yes"}`)}
	daemon.handleCommand(context.Background(), command)
	daemon.handleCommand(context.Background(), command)
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(process.input); got != "{\"type\":\"provide_input\",\"goal\":\"g\",\"input\":{\"answer\":\"yes\"}}\n" {
		t.Fatalf("input = %q, want one write", got)
	}
	if len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("acknowledgements = %#v", journal.PendingCommandAcknowledgements)
	}

	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "command-2", RunID: key.RunID, Generation: key.Generation, Kind: "unknown"})
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := journal.PendingCommandAcknowledgements[1].Outcome; got != "rejected" {
		t.Fatalf("unknown command outcome = %q, want rejected", got)
	}
}

func TestProvideInputPersistsIntentBeforeStdinWrite(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	digest, err := canonicalInputDigest(command.Payload)
	if err != nil {
		t.Fatal(err)
	}
	process := &recordingProcess{beforeWrite: func() {
		journal, loadErr := store.LoadJournal(key)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		intent := journal.InputCommandIntent
		if journal.LocalState != "waiting_for_input" || intent == nil || intent.CommandID != command.CommandID || intent.PayloadDigest != digest || intent.RunningTransitionID == "" || intent.AckID == "" || intent.Outcome != "" || intent.AcknowledgementDelivered || len(journal.PendingCommandAcknowledgements) != 0 {
			t.Fatalf("journal before stdin write = %#v", journal)
		}
	}}
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	if !daemon.handleCommand(context.Background(), command) {
		t.Fatal("provide_input was not completed")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if process.writes != 1 || journal.LocalState != "running" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "applied" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].TransitionID != journal.InputCommandIntent.RunningTransitionID || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != journal.InputCommandIntent.AckID {
		t.Fatalf("journal after stdin write = %#v, writes = %d", journal, process.writes)
	}
}

func TestProvideInputDoesNotReplayUnresolvedIntent(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	digest, err := canonicalInputDigest(command.Payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: command.CommandID, PayloadDigest: digest, RunningTransitionID: "running-1", AckID: "ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	process := &recordingProcess{}
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	if !daemon.handleCommand(context.Background(), command) {
		t.Fatal("unresolved command did not converge")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if process.writes != 0 || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "failed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != intent.AckID || journal.PendingCommandAcknowledgements[0].Outcome != "failed" {
		t.Fatalf("unresolved command replay = %#v, writes = %d", journal, process.writes)
	}
}

func TestRecoverUnresolvedInputAfterWriteTerminatesAndDoesNotReplay(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	digest, err := canonicalInputDigest(command.Payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: command.CommandID, PayloadDigest: digest, RunningTransitionID: "running-1", AckID: "ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	process := &recordingProcess{}
	if err := process.WriteInputContext(context.Background(), []byte(`already written`)); err != nil {
		t.Fatal(err)
	}
	terminated := false
	daemon := &daemon{
		store: store,
		options: options{
			newID: ids(),
			terminatePersist: func(pid int, identity string) error {
				if pid != 71 || identity != "agent:71" {
					t.Fatalf("persisted process = (%d, %q)", pid, identity)
				}
				terminated = true
				return nil
			},
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := daemon.recoverUnresolvedInputIntents(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !terminated || process.writes != 1 || journal.LocalState != "terminal_pending" || journal.TerminalState != "failed" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "failed" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "failed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != intent.AckID || journal.PendingCommandAcknowledgements[0].Outcome != "failed" {
		t.Fatalf("recovered journal = %#v, terminated = %t, writes = %d", journal, terminated, process.writes)
	}
	if _, err := store.ResolveTerminal(key, state.TerminalVerdictAccepted, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTransitionsDelivered(key, []string{journal.PendingTransitions[0].TransitionID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnterCleanupPending(key); err == nil {
		t.Fatal("cleanup bypassed the failed input acknowledgement")
	}
	if _, err := store.MarkCommandAcknowledgementsDelivered(key, []string{intent.AckID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnterCleanupPending(key); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeRecoversPersistedInputIntentWithoutReplayingStdin(t *testing.T) {
	directory := t.TempDir()
	store, key := claimedStoreAt(t, directory)
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	digest, err := canonicalInputDigest(command.Payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: command.CommandID, PayloadDigest: digest, RunningTransitionID: "running-1", AckID: "ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	original := &recordingProcess{}
	if err := original.WriteInputContext(context.Background(), []byte(`already written`)); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	recoveredStore, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveredStore.Close()
	terminated := false
	daemon := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:     recoveredStore,
			control:   &fakeControl{},
			workspace: &fakeWorkspace{},
			start:     failStart,
			clock:     time.Now,
			newID:     ids(),
			terminatePersist: func(pid int, identity string) error {
				if pid != 71 || identity != "agent:71" {
					t.Fatalf("persisted process = (%d, %q)", pid, identity)
				}
				terminated = true
				return nil
			},
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := daemon.initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := recoveredStore.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	replacement := &recordingProcess{}
	daemon.running[key] = &runningRun{process: replacement}
	if !daemon.handleCommand(context.Background(), command) {
		t.Fatal("replayed command was not recognized from its durable receipt")
	}
	if !terminated || replacement.writes != 0 || journal.LocalState != "terminal_pending" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "failed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != intent.AckID {
		t.Fatalf("recovered journal = %#v, terminated = %t, replacement writes = %d", journal, terminated, replacement.writes)
	}
}

func TestRunRestartDrainsAppliedInputOutboxBeforeRegistrationThenFailsTerminal(t *testing.T) {
	directory := t.TempDir()
	store, key := claimedStoreAt(t, directory)
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 4, 1, 2, 3, 0, time.UTC)
	beforeInput := protocol.RunEvent{EventID: "event-before-input", Sequence: 1, Kind: "waiting_for_input", OccurredAt: now, Payload: json.RawMessage(`{}`)}
	if _, err := store.QueueEvent(key, beforeInput); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"answer":"yes"}`)
	digest, err := canonicalInputDigest(payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: "input-1", PayloadDigest: digest, RunningTransitionID: "running-after-input", AckID: "input-ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.CompleteProvideInput(key, intent.CommandID, intent.PayloadDigest, "applied"); err != nil {
		t.Fatal(err)
	}
	afterInput := protocol.RunEvent{EventID: "event-after-input", Sequence: 2, Kind: "waiting_for_input", OccurredAt: now.Add(time.Second), Payload: json.RawMessage(`{}`)}
	if _, err := store.QueueEvent(key, afterInput); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueTransition(key, protocol.StateTransitionRequest{TransitionID: "waiting-after-input", State: "waiting_for_input", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	persistedOrdinaryTransitions, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(persistedOrdinaryTransitions.PendingTransitions) != 2 {
		t.Fatalf("persisted ordinary transitions = %#v, want running and waiting transitions", persistedOrdinaryTransitions.PendingTransitions)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	recoveredStore, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveredStore.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := &restartRecoveryControl{registeredEpoch: 2}
	cleaner := &restartRecoveryWorkspace{store: recoveredStore, key: key, cancel: cancel, observed: make(chan state.RunJournal, 1)}
	startCalls := 0
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, testConfig(t), withStore(recoveredStore), withControl(api), withWorkspace(cleaner), withStartProcess(func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			startCalls++
			return nil, errors.New("restart recovery must not start an agent")
		}), WithLogWriter(io.Discard))
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(testHangGuard):
		cancel()
		t.Fatal("restart recovery did not converge")
	}

	select {
	case journal := <-cleaner.observed:
		if journal.LocalState != "cleanup_pending" || journal.TerminalState != "failed" || journal.TerminalVerdict != state.TerminalVerdictAccepted || journal.InputCommandIntent == nil || !journal.InputCommandIntent.AcknowledgementDelivered {
			t.Fatalf("terminal journal before cleanup = %#v", journal)
		}
	case <-time.After(testHangGuard):
		t.Fatal("failed terminal was not durably queued before cleanup")
	}
	if _, err := recoveredStore.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want removed after restart cleanup", err)
	}
	if startCalls != 0 || api.claimCalls != 0 {
		t.Fatalf("restart recovery started=%d claimed=%d, want zero", startCalls, api.claimCalls)
	}
	if got, want := api.callsSnapshot(), []string{
		"event:event-before-input",
		"transition:running",
		"ack:input-1:applied:input-ack-1",
		"event:event-after-input",
		"transition:waiting_for_input",
		"register",
		"transition:failed",
	}; !sameStrings(got, want) {
		t.Fatalf("restart recovery calls = %#v, want %#v", got, want)
	}
	ordinaryTransitions := api.ordinaryTransitionsSnapshot()
	if len(ordinaryTransitions) != len(persistedOrdinaryTransitions.PendingTransitions) {
		t.Fatalf("ordinary transition count = %d, want %d", len(ordinaryTransitions), len(persistedOrdinaryTransitions.PendingTransitions))
	}
	wantOldFence := protocol.Fence{RuntimeID: "runtime-1", RuntimeEpoch: 1, Generation: key.Generation, ClaimID: "claim-1", LeaseToken: "lease"}
	for index, want := range persistedOrdinaryTransitions.PendingTransitions {
		got := ordinaryTransitions[index]
		if got.TransitionID != want.TransitionID || got.State != want.State || !bytes.Equal(got.Payload, want.Payload) || got.Fence != want.Fence || got.Fence != wantOldFence {
			t.Fatalf("ordinary transition %d = %#v, want persisted %#v with old fence %#v", index, got, want, wantOldFence)
		}
	}
	if api.failedTransition.Fence.RuntimeEpoch != 1 || api.failedTransition.Fence.RuntimeID != "runtime-1" {
		t.Fatalf("failed terminal fence = %#v, want old epoch", api.failedTransition.Fence)
	}
	var failure map[string]string
	if err := json.Unmarshal(api.failedTransition.Payload, &failure); err != nil || failure["stage"] != "daemon_restart" || failure["error"] != "input command recovery cannot safely replay stdin" {
		t.Fatalf("failed terminal payload = %s, error = %v", api.failedTransition.Payload, err)
	}
	if api.inputAcknowledgement.AckID != intent.AckID || api.inputAcknowledgement.Outcome != "applied" || api.inputAcknowledgement.Fence.RuntimeEpoch != 1 {
		t.Fatalf("input acknowledgement = %#v, want preserved old-epoch applied acknowledgement", api.inputAcknowledgement)
	}
}

func TestRestartInputRecoveryRetryDelayUsesFallbackAndMinimumCadence(t *testing.T) {
	t.Run("malformed success response uses fallback", func(t *testing.T) {
		err := malformedControlResponseError(t)
		var responseError *control.ResponseError
		if !errors.As(err, &responseError) {
			t.Fatalf("error = %T %v, want *control.ResponseError", err, err)
		}
		fallback := 7 * time.Second
		delay, retryable := restartInputRecoveryRetryDelay(context.Background(), err, fallback)
		if !retryable || delay != fallback {
			t.Fatalf("retry delay = (%s, %t), want (%s, true)", delay, retryable, fallback)
		}
	})

	t.Run("explicit zero retry after is clamped", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Retry-After", "0")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = writer.Write([]byte(`{"error":{"code":"rate_limited","message":"retry"}}`))
		}))
		defer server.Close()
		client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Dispatch(context.Background(), "runtime-1", 1)
		if err == nil {
			t.Fatal("Dispatch() error = nil, want HTTP 429")
		}
		delay, retryable := restartInputRecoveryRetryDelay(context.Background(), err, 7*time.Second)
		if !retryable || delay != minimumInterval {
			t.Fatalf("retry delay = (%s, %t), want (%s, true)", delay, retryable, minimumInterval)
		}
	})

	t.Run("subsecond retry after is clamped", func(t *testing.T) {
		delay, retryable := restartInputRecoveryRetryDelay(context.Background(), &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: time.Nanosecond}, 7*time.Second)
		if !retryable || delay != minimumInterval {
			t.Fatalf("retry delay = (%s, %t), want (%s, true)", delay, retryable, minimumInterval)
		}
	})
}

func TestRestartInputRecoveryDoesNotRegisterUntilMalformedResponseDrainSucceeds(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"answer":"yes"}`)
	digest, err := canonicalInputDigest(payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: "input-1", PayloadDigest: digest, RunningTransitionID: "running-after-input", AckID: "input-ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.CompleteProvideInput(key, intent.CommandID, intent.PayloadDigest, "applied"); err != nil {
		t.Fatal(err)
	}

	timers := make(chan *manualDeadlineTimer, 1)
	api := &restartRecoveryControl{registeredEpoch: 2, ordinaryErrors: []error{malformedControlResponseError(t)}}
	restarted := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:     store,
			control:   api,
			workspace: &fakeWorkspace{},
			start:     failStart,
			clock:     time.Now,
			newID:     ids(),
			newTimer: func(delay time.Duration) deadlineTimer {
				timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: delay}
				timers <- timer
				return timer
			},
		},
		running: make(map[state.RunKey]*runningRun),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- restarted.initialize(ctx) }()

	var timer *manualDeadlineTimer
	select {
	case timer = <-timers:
	case <-time.After(testHangGuard):
		t.Fatal("restart recovery did not schedule a retry")
	}
	if timer.delay != minimumInterval {
		t.Fatalf("restart retry delay = %s, want %s", timer.delay, minimumInterval)
	}
	if got, want := api.callsSnapshot(), []string{"transition:running"}; !sameStrings(got, want) {
		t.Fatalf("calls before successful drain = %#v, want %#v", got, want)
	}
	timer.channel <- time.Now()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("initialize error = %v", err)
		}
	case <-time.After(testHangGuard):
		t.Fatal("restart recovery did not complete after a successful drain")
	}
	if got, want := api.callsSnapshot(), []string{"transition:running", "transition:running", "ack:input-1:applied:input-ack-1", "register"}; !sameStrings(got, want) {
		t.Fatalf("calls after successful drain = %#v, want %#v", got, want)
	}
}

func malformedControlResponseError(t *testing.T) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"`))
	}))
	t.Cleanup(server.Close)
	client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Dispatch(context.Background(), "runtime-1", 1)
	if err == nil {
		t.Fatal("Dispatch() error = nil, want malformed success response error")
	}
	return err
}

func TestRestartInputRecoveryOwnershipLossQueuesTerminalBeforeCleanup(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 4, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-before-input", Sequence: 1, Kind: "waiting_for_input", OccurredAt: now, Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"answer":"yes"}`)
	digest, err := canonicalInputDigest(payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: "input-1", PayloadDigest: digest, RunningTransitionID: "running-after-input", AckID: "input-ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.CompleteProvideInput(key, intent.CommandID, intent.PayloadDigest, "applied"); err != nil {
		t.Fatal(err)
	}
	api := &restartRecoveryControl{registeredEpoch: 2, ordinaryErr: &control.APIError{StatusCode: http.StatusConflict, Code: control.OwnershipLost}, terminalErr: &control.APIError{StatusCode: http.StatusConflict, Code: control.OwnershipLost}}
	daemon := &daemon{
		config:  testConfig(t),
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{store: store, control: api, workspace: &fakeWorkspace{}, start: failStart, clock: func() time.Time { return now }, newID: ids()},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := daemon.initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "terminal_pending" || journal.TerminalState != "failed" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "applied" || journal.InputCommandIntent.AcknowledgementDelivered || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != intent.AckID {
		t.Fatalf("ownership-loss fallback journal = %#v", journal)
	}
	if got, want := api.callsSnapshot(), []string{"event:event-before-input", "register"}; !sameStrings(got, want) {
		t.Fatalf("calls before terminal fallback delivery = %#v, want %#v", got, want)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil || !control.IsOwnershipLost(err) {
		t.Fatalf("terminal fallback delivery error = %v, want ownership_lost", err)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want cleanup after conclusive terminal ownership loss", err)
	}
	if got, want := api.callsSnapshot(), []string{"event:event-before-input", "register", "event:event-before-input", "transition:failed"}; !sameStrings(got, want) {
		t.Fatalf("conclusive terminal calls = %#v, want %#v", got, want)
	}
}

func TestRestartInputRecoveryKeepsUnprovenProcessAfterExistingTerminalSettles(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Date(2026, time.September, 26, 1, 2, 3, 0, time.UTC)
	if _, err := store.SetProcessDetails(key, 71, "agent:71", startedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkContainmentUnproven(key, 71, "agent:71"); err != nil {
		t.Fatal(err)
	}
	priorFailure := protocol.StateTransitionRequest{
		TransitionID: "prior-failure",
		State:        "failed",
		Payload:      json.RawMessage(`{"stage":"prior_failure"}`),
	}
	if _, err := store.QueueTerminalTransitionAt(key, priorFailure, startedAt); err != nil {
		t.Fatal(err)
	}

	// initialize drains this terminal before considering a restart fallback.
	api := &restartRecoveryControl{registeredEpoch: 2}
	restarted := &daemon{
		config: testConfig(t),
		log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			store:     store,
			control:   api,
			workspace: &fakeWorkspace{},
			start:     failStart,
			clock:     time.Now,
			newID:     ids(),
		},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := restarted.initialize(context.Background()); err != nil {
		t.Fatalf("initialize with an already-durable terminal = %v", err)
	}

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || journal.TerminalVerdict != state.TerminalVerdictAccepted || len(journal.PendingTransitions) != 0 {
		t.Fatalf("settled prior terminal = %#v", journal)
	}
	if journal.PID != 71 || journal.ProcessIdentity != "agent:71" || !journal.StartedAt.Equal(startedAt) || !journal.ContainmentUnproven {
		t.Fatalf("unproven process marker was cleared or changed: %#v", journal)
	}
	if !restartInputRecoveryRequired(journal) {
		t.Fatal("settled terminal disabled the unresolved-containment recovery barrier")
	}
	if got, want := api.callsSnapshot(), []string{"transition:failed", "register"}; !sameStrings(got, want) {
		t.Fatalf("startup calls = %#v, want one terminal settlement before registration", got)
	}

	if err := restarted.recoverUnresolvedInputIntents(context.Background()); err != nil {
		t.Fatalf("subsequent unresolved-containment recovery = %v", err)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.PID != 71 || journal.ProcessIdentity != "agent:71" || !journal.ContainmentUnproven || !restartInputRecoveryRequired(journal) {
		t.Fatalf("subsequent recovery lost its retry barrier: %#v", journal)
	}
	if got, want := api.callsSnapshot(), []string{"transition:failed", "register"}; !sameStrings(got, want) {
		t.Fatalf("recovery calls = %#v, want no duplicate terminal", got)
	}
}

func TestRestartInputRecoveryDoesNotRegisterAfterPermanentOrdinaryFailure(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 4, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-before-input", Sequence: 1, Kind: "waiting_for_input", OccurredAt: now, Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"answer":"yes"}`)
	digest, err := canonicalInputDigest(payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: "input-1", PayloadDigest: digest, RunningTransitionID: "running-after-input", AckID: "input-ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	if _, err := store.CompleteProvideInput(key, intent.CommandID, intent.PayloadDigest, "applied"); err != nil {
		t.Fatal(err)
	}
	api := &restartRecoveryControl{registeredEpoch: 2, ordinaryErr: &control.APIError{StatusCode: http.StatusUnprocessableEntity, Code: control.InvalidTransition}}
	daemon := &daemon{
		config:  testConfig(t),
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{store: store, control: api, workspace: &fakeWorkspace{}, start: failStart, clock: func() time.Time { return now }, newID: ids()},
		running: make(map[state.RunKey]*runningRun),
	}
	if err := daemon.initialize(context.Background()); err == nil || !strings.Contains(err.Error(), "drain input command outbox") {
		t.Fatalf("initialize error = %v, want failed old-epoch drain", err)
	}
	if got, want := api.callsSnapshot(), []string{"event:event-before-input"}; !sameStrings(got, want) {
		t.Fatalf("permanent recovery calls = %#v, want %#v", got, want)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "running" || len(journal.PendingEvents) != 1 || journal.InputCommandIntent == nil || journal.InputCommandIntent.AcknowledgementDelivered {
		t.Fatalf("permanent recovery changed journal = %#v", journal)
	}
}

func TestRecoverUnresolvedInputIntentsSkipsLiveRun(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	payload := json.RawMessage(`{"answer":"yes"}`)
	digest, err := canonicalInputDigest(payload)
	if err != nil {
		t.Fatal(err)
	}
	intent := state.InputCommandIntent{CommandID: "input-1", PayloadDigest: digest, RunningTransitionID: "running-after-input", AckID: "input-ack-1"}
	if _, created, err := store.PrepareProvideInput(key, intent); err != nil || !created {
		t.Fatalf("PrepareProvideInput() created=%t error=%v", created, err)
	}
	terminated := false
	daemon := &daemon{
		store: store,
		options: options{
			newID: ids(),
			terminatePersist: func(int, string) error {
				terminated = true
				return nil
			},
		},
		running: map[state.RunKey]*runningRun{key: {process: &recordingProcess{}}},
	}
	if err := daemon.recoverUnresolvedInputIntents(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if terminated || journal.LocalState != "waiting_for_input" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "" || len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 0 {
		t.Fatalf("live journal was recovered: %#v, terminated=%t", journal, terminated)
	}
}

func TestCancelWinsInputLifecycleGateWithoutWritingStdin(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	terminated := make(chan struct{}, 1)
	process := &recordingProcess{onTerminate: func() { terminated <- struct{}{} }}
	active := &runningRun{process: process, runLifecycle: runLifecycle{claimed: true}}
	active.inputMu.Lock()
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: active},
	}
	inputDone := make(chan bool, 1)
	go func() { inputDone <- daemon.handleCommand(context.Background(), command) }()
	cancelDone := make(chan bool, 1)
	go func() {
		cancelDone <- daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	}()
	select {
	case <-terminated:
	case <-time.After(testHangGuard):
		t.Fatal("cancel did not terminate before entering the input lifecycle gate")
	}
	active.inputMu.Unlock()
	if !<-inputDone || !<-cancelDone {
		t.Fatal("input or cancellation receipt did not persist")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := make(map[string]string, len(journal.PendingCommandAcknowledgements))
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		outcomes[acknowledgement.CommandID] = acknowledgement.Outcome
	}
	if process.writes != 0 || journal.InputCommandIntent != nil || journal.LocalState != "terminal_pending" || outcomes[command.CommandID] != "rejected" || outcomes["cancel-1"] != "applied" {
		t.Fatalf("cancelled input journal = %#v, writes = %d", journal, process.writes)
	}
}

func TestConclusiveCleanupStopsQueuedInputAndCancellationReceipts(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	active := &runningRun{process: process, runLifecycle: runLifecycle{claimed: true}}
	active.inputMu.Lock()
	daemon := &daemon{
		store:       store,
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: active},
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executorDone := make(chan struct{})
	go func() {
		daemon.runCommandExecutor(ctx)
		close(executorDone)
	}()
	inputDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)})
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "failed-1", State: "failed", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveTerminalForCleanup(key, state.TerminalVerdictOwnershipLost, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	cancelDone := daemon.enqueueCommand(protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	active.inputMu.Unlock()
	for name, completion := range map[string]<-chan struct{}{"input": inputDone, "cancel": cancelDone} {
		select {
		case <-completion:
		case <-time.After(testHangGuard):
			t.Fatalf("%s command completion hung after conclusive cleanup", name)
		}
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "cleanup_pending" || len(journal.PendingCommandAcknowledgements) != 0 || process.writes != 0 {
		t.Fatalf("conclusive cleanup journal = %#v, writes = %d", journal, process.writes)
	}
	cancel()
	<-executorDone
}

func TestShutdownCancelsInputCompletionRetryBeforeTerminating(t *testing.T) {
	store, key := claimedStore(t)
	writeClosed := make(chan struct{}, 1)
	process := &recordingProcess{afterWrite: func() {
		_ = store.Close()
		writeClosed <- struct{}{}
	}}
	daemon := &daemon{
		store:   store,
		options: options{newID: ids(), newTimer: blockedTimerFactory},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	background, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := daemon.startBackground(background)
	inputDone := make(chan bool, 1)
	go func() {
		inputDone <- daemon.handleCommand(background, protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)})
	}()
	select {
	case <-writeClosed:
	case <-time.After(testHangGuard):
		t.Fatal("input write did not begin")
	}
	waitingDone := make(chan error, 1)
	go func() {
		waitingDone <- daemon.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input"}`), time.Now().UTC())
	}()
	shutdownDone := make(chan struct{})
	go func() {
		daemon.stopBackground()
		daemon.stopAll()
		done()
		close(shutdownDone)
	}()
	select {
	case received := <-inputDone:
		if received {
			t.Fatal("input completion unexpectedly persisted after closing the store")
		}
	case <-time.After(testHangGuard):
		t.Fatal("input completion retry did not stop during shutdown")
	}
	select {
	case <-waitingDone:
	case <-time.After(testHangGuard):
		t.Fatal("waiting output remained blocked on input lifecycle mutex")
	}
	select {
	case <-shutdownDone:
	case <-time.After(testHangGuard):
		t.Fatal("shutdown did not join after cancelling input completion retry")
	}
	if process.terminations != 1 {
		t.Fatalf("process terminations = %d, want 1", process.terminations)
	}
}

func TestInputLifecycleOrdersInputBeforeWaitingOrExit(t *testing.T) {
	t.Run("waiting follows completed input", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		process := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
		daemon := &daemon{store: store, options: options{newID: ids()}, running: map[state.RunKey]*runningRun{key: {process: process}}}
		inputDone := make(chan bool, 1)
		go func() {
			inputDone <- daemon.handleCommand(context.Background(), protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)})
		}()
		<-process.entered
		waitingStarted := make(chan struct{}, 1)
		waitingDone := make(chan error, 1)
		go func() {
			waitingStarted <- struct{}{}
			waitingDone <- daemon.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input"}`), time.Now().UTC())
		}()
		<-waitingStarted
		select {
		case err := <-waitingDone:
			t.Fatalf("waiting output bypassed the input lifecycle mutex: %v", err)
		default:
		}
		close(process.release)
		if !<-inputDone {
			t.Fatal("input was not completed")
		}
		if err := <-waitingDone; err != nil {
			t.Fatal(err)
		}
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		if journal.LocalState != "waiting_for_input" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "applied" || len(journal.PendingTransitions) != 2 || journal.PendingTransitions[0].State != "running" || journal.PendingTransitions[1].State != "waiting_for_input" {
			t.Fatalf("input then waiting journal = %#v", journal)
		}
	})

	t.Run("exit follows completed input", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		process := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{}), waitEntered: make(chan struct{}, 1)}
		daemon := &daemon{store: store, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), options: options{newID: ids()}, running: map[state.RunKey]*runningRun{key: {process: process}}}
		inputDone := make(chan bool, 1)
		go func() {
			inputDone <- daemon.handleCommand(context.Background(), protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)})
		}()
		<-process.entered
		exitDone := make(chan struct{})
		go func() {
			daemon.waitForRunWithContext(context.Background(), key)
			close(exitDone)
		}()
		select {
		case <-process.waitEntered:
		case <-time.After(testHangGuard):
			t.Fatal("process exit did not reach Wait()")
		}
		select {
		case <-exitDone:
			t.Fatal("process exit bypassed the input lifecycle mutex")
		default:
		}
		close(process.release)
		if !<-inputDone {
			t.Fatal("input was not completed")
		}
		select {
		case <-exitDone:
		case <-time.After(testHangGuard):
			t.Fatal("process exit did not finish")
		}
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		if journal.LocalState != "terminal_pending" || journal.InputCommandIntent == nil || journal.InputCommandIntent.Outcome != "applied" || len(journal.PendingTransitions) != 2 || journal.PendingTransitions[0].State != "running" || journal.PendingTransitions[1].State != "completed" {
			t.Fatalf("input then exit journal = %#v", journal)
		}
	})
}

func TestBoundedInputWriteCancelsExecutionAfterTimeout(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	active := &runningRun{process: process}
	timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: inputWriteTimeout}
	stopCause := make(chan error, 1)
	active.stopExecution = func(err error) {
		stopCause <- err
		close(process.release)
	}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newTimer: func(time.Duration) deadlineTimer { return timer }},
		running: map[state.RunKey]*runningRun{key: active},
	}
	done := make(chan error, 1)
	go func() { done <- daemon.writeInputBounded(context.Background(), active, process, []byte("input")) }()
	<-process.entered
	timer.channel <- time.Now()
	if err := <-done; !errors.Is(err, errInputWriteTimeout) {
		t.Fatalf("writeInputBounded() error = %v, want timeout", err)
	}
	if timer.delay != inputWriteTimeout {
		t.Fatalf("timer delay = %s, want %s", timer.delay, inputWriteTimeout)
	}
	select {
	case cause := <-stopCause:
		if !errors.Is(cause, errInputWriteTimeout) {
			t.Fatalf("stopExecution cause = %v, want timeout", cause)
		}
	case <-time.After(testHangGuard):
		t.Fatal("timeout did not cancel execution")
	}
}

func TestBoundedInputWriteJoinsBlockedWriterAfterTimeout(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	process := newHeldReturnInputProcess()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(process.release) }) }
	defer release()
	active := &runningRun{process: process}
	timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: inputWriteTimeout}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newTimer: func(time.Duration) deadlineTimer { return timer }},
		running: map[state.RunKey]*runningRun{key: active},
	}
	done := make(chan error, 1)
	go func() { done <- daemon.writeInputBounded(context.Background(), active, process, []byte("input")) }()
	<-process.entered
	timer.channel <- time.Now()
	<-process.cancelled
	// The writer holds its return until the test releases it, so a joined call
	// cannot have returned yet.
	select {
	case err := <-done:
		t.Fatalf("writeInputBounded() returned before its writer exited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-done; !errors.Is(err, errInputWriteTimeout) {
		t.Fatalf("writeInputBounded() error = %v, want timeout", err)
	}
}

func TestBoundedInputWriteJoinsBlockedWriterAfterContextCancellation(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	process := newHeldReturnInputProcess()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(process.release) }) }
	defer release()
	active := &runningRun{process: process}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newTimer: blockedTimerFactory},
		running: map[state.RunKey]*runningRun{key: active},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- daemon.writeInputBounded(ctx, active, process, []byte("input")) }()
	<-process.entered
	cancel()
	<-process.cancelled
	select {
	case err := <-done:
		t.Fatalf("writeInputBounded() returned before its writer exited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("writeInputBounded() error = %v, want context.Canceled", err)
	}
}

func TestInputWriteTimeoutFailsAcknowledgementAndTerminalForCommandPaths(t *testing.T) {
	for _, test := range []struct {
		name       string
		command    protocol.Command
		localState string
		profile    func(*config.AgentProfile)
	}{
		{
			name:    "provide input",
			command: protocol.Command{CommandID: "input-1", Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)},
		},
		{
			name:       "supervisory guidance",
			command:    protocol.Command{CommandID: "guidance-1", Kind: "guidance", Payload: json.RawMessage(`{"message":"use the existing adapter"}`)},
			localState: "running",
			profile: func(profile *config.AgentProfile) {
				profile.Interactive = true
				profile.SupervisoryControl = true
				profile.InputMode = config.InputModeJSON
				profile.EventFormat = config.EventFormatJSONL
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			if test.localState != "" {
				if _, err := store.SetLocalState(key, test.localState); err != nil {
					t.Fatal(err)
				}
			}
			value := testConfig(t)
			profile := value.AgentProfiles[value.Runtime.AgentProfile]
			if test.profile != nil {
				test.profile(&profile)
				value.AgentProfiles[value.Runtime.AgentProfile] = profile
			}
			process := newInputTimeoutProcess()
			executionContext, stopExecution := context.WithCancelCause(context.Background())
			active := &runningRun{process: process, output: &agentOutput{executionContext: executionContext}, stopExecution: stopExecution}
			timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: inputWriteTimeout}
			control := &commandTerminalControl{}
			d := &daemon{
				config:    value,
				store:     store,
				control:   control,
				workspace: &fakeWorkspace{},
				log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
				options: options{
					clock:    time.Now,
					newID:    ids(),
					newTimer: func(time.Duration) deadlineTimer { return timer },
				},
				running: map[state.RunKey]*runningRun{key: active},
				slots:   make(chan struct{}, 1),
			}
			terminationDone := make(chan struct{})
			go func() {
				<-executionContext.Done()
				_ = process.Terminate(context.Background(), 5*time.Second)
				close(terminationDone)
			}()
			waitDone := make(chan struct{})
			go func() {
				d.waitForRunWithContext(context.Background(), key)
				close(waitDone)
			}()
			command := test.command
			command.RunID = key.RunID
			command.Generation = key.Generation
			handled := make(chan bool, 1)
			go func() { handled <- d.handleCommand(context.Background(), command) }()
			select {
			case <-process.entered:
			case <-time.After(testHangGuard):
				t.Fatal("command did not reach blocking WriteInput")
			}
			timer.channel <- time.Now()
			select {
			case accepted := <-handled:
				if !accepted {
					t.Fatal("command timeout was not durably acknowledged")
				}
			case <-time.After(testHangGuard):
				t.Fatal("bounded command handler did not return after timer fired")
			}
			select {
			case <-terminationDone:
			case <-time.After(testHangGuard):
				t.Fatal("timeout did not terminate the execution")
			}
			select {
			case <-waitDone:
			case <-time.After(testHangGuard):
				t.Fatal("process exit did not queue a terminal failure")
			}
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if !journalHasFailedAcknowledgement(journal, command.CommandID) {
				t.Fatalf("command acknowledgement after timeout = %#v", journal.PendingCommandAcknowledgements)
			}
			if !journalHasTerminalFailure(journal) {
				t.Fatalf("terminal transitions after timeout = %#v", journal.PendingTransitions)
			}
			if !journalTerminalFailureContains(journal, "standard input") {
				t.Fatalf("terminal failure did not preserve the write timeout cause: %#v", journal.PendingTransitions)
			}
			if err := d.flushRun(context.Background(), journal); err != nil {
				t.Fatalf("flushRun() error = %v", err)
			}
			if !control.hasFailedAcknowledgement(command.CommandID) || !control.hasFailedTerminal() {
				t.Fatalf("delivered acknowledgements = %#v, transitions = %#v", control.acknowledgements, control.transitions)
			}
		})
	}
}

func TestStartupFailureRetriesTerminalPersistenceWithStableID(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	retryTimer := &manualDeadlineTimer{channel: make(chan time.Time, 1)}
	timerCreated := make(chan struct{}, 1)
	firstFailure := make(chan struct{}, 1)
	var transitions []protocol.StateTransitionRequest
	daemon := startupTestDaemon(t, faultStore, &fakeWorkspace{})
	daemon.options.newTimer = func(time.Duration) deadlineTimer {
		timerCreated <- struct{}{}
		return retryTimer
	}
	faultStore.OnQueueTerminalTransitionAt = func(key state.RunKey, transition protocol.StateTransitionRequest, pendingAt time.Time) (state.RunJournal, error) {
		transitions = append(transitions, transition)
		if len(transitions) == 1 {
			firstFailure <- struct{}{}
			return state.RunJournal{}, errors.New("injected terminal persistence failure")
		}
		return store.QueueTerminalTransitionAt(key, transition, pendingAt)
	}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}})
	select {
	case <-firstFailure:
	case <-time.After(testHangGuard):
		t.Fatal("startup failure did not enter terminal persistence retry")
	}
	select {
	case <-timerCreated:
	case <-time.After(testHangGuard):
		t.Fatal("terminal persistence retry did not create its timer")
	}
	if len(transitions) != 1 {
		t.Fatalf("terminal retries before timer = %#v", transitions)
	}
	retryTimer.channel <- time.Now()
	daemon.workers.Wait()
	journal, err := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(transitions) != 2 || transitions[0].TransitionID != transitions[1].TransitionID || journal.LocalState != "terminal_pending" || journal.TerminalState != "failed" {
		t.Fatalf("terminal retries = %#v, journal = %#v", transitions, journal)
	}
}

func TestRenewLeaseErrorClearsCommandRequestBarrier(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	daemon := &daemon{
		store:   store,
		control: &failingRenewControl{err: errors.New("injected renew failure"), entered: entered, release: release},
		options: options{clock: func() time.Time { return now }},
		running: map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan struct {
		requestID uint64
		err       error
	}, 1)
	go func() {
		_, requestID, renewErr := daemon.renewLease(context.Background(), journal)
		result <- struct {
			requestID uint64
			err       error
		}{requestID, renewErr}
	}()
	select {
	case <-entered:
	case <-time.After(testHangGuard):
		t.Fatal("renew RPC did not start")
	}
	if requests, _ := commandRequestCounts(daemon); requests != 1 {
		t.Fatalf("command request barriers during renew = %d, want 1", requests)
	}
	close(release)
	completed := <-result
	if completed.err == nil || completed.requestID != 0 {
		t.Fatalf("renewLease() requestID=%d error=%v", completed.requestID, completed.err)
	}
	if requests, _ := commandRequestCounts(daemon); requests != 0 {
		t.Fatalf("command request barriers = %d, want 0", requests)
	}
}

func TestAssignmentQueuesRunningBeforeSynchronousAgentOutput(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	observed := make(chan state.RunJournal, 1)
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   &fakeControl{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace: &fakeWorkspace{},
		start: func(_ context.Context, _ execution.Invocation, sink execution.Sink) (Process, error) {
			if err := sink.Handle(context.Background(), execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("output")}); err != nil {
				return nil, err
			}
			journal, loadErr := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
			if loadErr != nil {
				return nil, loadErr
			}
			observed <- journal
			return fakeProcess{result: execution.Result{}}, nil
		},
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}})
	daemon.workers.Wait()
	select {
	case journal := <-observed:
		if len(journal.PendingTransitions) == 0 || journal.PendingTransitions[0].State != "running" || len(journal.PendingEvents) != 1 {
			t.Fatalf("journal = %#v", journal)
		}
	default:
		t.Fatal("agent output was not observed")
	}
}

func TestStartAssignmentDoesNotBlockReactor(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	entered := make(chan struct{})
	gate := make(chan struct{})
	control := &fakeControl{claimBlock: gate, claimEntered: entered}
	daemon := &daemon{
		config:       testConfig(t),
		store:        store,
		control:      control,
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace:    &fakeWorkspace{},
		start:        failStart,
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	done := make(chan struct{})
	go func() {
		daemon.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testHangGuard):
		t.Fatal("startAssignment blocked the reactor")
	}
	select {
	case <-entered:
	case <-time.After(testHangGuard):
		t.Fatal("claim worker did not start")
	}
	close(gate)
	daemon.workers.Wait()
}

func TestPreparedWorkspaceIsCleanedAfterStartFailure(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cleaned := make(chan bool, 1)
	daemon := &daemon{
		config:       testConfig(t),
		store:        store,
		control:      &fakeControl{},
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace:    &trackingWorkspace{cleaned: cleaned},
		start:        failStart,
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	daemon.workers.Wait()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	select {
	case succeeded := <-cleaned:
		if succeeded {
			t.Fatal("cleanup used success policy after failed start")
		}
	default:
		t.Fatal("prepared workspace was not cleaned")
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want deleted after terminal cleanup", err)
	}
}

func TestLeaseExpiryCancelsBlockedPrepareWithoutProcess(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	workspace := newBlockingWorkspace()
	daemon := startupTestDaemon(t, store, workspace)
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	<-workspace.entered
	if _, err := store.UpdateLeaseExpiry(key, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	daemon.renewLeases(context.Background())
	select {
	case <-workspace.cancelled:
	case <-time.After(testHangGuard):
		t.Fatal("lease expiry did not cancel blocked Prepare")
	}
	daemon.workers.Wait()
	select {
	case succeeded := <-workspace.cleaned:
		if succeeded {
			t.Fatal("stale startup cleanup used success policy")
		}
	default:
		t.Fatal("completed Prepare was not cleaned after lease expiry")
	}
}

func TestRenewLeasesStopsExpiredRecoveredJournalBeforeEligibility(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetProcessDetails(key, 42, "test:42", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateLeaseExpiry(key, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	terminated := make(chan struct{}, 1)
	daemon := &daemon{
		store:     store,
		control:   &fakeControl{},
		workspace: &fakeWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			clock:            time.Now,
			terminatePersist: func(int, string) error { terminated <- struct{}{}; return nil },
		},
		running: make(map[state.RunKey]*runningRun),
		slots:   make(chan struct{}, 1),
	}
	daemon.renewLeases(context.Background())
	select {
	case <-terminated:
	case <-time.After(testHangGuard):
		t.Fatal("expired recovered journal did not terminate persisted process")
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("expired recovered journal = %v, want removed", err)
	}
}

func TestCancelDuringBlockedPrepareAcknowledgesAndCleansUp(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	workspace := newBlockingWorkspace()
	daemon := startupTestDaemon(t, faultStore, workspace)
	key := state.RunKey{RunID: "run-1", Generation: 1}
	retryTimer := &manualDeadlineTimer{channel: make(chan time.Time, 1)}
	firstPersistenceFailure := make(chan struct{}, 1)
	attempts := 0
	daemon.options.newTimer = func(time.Duration) deadlineTimer { return retryTimer }
	faultStore.OnQueueTerminalTransitionAndAcknowledgementAt = func(key state.RunKey, transition protocol.StateTransitionRequest, acknowledgement protocol.CommandAcknowledgement, enteredAt time.Time) (state.RunJournal, error) {
		attempts++
		if attempts == 1 {
			firstPersistenceFailure <- struct{}{}
			return state.RunJournal{}, errors.New("injected atomic persistence failure before write")
		}
		return store.QueueTerminalTransitionAndAcknowledgementAt(key, transition, acknowledgement, enteredAt)
	}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	<-workspace.entered
	active := daemon.runningRun(key)
	if active == nil {
		t.Fatal("run was not active during Prepare")
	}
	active.inputMu.Lock()
	inputUnlocked := false
	defer func() {
		if !inputUnlocked {
			active.inputMu.Unlock()
		}
	}()
	commandDone := make(chan bool, 1)
	go func() {
		commandDone <- daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	}()
	select {
	case <-workspace.cancelled:
	case <-time.After(testHangGuard):
		t.Fatal("cancel command did not cancel blocked Prepare")
	}
	daemon.workers.Wait()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "running" || len(journal.PendingCommandAcknowledgements) != 0 {
		t.Fatalf("journal changed before cancellation receipt persisted: %#v", journal)
	}
	select {
	case <-workspace.cleaned:
		t.Fatal("workspace cleanup started before terminal receipt delivery")
	default:
	}
	active.inputMu.Unlock()
	inputUnlocked = true
	select {
	case <-firstPersistenceFailure:
	case <-time.After(testHangGuard):
		t.Fatal("cancel command did not attempt atomic receipt persistence")
	}
	retryTimer.channel <- time.Now()
	select {
	case acknowledged := <-commandDone:
		if !acknowledged {
			t.Fatal("cancel command did not persist an atomic terminal receipt")
		}
	case <-time.After(testHangGuard):
		t.Fatal("cancel command did not retry atomic receipt persistence")
	}
	if attempts != 2 {
		t.Fatalf("atomic receipt persistence attempts = %d, want 2", attempts)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "terminal_pending" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("atomic cancellation journal = %#v", journal)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	select {
	case <-workspace.cleaned:
		t.Fatal("cancelled startup workspace artifacts were not retained")
	default:
	}
}

func TestFlushCancelledTransitionsBeforeAcknowledgementAndRetries(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	api := &orderingControl{failCancelledOnce: true}
	daemon := &daemon{store: store, control: api, workspace: &fakeWorkspace{}, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), options: options{newID: ids()}}
	if err := daemon.queueTransition(key, "running", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.queueTerminalTransition(key, "cancelled", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	daemon.queueCommandAcknowledgement(key, "cancel-1", "applied")

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	ackID := journal.PendingCommandAcknowledgements[0].AckID
	transitionID := journal.PendingTransitions[0].TransitionID
	daemon.flushRun(context.Background(), journal)

	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].AckID != ackID || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].TransitionID != transitionID {
		t.Fatalf("failed flush did not preserve retry IDs: %#v", journal)
	}
	if got, want := api.calls, []string{"transition:cancelled"}; !sameStrings(got, want) {
		t.Fatalf("first flush calls = %#v, want %#v", got, want)
	}

	daemon.flushRun(context.Background(), journal)
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("terminal journal = %v, want deleted", err)
	}
	want := []string{"transition:cancelled", "transition:cancelled", "ack:cancel-1"}
	if !sameStrings(api.calls, want) {
		t.Fatalf("retry calls = %#v, want %#v", api.calls, want)
	}
}

func TestPermanentCancelledAcknowledgementDoesNotBlockTerminalTransition(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	api := &permanentTerminalAcknowledgementControl{}
	daemon := &daemon{store: store, control: api, options: options{newID: ids()}}
	if err := daemon.queueTerminalTransition(key, "cancelled", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	daemon.queueCommandAcknowledgement(key, "cancel-1", "applied")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite permanent acknowledgement failure")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if api.transitionCalls != 1 || api.acknowledgementCalls != 1 || journal.TerminalVerdict != state.TerminalVerdictAccepted || len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 1 {
		t.Fatalf("permanent acknowledgement prevented terminal acceptance: %#v", journal)
	}
}

func TestCancelledCommandSignalsOutboxAfterAtomicReceipt(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	wake := make(chan struct{}, 1)
	daemon := &daemon{store: store, control: &fakeControl{}, options: options{newID: ids()}, outboxWake: wake}
	if err := daemon.queueCancelledTerminalAndAcknowledgement(key, "cancel-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(testHangGuard):
		t.Fatal("atomic cancellation did not wake outbox")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "terminal_pending" || journal.TerminalState != "cancelled" || len(journal.PendingTransitions) != 1 || len(journal.PendingCommandAcknowledgements) != 1 {
		t.Fatalf("outbox wake observed partial cancellation journal: %#v", journal)
	}
}

func TestCancelledReceiptTreatsDurablePersistenceAsIdempotent(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	firstFailure := make(chan struct{}, 1)
	type receiptIDs struct{ transition, acknowledgement string }
	attempted := make([]receiptIDs, 0, 2)
	faultStore.OnQueueTerminalTransitionAndAcknowledgementAt = func(key state.RunKey, transition protocol.StateTransitionRequest, acknowledgement protocol.CommandAcknowledgement, enteredAt time.Time) (state.RunJournal, error) {
		attempted = append(attempted, receiptIDs{transition: transition.TransitionID, acknowledgement: acknowledgement.AckID})
		journal, err := store.QueueTerminalTransitionAndAcknowledgementAt(key, transition, acknowledgement, enteredAt)
		if err != nil {
			return state.RunJournal{}, err
		}
		if len(attempted) == 1 {
			firstFailure <- struct{}{}
			return journal, errors.New("injected uncertain atomic persistence result")
		}
		return journal, nil
	}
	daemon := &daemon{
		store: faultStore,
		log:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			newID: ids(),
		},
		running: map[state.RunKey]*runningRun{key: {}},
	}
	done := make(chan error, 1)
	go func() {
		done <- daemon.queueCancelledTerminalAndAcknowledgementWithContext(context.Background(), key, "cancel-1")
	}()
	<-firstFailure
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("atomic receipt error = %v, want idempotent success", err)
		}
	case <-time.After(testHangGuard):
		t.Fatal("atomic receipt did not stop after durable persistence")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempted) != 1 || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != "cancel-1" || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("attempts = %#v, journal = %#v", attempted, journal)
	}
}

func TestTerminalTransitionRetryRejectsConflictingDurableTerminal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{
		TransitionID: "completed-1",
		State:        "completed",
		Payload:      json.RawMessage(`{"result":"accepted"}`),
	}); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {}},
	}

	err := daemon.queueTerminalTransitionWithRetry(context.Background(), key, "failed", map[string]any{"reason": "late failure"})
	if err == nil || !errors.Is(err, errAuthoritativeTerminal) {
		t.Fatalf("queueTerminalTransitionWithRetry() error = %v, want authoritative terminal conflict", err)
	}
	var conflict *terminalTransitionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %T %v, want terminalTransitionConflictError", err, err)
	}
	active := daemon.running[key]
	if active == nil || active.terminal || active.terminalizing != 0 {
		t.Fatalf("conflicting terminal changed local reservation: %#v", active)
	}
}

func TestTerminalTransitionRetryTreatsExactDurableTerminalAsIdempotent(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	attempts := 0
	faultStore.OnQueueTerminalTransitionAt = func(key state.RunKey, transition protocol.StateTransitionRequest, pendingAt time.Time) (state.RunJournal, error) {
		attempts++
		journal, err := store.QueueTerminalTransitionAt(key, transition, pendingAt)
		if err != nil {
			return state.RunJournal{}, err
		}
		return journal, errors.New("injected uncertain terminal persistence result")
	}
	daemon := &daemon{
		store: faultStore,
		log:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			newID: ids(),
		},
		running: map[state.RunKey]*runningRun{key: {}},
	}

	if err := daemon.queueTerminalTransitionWithRetry(context.Background(), key, "failed", map[string]any{"reason": "known"}); err != nil {
		t.Fatalf("queueTerminalTransitionWithRetry() error = %v, want idempotent success", err)
	}
	if attempts != 1 {
		t.Fatalf("terminal persistence attempts = %d, want one readback-resolved attempt", attempts)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "failed" {
		t.Fatalf("terminal journal = %#v", journal)
	}
}

func TestAtomicCancelledReceiptCannotBeDeletedBeforeAcknowledgement(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timers := make(chan *manualDeadlineTimer, 1)
	control := &atomicCancelDeliveryControl{cancel: cancel}
	daemon := &daemon{
		store:   store,
		control: control,
		options: options{newID: ids(), newTimer: func(delay time.Duration) deadlineTimer {
			timer := &manualDeadlineTimer{channel: make(chan time.Time), delay: delay}
			timers <- timer
			return timer
		}},
		outboxWake:  make(chan struct{}, 1),
		outboxRetry: make(map[state.RunKey]outboxRetry),
	}
	outboxDone := make(chan struct{})
	go func() { daemon.runOutbox(ctx); close(outboxDone) }()
	<-timers
	if err := daemon.queueCancelledTerminalAndAcknowledgement(key, "cancel-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-outboxDone:
	case <-time.After(testHangGuard):
		t.Fatal("outbox did not drain atomic cancellation")
	}
	if got, want := control.calls, []string{"transition:cancelled", "ack:cancel-1"}; !sameStrings(got, want) {
		t.Fatalf("atomic cancellation delivery order = %#v, want %#v", got, want)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("atomic cancellation journal = %v, want deleted after transition and acknowledgement", err)
	}
}

func TestDurableTerminalRejectsConcurrentCancellation(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now); err != nil {
		t.Fatal(err)
	}
	api := &staleTerminalFailureControl{completedStarted: make(chan struct{}), releaseCompleted: make(chan struct{})}
	daemon := &daemon{
		store:       store,
		control:     api,
		workspace:   &fakeWorkspace{},
		log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:     options{newID: ids(), clock: func() time.Time { return now }},
		outboxRetry: make(map[state.RunKey]outboxRetry),
	}

	flushed := make(chan struct{})
	go func() {
		daemon.flushAll(context.Background())
		close(flushed)
	}()
	<-api.completedStarted
	if !daemon.queueCancellationReceipt(context.Background(), key, "cancel-1") {
		t.Fatal("cancellation was not acknowledged as rejected")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "completed" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("concurrent cancellation changed the authoritative terminal: %#v", journal)
	}
	close(api.releaseCompleted)
	select {
	case <-flushed:
	case <-time.After(testHangGuard):
		t.Fatal("outbox did not recover from stale terminal response")
	}

	if got, want := api.calls, []string{"transition:completed", "ack:cancel-1"}; !sameStrings(got, want) {
		t.Fatalf("terminal/cancellation delivery = %#v, want %#v", got, want)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("terminal journal = %v, want deleted", err)
	}
}

func TestTerminalFailureAfterOrdinaryFlushUsesCurrentJournal(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		permanent bool
		retryAt   time.Duration
	}{
		{name: "retry after", err: &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: 10 * time.Second}, retryAt: 10 * time.Second},
		{name: "permanent", err: &control.APIError{StatusCode: http.StatusUnprocessableEntity, Code: control.InvalidTransition}, permanent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-1", Sequence: 1, Kind: "progress", OccurredAt: now, Payload: json.RawMessage(`{}`)}); err != nil {
				t.Fatal(err)
			}
			api := &terminalAfterEventControl{transitionErr: test.err}
			daemon := &daemon{
				store:       store,
				control:     api,
				workspace:   &fakeWorkspace{},
				log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
				options:     options{newID: ids(), clock: func() time.Time { return now }},
				outboxRetry: make(map[state.RunKey]outboxRetry),
			}
			api.afterEvent = func() {
				if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
					t.Fatal(err)
				}
			}

			daemon.flushAll(context.Background())

			entry, exists := daemon.outboxRetry[key]
			if !exists || entry.permanent != test.permanent {
				t.Fatalf("terminal retry state = %#v, exists = %t", entry, exists)
			}
			if test.retryAt > 0 && !entry.retryAt.Equal(now.Add(test.retryAt)) {
				t.Fatalf("terminal retry at = %s, want %s", entry.retryAt, now.Add(test.retryAt))
			}
			if api.transitionCalls != 1 {
				t.Fatalf("terminal transition calls = %d, want 1", api.transitionCalls)
			}
		})
	}
}

func TestAcceptedTerminalPermanentAcknowledgementIsSuppressed(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	api := &permanentTerminalAcknowledgementControl{}
	daemon := &daemon{store: store, control: api, options: options{newID: ids(), clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
	if err := daemon.queueCancelledTerminalAndAcknowledgement(key, "cancel-1"); err != nil {
		t.Fatal(err)
	}
	daemon.flushAll(context.Background())
	daemon.flushAll(context.Background())
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalVerdict != state.TerminalVerdictAccepted || len(journal.PendingCommandAcknowledgements) != 1 || api.transitionCalls != 1 || api.acknowledgementCalls != 1 || !daemon.outboxRetry[key].permanent {
		t.Fatalf("permanent terminal acknowledgement was retried or changed verdict: %#v", journal)
	}
}

func TestFlushInputTransitionStillPrecedesAcknowledgement(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	api := &orderingControl{}
	daemon := &daemon{store: store, control: api, options: options{newID: ids()}}
	if err := daemon.queueTransition(key, "running", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	daemon.queueCommandAcknowledgement(key, "input-1", "applied")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	daemon.flushRun(context.Background(), journal)
	if got, want := api.calls, []string{"transition:running", "ack:input-1"}; !sameStrings(got, want) {
		t.Fatalf("calls = %#v, want %#v", got, want)
	}
}

func TestFlushAppliedInputAcknowledgementPrecedesLaterNonTerminalTransition(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	process := &recordingProcess{}
	api := &orderingControl{recordEvents: true}
	daemon := &daemon{
		store:   store,
		control: api,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	if err := daemon.queueEvent(key, "progress", json.RawMessage(`{}`), now); err != nil {
		t.Fatal(err)
	}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	if !daemon.handleCommand(context.Background(), command) {
		t.Fatal("provide_input was not completed")
	}
	if err := daemon.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input","question":"next"}`), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if journal.InputCommandIntent == nil || journal.InputCommandIntent.EventSequenceBarrier != 1 {
		t.Fatalf("input event barrier = %#v", journal.InputCommandIntent)
	}
	if got, want := api.calls, []string{"event:progress", "transition:running", "ack:input-1", "event:waiting_for_input", "transition:waiting_for_input"}; !sameStrings(got, want) {
		t.Fatalf("calls = %#v, want %#v", got, want)
	}
}

func TestFlushRetriesAppliedInputAcknowledgementBeforeLaterNonTerminalTransition(t *testing.T) {
	directory := t.TempDir()
	store, key := claimedStoreAt(t, directory)
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	process := &recordingProcess{}
	api := &orderingControl{recordEvents: true, failAcknowledgementOnce: true}
	app := &daemon{
		store:   store,
		control: api,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: process}},
	}
	if err := app.queueEvent(key, "progress", json.RawMessage(`{}`), now); err != nil {
		t.Fatal(err)
	}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"yes"}`)}
	if !app.handleCommand(context.Background(), command) {
		t.Fatal("provide_input was not completed")
	}
	if err := app.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input","question":"next"}`), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite acknowledgement failure")
	}
	if got, want := api.calls, []string{"event:progress", "transition:running", "ack:input-1"}; !sameStrings(got, want) {
		t.Fatalf("first flush calls = %#v, want %#v", got, want)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.InputCommandIntent == nil || journal.InputCommandIntent.EventSequenceBarrier != 1 || len(journal.PendingEvents) != 1 || journal.PendingEvents[0].Kind != "waiting_for_input" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "waiting_for_input" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != command.CommandID {
		t.Fatalf("journal after failed acknowledgement = %#v", journal)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	journal, err = restarted.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	resumed := &daemon{store: restarted, control: api, options: options{newID: ids()}}
	if err := resumed.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if got, want := api.calls, []string{"event:progress", "transition:running", "ack:input-1", "ack:input-1", "event:waiting_for_input", "transition:waiting_for_input"}; !sameStrings(got, want) {
		t.Fatalf("retry flush calls = %#v, want %#v", got, want)
	}
}

func TestFlushTransitionRetriesUnknownResultWithFrozenBody(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	api := &retryTransitionControl{failFirst: true}
	daemon := &daemon{store: store, control: api, options: options{newID: ids()}}
	if err := daemon.queueWaitingForInput(key, json.RawMessage(`{"type":"waiting_for_input","question":"first"}`), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded after unknown transition result")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 1 || len(journal.AttemptedTransitionIDs) != 1 || journal.AttemptedTransitionIDs[0] != journal.PendingTransitions[0].TransitionID {
		t.Fatalf("journal after unknown result = %#v", journal)
	}
	daemon.flushRun(context.Background(), journal)
	if len(api.requests) != 2 || api.requests[0].TransitionID != api.requests[1].TransitionID || string(api.requests[0].Payload) != string(api.requests[1].Payload) {
		t.Fatalf("retry requests = %#v", api.requests)
	}
}

func TestJSONLNULFallsBackToRawOutputWithoutMisclassifyingLiteralEscape(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	daemon := &daemon{store: store, options: options{newID: ids()}}
	actualNUL := []byte("{\"message\":\"\\u0000\"}\n")
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: actualNUL}); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 1 || journal.PendingEvents[0].Kind != "output" {
		t.Fatalf("NUL event = %#v", journal.PendingEvents)
	}
	var raw map[string]string
	if err := json.Unmarshal(journal.PendingEvents[0].Payload, &raw); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(raw["data"])
	if err != nil || string(decoded) != string(actualNUL[:len(actualNUL)-1]) {
		t.Fatalf("raw event bytes = %q, %v", decoded, err)
	}
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte("{\"message\":\"\\\\u0000\"}\n")}); err != nil {
		t.Fatal(err)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 2 || journal.PendingEvents[1].Kind != "agent_event" {
		t.Fatalf("literal escape event = %#v", journal.PendingEvents)
	}
}

func TestTerminalPendingLeaseIsNotRenewed(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Now().UTC()
	if _, err := store.UpdateLeaseExpiry(key, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now); err != nil {
		t.Fatal(err)
	}
	api := &fakeControl{}
	daemon := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, leaseDuration: 10 * time.Second}
	daemon.renewLeases(context.Background())
	if api.renewCalls != 0 {
		t.Fatalf("RenewLease calls = %d, want 0", api.renewCalls)
	}
}

func TestTerminalGraceReleasesSlotExactlyOnceWithoutVerdict(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	enteredAt := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, enteredAt); err != nil {
		t.Fatal(err)
	}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	now := enteredAt
	timers := make(chan *manualDeadlineTimer, 1)
	daemon := &daemon{
		store:   store,
		control: &fakeControl{},
		options: options{clock: func() time.Time { return now }, newTimer: func(delay time.Duration) deadlineTimer {
			timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: delay}
			timers <- timer
			return timer
		}},
		background:    context.Background(),
		running:       map[state.RunKey]*runningRun{key: {runLifecycle: runLifecycle{slotHeld: true}}},
		slots:         slots,
		leaseDuration: 10 * time.Second,
	}
	daemon.scheduleTerminalSlotRelease(key, enteredAt)
	timer := <-timers
	if timer.delay != terminalGrace {
		t.Fatalf("terminal grace delay = %s, want %s", timer.delay, terminalGrace)
	}
	now = enteredAt.Add(terminalGrace)
	timer.channel <- now
	daemon.terminalReleaseWG.Wait()
	daemon.releaseTerminalSlotAt(key, enteredAt)
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	active := daemon.running[key]
	if len(slots) != 0 || active == nil || active.slotHeld || journal.TerminalVerdict != "" || journal.LocalState != "terminal_pending" {
		t.Fatalf("terminal grace journal = %#v, slots = %d", journal, len(slots))
	}
}

func TestTerminalGraceRejectsLaterTerminalReplacement(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	enteredAt := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, enteredAt); err != nil {
		t.Fatal(err)
	}
	now := enteredAt.Add(time.Minute)
	timers := make(chan *manualDeadlineTimer, 1)
	daemon := &daemon{
		store: store,
		options: options{clock: func() time.Time { return now }, newID: ids(), newTimer: func(delay time.Duration) deadlineTimer {
			timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: delay}
			timers <- timer
			return timer
		}},
		background: context.Background(),
		running:    map[state.RunKey]*runningRun{key: {runLifecycle: runLifecycle{slotHeld: true}}},
		slots:      make(chan struct{}, 1),
	}
	daemon.slots <- struct{}{}
	if err := daemon.queueTerminalTransition(key, "cancelled", map[string]any{}); err == nil {
		t.Fatal("later cancellation replaced the durable completed terminal")
	}
	select {
	case timer := <-timers:
		t.Fatalf("later terminal scheduled a new grace timer: %#v", timer)
	default:
	}
	active := daemon.running[key]
	if active == nil || active.terminalizing != 0 || active.terminal {
		t.Fatalf("rejected replacement changed active terminal state: %#v", active)
	}
}

func TestRenewalThresholdFollowsGrantedLease(t *testing.T) {
	for _, test := range []struct {
		name        string
		grant       time.Duration
		before      time.Duration
		atThreshold time.Duration
	}{
		{name: "120 second grant renews at 90 seconds", grant: 120 * time.Second, before: 91 * time.Second, atThreshold: 90 * time.Second},
		{name: "40 second grant renews at 30 seconds", grant: 40 * time.Second, before: 31 * time.Second, atThreshold: 30 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			api := &fakeControl{}
			daemon := &daemon{
				store:         store,
				control:       api,
				options:       options{clock: func() time.Time { return now }},
				leaseDuration: test.grant,
				running:       map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
				slots:         make(chan struct{}, 1),
			}
			if _, err := store.UpdateLeaseExpiry(key, now.Add(test.before)); err != nil {
				t.Fatal(err)
			}
			daemon.renewLeases(context.Background())
			if api.renewCalls != 0 {
				t.Fatalf("RenewLease calls before threshold = %d, want 0", api.renewCalls)
			}
			if _, err := store.UpdateLeaseExpiry(key, now.Add(test.atThreshold)); err != nil {
				t.Fatal(err)
			}
			daemon.renewLeases(context.Background())
			if api.renewCalls != 1 {
				t.Fatalf("RenewLease calls at threshold = %d, want 1", api.renewCalls)
			}
		})
	}
}

func TestRenewalRequiresLiveNonterminalProcess(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *state.Store, state.RunKey)
		active  func(state.RunKey) map[state.RunKey]*runningRun
	}{
		{
			name:   "recovered journal has no local process",
			active: func(state.RunKey) map[state.RunKey]*runningRun { return nil },
		},
		{
			name: "terminal journal",
			prepare: func(t *testing.T, store *state.Store, key state.RunKey) {
				t.Helper()
				if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)); err != nil {
					t.Fatal(err)
				}
			},
			active: func(key state.RunKey) map[state.RunKey]*runningRun {
				return map[state.RunKey]*runningRun{key: {process: fakeProcess{}, runLifecycle: runLifecycle{terminal: true}}}
			},
		},
		{
			name: "cleanup journal",
			prepare: func(t *testing.T, store *state.Store, key state.RunKey) {
				t.Helper()
				if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
				if _, err := store.ResolveTerminal(key, state.TerminalVerdictAccepted, time.Date(2026, 9, 3, 1, 2, 4, 0, time.UTC)); err != nil {
					t.Fatal(err)
				}
				if _, err := store.MarkTransitionsDelivered(key, []string{"completed-1"}); err != nil {
					t.Fatal(err)
				}
				if _, err := store.EnterCleanupPending(key); err != nil {
					t.Fatal(err)
				}
			},
			active: func(key state.RunKey) map[state.RunKey]*runningRun {
				return map[state.RunKey]*runningRun{key: {process: fakeProcess{}}}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			if _, err := store.UpdateLeaseExpiry(key, now.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if test.prepare != nil {
				test.prepare(t, store, key)
			}
			api := &fakeControl{}
			daemon := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, leaseDuration: 10 * time.Second, running: test.active(key), slots: make(chan struct{}, 1)}
			daemon.renewLeases(context.Background())
			if api.renewCalls != 0 {
				t.Fatalf("RenewLease calls = %d, want 0", api.renewCalls)
			}
		})
	}
}

func TestBlockedReactorDoesNotBlockLiveness(t *testing.T) {
	t.Run("blocked dispatch does not prevent renewal", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		api := &blockingReactorControl{dispatchEntered: make(chan struct{}, 1), dispatchRelease: make(chan struct{}), renewEntered: make(chan struct{}, 1)}
		var releaseDispatch sync.Once
		release := func() { releaseDispatch.Do(func() { close(api.dispatchRelease) }) }
		defer release()
		daemon := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }, newTimer: blockedTimerFactory}, leaseDuration: 10 * time.Second, running: map[state.RunKey]*runningRun{key: {process: fakeProcess{}}}, slots: make(chan struct{}, 1), runtimeID: "runtime-1", runtimeEpoch: 1}
		dispatched := make(chan struct{})
		go func() { daemon.sync(ctx); close(dispatched) }()
		<-api.dispatchEntered
		livenessDone := make(chan struct{})
		go func() { daemon.runLiveness(ctx); close(livenessDone) }()
		select {
		case <-api.renewEntered:
		case <-time.After(testHangGuard):
			t.Fatal("blocked dispatch prevented renewal")
		}
		cancel()
		release()
		<-dispatched
		<-livenessDone
	})

	t.Run("blocked reconcile does not prevent terminal grace release", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		enteredAt := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, enteredAt); err != nil {
			t.Fatal(err)
		}
		now := enteredAt
		timers := make(chan *manualDeadlineTimer, 1)
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		api := &blockingReactorControl{reconcileEntered: make(chan struct{}, 1), reconcileRelease: make(chan struct{})}
		daemon := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }, newTimer: func(delay time.Duration) deadlineTimer {
			timer := &manualDeadlineTimer{channel: make(chan time.Time, 1), delay: delay}
			timers <- timer
			return timer
		}}, background: context.Background(), running: map[state.RunKey]*runningRun{key: {runLifecycle: runLifecycle{slotHeld: true}}}, slots: slots, runtimeID: "runtime-1", runtimeEpoch: 1}
		reconciled := make(chan struct{})
		go func() { daemon.reconcile(context.Background()); close(reconciled) }()
		<-api.reconcileEntered
		daemon.scheduleTerminalSlotRelease(key, enteredAt)
		timer := <-timers
		now = enteredAt.Add(terminalGrace)
		timer.channel <- now
		daemon.terminalReleaseWG.Wait()
		if len(slots) != 0 {
			t.Fatal("blocked reconcile prevented terminal slot release")
		}
		close(api.reconcileRelease)
		<-reconciled
	})
}

func TestRenewalDeadlineDoesNotOutliveLeaseSafetyMargin(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
		t.Fatal(err)
	}
	process := newBlockingProcess()
	api := &expiringRenewalControl{advance: func() { now = now.Add(leaseSafetyMargin + 2*time.Second) }}
	daemon := &daemon{
		store:         store,
		control:       api,
		options:       options{clock: func() time.Time { return now }},
		leaseDuration: 120 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {process: process}},
		slots:         make(chan struct{}, 1),
	}

	daemon.renewLeases(context.Background())

	if api.deadlineRemaining <= 0 || api.deadlineRemaining > 1500*time.Millisecond {
		t.Fatalf("renewal deadline remaining = %s, want at most 1.5s", api.deadlineRemaining)
	}
	if process.terminations != 1 {
		t.Fatalf("process terminations = %d, want 1 after lease expiry", process.terminations)
	}
}

func TestRenewalRejectsSuccessfulButUnsafeLease(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
		t.Fatal(err)
	}
	process := newBlockingProcess()
	daemon := &daemon{
		store:         store,
		control:       &unsafeRenewalControl{expiry: now.Add(leaseSafetyMargin)},
		options:       options{clock: func() time.Time { return now }},
		leaseDuration: 120 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {process: process}},
		slots:         make(chan struct{}, 1),
	}

	daemon.renewLeases(context.Background())

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if process.terminations != 1 || journal.LocalState != "stale" {
		t.Fatalf("terminations = %d, journal = %#v", process.terminations, journal)
	}
}

func TestCancelCancelsRenewalAndIgnoresLateResponse(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	originalExpiry := now.Add(leaseSafetyMargin + time.Second)
	if _, err := store.UpdateLeaseExpiry(key, originalExpiry); err != nil {
		t.Fatal(err)
	}
	control := &lateRenewalControl{started: make(chan struct{}, 1), cancelled: make(chan struct{}, 1), release: make(chan struct{}), lateExpiry: now.Add(time.Hour)}
	daemon := &daemon{
		store:         store,
		control:       control,
		options:       options{clock: func() time.Time { return now }, newID: ids()},
		leaseDuration: 10 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {runLifecycle: runLifecycle{slotHeld: true, claimed: true}, process: fakeProcess{}}},
		slots:         make(chan struct{}, 1),
	}
	daemon.slots <- struct{}{}
	done := make(chan struct{})
	go func() { daemon.renewLeases(context.Background()); close(done) }()
	<-control.started
	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	<-control.cancelled
	close(control.release)
	<-done
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "terminal_pending" || !journal.LeaseExpiresAt.Equal(originalExpiry) {
		t.Fatalf("late renewal mutated terminal journal: %#v", journal)
	}
	if requests, _ := commandRequestCounts(daemon); requests != 0 {
		t.Fatalf("command request barriers after discarded renewal = %d, want 0", requests)
	}
}

func TestTerminalAcceptanceReleasesSlotBeforeCleanup(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:     store,
		control:   &orderingControl{},
		workspace: failingCleanupWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:   options{clock: func() time.Time { return now }, newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{slotHeld: true},
			prepared:     workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
		}},
		slots: slots,
	}
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite cleanup failure")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "cleanup_pending" || journal.TerminalVerdict != state.TerminalVerdictAccepted || !journal.TerminalResolvedAt.Equal(now) || len(slots) != 0 {
		t.Fatalf("accepted terminal journal = %#v, slots = %d", journal, len(slots))
	}
}

func TestTerminalAcknowledgementDoesNotMaskTransitionRejection(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		verdict string
	}{
		{name: "ownership lost", err: &control.APIError{StatusCode: http.StatusConflict, Code: control.OwnershipLost}, verdict: state.TerminalVerdictOwnershipLost},
		{name: "grace expired", err: &control.APIError{StatusCode: http.StatusConflict, Code: control.TerminalGraceExpired}, verdict: state.TerminalVerdictGraceExpired},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			daemon := &daemon{
				store:       store,
				control:     &terminalAcknowledgementControl{transitionErr: test.err},
				workspace:   failingCleanupWorkspace{},
				cleanupWake: make(chan struct{}, 1),
				background:  context.Background(),
				log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
				options:     options{clock: func() time.Time { return now }, newID: ids()},
				running:     map[state.RunKey]*runningRun{key: {runLifecycle: runLifecycle{slotHeld: true}}},
				slots:       slots,
			}
			if err := daemon.queueTerminalTransition(key, "cancelled", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			persistWorkspacePath(t, store, key, "C:\\workspace")
			daemon.queueCommandAcknowledgement(key, "cancel-1", "applied")
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if err := daemon.flushRun(context.Background(), journal); err == nil {
				t.Fatal("flushRun() succeeded despite terminal transition rejection")
			}
			journal, err = store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if journal.LocalState != "cleanup_pending" || journal.TerminalVerdict != test.verdict || !journal.TerminalResolvedAt.Equal(now) || len(slots) != 0 || len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 0 {
				t.Fatalf("acknowledged terminal journal = %#v, slots = %d", journal, len(slots))
			}
			if !journal.RetainWorkspace {
				t.Fatal("cancelled artifacts were not retained with terminal verdict")
			}
			daemon.flushCleanups(context.Background())
			if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
				t.Fatalf("conclusively rejected journal = %v, want deleted after cleanup", err)
			}
		})
	}
}

func TestTerminalOutboxOwnershipLossDropsOrdinaryItemsAndDeliversTerminal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	control := &terminalOutboxOwnershipControl{}
	daemon := &daemon{
		store:     store,
		control:   control,
		workspace: failingCleanupWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:   options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{slotHeld: true},
			prepared:     workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
		}},
		slots: slots,
	}
	if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-1", Sequence: 1, Kind: "output", OccurredAt: time.Now().UTC(), Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.queueTransition(key, "running", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite cleanup failure")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 0 || len(journal.PendingTransitions) != 0 || journal.TerminalVerdict != state.TerminalVerdictAccepted {
		t.Fatalf("ordinary terminal outbox items were not retired: %#v", journal)
	}
	if control.eventCalls != 1 || control.nonTerminalTransitionCalls != 0 {
		t.Fatalf("terminal flush called ordinary control APIs: events=%d transitions=%d", control.eventCalls, control.nonTerminalTransitionCalls)
	}
}

func TestRecoveredTerminalCancelRejectsUnconfirmedTerminal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	enteredAt := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, enteredAt); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	if !daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"}) {
		t.Fatal("recovered cancellation was not acknowledged as rejected")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "completed" || !journal.TerminalPendingAt.Equal(enteredAt) || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("recovered cancellation changed terminal state: %#v", journal)
	}
}

func TestRecoveredTerminalCancelRejectsResolvedTerminal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveTerminal(key, state.TerminalVerdictAccepted, time.Date(2026, 9, 3, 1, 2, 4, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	if !daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"}) {
		t.Fatal("cancel command was not acknowledged as rejected")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("recovered cancellation changed a resolved terminal journal: %#v", journal)
	}
}

func TestTerminalCancellationReplayPreservesPendingCommandAcknowledgement(t *testing.T) {
	for _, path := range []string{"recovered", "receipt"} {
		for _, outcome := range []string{"applied", "failed"} {
			t.Run(path+"/"+outcome, func(t *testing.T) {
				store, key := claimedStore(t)
				defer store.Close()
				if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
				acknowledgement := protocol.CommandAcknowledgement{RunID: key.RunID, CommandID: "cancel-1", Outcome: outcome, AckID: "ack-" + outcome}
				queued, err := store.QueueCommandAcknowledgement(key, acknowledgement)
				if err != nil {
					t.Fatal(err)
				}
				acknowledgement = queued.PendingCommandAcknowledgements[0]
				journal, err := store.LoadJournal(key)
				if err != nil {
					t.Fatal(err)
				}
				daemon := &daemon{store: store, options: options{newID: ids()}, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
				var acknowledged bool
				if path == "recovered" {
					acknowledged = daemon.cancelRecoveredJournal(context.Background(), journal, acknowledgement.CommandID)
				} else {
					acknowledged = daemon.queueCancellationReceipt(context.Background(), key, acknowledgement.CommandID)
				}
				if !acknowledged {
					t.Fatal("existing cancellation acknowledgement was not replayed")
				}
				loaded, err := store.LoadJournal(key)
				if err != nil {
					t.Fatal(err)
				}
				if loaded.TerminalState != "completed" || len(loaded.PendingTransitions) != 1 || loaded.PendingTransitions[0].State != "completed" || len(loaded.PendingCommandAcknowledgements) != 1 || loaded.PendingCommandAcknowledgements[0] != acknowledgement {
					t.Fatalf("terminal cancellation replay changed durable receipt: %#v", loaded)
				}
			})
		}
	}
}

func TestCancelRecoveredJournalRejectsExistingTerminalWithoutStoppingProcess(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetProcessDetails(key, 42, "test:42", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	terminated := false
	daemon := &daemon{
		store: store,
		options: options{
			newID: ids(),
			terminatePersist: func(int, string) error {
				terminated = true
				return nil
			},
		},
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	if !daemon.cancelRecoveredJournal(context.Background(), journal, "cancel-1") {
		t.Fatal("recovered cancellation was not acknowledged as rejected")
	}
	if terminated {
		t.Fatal("recovered cancellation stopped a process after a durable terminal")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "completed" || len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("recovered terminal cancellation journal = %#v", journal)
	}
}

func TestActiveTerminalCancelDoesNotTerminateProcess(t *testing.T) {
	for _, terminalState := range []string{"completed", "failed"} {
		t.Run(terminalState, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: terminalState + "-1", State: terminalState, Payload: json.RawMessage(`{}`)}); err != nil {
				t.Fatal(err)
			}
			process := &recordingProcess{}
			daemon := &daemon{
				store:   store,
				options: options{newID: ids()},
				running: map[state.RunKey]*runningRun{key: {process: process, runLifecycle: runLifecycle{claimed: true}}},
				log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
			}
			if !daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"}) {
				t.Fatal("active cancellation was not acknowledged as rejected")
			}
			if process.terminations != 0 {
				t.Fatalf("active process was terminated after %s became durable: %d", terminalState, process.terminations)
			}
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if journal.TerminalState != terminalState || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
				t.Fatalf("active terminal cancellation journal = %#v", journal)
			}
		})
	}
}

func TestCancelDuringTerminalReservationDoesNotPublishCancellation(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	cancelCalled := false
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{
				claimed:       true,
				cancel:        func() { cancelCalled = true },
				terminalizing: 1,
			},
			process: process,
		}},
		log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}

	if daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"}) {
		t.Fatal("cancel command was acknowledged before terminal reservation became durable")
	}
	if process.terminations != 0 || cancelCalled {
		t.Fatalf("cancel side effects occurred during terminal reservation: process=%d cancel=%t", process.terminations, cancelCalled)
	}
	active := daemon.running[key]
	if active == nil || active.cancelled || active.cancelCommandID != "" {
		t.Fatalf("terminal reservation cancellation marker = %#v, want unchanged", active)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 0 {
		t.Fatalf("terminal reservation published cancellation state: %#v", journal)
	}
}

func TestTerminalCleanupRetryPreservesSucceededOutcome(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	cleaner := &retryCleanupWorkspace{remainingFailures: 1}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:     store,
		control:   &fakeControl{},
		workspace: cleaner,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:   options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{slotHeld: true},
			prepared:     workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
		}},
		slots: slots,
	}
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded despite first cleanup failure")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatalf("retry flushRun() error = %v", err)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want deleted after cleanup retry", err)
	}
	if got, want := cleaner.outcomes, []bool{true, true}; !sameBools(got, want) {
		t.Fatalf("cleanup outcomes = %#v, want %#v", got, want)
	}
}

func TestTerminalQueueFailureClearsTerminalizing(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	daemon := &daemon{
		store:   store,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {}},
	}
	if err := daemon.queueTerminalTransition(key, "running", map[string]any{}); err == nil {
		t.Fatal("queueTerminalTransition() accepted a nonterminal state")
	}
	active := daemon.running[key]
	if active == nil || active.terminal || active.terminalizing != 0 {
		t.Fatalf("failed terminal queue left active state = %#v", active)
	}
}

func TestEarlierRenewalCompletionKeepsLaterCancellationHandle(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	control := &overlappingRenewalControl{
		firstStarted:    make(chan struct{}, 1),
		firstRelease:    make(chan struct{}),
		secondStarted:   make(chan struct{}, 1),
		secondCancelled: make(chan struct{}, 1),
	}
	daemon := &daemon{
		store:   store,
		control: control,
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan struct{})
	go func() {
		_, _, _ = daemon.renewLease(context.Background(), journal)
		close(firstDone)
	}()
	<-control.firstStarted
	if err := daemon.queueTerminalTransition(key, "running", map[string]any{}); err == nil {
		t.Fatal("queueTerminalTransition() accepted a nonterminal state")
	}
	secondDone := make(chan struct{})
	go func() {
		_, _, _ = daemon.renewLease(context.Background(), journal)
		close(secondDone)
	}()
	<-control.secondStarted
	close(control.firstRelease)
	<-firstDone
	finishTerminal := daemon.beginTerminal(key)
	select {
	case <-control.secondCancelled:
	case <-time.After(testHangGuard):
		t.Fatal("older renewal completion cleared the newer cancellation handle")
	}
	finishTerminal(false)
	<-secondDone
}

func TestAcceptedTerminalRetiresFenceRejectedAcknowledgement(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "ownership lost", err: &control.APIError{StatusCode: http.StatusConflict, Code: control.OwnershipLost}},
		{name: "grace expired", err: &control.APIError{StatusCode: http.StatusConflict, Code: control.TerminalGraceExpired}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			cleaner := &retryCleanupWorkspace{remainingFailures: 1}
			daemon := &daemon{
				store:     store,
				control:   &terminalAcceptedAcknowledgementControl{acknowledgementErr: test.err},
				workspace: cleaner,
				log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
				options:   options{newID: ids()},
				running: map[state.RunKey]*runningRun{key: {
					prepared: workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
				}},
			}
			if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			persistWorkspacePath(t, store, key, "C:\\workspace")
			daemon.queueCommandAcknowledgement(key, "input-1", "applied")
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if err := daemon.flushRun(context.Background(), journal); err == nil {
				t.Fatal("flushRun() succeeded despite cleanup failure")
			}
			journal, err = store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			if journal.TerminalVerdict != state.TerminalVerdictAccepted || len(journal.PendingCommandAcknowledgements) != 0 {
				t.Fatalf("accepted terminal acknowledgement was not retired: %#v", journal)
			}
			if err := daemon.flushRun(context.Background(), journal); err != nil {
				t.Fatalf("cleanup retry after acknowledgement retirement: %v", err)
			}
			if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
				t.Fatalf("journal = %v, want deleted", err)
			}
		})
	}
}

func TestTerminalVerdictPersistsAndReleasesSlotBeforeCleanup(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:     store,
		control:   &terminalVerdictControl{transitionErr: &control.APIError{StatusCode: http.StatusConflict, Code: control.TerminalGraceExpired}},
		workspace: failingCleanupWorkspace{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:   options{clock: func() time.Time { return now }, newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{slotHeld: true},
			prepared:     workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
		}},
		slots: slots,
	}
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded after terminal grace rejection")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalVerdict != state.TerminalVerdictGraceExpired || !journal.TerminalResolvedAt.Equal(now) || len(slots) != 0 {
		t.Fatalf("terminal verdict journal = %#v, slots = %d", journal, len(slots))
	}
}

func TestCancelledTerminalOwnershipLossPersistsVerdictAndReleasesSlot(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:       store,
		control:     &terminalVerdictControl{transitionErr: &control.APIError{StatusCode: http.StatusConflict, Code: control.OwnershipLost}},
		workspace:   failingCleanupWorkspace{},
		cleanupWake: make(chan struct{}, 1),
		background:  context.Background(),
		log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:     options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			runLifecycle: runLifecycle{slotHeld: true},
		}},
		slots: slots,
	}
	if err := daemon.queueTerminalTransition(key, "cancelled", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	daemon.queueCommandAcknowledgement(key, "cancel-1", "applied")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded after reaper ownership loss")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "cancelled" || journal.TerminalVerdict != state.TerminalVerdictOwnershipLost || !journal.RetainWorkspace || len(slots) != 0 {
		t.Fatalf("cancelled terminal ownership loss = %#v, slots = %d", journal, len(slots))
	}
	daemon.flushCleanups(context.Background())
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("resolved cancelled journal = %v, want deleted with artifacts retained", err)
	}
}

func TestReconcileRetainsTerminalPendingJournal(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveTerminal(key, state.TerminalVerdictOwnershipLost, time.Date(2026, 9, 3, 1, 2, 4, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	control := &reconcileCaptureControl{}
	daemon := &daemon{store: store, control: control, workspace: &fakeWorkspace{}, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), running: make(map[state.RunKey]*runningRun)}
	daemon.reconcile(context.Background())
	if len(control.request.Runs) != 0 {
		t.Fatalf("ReconcileRequest.Runs = %#v, want none", control.request.Runs)
	}
	if _, err := store.LoadJournal(key); err != nil {
		t.Fatalf("terminal journal = %v, want retained", err)
	}
}

func TestOwnershipLossReleasesActiveSlotAfterProcessStops(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-1", Sequence: 1, Kind: "output", OccurredAt: time.Now().UTC(), Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	process := newDeferredExitProcess()
	cleaned := make(chan bool, 1)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:     store,
		control:   &ownershipLossControl{},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace: &trackingWorkspace{cleaned: cleaned},
		running:   map[state.RunKey]*runningRun{key: {process: process, prepared: workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}}, runLifecycle: runLifecycle{slotHeld: true}}},
		slots:     slots,
	}
	daemon.workers.Add(1)
	go func() {
		defer daemon.workers.Done()
		daemon.waitForRun(key)
	}()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	daemon.flushRun(context.Background(), journal)
	select {
	case <-process.terminated:
	case <-time.After(testHangGuard):
		t.Fatal("ownership loss did not terminate the process")
	}
	select {
	case <-cleaned:
		t.Fatal("workspace cleanup started before the process exited")
	default:
	}
	if len(slots) != 1 {
		t.Fatal("slot was released before the process exited")
	}
	expireLeaseBeforeCleanup(t, store, key)
	close(process.exit)
	daemon.workers.Wait()
	daemon.flushCleanups(context.Background())
	if process.terminations != 1 {
		t.Fatalf("Terminate calls = %d, want 1", process.terminations)
	}
	if len(slots) != 0 {
		t.Fatal("slot was not released after ownership loss")
	}
	if _, exists := daemon.running[key]; exists {
		t.Fatal("run remained active after ownership loss")
	}
	select {
	case succeeded := <-cleaned:
		if succeeded {
			t.Fatal("ownership cleanup used success policy")
		}
	default:
		t.Fatal("workspace was not cleaned after ownership loss")
	}
}

func TestRetainedTerminalJournalDoesNotBlockNewSessionRegistration(t *testing.T) {
	store, key := terminalStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testHangGuard)
	defer cancel()
	control := &terminalRecoveryControl{cancel: cancel, cancelAfterFlush: true, transitionErr: errors.New("temporary failure")}
	err := Run(ctx, testConfig(t), withStore(store), withControl(control), withWorkspace(&fakeWorkspace{}), withStartProcess(failStart))
	if err != nil {
		t.Fatal(err)
	}
	if control.registeredAfterFlush {
		t.Fatal("terminal journal was flushed before new session registration")
	}
	if control.registerCalls != 1 {
		t.Fatalf("RegisterSession calls = %d, want 1", control.registerCalls)
	}
	if control.transitionCalls != 1 {
		t.Fatalf("terminal flush attempts = %d, want 1", control.transitionCalls)
	}
	if _, err := store.LoadJournal(key); err != nil {
		t.Fatalf("terminal journal = %v, want retained", err)
	}
}

func TestTerminalDeliveryContinuesAfterSessionRegistration(t *testing.T) {
	store, key := terminalStore(t)
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	control := &terminalRecoveryControl{failOnce: true}
	daemon := startupTestDaemon(t, store, &fakeWorkspace{})
	daemon.control = control
	daemon.options.clock = time.Now
	if err := daemon.flushRun(context.Background(), func() state.RunJournal {
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		return journal
	}()); err == nil {
		t.Fatal("flushRun() succeeded on the first transient failure")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if control.transitionCalls != 2 {
		t.Fatalf("transition calls = %d, want 2", control.transitionCalls)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("terminal journal = %v, want deleted", err)
	}
}

func TestReconcileCancelPreservesActiveExecution(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	process := newBlockingProcess()
	control := &reconcileControl{response: protocol.ReconcileResponse{Decisions: []protocol.ReconcileDecision{{RunID: key.RunID, Generation: key.Generation, Decision: protocol.ReconcileCancel}}}}
	daemon := &daemon{store: store, control: control, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), running: map[state.RunKey]*runningRun{key: {process: process}}, slots: make(chan struct{}, 1)}
	daemon.reconcile(context.Background())
	if process.terminations != 0 {
		t.Fatal("ReconcileCancel terminated active execution")
	}
	if _, err := store.LoadJournal(key); err != nil {
		t.Fatalf("active journal was removed: %v", err)
	}
	close(process.done)
}

func TestReconcileCancelStopsRecoveredExecutionAndRecordsCommandReceipt(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Date(2026, 9, 10, 1, 2, 3, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	terminated := 0
	control := &reconcileControl{response: protocol.ReconcileResponse{
		Decisions: []protocol.ReconcileDecision{{RunID: key.RunID, Generation: key.Generation, Decision: protocol.ReconcileCancel}},
		Commands:  []protocol.Command{{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"}},
	}}
	daemon := &daemon{
		store:   store,
		control: control,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{},
		slots:   make(chan struct{}, 1),
		options: options{
			newID: ids(),
			terminatePersist: func(pid int, identity string) error {
				if pid != 71 || identity != "agent:71" {
					t.Fatalf("recovered termination = (%d, %q)", pid, identity)
				}
				terminated++
				return nil
			},
		},
	}
	if !daemon.reconcile(context.Background()) {
		t.Fatal("reconcile() failed")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if terminated != 1 || journal.PID != 0 || journal.ProcessIdentity != "" || journal.TerminalState != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != "cancel-1" || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("recovered cancellation was not stopped and durably acknowledged: terminated=%d journal=%#v", terminated, journal)
	}
}

func TestReconcileCancelKeepsRecoveredExecutionWhenTerminationFails(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Date(2026, 9, 10, 1, 2, 3, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	control := &reconcileControl{response: protocol.ReconcileResponse{Decisions: []protocol.ReconcileDecision{{RunID: key.RunID, Generation: key.Generation, Decision: protocol.ReconcileCancel}}}}
	daemon := &daemon{
		store:   store,
		control: control,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{},
		slots:   make(chan struct{}, 1),
		options: options{
			newID: ids(),
			terminatePersist: func(int, string) error {
				return errors.New("still running")
			},
		},
	}
	if !daemon.reconcile(context.Background()) {
		t.Fatal("reconcile() failed")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "running" || journal.PID != 71 || journal.TerminalState != "" || len(journal.PendingCommandAcknowledgements) != 0 || !journal.RetainWorkspace {
		t.Fatalf("failed recovered cancellation retired mutable execution: %#v", journal)
	}
}

func TestRecoveredCancelResolvesCompatibleGoalSessionAfterConfirmedStop(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	store, key := claimedGoalDeliveryStore(t)
	defer store.Close()
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	if _, err := store.MarkGoalSessionUncertain(sessionKey, "daemon stopped before native close"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Date(2026, 9, 10, 1, 2, 3, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{},
		slots:   make(chan struct{}, 1),
		options: options{
			newID: ids(),
			terminatePersist: func(int, string) error {
				return nil
			},
		},
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !daemon.cancelRecoveredJournal(context.Background(), journal, "") {
		t.Fatal("cancelRecoveredJournal() failed after confirmed stop")
	}
	session, err := store.LoadGoalSession(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	if session.NeedsReconciliation() || session.SessionState != state.GoalSessionStateClosed {
		t.Fatalf("confirmed recovered cancellation did not resolve Goal session barrier: %#v", session)
	}
}

func TestRecoveredCancelDoesNotResolveGoalSessionWithoutStopEvidence(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	store, key := claimedGoalDeliveryStore(t)
	defer store.Close()
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	if _, err := store.MarkGoalSessionUncertain(sessionKey, "native launch stop is not proven"); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{},
		slots:   make(chan struct{}, 1),
		options: options{newID: ids()},
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if daemon.cancelRecoveredJournal(context.Background(), journal, "") {
		t.Fatal("cancelRecoveredJournal() accepted a Goal session without stop evidence")
	}
	session, err := store.LoadGoalSession(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !session.NeedsReconciliation() || journal.TerminalState != "" || !journal.RetainWorkspace {
		t.Fatalf("unproven recovered Goal stop lost its barrier or workspace: session=%#v journal=%#v", session, journal)
	}
}

func TestRecoveredCancelQueuesReceiptBeforeResolvingGoalSessionBarrier(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	store, key := claimedGoalDeliveryStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	if _, err := store.MarkGoalSessionUncertain(sessionKey, "native launch stop requires reconciliation"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetProcessDetails(key, 71, "agent:71", time.Date(2026, 9, 10, 1, 2, 3, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	queueAttempted := make(chan struct{})
	faultStore.OnQueueTerminalTransitionAndAcknowledgementAt = func(state.RunKey, protocol.StateTransitionRequest, protocol.CommandAcknowledgement, time.Time) (state.RunJournal, error) {
		close(queueAttempted)
		return state.RunJournal{}, errors.New("simulated durable cancellation write failure")
	}
	daemon := &daemon{
		store:   faultStore,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{},
		slots:   make(chan struct{}, 1),
		options: options{
			newID: ids(),
			terminatePersist: func(int, string) error {
				return nil
			},
		},
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- daemon.cancelRecoveredJournal(ctx, journal, "cancel-1") }()
	<-queueAttempted
	session, err := store.LoadGoalSession(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	if !session.NeedsReconciliation() {
		t.Fatalf("Goal session barrier was resolved before cancelled receipt persisted: %#v", session)
	}
	cancel()
	if <-done {
		t.Fatal("recovered cancel succeeded despite durable receipt failure")
	}
}

func TestRecoveredJournalCleanupDeletesOnlyAfterRecover(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	journal.WorkspacePath = "C:\\workspace"
	journal.WorkspaceBindingKey = "local"
	if err := store.SaveJournal(journal); err != nil {
		t.Fatal(err)
	}
	journal = expireLeaseBeforeCleanup(t, store, key)
	cleaned := make(chan bool, 1)
	daemon := &daemon{store: store, workspace: &trackingWorkspace{cleaned: cleaned}, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	daemon.stopRecoveredJournal(journal, "stale")
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("recovered journal = %v, want deleted", err)
	}
	select {
	case <-cleaned:
	default:
		t.Fatal("recovered workspace was not cleaned")
	}
}

func TestReconcileFiltersIneligibleJournalStates(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	journal.LocalState = "unexpected_local_state"
	journal.WorkspacePath = "C:\\workspace"
	journal.WorkspaceBindingKey = "local"
	if err := store.SaveJournal(journal); err != nil {
		t.Fatal(err)
	}
	expireLeaseBeforeCleanup(t, store, key)
	control := &reconcileCaptureControl{}
	daemon := &daemon{store: store, control: control, workspace: &fakeWorkspace{}, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), running: make(map[state.RunKey]*runningRun)}
	daemon.reconcile(context.Background())
	if len(control.request.Runs) != 0 {
		t.Fatalf("ReconcileRequest.Runs = %#v, want no ineligible journals", control.request.Runs)
	}
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("ineligible journal = %v, want safely removed", err)
	}
}

func TestReconcileReportsTransientFailureAndEventuallyProcessesResponse(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	initial, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	leaseExpiry := initial.LeaseExpiresAt.Add(time.Hour)
	control := &retryReconcileControl{failures: 2, response: protocol.ReconcileResponse{Decisions: []protocol.ReconcileDecision{{RunID: key.RunID, Generation: key.Generation, Decision: protocol.ReconcileContinue, LeaseExpiresAt: &leaseExpiry}}}}
	daemon := &daemon{
		store:     store,
		control:   control,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace: &fakeWorkspace{},
		options:   options{terminatePersist: func(int, string) error { return nil }},
		running:   make(map[state.RunKey]*runningRun),
	}
	if daemon.reconcile(context.Background()) {
		t.Fatal("first transient reconcile unexpectedly succeeded")
	}
	if daemon.reconcile(context.Background()) {
		t.Fatal("second transient reconcile unexpectedly succeeded")
	}
	if !daemon.reconcile(context.Background()) {
		t.Fatal("successful reconcile reported failure")
	}
	if control.calls != 3 {
		t.Fatalf("Reconcile calls = %d, want 3", control.calls)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "waiting_for_input" || !journal.LeaseExpiresAt.Equal(leaseExpiry) {
		t.Fatalf("journal after retry = %#v", journal)
	}
}

func TestRunRetriesReconcileWithBackoffWithoutNotifications(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	persisted, err := store.SetProcessDetails(key, 99, "test:99", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	persisted.WorkspacePath = "C:\\workspace"
	persisted.WorkspaceBindingKey = "local"
	if err := store.SaveJournal(persisted); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}

	control := &runRetryReconcileControl{
		failures: 2,
		calls:    make(chan int, 4),
		response: protocol.ReconcileResponse{Decisions: []protocol.ReconcileDecision{{
			RunID: key.RunID, Generation: key.Generation, Decision: protocol.ReconcileStaleStop,
		}}},
	}
	timers := newRecordingTimerFactory()
	terminated := make(chan int, 1)
	cleanup := newBlockingCleanupWorkspace()
	value := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &atomic.Value{}
	clock.Store(time.Now().UTC())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, value, withStore(store), withControl(control), withWorkspace(cleanup), withStartProcess(failStart), WithLogWriter(io.Discard), func(settings *options) {
			settings.newTimer = timers.new
			settings.newID = ids()
			settings.clock = func() time.Time { return clock.Load().(time.Time) }
			settings.terminatePersist = func(pid int, identity string) error {
				if identity != "test:99" {
					return errors.New("unexpected persisted process identity")
				}
				terminated <- pid
				return nil
			}
		})
	}()

	awaitReconcileCall(t, control.calls, 1)
	timers.fireUntil(t, minimumInterval, control.calls, 2)
	secondRetry := timers.await(t, 2*time.Second)
	leaseJournal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	clock.Store(leaseJournal.LeaseExpiresAt.Add(time.Second))
	secondRetry.channel <- time.Now()
	awaitReconcileCall(t, control.calls, 3)
	select {
	case pid := <-terminated:
		if pid != 99 {
			t.Fatalf("terminated persisted PID = %d, want 99", pid)
		}
	case <-time.After(testHangGuard):
		t.Fatal("retry did not process stale_stop for the persisted run")
	}
	select {
	case <-cleanup.entered:
	case <-time.After(testHangGuard):
		t.Fatal("stale journal cleanup did not start")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "stale" {
		t.Fatalf("journal local state = %q, want stale", journal.LocalState)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

func TestHeartbeatExcludesTerminalPendingRun(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "cancelled-1", State: "cancelled", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	control := &fakeControl{}
	daemon := &daemon{store: store, control: control, runtimeID: "runtime-1", runtimeEpoch: 1}
	daemon.heartbeat(context.Background())
	if len(control.heartbeat.ActiveRuns) != 0 {
		t.Fatalf("heartbeat active runs = %#v, want none", control.heartbeat.ActiveRuns)
	}
}

func TestTerminalTransitionEnqueueFailureRetainsJournalAndSlot(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	background, cancel := context.WithCancel(context.Background())
	attempted := make(chan struct{}, 1)
	daemon := &daemon{
		store: store,
		log:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newID: func() (string, error) {
			attempted <- struct{}{}
			return "", errors.New("disk failure")
		}},
		background: background,
		running:    map[state.RunKey]*runningRun{key: {process: fakeProcess{result: execution.Result{}}, runLifecycle: runLifecycle{slotHeld: true}}},
		slots:      slots,
	}
	done := make(chan struct{})
	go func() {
		daemon.waitForRun(key)
		close(done)
	}()
	<-attempted
	cancel()
	select {
	case <-done:
	case <-time.After(testHangGuard):
		t.Fatal("terminal persistence retry did not stop after root cancellation")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState == "terminal_pending" || len(journal.PendingTransitions) != 0 {
		t.Fatalf("journal = %#v", journal)
	}
	if len(slots) != 1 {
		t.Fatal("slot was released after failed terminal enqueue")
	}
	if _, exists := daemon.running[key]; !exists {
		t.Fatal("run was removed after failed terminal enqueue")
	}
}

func TestRawOutputBudgetDropsWithoutFailingSemanticEvents(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	var logs bytes.Buffer
	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(&logs, nil)),
		options: options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {}},
	}
	data := bytes.Repeat([]byte("x"), rawOutputChunkBytes)
	for index := range 100 {
		if err := daemon.queueRawEvent(key, execution.Event{Stream: execution.Stdout, At: time.Now().UTC().Add(time.Duration(index) * time.Millisecond), Data: data}); err != nil {
			t.Fatalf("queueRawEvent(%d) error = %v", index, err)
		}
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.DroppedOutputChunks == 0 || journal.DroppedOutputBytes == 0 || journal.LastEventSequence == 0 {
		t.Fatalf("output budget journal = %#v", journal)
	}
	if got := strings.Count(logs.String(), "output_dropped_pending_budget"); got != 1 {
		t.Fatalf("output drop warning count = %d, want 1; logs=%s", got, logs.String())
	}
	before := journal.LastEventSequence
	if err := daemon.queueEvent(key, "agent_event", json.RawMessage(`{"type":"progress"}`), time.Now().UTC()); err != nil {
		t.Fatalf("queueEvent() after output drops = %v", err)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LastEventSequence != before+1 {
		t.Fatalf("semantic event sequence = %d, want %d", journal.LastEventSequence, before+1)
	}
}

func TestOutputBackpressureRecoversWithOneTruncationMarker(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	control := &gatedAppendControl{release: make(chan struct{})}
	value := testConfig(t)
	profile := value.AgentProfiles[value.Runtime.AgentProfile]
	profile.EventFormat = config.EventFormatJSONL
	value.AgentProfiles[value.Runtime.AgentProfile] = profile
	const outputBytes = 5 << 20
	chunks := outputBytes / rawOutputChunkBytes
	d := &daemon{
		config:       value,
		store:        store,
		control:      control,
		workspace:    &fakeWorkspace{},
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		start: func(_ context.Context, _ execution.Invocation, sink execution.Sink) (Process, error) {
			chunk := append(bytes.Repeat([]byte("x"), rawOutputChunkBytes-1), '\n')
			for index := range chunks {
				if err := sink.Handle(context.Background(), execution.Event{Stream: execution.Stdout, Sequence: uint64(index), At: time.Now().UTC(), Data: chunk}); err != nil {
					return nil, err
				}
			}
			if err := sink.Handle(context.Background(), execution.Event{Stream: execution.Stdout, Sequence: uint64(chunks), At: time.Now().UTC(), Data: []byte("{\"type\":\"waiting_for_input\",\"question\":\"continue?\"}\n")}); err != nil {
				return nil, err
			}
			return fakeProcess{result: execution.Result{}}, nil
		},
		options: options{newID: ids(), clock: time.Now},
		running: make(map[state.RunKey]*runningRun),
		slots:   make(chan struct{}, 1),
	}
	d.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}})
	d.workers.Wait()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !journalHasEvent(journal, "waiting_for_input") || journal.DroppedOutputChunks == 0 {
		t.Fatalf("journal before recovery: event_kinds=%v dropped_chunks=%d", journalEventKinds(journal), journal.DroppedOutputChunks)
	}
	if err := d.flushRun(context.Background(), journal); err == nil {
		t.Fatal("flushRun() succeeded while control was unavailable")
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journalHasTerminalFailure(journal) {
		t.Fatalf("output backpressure queued a failed terminal transition: %#v", journal.PendingTransitions)
	}
	close(control.release)
	if err := d.flushRun(context.Background(), journal); err != nil {
		t.Fatalf("flushRun() after control recovery = %v", err)
	}
	if got := control.acceptedEventKindCount("output_truncated"); got != 1 {
		t.Fatalf("accepted output_truncated events = %d, want 1; events=%#v", got, control.acceptedEvents())
	}
}

func TestDeliverEventsAtomicallyQueuesConcurrentOutputTruncationMarker(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 8, 1, 2, 3, 0, time.UTC)
	payload := json.RawMessage(`{"chunk":"first"}`)
	journal, dropped, err := store.QueueOutputEvent(key, protocol.RunEvent{
		EventID: "output-accepted", Kind: "output", OccurredAt: now, Payload: payload,
	}, len(payload))
	if err != nil || dropped {
		t.Fatalf("QueueOutputEvent(accepted) dropped=%t, err=%v", dropped, err)
	}

	control := &markerInterleavingControl{afterAccepted: func() error {
		_, dropped, err := store.QueueOutputEvent(key, protocol.RunEvent{
			EventID: "output-dropped", Kind: "output", OccurredAt: now.Add(time.Second), Payload: json.RawMessage(`{"chunk":"second"}`),
		}, len(payload))
		if err != nil {
			return err
		}
		if !dropped {
			return errors.New("concurrent output was not dropped")
		}
		return nil
	}}
	markerIDCalls := 0
	d := &daemon{
		store:   store,
		control: control,
		options: options{
			clock: func() time.Time { return now.Add(2 * time.Second) },
			newID: func() (string, error) {
				markerIDCalls++
				return "marker-1", nil
			},
		},
	}

	updated, err := d.deliverEvents(context.Background(), journal, journal.PendingEvents)
	if err != nil {
		t.Fatalf("deliverEvents(accepted output) = %v", err)
	}
	if markerIDCalls != 1 || len(updated.PendingEvents) != 1 || updated.PendingEvents[0].Kind != "output_truncated" || updated.DroppedOutputChunks != 0 {
		t.Fatalf("journal after concurrent drop = %#v, marker ID calls=%d", updated, markerIDCalls)
	}
	updated, err = d.deliverEvents(context.Background(), updated, updated.PendingEvents)
	if err != nil {
		t.Fatalf("deliverEvents(marker) = %v", err)
	}
	if markerIDCalls != 1 || len(updated.PendingEvents) != 0 {
		t.Fatalf("journal after marker delivery = %#v, marker ID calls=%d", updated, markerIDCalls)
	}
	if got := control.acceptedEventIDCount("output-accepted"); got != 1 {
		t.Fatalf("accepted output deliveries = %d, want 1; events=%#v", got, control.acceptedEvents())
	}
	if got := control.acceptedEventKindCount("output_truncated"); got != 1 {
		t.Fatalf("accepted truncation markers = %d, want 1; events=%#v", got, control.acceptedEvents())
	}
}

func TestDeliverEventsWithoutDroppedOutputDoesNotNeedMarkerIDGenerator(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 8, 1, 2, 3, 0, time.UTC)
	journal, err := store.QueueNextEvent(key, protocol.RunEvent{
		EventID: "progress-1", Kind: "progress", OccurredAt: now, Payload: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("QueueNextEvent() = %v", err)
	}
	d := &daemon{store: store, control: &fakeControl{}}
	updated, err := d.deliverEvents(context.Background(), journal, journal.PendingEvents)
	if err != nil {
		t.Fatalf("deliverEvents() = %v", err)
	}
	if len(updated.PendingEvents) != 0 {
		t.Fatalf("journal pending events = %#v, want none", updated.PendingEvents)
	}
}

func TestFlushRunQueuesCounterOnlyMarkerBeforeTerminalCleanup(t *testing.T) {
	directory := t.TempDir()
	store, key := claimedStoreAt(t, directory)
	now := time.Date(2026, 9, 7, 1, 2, 3, 0, time.UTC)
	if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{
		TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`),
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveTerminal(key, state.TerminalVerdictAccepted, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkTransitionsDelivered(key, []string{"completed-1"}); err != nil {
		t.Fatal(err)
	}

	payload := json.RawMessage(`{"chunk":"first"}`)
	if _, dropped, err := store.QueueOutputEvent(key, protocol.RunEvent{
		EventID: "output-1", Kind: "output", OccurredAt: now, Payload: payload,
	}, len(payload)); err != nil || dropped {
		t.Fatalf("QueueOutputEvent(first) dropped=%t, err=%v", dropped, err)
	}
	if _, dropped, err := store.QueueOutputEvent(key, protocol.RunEvent{
		EventID: "output-2", Kind: "output", OccurredAt: now.Add(time.Second), Payload: json.RawMessage(`{"chunk":"second"}`),
	}, len(payload)); err != nil || !dropped {
		t.Fatalf("QueueOutputEvent(second) dropped=%t, err=%v", dropped, err)
	}

	// Simulate a pre-fix crash after confirming the output event but before
	// queuing its truncation marker.
	if _, err := store.MarkEventsDelivered(key, []string{"output-1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	journal, err := restarted.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 0 || journal.DroppedOutputChunks == 0 {
		t.Fatalf("simulated crash journal = %#v", journal)
	}

	daemon := &daemon{
		store:   restarted,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newID: ids(), clock: func() time.Time { return now.Add(2 * time.Second) }},
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatalf("flushRun() = %v", err)
	}
	journal, err = restarted.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "terminal_pending" || journal.DroppedOutputChunks != 0 || len(journal.PendingEvents) != 1 || journal.PendingEvents[0].Kind != "output_truncated" {
		t.Fatalf("counter-only recovery lost the marker or entered cleanup: %#v", journal)
	}
}

func TestRecoveredCleanupRulesPreserveOrRemoveJournalSafely(t *testing.T) {
	t.Run("empty path is no-op", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		journal = expireLeaseBeforeCleanup(t, store, key)
		daemon := &daemon{store: store, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
		daemon.stopRecoveredJournal(journal, "stale")
		if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
			t.Fatalf("journal = %v, want deleted", err)
		}
	})
	t.Run("missing binding is retained", func(t *testing.T) {
		daemon := &daemon{log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
		if err := daemon.cleanupRecoveredWorkspace(context.Background(), state.RunJournal{WorkspacePath: "C:\\workspace"}, false); err == nil {
			t.Fatal("cleanupRecoveredWorkspace accepted a missing binding key")
		}
	})
}

func TestTerminalRecoveredCleanupFailureRetainsJournal(t *testing.T) {
	store, key := terminalStore(t)
	defer store.Close()
	daemon := &daemon{store: store, control: &orderingControl{}, workspace: failingRecoverWorkspace{}, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	daemon.flushRun(context.Background(), journal)
	if _, err := store.LoadJournal(key); err != nil {
		t.Fatalf("journal was deleted after cleanup failure: %v", err)
	}
}

func TestJSONLParserBoundsUnterminatedRecordsAndPreservesNormalJSONL(t *testing.T) {
	parser := &jsonlParser{}
	input := make([]byte, maxJSONLRecordBytes+rawOutputChunkBytes+1)
	for index := range input {
		input[index] = 'x'
	}
	records := parser.push(input)
	if len(records) < 2 || !parser.overflow || len(parser.pending) != 0 {
		t.Fatalf("overflow records = %d, overflow = %v, pending = %d", len(records), parser.overflow, len(parser.pending))
	}
	total := 0
	for _, record := range records {
		if !record.raw || len(record.data) > rawOutputChunkBytes {
			t.Fatalf("record = %#v", record)
		}
		total += len(record.data)
	}
	if total != len(input) {
		t.Fatalf("raw bytes = %d, want %d", total, len(input))
	}
	followUp := parser.push([]byte("tail\n"))
	if len(followUp) != 1 || !followUp[0].raw || string(followUp[0].data) != "tail" {
		t.Fatalf("overflow tail = %#v", followUp)
	}

	normal := (&jsonlParser{}).push([]byte(`{"type":"progress"}` + "\n"))
	if len(normal) != 1 || normal[0].raw || string(normal[0].data) != `{"type":"progress"}` {
		t.Fatalf("normal JSONL = %#v", normal)
	}
}

func TestProviderTokenIsRedactedAcrossOutputStreamsAndChunkBoundaries(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	daemon := &daemon{store: store, options: options{newID: ids()}}
	const token = "provider-secret"
	output := newAgentOutput(config.EventFormatJSONL, token)
	now := time.Now().UTC()
	events := []execution.Event{
		{Stream: execution.Stdout, Sequence: 1, At: now, Data: []byte(`{"type":"progress","message":"before provider-`)},
		{Stream: execution.Stdout, Sequence: 2, At: now, Data: []byte("secret after" + `"}` + "\n")},
		{Stream: execution.Stderr, Sequence: 3, At: now, Data: []byte("stderr provider-")},
		{Stream: execution.Stderr, Sequence: 4, At: now, Data: []byte("secret after")},
		{Stream: execution.Stdout, Sequence: 5, At: now, Data: []byte("tail provider")},
	}
	for _, event := range events {
		if err := output.handle(daemon, key, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := output.flush(daemon, key, now); err != nil {
		t.Fatal(err)
	}
	if output.redactor == nil || output.redactor.token != nil {
		t.Fatal("provider token remained in redactor after output flush")
	}

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(token)) || bytes.Contains(encoded, []byte(base64.StdEncoding.EncodeToString([]byte(token)))) {
		t.Fatalf("provider token leaked into journal: %s", encoded)
	}
	streams := map[string][]byte{}
	var progress protocol.RunEvent
	for _, event := range journal.PendingEvents {
		if event.Kind == "progress" {
			progress = event
			continue
		}
		if event.Kind != "output" {
			continue
		}
		var payload struct {
			Stream string `json:"stream"`
			Data   string `json:"data"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.StdEncoding.DecodeString(payload.Data)
		if err != nil {
			t.Fatal(err)
		}
		streams[payload.Stream] = append(streams[payload.Stream], decoded...)
	}
	if progress.EventID == "" || strings.Contains(string(progress.Payload), token) || !strings.Contains(string(progress.Payload), redactedProviderToken) {
		t.Fatalf("progress payload = %s", progress.Payload)
	}
	if got := string(streams[string(execution.Stderr)]); got != "stderr * after" || strings.Contains(got, token) {
		t.Fatalf("stderr output = %q", got)
	}
	if got := string(streams[string(execution.Stdout)]); got != "tail provider" {
		t.Fatalf("stdout tail = %q", got)
	}
}

func TestStreamingTokenRedactorPreservesGlobalSequenceWhilePrefixIsPending(t *testing.T) {
	redactor := newStreamingTokenRedactor("provider-secret")
	now := time.Now().UTC()
	if ready := redactor.push(execution.Event{Stream: execution.Stdout, Sequence: 1, At: now, Data: []byte("stdout provider")}); len(ready) != 0 {
		t.Fatalf("stdout prefix released early: %#v", ready)
	}
	if ready := redactor.push(execution.Event{Stream: execution.Stderr, Sequence: 2, At: now, Data: []byte("stderr normal")}); len(ready) != 0 {
		t.Fatalf("later stderr released before stdout: %#v", ready)
	}
	ready := redactor.flush()
	if len(ready) != 2 || ready[0].Sequence != 1 || ready[0].Stream != execution.Stdout || string(ready[0].Data) != "stdout provider" || ready[1].Sequence != 2 || ready[1].Stream != execution.Stderr || string(ready[1].Data) != "stderr normal" {
		t.Fatalf("flushed events = %#v", ready)
	}
}

func TestStreamingTokenRedactorBoundsBlockedGlobalQueue(t *testing.T) {
	tests := []struct {
		name    string
		count   int
		payload []byte
	}{
		{name: "event limit", count: maxProviderRedactorPendingEvents + 1, payload: []byte("x")},
		{name: "byte limit", count: 5, payload: bytes.Repeat([]byte("x"), maxProviderRedactorPendingBytes/4)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			redactor := newStreamingTokenRedactor("provider-secret")
			now := time.Now().UTC()
			ready := redactor.push(execution.Event{Stream: execution.Stdout, Sequence: 1, At: now, Data: []byte("provider")})
			if len(ready) != 0 {
				t.Fatalf("stdout prefix released early: %#v", ready)
			}
			for index := 0; index < test.count; index++ {
				ready = append(ready, redactor.push(execution.Event{Stream: execution.Stderr, Sequence: uint64(index + 2), At: now, Data: test.payload})...)
				if len(redactor.pending) > maxProviderRedactorPendingEvents || redactor.pendingBytes > maxProviderRedactorPendingBytes {
					t.Fatalf("pending queue exceeded bounds: events=%d bytes=%d", len(redactor.pending), redactor.pendingBytes)
				}
			}
			ready = append(ready, redactor.flush()...)
			if len(ready) != test.count+1 || ready[0].Sequence != 1 || ready[0].Stream != execution.Stdout || string(ready[0].Data) != redactedProviderToken {
				t.Fatalf("first released event = %#v, count=%d", ready, len(ready))
			}
			stderr := make([]byte, 0, test.count*len(test.payload))
			for index, event := range ready[1:] {
				if event.Sequence != uint64(index+2) || event.Stream != execution.Stderr {
					t.Fatalf("event %d = %#v", index+1, event)
				}
				stderr = append(stderr, event.Data...)
			}
			if want := bytes.Repeat(test.payload, test.count); !bytes.Equal(stderr, want) {
				t.Fatalf("stderr bytes = %d, want %d", len(stderr), len(want))
			}
			if bytes.Contains(stderr, []byte("provider-secret")) {
				t.Fatal("provider token leaked into buffered stderr")
			}
		})
	}
}

func TestJSONLPrimitiveAndArrayUseAgentEventsAndFlushWithTerminal(t *testing.T) {
	store, key := terminalStore(t)
	defer store.Close()
	daemon := &daemon{store: store, control: &payloadValidatingControl{}, workspace: &fakeWorkspace{}, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), options: options{newID: ids()}}
	parser := &jsonlParser{}
	for _, value := range [][]byte{
		[]byte("42\n"),
		[]byte("[\"progress\"]\n"),
		[]byte("9007199254740993\n"),
	} {
		if err := daemon.queueOutput(key, config.EventFormatJSONL, parser, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: value}); err != nil {
			t.Fatal(err)
		}
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 3 || journal.PendingEvents[0].Kind != "agent_event" || journal.PendingEvents[1].Kind != "agent_event" || journal.PendingEvents[2].Kind != "agent_event" {
		t.Fatalf("events = %#v", journal.PendingEvents)
	}
	if got, want := string(journal.PendingEvents[0].Payload), `{"value":42}`; got != want {
		t.Fatalf("scalar payload = %s, want %s", got, want)
	}
	if got, want := string(journal.PendingEvents[1].Payload), `{"value":["progress"]}`; got != want {
		t.Fatalf("array payload = %s, want %s", got, want)
	}
	if got, want := string(journal.PendingEvents[2].Payload), `{"value":9007199254740993}`; got != want {
		t.Fatalf("large integer payload = %s, want %s", got, want)
	}
	daemon.flushRun(context.Background(), journal)
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("terminal journal = %v, want deleted", err)
	}
}

func TestJSONLUnknownValuesDoNotDropLaterRecords(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}}
	data := []byte("42\n[\"raw\"]\n{\"type\":\"waiting_for_input\"}\n{\"type\":\"progress\"}\n")
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: data}); err != nil {
		t.Fatal(err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 4 || journal.PendingEvents[0].Kind != "agent_event" || journal.PendingEvents[1].Kind != "agent_event" || journal.PendingEvents[2].Kind != "waiting_for_input" || journal.PendingEvents[3].Kind != "progress" {
		t.Fatalf("events = %#v", journal.PendingEvents)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "waiting_for_input" {
		t.Fatalf("transitions = %#v", journal.PendingTransitions)
	}
}

func TestJSONLSemanticEventsPreserveValidKindsAndDowngradeInvalidRecords(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.SetLocalState(key, "running"); err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{store: store, options: options{newID: ids()}}
	records := []string{
		`{"type":"summary","schema_version":1,"summary":"done"}`,
		`{"type":"finding","schema_version":1,"message":"race fixed","severity":"high"}`,
		`{"type":"artifact","schema_version":1,"path":"control/portal.js"}`,
		`{"type":"test","schema_version":1,"name":"portal","status":"passed"}`,
		`{"type":"pull_request","schema_version":1,"url":"https://example.invalid/pull/1"}`,
		`{"type":"ci","schema_version":1,"status":"passed"}`,
		`{"type":"review","schema_version":1,"status":"required"}`,
		`{"type":"ci","schema_version":2,"status":"passed"}`,
		`{"type":"pull_request","schema_version":1,"url":"javascript:alert(1)"}`,
		`{"type":"pull_request","schema_version":1,"url":"https://"}`,
	}

	data := []byte(strings.Join(records, "\n") + "\n")
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: data}); err != nil {
		t.Fatal(err)
	}

	oversized := `{"type":"summary","schema_version":1,"summary":"` + strings.Repeat("x", maxSemanticEventBytes) + `"}` + "\n"
	if err := daemon.queueOutput(key, config.EventFormatJSONL, &jsonlParser{}, execution.Event{Stream: execution.Stdout, At: time.Now().UTC(), Data: []byte(oversized)}); err != nil {
		t.Fatal(err)
	}

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"summary", "finding", "artifact", "test", "pull_request", "ci", "review", "agent_event", "agent_event", "agent_event", "agent_event"}
	if len(journal.PendingEvents) != len(want) {
		t.Fatalf("events = %d, want %d", len(journal.PendingEvents), len(want))
	}
	for index, event := range journal.PendingEvents {
		if event.Kind != want[index] {
			t.Fatalf("event %d kind = %q, want %q", index, event.Kind, want[index])
		}
	}
}

func TestRetryStopsAfterPermanentError(t *testing.T) {
	var calls int
	want := &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}
	err := retry(context.Background(), func() error {
		calls++
		return want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("retry error = %v, calls = %d", err, calls)
	}
}

func TestRetryHonorsRetryAfter(t *testing.T) {
	var calls int
	err := retry(context.Background(), func() error {
		calls++
		if calls == 1 {
			return &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: time.Nanosecond}
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("retry error = %v, calls = %d", err, calls)
	}
}

func TestRequestTimeoutRetriesButRootCancellationStops(t *testing.T) {
	t.Run("request deadline is retryable", func(t *testing.T) {
		var calls int
		err := retryWithWait(context.Background(), func() error {
			calls++
			if calls == 1 {
				return context.DeadlineExceeded
			}
			return nil
		}, func(context.Context, time.Duration) error { return nil })
		if err != nil || calls != 2 {
			t.Fatalf("retry error = %v, calls = %d", err, calls)
		}
	})

	t.Run("root cancellation stops retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls int
		err := retryWithWait(ctx, func() error {
			calls++
			return context.DeadlineExceeded
		}, func(context.Context, time.Duration) error {
			cancel()
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("retry error = %v, calls = %d", err, calls)
		}
	})
}

func TestExplicitZeroRetryAfterUsesMinimumRetryFloor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Retry-After", "0")
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = writer.Write([]byte(`{"error":{"code":"rate_limited","message":"retry"}}`))
	}))
	defer server.Close()
	client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("generic retry", func(t *testing.T) {
		var calls int
		var observed time.Duration
		err := retryWithWait(context.Background(), func() error {
			calls++
			if calls == 1 {
				_, requestErr := client.Dispatch(context.Background(), "runtime-1", 1)
				return requestErr
			}
			return nil
		}, func(_ context.Context, delay time.Duration) error {
			observed = delay
			return nil
		})
		if err != nil || calls != 2 || observed != minimumInterval {
			t.Fatalf("retry error = %v, calls = %d, delay = %s", err, calls, observed)
		}
	})

	t.Run("claim retry", func(t *testing.T) {
		api := &zeroRetryClaimControl{client: client}
		daemon := &daemon{control: api}
		var observed time.Duration
		_, err := daemon.claimWithRetryWait(context.Background(), "run-1", protocol.ClaimRequest{RuntimeID: "runtime-1", RuntimeEpoch: 1, Generation: 1, ClaimID: "claim-1"}, func(_ context.Context, delay time.Duration) error {
			observed = delay
			return nil
		})
		if err != nil || api.calls != 2 || observed != minimumInterval {
			t.Fatalf("claim error = %v, calls = %d, delay = %s", err, api.calls, observed)
		}
	})
}

func TestRenewalCommandsUseSerialExecutorWithoutBlockingLiveness(t *testing.T) {
	store, first := claimedStore(t)
	defer store.Close()
	second := state.RunKey{RunID: "run-2", Generation: 1}
	_, err := store.SaveClaimIntent(state.ClaimIntent{Key: second, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-2", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveClaimGrant(second, protocol.ClaimResponse{RunID: second.RunID, Generation: second.Generation, ClaimID: "claim-2", LeaseToken: "lease-2", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(first, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateLeaseExpiry(second, now.Add(leaseSafetyMargin+time.Second)); err != nil {
		t.Fatal(err)
	}
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	api := &blockingReactorControl{renewEntered: make(chan struct{}, 1)}
	daemon := &daemon{
		store:         store,
		control:       api,
		options:       options{clock: func() time.Time { return now }, newID: ids()},
		leaseDuration: 10 * time.Second,
		running:       map[state.RunKey]*runningRun{first: {process: input}, second: {process: fakeProcess{}}},
		slots:         make(chan struct{}, 2),
		commandWake:   make(chan struct{}, 1),
		commands:      newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var releaseInput sync.Once
	release := func() { releaseInput.Do(func() { close(input.release) }) }
	defer func() {
		release()
		cancel()
	}()
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	command := protocol.Command{CommandID: "input-1", RunID: first.RunID, Generation: first.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	daemon.enqueueCommand(command)
	daemon.enqueueCommand(command)
	<-input.entered
	renewed := make(chan struct{})
	go func() { daemon.renewLeases(ctx); close(renewed) }()
	select {
	case <-api.renewEntered:
	case <-time.After(testHangGuard):
		t.Fatal("blocked command executor prevented another run renewal")
	}
	<-renewed
	release()
	cancel()
	select {
	case <-executorDone:
	case <-time.After(testHangGuard):
		t.Fatal("command executor did not exit after shutdown")
	}
	if input.writes != 1 {
		t.Fatalf("WriteInput calls = %d, want 1 for duplicate command ID", input.writes)
	}
}

func TestObserveControlClockLogsOnlyStateChanges(t *testing.T) {
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	var logs bytes.Buffer
	daemon := &daemon{
		options: options{clock: func() time.Time { return now }},
		log:     slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	daemon.observeControlClock(now.Add(30 * time.Second))
	daemon.observeControlClock(now.Add(30 * time.Second))
	daemon.observeControlClock(now.Add(30 * time.Second))
	if got := strings.Count(logs.String(), "control_clock_skew_detected"); got != 1 {
		t.Fatalf("skew warning count = %d, want 1; logs=%s", got, logs.String())
	}
	daemon.observeControlClock(now)
	if got := strings.Count(logs.String(), "control_clock_skew_cleared"); got != 1 {
		t.Fatalf("skew cleared count = %d, want 1; logs=%s", got, logs.String())
	}
}

func TestHeartbeatAndSyncObserveControlServerTime(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 8, 1, 2, 3, 0, time.UTC)
	var logs bytes.Buffer
	control := &clockSnapshotControl{
		heartbeat: protocol.RuntimeSnapshot{ServerTime: now.Add(30 * time.Second)},
		dispatch:  protocol.RuntimeSnapshot{ServerTime: now.Add(30 * time.Second)},
	}
	d := &daemon{
		store:        store,
		control:      control,
		log:          slog.New(slog.NewJSONHandler(&logs, nil)),
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		options:      options{clock: func() time.Time { return now }},
	}
	d.heartbeat(context.Background())
	d.sync(context.Background())
	d.heartbeat(context.Background())
	if got := strings.Count(logs.String(), "control_clock_skew_detected"); got != 1 {
		t.Fatalf("clock skew warnings = %d, want 1; logs=%s", got, logs.String())
	}
	control.heartbeat.ServerTime = now
	d.heartbeat(context.Background())
	if got := strings.Count(logs.String(), "control_clock_skew_cleared"); got != 1 {
		t.Fatalf("clock skew clear messages = %d, want 1; logs=%s", got, logs.String())
	}
}

func TestRenewalAndSnapshotDoNotDuplicateCommandExecution(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
		t.Fatal(err)
	}
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	api := &renewalCommandControl{command: command, renewEntered: make(chan struct{}, 1)}
	daemon := &daemon{
		store:         store,
		control:       api,
		options:       options{clock: func() time.Time { return now }, newID: ids()},
		leaseDuration: 10 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {process: input}},
		slots:         make(chan struct{}, 1),
		commandWake:   make(chan struct{}, 1),
		commands:      newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var releaseInput sync.Once
	release := func() { releaseInput.Do(func() { close(input.release) }) }
	defer func() {
		release()
		cancel()
	}()
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	renewed := make(chan struct{})
	go func() { daemon.renewLeases(ctx); close(renewed) }()
	<-api.renewEntered
	<-input.entered
	snapshotDone := make(chan struct{})
	go func() {
		daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
		close(snapshotDone)
	}()
	select {
	case <-snapshotDone:
		t.Fatal("snapshot bypassed in-flight command serialization")
	default:
	}
	release()
	<-renewed
	<-snapshotDone
	cancel()
	<-executorDone
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if input.writes != 1 || len(journal.PendingCommandAcknowledgements) != 1 {
		t.Fatalf("stdin writes = %d, acknowledgements = %#v", input.writes, journal.PendingCommandAcknowledgements)
	}
}

func TestBlockedInputDoesNotBlockAnotherRunCommand(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, first := claimedStore(t)
	defer store.Close()
	second := state.RunKey{RunID: "run-2", Generation: 1}
	if _, err := store.SaveClaimIntent(state.ClaimIntent{Key: second, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-2", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveClaimGrant(second, protocol.ClaimResponse{RunID: second.RunID, Generation: second.Generation, ClaimID: "claim-2", LeaseToken: "lease-2", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetLocalState(second, "waiting_for_input"); err != nil {
		t.Fatal(err)
	}
	blocked := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	otherEntered := make(chan struct{})
	other := &recordingProcess{beforeWrite: func() { close(otherEntered) }}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{first: {process: blocked}, second: {process: other}},
		slots:       make(chan struct{}, 2),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	firstDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-1", RunID: first.RunID, Generation: first.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)})
	<-blocked.entered
	secondDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-2", RunID: second.RunID, Generation: second.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)})
	otherStartedBeforeRelease := false
	select {
	case <-otherEntered:
		otherStartedBeforeRelease = true
	case <-time.After(3 * time.Second):
	}
	close(blocked.release)
	<-firstDone
	<-secondDone
	cancel()
	<-executorDone
	if !otherStartedBeforeRelease {
		t.Fatal("blocked input delayed a command for another run")
	}
	if other.writes != 1 {
		t.Fatalf("other run writes = %d, want 1", other.writes)
	}
}

func TestSameRunCommandsPreserveFIFO(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: process}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()

	firstDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"sequence":1}`)})
	<-firstDone
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandAcknowledgementsDelivered(key, []string{journal.InputCommandIntent.AckID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetLocalState(key, "waiting_for_input"); err != nil {
		t.Fatal(err)
	}
	secondDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-2", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"sequence":2}`)})
	<-secondDone
	cancel()
	<-executorDone

	firstIndex := bytes.Index(process.input, []byte(`"sequence":1`))
	secondIndex := bytes.Index(process.input, []byte(`"sequence":2`))
	if process.writes != 2 || firstIndex < 0 || secondIndex <= firstIndex {
		t.Fatalf("writes = %d, input = %q, want FIFO input records", process.writes, process.input)
	}
}

func TestSameCommandIDIsScopedToRun(t *testing.T) {
	store, first := claimedStore(t)
	defer store.Close()
	second := state.RunKey{RunID: "run-2", Generation: 1}
	if _, err := store.SaveClaimIntent(state.ClaimIntent{Key: second, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-2", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveClaimGrant(second, protocol.ClaimResponse{RunID: second.RunID, Generation: second.Generation, ClaimID: "claim-2", LeaseToken: "lease-2", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetLocalState(second, "waiting_for_input"); err != nil {
		t.Fatal(err)
	}
	firstProcess := &recordingProcess{}
	secondProcess := &recordingProcess{}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{first: {process: firstProcess}, second: {process: secondProcess}},
		slots:       make(chan struct{}, 2),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()

	firstDone := daemon.enqueueCommand(protocol.Command{CommandID: "shared-id", RunID: first.RunID, Generation: first.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"run":1}`)})
	secondDone := daemon.enqueueCommand(protocol.Command{CommandID: "shared-id", RunID: second.RunID, Generation: second.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"run":2}`)})
	<-firstDone
	<-secondDone
	cancel()
	<-executorDone

	if firstProcess.writes != 1 || secondProcess.writes != 1 {
		t.Fatalf("writes = (%d, %d), want one command per run", firstProcess.writes, secondProcess.writes)
	}
}

func TestCancelPreemptsBlockedInputInSameSnapshot(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{}), terminated: make(chan struct{})}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: input, runLifecycle: runLifecycle{claimed: true}}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	completions, ok := daemon.enqueueSnapshotCommands([]protocol.Command{
		{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)},
		{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel", Payload: json.RawMessage(`{}`)},
	})
	if !ok {
		t.Fatal("snapshot commands were not queued")
	}
	snapshotDone := make(chan struct{})
	go func() {
		waitCommandCompletions(ctx, completions)
		close(snapshotDone)
	}()
	select {
	case <-input.terminated:
	case <-time.After(testHangGuard):
		t.Fatal("cancel did not preempt blocked input")
	}
	// A terminated process cannot accept more input: release the blocked write here instead of waiting
	// out inputWriteTimeout when the input handler won the race for inputMu and the cancel receipt is queued behind it.
	close(input.release)
	<-completions[1].done
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	terminalQueued := journal.LocalState == "terminal_pending" && journal.TerminalState == "cancelled"
	cancelAcknowledged := false
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		if acknowledgement.CommandID == "cancel-1" && acknowledgement.Outcome == "applied" {
			cancelAcknowledged = true
		}
	}
	<-snapshotDone
	cancel()
	<-executorDone
	if !terminalQueued || !cancelAcknowledged {
		t.Fatalf("terminal queued = %t, cancel acknowledged = %t", terminalQueued, cancelAcknowledged)
	}
}

func TestCancelRejectsQueuedInputAfterPreemption(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{}), terminated: make(chan struct{})}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		log:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: input, runLifecycle: runLifecycle{claimed: true}}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()

	firstDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"first"}`)})
	<-input.entered
	secondDone := daemon.enqueueCommand(protocol.Command{CommandID: "input-2", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{"answer":"second"}`)})
	cancelDone := daemon.enqueueCommand(protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel", Payload: json.RawMessage(`{}`)})
	<-input.terminated
	close(input.release)
	<-firstDone
	<-secondDone
	<-cancelDone
	cancel()
	<-executorDone

	if input.writes != 1 {
		t.Fatalf("WriteInput calls after cancellation = %d, want 1", input.writes)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := make(map[string]string, len(journal.PendingCommandAcknowledgements))
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		outcomes[acknowledgement.CommandID] = acknowledgement.Outcome
	}
	if outcomes["input-2"] != "rejected" {
		t.Fatalf("queued input outcome = %q, want rejected", outcomes["input-2"])
	}
	if outcomes["input-1"] != "applied" {
		t.Fatalf("in-flight input outcome = %q, want applied after it won the input lifecycle lock", outcomes["input-1"])
	}
}

func TestScheduledSnapshotCancelPreemptsBlockedInputAndJoins(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{}), terminated: make(chan struct{})}
	cancelPersisted := make(chan struct{}, 1)
	faultStore.OnQueueTerminalTransitionAndAcknowledgementAt = func(key state.RunKey, transition protocol.StateTransitionRequest, acknowledgement protocol.CommandAcknowledgement, enteredAt time.Time) (state.RunJournal, error) {
		journal, err := store.QueueTerminalTransitionAndAcknowledgementAt(key, transition, acknowledgement, enteredAt)
		if err == nil {
			cancelPersisted <- struct{}{}
		}
		return journal, err
	}
	daemon := &daemon{
		store:   faultStore,
		control: &terminalRetryControl{transitionErr: transportError("offline")},
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{
			clock:    func() time.Time { return now },
			newID:    ids(),
			newTimer: blockedTimerFactory,
		},
		leaseDuration: 120 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {process: input, runLifecycle: runLifecycle{claimed: true}}},
		slots:         make(chan struct{}, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := daemon.startBackground(ctx)

	daemon.scheduleSnapshot(protocol.RuntimeSnapshot{Commands: []protocol.Command{{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}}})
	<-input.entered
	daemon.scheduleSnapshot(protocol.RuntimeSnapshot{Commands: []protocol.Command{{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel", Payload: json.RawMessage(`{}`)}}})
	select {
	case <-input.terminated:
	case <-time.After(testHangGuard):
		t.Fatal("scheduled cancel did not preempt blocked input")
	}
	close(input.release)
	select {
	case <-cancelPersisted:
	case <-time.After(testHangGuard):
		t.Fatal("scheduled cancellation did not persist after input completion")
	}
	// The cancellation receipt is persisted under the run's input lock, after the preempted input
	// command recorded its outcome and acknowledgement: the durable state below is already settled, no poll is needed.
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	inputSettled := journal.InputCommandIntent != nil &&
		(journal.InputCommandIntent.Outcome == "applied" || journal.InputCommandIntent.Outcome == "failed")
	if inputSettled && !journal.InputCommandIntent.AcknowledgementDelivered {
		inputSettled = false
		for _, acknowledgement := range journal.PendingCommandAcknowledgements {
			if acknowledgement.CommandID == "input-1" && acknowledgement.Outcome == journal.InputCommandIntent.Outcome {
				inputSettled = true
				break
			}
		}
	}
	if journal.LocalState != "terminal_pending" || !inputSettled {
		t.Fatalf("scheduled cancellation journal = %#v", journal)
	}
	outcomes := make(map[string]string, len(journal.PendingCommandAcknowledgements))
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		outcomes[acknowledgement.CommandID] = acknowledgement.Outcome
	}
	if outcomes["cancel-1"] != "applied" {
		t.Fatalf("scheduled cancellation outcomes = %#v", outcomes)
	}

	joined := make(chan struct{})
	go func() {
		done()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(testHangGuard):
		t.Fatal("background shutdown did not join command and snapshot workers")
	}
}

func TestBlockedCommandDoesNotDelayUnrelatedScheduledAssignment(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	started := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   &fakeControl{},
		workspace: &fakeWorkspace{},
		start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			started <- struct{}{}
			return fakeProcess{}, nil
		},
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      map[state.RunKey]*runningRun{key: {process: input, runLifecycle: runLifecycle{claimed: true}}},
		slots:        make(chan struct{}, 2),
		background:   ctx,
		commandWake:  make(chan struct{}, 1),
		commands:     newCommandQueue(),
	}
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	var release sync.Once
	defer func() {
		release.Do(func() { close(input.release) })
		cancel()
		<-executorDone
		daemon.snapshotWG.Wait()
		daemon.workers.Wait()
	}()

	daemon.scheduleSnapshot(protocol.RuntimeSnapshot{
		Commands:    []protocol.Command{{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}},
		Assignments: []protocol.Assignment{{RunID: "run-2", Generation: 1, Work: protocol.Work{Goal: "g"}}},
	})
	<-input.entered
	select {
	case <-started:
	case <-time.After(testHangGuard):
		t.Fatal("blocked command delayed an unrelated assignment")
	}
	release.Do(func() { close(input.release) })
}

func TestReleaseRunUnblocksCommandWaiters(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: input}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	firstDone := daemon.enqueueCommand(command)
	<-input.entered
	duplicateDone := daemon.enqueueCommand(command)

	daemon.releaseRun(key)
	for name, completion := range map[string]<-chan struct{}{"original": firstDone, "duplicate": duplicateDone} {
		select {
		case <-completion:
		case <-time.After(testHangGuard):
			t.Fatalf("%s command waiter remained blocked after run release", name)
		}
	}
	close(input.release)
	cancel()
	<-executorDone
}

func TestDeliveredCommandReceiptEvictsCompletedDedupeEntry(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	daemon := &daemon{
		store:       store,
		control:     &fakeControl{},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: process}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(ctx, journal); err != nil {
		t.Fatal(err)
	}
	if len(daemon.commands.byKey) != 0 {
		t.Fatalf("completed command receipt survived delivery: %#v", daemon.commands.byKey)
	}
	daemon.releaseRun(key)
	if len(daemon.commands.byKey) != 0 {
		t.Fatalf("completed command receipts survived run release: %#v", daemon.commands.byKey)
	}
	cancel()
	select {
	case <-executorDone:
	case <-time.After(testHangGuard):
		t.Fatal("command executor did not exit")
	}
}

func TestAcknowledgementDeliverySuppressesLateCommandsFromEverySnapshotResponse(t *testing.T) {
	tests := []struct {
		name   string
		method string
		start  func(*daemon, context.Context)
	}{
		{name: "heartbeat", method: "heartbeat", start: func(daemon *daemon, ctx context.Context) { daemon.heartbeat(ctx) }},
		{name: "dispatch", method: "dispatch", start: func(daemon *daemon, ctx context.Context) { daemon.sync(ctx) }},
		{name: "reconcile", method: "reconcile", start: func(daemon *daemon, ctx context.Context) { daemon.reconcile(ctx) }},
		{name: "renew lease", method: "renew", start: func(daemon *daemon, ctx context.Context) { daemon.renewLeases(ctx) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			if test.method == "renew" {
				if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			process := &recordingProcess{}
			command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
			control := &lateCommandControl{method: test.method, entered: make(chan struct{}, 1), release: make(chan struct{}), command: command, leaseExpiresAt: now.Add(time.Minute)}
			daemon := &daemon{
				store:         store,
				control:       control,
				options:       options{clock: func() time.Time { return now }, newID: ids()},
				leaseDuration: 10 * time.Second,
				running:       map[state.RunKey]*runningRun{key: {process: process}},
				slots:         make(chan struct{}, 1),
				commandWake:   make(chan struct{}, 1),
				commands:      newCommandQueue(),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			executorDone := make(chan struct{})
			go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
			daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
			journal, err := store.LoadJournal(key)
			if err != nil {
				t.Fatal(err)
			}
			responseDone := make(chan struct{})
			go func() {
				test.start(daemon, ctx)
				close(responseDone)
			}()
			<-control.entered
			if err := daemon.flushRun(ctx, journal); err != nil {
				t.Fatal(err)
			}
			if !hasCommandRequestTombstone(daemon, commandKey{run: key, id: command.CommandID}) {
				t.Fatal("acknowledgement delivery did not retain a tombstone for the in-flight response")
			}
			close(control.release)
			select {
			case <-responseDone:
			case <-time.After(testHangGuard):
				t.Fatal("late response did not complete")
			}
			if process.writes != 1 {
				t.Fatalf("WriteInput calls after late response = %d, want 1", process.writes)
			}
			if requests, queued := commandRequestCounts(daemon); requests != 0 || queued != 0 {
				t.Fatalf("request tombstones = %d, queued commands = %d, want none", requests, queued)
			}
			cancel()
			select {
			case <-executorDone:
			case <-time.After(testHangGuard):
				t.Fatal("command executor did not exit")
			}
		})
	}
}

func TestAcknowledgementDeliveryTombstonesEveryPreAckRequest(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	process := &recordingProcess{}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	firstGate := make(chan struct{})
	secondGate := make(chan struct{})
	control := &lateCommandControl{method: "dispatch", entered: make(chan struct{}, 2), releases: []<-chan struct{}{firstGate, secondGate}, command: command}
	daemon := &daemon{store: store, control: control, options: options{newID: ids()}, running: map[state.RunKey]*runningRun{key: {process: process}}, commandWake: make(chan struct{}, 1), commands: newCommandQueue()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan struct{}, 2)
	go func() { daemon.sync(ctx); completed <- struct{}{} }()
	go func() { daemon.sync(ctx); completed <- struct{}{} }()
	<-control.entered
	<-control.entered
	if err := daemon.flushRun(ctx, journal); err != nil {
		t.Fatal(err)
	}
	if requests, _ := commandRequestCounts(daemon); requests != 2 {
		t.Fatalf("pre-ack request count = %d, want 2", requests)
	}
	if !hasCommandRequestTombstone(daemon, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("pre-ack requests were not tombstoned")
	}
	close(firstGate)
	select {
	case <-completed:
	case <-time.After(testHangGuard):
		t.Fatal("first late dispatch did not complete")
	}
	if requests, _ := commandRequestCounts(daemon); requests != 1 {
		t.Fatalf("request count after first stale response = %d, want 1", requests)
	}
	if !hasCommandRequestTombstone(daemon, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("second pre-ack request lost its tombstone")
	}
	close(secondGate)
	select {
	case <-completed:
	case <-time.After(testHangGuard):
		t.Fatal("second late dispatch did not complete")
	}
	if process.writes != 1 {
		t.Fatalf("WriteInput calls after two stale responses = %d, want 1", process.writes)
	}
	if requests, queued := commandRequestCounts(daemon); requests != 0 || queued != 0 {
		t.Fatalf("request tombstones = %d, queued commands = %d, want none", requests, queued)
	}
	cancel()
	<-executorDone
}

func TestAcknowledgementPersistenceDoesNotBlockNewCommandRequests(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	process := &recordingProcess{}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	control := &lateCommandControl{method: "dispatch", entered: make(chan struct{}, 1), release: make(chan struct{}), command: command}
	persistEntered := make(chan struct{}, 1)
	persistRelease := make(chan struct{})
	faultStore.OnMarkCommandAcknowledgementsDelivered = func(key state.RunKey, acknowledgementIDs []string) (state.RunJournal, error) {
		persistEntered <- struct{}{}
		<-persistRelease
		return store.MarkCommandAcknowledgementsDelivered(key, acknowledgementIDs)
	}
	daemon := &daemon{
		store:   faultStore,
		control: control,
		options: options{
			newID: ids(),
		},
		running:     map[state.RunKey]*runningRun{key: {process: process}},
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	responseDone := make(chan struct{})
	go func() { daemon.sync(ctx); close(responseDone) }()
	<-control.entered
	flushDone := make(chan error, 1)
	go func() { flushDone <- daemon.flushRun(ctx, journal) }()
	<-persistEntered
	if !hasCommandRequestTombstone(daemon, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("acknowledgement persistence did not preinstall the stale response tombstone")
	}
	requestStarted := make(chan uint64, 1)
	go func() { requestStarted <- daemon.beginCommandRequest() }()
	var duringPersistenceRequestID uint64
	select {
	case duringPersistenceRequestID = <-requestStarted:
	case <-time.After(testHangGuard):
		t.Fatal("beginCommandRequest blocked on acknowledgement persistence")
	}
	if requests, queued := commandRequestCounts(daemon); requests != 2 || queued != 1 {
		t.Fatalf("during persistence requests = %d, queued commands = %d, want 2 and 1", requests, queued)
	}
	if commandRequestHasTombstone(daemon, duringPersistenceRequestID, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("request started after the pre-ack cutoff inherited a tombstone")
	}
	close(control.release)
	select {
	case <-responseDone:
	case <-time.After(testHangGuard):
		t.Fatal("stale dispatch did not complete during acknowledgement persistence")
	}
	if process.writes != 1 {
		t.Fatalf("WriteInput calls while acknowledgement persistence was blocked = %d, want 1", process.writes)
	}
	daemon.finishCommandRequest(duringPersistenceRequestID)
	close(persistRelease)
	if err := <-flushDone; err != nil {
		t.Fatal(err)
	}
	postAckRequestID := daemon.beginCommandRequest()
	if commandRequestHasTombstone(daemon, postAckRequestID, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("request started after acknowledgement persistence inherited a tombstone")
	}
	if requests, queued := commandRequestCounts(daemon); requests != 1 || queued != 0 {
		t.Fatalf("post-ack request count = %d, queued commands = %d, want 1 and 0", requests, queued)
	}
	daemon.finishCommandRequest(postAckRequestID)
	if process.writes != 1 {
		t.Fatalf("WriteInput calls after stale response = %d, want 1", process.writes)
	}
	if requests, queued := commandRequestCounts(daemon); requests != 0 || queued != 0 {
		t.Fatalf("request tombstones = %d, queued commands = %d, want none", requests, queued)
	}
	cancel()
	<-executorDone
}

func TestFailedAcknowledgementPersistenceKeepsProvisionalTombstoneUntilResponseEnds(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	faultStore := apptest.NewFaultStoreFrom(store)
	process := &recordingProcess{}
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	control := &lateCommandControl{method: "dispatch", entered: make(chan struct{}, 1), release: make(chan struct{}), command: command}
	faultStore.OnMarkCommandAcknowledgementsDelivered = func(state.RunKey, []string) (state.RunJournal, error) {
		return state.RunJournal{}, errors.New("injected acknowledgement persistence failure")
	}
	daemon := &daemon{
		store:   faultStore,
		control: control,
		options: options{
			newID: ids(),
		},
		running:     map[state.RunKey]*runningRun{key: {process: process}},
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{Commands: []protocol.Command{command}})
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	responseDone := make(chan struct{})
	go func() { daemon.sync(ctx); close(responseDone) }()
	<-control.entered
	if err := daemon.flushRun(ctx, journal); err == nil {
		t.Fatal("flushRun() succeeded despite acknowledgement persistence failure")
	}
	if !hasCommandRequestTombstone(daemon, commandKey{run: key, id: command.CommandID}) {
		t.Fatal("failed acknowledgement persistence rolled back the provisional tombstone")
	}
	close(control.release)
	select {
	case <-responseDone:
	case <-time.After(testHangGuard):
		t.Fatal("stale dispatch did not complete")
	}
	if process.writes != 1 {
		t.Fatalf("WriteInput calls after failed acknowledgement persistence = %d, want 1", process.writes)
	}
	if requests, queued := commandRequestCounts(daemon); requests != 0 || queued != 1 {
		t.Fatalf("request tombstones = %d, queued commands = %d, want 0 and 1", requests, queued)
	}
	cancel()
	<-executorDone
}

func TestCommandRequestClearsAfterErroredSnapshotResponses(t *testing.T) {
	for _, test := range []struct {
		name   string
		method string
		start  func(*daemon, context.Context)
	}{
		{name: "heartbeat", method: "heartbeat", start: func(daemon *daemon, ctx context.Context) { daemon.heartbeat(ctx) }},
		{name: "dispatch", method: "dispatch", start: func(daemon *daemon, ctx context.Context) { daemon.sync(ctx) }},
		{name: "reconcile", method: "reconcile", start: func(daemon *daemon, ctx context.Context) { daemon.reconcile(ctx) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := state.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			control := &lateCommandControl{method: test.method, entered: make(chan struct{}, 1), release: make(chan struct{}), err: errors.New("injected response failure")}
			daemon := &daemon{store: store, control: control, log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { test.start(daemon, ctx); close(done) }()
			<-control.entered
			close(control.release)
			select {
			case <-done:
			case <-time.After(testHangGuard):
				t.Fatal("response handling did not finish")
			}
			if requests, _ := commandRequestCounts(daemon); requests != 0 {
				t.Fatalf("command request barriers = %d, want 0", requests)
			}
			cancel()
		})
	}
}

func TestCancelledSnapshotDoesNotLaunchAssignmentsBehindBlockedCommand(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	input := &blockingInputProcess{entered: make(chan struct{}, 1), release: make(chan struct{})}
	started := make(chan struct{}, 1)
	command := protocol.Command{CommandID: "input-1", RunID: key.RunID, Generation: key.Generation, Kind: "provide_input", Payload: json.RawMessage(`{}`)}
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   &fakeControl{},
		workspace: &fakeWorkspace{},
		start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
			started <- struct{}{}
			return fakeProcess{}, nil
		},
		options:     options{newID: ids()},
		running:     map[state.RunKey]*runningRun{key: {process: input}},
		slots:       make(chan struct{}, 1),
		commandWake: make(chan struct{}, 1),
		commands:    newCommandQueue(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	executorDone := make(chan struct{})
	go func() { daemon.runCommandExecutor(ctx); close(executorDone) }()
	snapshotDone := make(chan struct{})
	go func() {
		daemon.handleSnapshot(ctx, protocol.RuntimeSnapshot{
			Commands:    []protocol.Command{command},
			Assignments: []protocol.Assignment{{RunID: "run-2", Generation: 1, Work: protocol.Work{Goal: "g"}}},
		})
		close(snapshotDone)
	}()
	<-input.entered
	cancel()
	select {
	case <-snapshotDone:
	case <-time.After(testHangGuard):
		t.Fatal("cancelled snapshot stayed blocked behind command execution")
	}
	select {
	case <-started:
		t.Fatal("cancelled snapshot started an assignment")
	default:
	}
	close(input.release)
	select {
	case <-executorDone:
	case <-time.After(testHangGuard):
		t.Fatal("command executor did not join after blocked input released")
	}
}

func TestTerminalOutboxBackoffSuppressesPermanentFailuresAndResets(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	t.Run("retry after delays terminal delivery no later than grace", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		if _, err := store.UpdateLeaseExpiry(key, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now); err != nil {
			t.Fatal(err)
		}
		api := &terminalRetryControl{transitionErr: &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: 10 * time.Minute}}
		loop := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		loop.flushAll(context.Background())
		loop.flushAll(context.Background())
		if api.transitionCalls != 1 {
			t.Fatalf("terminal transition calls before Retry-After = %d, want 1", api.transitionCalls)
		}
		entry := loop.outboxRetry[key]
		if want := now.Add(terminalGrace); !entry.retryAt.Equal(want) {
			t.Fatalf("retry at = %s, want delivery deadline %s", entry.retryAt, want)
		}
		now = now.Add(terminalGrace)
		loop.flushAll(context.Background())
		if api.transitionCalls != 2 {
			t.Fatalf("terminal transition calls at grace = %d, want 2", api.transitionCalls)
		}
	})

	t.Run("delivery deadline follows lease rather than later terminal entry", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		leaseExpiry := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		entryAt := leaseExpiry.Add(time.Minute)
		if _, err := store.UpdateLeaseExpiry(key, leaseExpiry); err != nil {
			t.Fatal(err)
		}
		if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, entryAt); err != nil {
			t.Fatal(err)
		}
		now := entryAt
		api := &terminalRetryControl{transitionErr: &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: 10 * time.Minute}}
		loop := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		loop.flushAll(context.Background())
		if want := leaseExpiry.Add(terminalGrace); !loop.outboxRetry[key].retryAt.Equal(want) {
			t.Fatalf("retry at = %s, want lease delivery deadline %s", loop.outboxRetry[key].retryAt, want)
		}
		now = leaseExpiry.Add(terminalGrace + time.Second)
		loop.flushAll(context.Background())
		if got := loop.outboxRetry[key].retryAt; !got.Equal(now.Add(10 * time.Minute)) {
			t.Fatalf("expired delivery deadline kept retry capped at %s", got)
		}
	})

	t.Run("permanent failure is suppressed until journal changes or restart", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now); err != nil {
			t.Fatal(err)
		}
		api := &terminalRetryControl{transitionErr: &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}}
		loop := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		loop.flushAll(context.Background())
		loop.flushAll(context.Background())
		if api.transitionCalls != 1 {
			t.Fatalf("permanent terminal calls = %d, want 1", api.transitionCalls)
		}
		if _, err := store.QueueCommandAcknowledgement(key, protocol.CommandAcknowledgement{CommandID: "journal-change", Outcome: "rejected", AckID: "journal-change-ack"}); err != nil {
			t.Fatal(err)
		}
		loop.flushAll(context.Background())
		if api.transitionCalls != 2 {
			t.Fatalf("changed terminal journal calls = %d, want 2", api.transitionCalls)
		}
		restarted := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		restarted.flushAll(context.Background())
		if api.transitionCalls != 3 {
			t.Fatalf("restarted terminal calls = %d, want 3", api.transitionCalls)
		}
	})

	t.Run("malformed terminal transition response retries on cadence", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		if _, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(`{"`))
		}))
		defer server.Close()
		client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		api := &responseErrorTerminalControl{client: client, transitionFailures: 1}
		loop := &daemon{store: store, control: api, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		loop.flushAll(context.Background())
		if api.transitionCalls != 1 {
			t.Fatalf("malformed terminal transition calls = %d, want 1", api.transitionCalls)
		}
		entry := loop.outboxRetry[key]
		if entry.permanent || !entry.retryAt.Equal(now.Add(minimumInterval)) {
			t.Fatalf("malformed terminal transition retry = %#v", entry)
		}
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].TransitionID != "completed-1" {
			t.Fatalf("malformed terminal transition changed durable outbox: %#v", journal)
		}
		now = now.Add(minimumInterval)
		loop.flushAll(context.Background())
		if api.transitionCalls != 2 {
			t.Fatalf("recovered terminal transition calls = %d, want 2", api.transitionCalls)
		}
		if got, want := api.transitionIDs, []string{"completed-1", "completed-1"}; !sameStrings(got, want) {
			t.Fatalf("terminal transition IDs = %#v, want %#v", got, want)
		}
		if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
			t.Fatalf("terminal transition journal = %v, want deleted", err)
		}
	})

	t.Run("malformed terminal acknowledgement response retries on cadence", func(t *testing.T) {
		store, key := claimedStore(t)
		defer store.Close()
		now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(`{"`))
		}))
		defer server.Close()
		client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		api := &responseErrorTerminalControl{client: client, acknowledgementFailures: 1}
		loop := &daemon{store: store, control: api, options: options{newID: ids(), clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
		if err := loop.queueCancelledTerminalAndAcknowledgement(key, "cancel-1"); err != nil {
			t.Fatal(err)
		}
		loop.flushAll(context.Background())
		if api.acknowledgementCalls != 1 {
			t.Fatalf("malformed terminal acknowledgement calls = %d, want 1", api.acknowledgementCalls)
		}
		entry := loop.outboxRetry[key]
		if entry.permanent || !entry.retryAt.Equal(now.Add(minimumInterval)) {
			t.Fatalf("malformed terminal acknowledgement retry = %#v", entry)
		}
		journal, err := store.LoadJournal(key)
		if err != nil {
			t.Fatal(err)
		}
		if journal.TerminalVerdict != state.TerminalVerdictAccepted || len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 1 {
			t.Fatalf("malformed terminal acknowledgement changed durable outbox: %#v", journal)
		}
		ackID := journal.PendingCommandAcknowledgements[0].AckID
		now = now.Add(minimumInterval)
		loop.flushAll(context.Background())
		if api.acknowledgementCalls != 2 {
			t.Fatalf("recovered terminal acknowledgement calls = %d, want 2", api.acknowledgementCalls)
		}
		if got, want := api.acknowledgementIDs, []string{ackID, ackID}; !sameStrings(got, want) {
			t.Fatalf("terminal acknowledgement IDs = %#v, want %#v", got, want)
		}
		if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
			t.Fatalf("terminal acknowledgement journal = %v, want deleted", err)
		}
		if ackID == "" {
			t.Fatal("terminal acknowledgement did not preserve an acknowledgement ID")
		}
	})
}

func TestTerminalOutboxRetryDelayUsesMinimumCadence(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	tests := []struct {
		name   string
		newErr func(*testing.T) error
	}{
		{
			name: "subsecond retry after",
			newErr: func(*testing.T) error {
				return &control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: time.Nanosecond}
			},
		},
		{
			name: "explicit zero retry after",
			newErr: func(t *testing.T) error {
				t.Helper()
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					writer.Header().Set("Retry-After", "0")
					writer.WriteHeader(http.StatusTooManyRequests)
					_, _ = writer.Write([]byte(`{"error":{"code":"rate_limited","message":"retry"}}`))
				}))
				t.Cleanup(server.Close)
				client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
				if err != nil {
					t.Fatal(err)
				}
				_, err = client.Dispatch(context.Background(), "runtime-1", 1)
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, key := claimedStore(t)
			defer store.Close()
			now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
			journal, err := store.QueueTerminalTransitionAt(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: json.RawMessage(`{}`)}, now)
			if err != nil {
				t.Fatal(err)
			}
			loop := &daemon{store: store, options: options{clock: func() time.Time { return now }}, outboxRetry: make(map[state.RunKey]outboxRetry)}
			loop.recordOutboxFailure(context.Background(), journal, test.newErr(t))
			entry := loop.outboxRetry[key]
			if entry.permanent || !entry.retryAt.Equal(now.Add(minimumInterval)) {
				t.Fatalf("terminal retry = %#v", entry)
			}
			if loop.outboxDue(journal) {
				t.Fatal("terminal outbox was due before the minimum retry interval")
			}
			now = now.Add(minimumInterval)
			if !loop.outboxDue(journal) {
				t.Fatal("terminal outbox was not due at the minimum retry interval")
			}
		})
	}
}

func TestOrdinaryOutboxFailuresRemainCadenceDriven(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	if _, err := store.QueueEvent(key, protocol.RunEvent{EventID: "event-1", Sequence: 1, Kind: "progress", OccurredAt: time.Now(), Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	api := &ordinaryOutboxFailureControl{}
	loop := &daemon{store: store, control: api, options: options{clock: time.Now}, outboxRetry: make(map[state.RunKey]outboxRetry)}
	loop.flushAll(context.Background())
	loop.flushAll(context.Background())
	if api.eventCalls != 2 {
		t.Fatalf("ordinary event calls = %d, want 2", api.eventCalls)
	}
	if len(loop.outboxRetry) != 0 {
		t.Fatalf("ordinary outbox created terminal retry state: %#v", loop.outboxRetry)
	}
}

func TestLargePersistedEventBacklogDrainsAfterNoContentAcknowledgement(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()

	payload := append([]byte{'"'}, bytes.Repeat([]byte("x"), (1<<20)+1)...)
	payload = append(payload, '"')
	journal, err := store.QueueEvent(key, protocol.RunEvent{
		EventID:    "event-1",
		Sequence:   1,
		Kind:       "output",
		OccurredAt: time.Date(2026, time.September, 3, 1, 2, 3, 0, time.UTC),
		Payload:    json.RawMessage(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	serializedEvents, err := json.Marshal(journal.PendingEvents)
	if err != nil {
		t.Fatal(err)
	}
	if len(serializedEvents) <= 1<<20 {
		t.Fatalf("serialized event backlog = %d bytes, want more than %d", len(serializedEvents), 1<<20)
	}

	var calls int
	var requestBytes int64
	var method string
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		method = request.Method
		path = request.URL.Path
		requestBytes, _ = io.Copy(io.Discard, request.Body)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}

	daemon := &daemon{store: store, control: client}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("append calls = %d, want 1", calls)
	}
	if method != http.MethodPost || path != "/api/v1/runs/run-1/events" {
		t.Fatalf("append request = %s %s, want POST /api/v1/runs/run-1/events", method, path)
	}
	if requestBytes <= 1<<20 {
		t.Fatalf("append request = %d bytes, want more than %d", requestBytes, 1<<20)
	}
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingEvents) != 0 {
		t.Fatalf("pending events = %#v, want none after 204 acknowledgement", journal.PendingEvents)
	}
}

func TestAllDaemonControlRPCsUseBoundedCancelledContexts(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
		t.Fatal(err)
	}
	api := &deadlineRecordingControl{}
	daemon := &daemon{
		config:        testConfig(t),
		store:         store,
		control:       api,
		workspace:     &fakeWorkspace{},
		options:       options{clock: func() time.Time { return now }, newID: ids()},
		runtimeID:     "runtime-1",
		runtimeEpoch:  1,
		leaseDuration: 10 * time.Second,
		running:       map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
		slots:         make(chan struct{}, 1),
	}
	daemon.heartbeat(context.Background())
	daemon.sync(context.Background())
	daemon.reconcile(context.Background())
	if _, err := daemon.claimWithRetry(context.Background(), "run-claim", protocol.ClaimRequest{RuntimeID: "runtime-1", RuntimeEpoch: 1, Generation: 1, ClaimID: "claim-2"}); err != nil {
		t.Fatal(err)
	}
	daemon.renewLeases(context.Background())
	if err := daemon.queueEvent(key, "progress", json.RawMessage(`{}`), now); err != nil {
		t.Fatal(err)
	}
	if err := daemon.queueTransition(key, "running", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	daemon.queueCommandAcknowledgement(key, "command-1", "applied")
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.flushRun(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	api.assertBoundedAndCancelled(t)
}

func TestEnrollmentAndRegistrationUseBoundedCancelledContexts(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("SYMMETRY_ENROLLMENT_TOKEN", "enrollment-token")
	enrollment := &deadlineRecordingEnrollment{}
	api := &deadlineRecordingControl{}
	daemon := &daemon{config: testConfig(t), log: slog.New(slog.NewJSONHandler(io.Discard, nil)), options: options{store: store, control: api, enrollment: enrollment, workspace: &fakeWorkspace{}, start: failStart, clock: time.Now, newID: ids()}, running: make(map[state.RunKey]*runningRun)}
	if err := daemon.initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	enrollment.assertBoundedAndCancelled(t)
	api.assertBoundedAndCancelled(t)
}

func TestLivenessExitsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	timers := make(chan *manualDeadlineTimer, 1)
	daemon := &daemon{options: options{newTimer: func(delay time.Duration) deadlineTimer {
		timer := &manualDeadlineTimer{channel: make(chan time.Time), delay: delay}
		timers <- timer
		return timer
	}}, store: store, control: &fakeControl{}}
	done := make(chan struct{})
	go func() { daemon.runLiveness(ctx); close(done) }()
	<-timers
	cancel()
	select {
	case <-done:
	case <-time.After(testHangGuard):
		t.Fatal("liveness did not exit after shutdown")
	}
}

func TestClaimWithRetryStopsAfterPermanentError(t *testing.T) {
	api := &fakeControl{claimErr: &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}}
	daemon := &daemon{control: api}
	_, err := daemon.claimWithRetry(context.Background(), "run-1", protocol.ClaimRequest{Generation: 1, ClaimID: "claim-1"})
	if err == nil || api.claimCalls != 1 {
		t.Fatalf("claim error = %v, calls = %d", err, api.claimCalls)
	}
}

func TestClaimWithRetryHonorsRetryAfter(t *testing.T) {
	api := &fakeControl{claimErrors: []error{&control.APIError{StatusCode: http.StatusTooManyRequests, Code: control.RateLimited, RetryAfter: time.Nanosecond}}}
	daemon := &daemon{control: api}
	claim, err := daemon.claimWithRetry(context.Background(), "run-1", protocol.ClaimRequest{Generation: 1, ClaimID: "claim-1"})
	if err != nil || api.claimCalls != 2 || claim.ClaimID != "claim-1" {
		t.Fatalf("claim = %#v, error = %v, calls = %d", claim, err, api.claimCalls)
	}
}

func TestClaimRetryStopsAtAssignmentExpiry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Retry-After", "0")
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = writer.Write([]byte(`{"error":{"code":"rate_limited","message":"retry"}}`))
	}))
	defer server.Close()
	client, err := control.NewClient(server.URL+"/api", "machine-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	api := &zeroRetryClaimControl{client: client}
	daemon := &daemon{control: api, options: options{clock: func() time.Time { return now }}}
	expiresAt := now.Add(minimumInterval)
	var observed time.Duration
	_, err = daemon.claimWithRetryUntil(context.Background(), "run-1", protocol.ClaimRequest{Generation: 1, ClaimID: "claim-1"}, expiresAt, func(_ context.Context, delay time.Duration) error {
		observed = delay
		now = now.Add(delay)
		return nil
	})
	if !errors.Is(err, errAssignmentExpired) || api.calls != 1 || observed != minimumInterval {
		t.Fatalf("claim error = %v, calls = %d, delay = %s", err, api.calls, observed)
	}
}

func TestClaimAcceptsSuccessfulResponseAfterLocalAssignmentDeadline(t *testing.T) {
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	expiresAt := now.Add(time.Second)
	api := &lateSuccessfulClaimControl{advance: func() { now = expiresAt.Add(time.Nanosecond) }}
	daemon := &daemon{control: api, options: options{clock: func() time.Time { return now }}}

	claim, err := daemon.claimWithRetryUntil(context.Background(), "run-1", protocol.ClaimRequest{Generation: 1, ClaimID: "claim-1"}, expiresAt, waitForRetry)
	if err != nil || claim.LeaseToken != "lease" {
		t.Fatalf("claim = %#v, error = %v, want authoritative success", claim, err)
	}
}

func TestClaimSkipsRequestWhenAssignmentAlreadyExpired(t *testing.T) {
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	api := &lateSuccessfulClaimControl{advance: func() {}}
	daemon := &daemon{control: api, options: options{clock: func() time.Time { return now }}}

	_, err := daemon.claimWithRetryUntil(context.Background(), "run-1", protocol.ClaimRequest{Generation: 1, ClaimID: "claim-1"}, now, waitForRetry)
	if !errors.Is(err, errAssignmentExpired) || api.calls != 0 {
		t.Fatalf("claim error = %v, calls = %d, want expired without request", err, api.calls)
	}
}

func TestCancelWinsCompletionAndFlushesAcknowledgement(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, key := claimedStore(t)
	defer store.Close()
	process := fakeProcess{result: execution.Result{ExitCode: 0}}
	cleaned := make(chan bool, 1)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	daemon := &daemon{
		store:     store,
		control:   &orderingControl{},
		workspace: &trackingWorkspace{cleaned: cleaned},
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:   options{newID: ids()},
		running: map[state.RunKey]*runningRun{key: {
			process:  process,
			prepared: workspace.Prepared{Path: "C:\\workspace", Run: workspace.RunRef{RunID: key.RunID, Generation: key.Generation}},
			runLifecycle: runLifecycle{
				claimed:  true,
				slotHeld: true,
			},
		}},
		slots: slots,
	}
	daemon.waitForRun(key)
	daemon.flushCleanups(context.Background())
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "completed" {
		t.Fatalf("completed journal = %#v", journal)
	}
	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("terminal journal = %#v", journal)
	}
	persistWorkspacePath(t, store, key, "C:\\workspace")
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	daemon.flushRun(context.Background(), journal)
	if _, err := store.LoadJournal(key); !state.IsNotFound(err) {
		t.Fatalf("journal = %v, want deleted", err)
	}
	if len(slots) != 0 {
		t.Fatal("slot was not released after cancelled terminal flush")
	}
	select {
	case succeeded := <-cleaned:
		if !succeeded {
			t.Fatal("completed terminal cleanup used failure policy")
		}
	case <-time.After(testHangGuard):
		t.Fatal("completed terminal cleanup did not run")
	}
}

func TestInitialInputUsesLocalModeAndPreservesGoalAndStructuredInput(t *testing.T) {
	const controlPlaneURL = "https://control.example.test/control-root"
	jsonInput, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON}, protocol.Work{Goal: "implement feature", Input: []byte(`{"mode":"review"}`)}, nil, controlPlaneURL)
	if err != nil {
		t.Fatal(err)
	}
	var payload protocol.AgentInputRecord
	if err := json.Unmarshal(jsonInput, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Type != protocol.AgentInputRecordTaskInput || payload.Goal != "implement feature" || string(payload.Input) != `{"mode":"review"}` {
		t.Fatalf("JSON input = %s", jsonInput)
	}
	omittedInput, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON}, protocol.Work{Goal: "implement feature"}, nil, controlPlaneURL)
	if err != nil || string(omittedInput) != "{\"type\":\"task_input\",\"goal\":\"implement feature\",\"input\":null}\n" {
		t.Fatalf("omitted JSON input = %q, %v", omittedInput, err)
	}
	emptyInput, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON}, protocol.Work{Goal: "implement feature", Input: json.RawMessage(`{}`)}, nil, controlPlaneURL)
	if err != nil || string(emptyInput) != "{\"type\":\"task_input\",\"goal\":\"implement feature\",\"input\":{}}\n" {
		t.Fatalf("empty JSON input = %q, %v", emptyInput, err)
	}
	providerAccess := &protocol.ProviderAccess{
		Path: "/api/v1/provider-actions", Token: "provider-token",
		Grants: []protocol.ProviderGrant{{ResourceID: "resource-1", Provider: "github", Kind: "repository", Operations: []string{"resource.sync", "change.upsert"}}},
	}
	connectedInput, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON, ProviderAccess: true}, protocol.Work{Goal: "implement feature", Input: json.RawMessage(`{}`)}, providerAccess, controlPlaneURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(connectedInput, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ProviderAccess == nil || payload.ProviderAccess.Path != "https://control.example.test/control-root/v1/provider-actions" || payload.ProviderAccess.Token != "provider-token" || len(payload.ProviderAccess.Grants) != 1 {
		t.Fatalf("connected JSON input = %s", connectedInput)
	}
	if providerAccess.Path != "/api/v1/provider-actions" {
		t.Fatalf("claim provider access was mutated: %#v", providerAccess)
	}
	goalInput, err := initialInput(config.AgentProfile{InputMode: config.InputModeGoal}, protocol.Work{Goal: "implement feature", Input: []byte(`{"ignored":true}`)}, nil, "not a URL")
	if err != nil || string(goalInput) != "implement feature\n" {
		t.Fatalf("goal input = %q, %v", goalInput, err)
	}
	if _, err := initialInput(config.AgentProfile{InputMode: config.InputModeGoal}, protocol.Work{Goal: "implement feature"}, providerAccess, controlPlaneURL); err == nil || !strings.Contains(err.Error(), "does not allow provider access") {
		t.Fatalf("goal provider access error = %v", err)
	}
	if _, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON}, protocol.Work{Goal: "implement feature"}, providerAccess, controlPlaneURL); err == nil || !strings.Contains(err.Error(), "does not allow provider access") {
		t.Fatalf("unconfigured JSON provider access error = %v", err)
	}
	invalidAccess := *providerAccess
	invalidAccess.Path = "/api/v1/other"
	if _, err := initialInput(config.AgentProfile{InputMode: config.InputModeJSON, ProviderAccess: true}, protocol.Work{Goal: "implement feature"}, &invalidAccess, controlPlaneURL); err == nil || !strings.Contains(err.Error(), "provider access path") {
		t.Fatalf("invalid provider path error = %v", err)
	}
}

func TestResolveProviderAccessPreservesControlPlanePrefix(t *testing.T) {
	access := &protocol.ProviderAccess{Path: "/api/v1/provider-actions", Token: "provider-token"}
	resolved, err := resolveProviderAccess("https://control.example.test/control-root/", access)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Path != "https://control.example.test/control-root/v1/provider-actions" {
		t.Fatalf("resolved provider access path = %q", resolved.Path)
	}
	if access.Path != "/api/v1/provider-actions" {
		t.Fatalf("provider access was mutated: %#v", access)
	}
}

func TestCancelDuringClaimDefersUntilGrantAndNeverLaunchesAgent(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	control := &fakeControl{claimBlock: gate, claimEntered: entered}
	started := make(chan struct{}, 1)
	daemon := &daemon{config: testConfig(t), store: store, control: control, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), workspace: &fakeWorkspace{}, start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
		started <- struct{}{}
		return fakeProcess{}, nil
	}, options: options{newID: ids(), clock: time.Now}, runtimeID: "runtime-1", runtimeEpoch: 1, running: make(map[state.RunKey]*runningRun), slots: make(chan struct{}, 1)}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	<-entered
	daemon.handleCommand(context.Background(), protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingCommandAcknowledgements) != 0 {
		t.Fatalf("pre-grant acknowledgements = %#v", journal.PendingCommandAcknowledgements)
	}
	close(gate)
	daemon.workers.Wait()
	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("post-grant journal = %#v", journal)
	}
	select {
	case <-started:
		t.Fatal("agent launched after pending cancel")
	default:
	}
}

func TestScheduledCancelDuringClaimCompletesAfterDurableReceipt(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	control := &fakeControl{claimBlock: gate, claimEntered: entered}
	daemon := &daemon{
		config:       testConfig(t),
		store:        store,
		control:      control,
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace:    &fakeWorkspace{},
		start:        failStart,
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
		commandWake:  make(chan struct{}, 1),
		commands:     newCommandQueue(),
	}
	ctx := context.Background()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	<-entered
	completion := daemon.enqueueCommand(protocol.Command{CommandID: "cancel-1", RunID: key.RunID, Generation: key.Generation, Kind: "cancel"})
	queued, ok := daemon.nextQueuedCommand()
	if !ok {
		t.Fatal("cancel command was not queued")
	}
	daemon.dispatchQueuedCommand(ctx, queued)
	select {
	case <-completion:
		t.Fatal("cancel command completed before its durable acknowledgement")
	case <-time.After(100 * time.Millisecond):
	}
	daemon.mu.Lock()
	parked := daemon.commands.byKey[commandKey{run: key, id: "cancel-1"}] == queued
	daemon.mu.Unlock()
	if !parked {
		t.Fatal("cancel command left the queue before its durable acknowledgement")
	}
	parkedJournal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, acknowledgement := range parkedJournal.PendingCommandAcknowledgements {
		if acknowledgement.CommandID == "cancel-1" {
			t.Fatalf("cancel command acknowledged before its durable receipt: %#v", acknowledgement)
		}
	}

	close(gate)
	daemon.workers.Wait()
	select {
	case <-completion:
	case <-time.After(testHangGuard):
		t.Fatal("cancel command did not complete after durable acknowledgement")
	}
	daemon.commandWG.Wait()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != "cancel-1" {
		t.Fatalf("post-grant journal = %#v", journal)
	}
}

func TestTransientClaimRetryUsesPersistedClaimID(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	control := &fakeControl{claimErrors: []error{transportError("network interrupted")}}
	daemon := &daemon{config: testConfig(t), store: store, control: control, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), workspace: &fakeWorkspace{}, start: func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
		return fakeProcess{}, nil
	}, options: options{newID: ids(), clock: time.Now}, runtimeID: "runtime-1", runtimeEpoch: 1, running: make(map[state.RunKey]*runningRun), slots: make(chan struct{}, 1)}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "g"}})
	daemon.workers.Wait()
	if len(control.claimIDs) != 2 || control.claimIDs[0] != control.claimIDs[1] {
		t.Fatalf("claim IDs = %#v", control.claimIDs)
	}
}

func TestShutdownDuringClaimDoesNotQueueCancelledTransitionOrEmptyAck(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	control := &fakeControl{claimBlock: gate, claimEntered: entered}
	daemon := &daemon{config: testConfig(t), store: store, control: control, log: slog.New(slog.NewJSONHandler(io.Discard, nil)), workspace: &fakeWorkspace{}, start: failStart, options: options{newID: ids(), clock: time.Now}, runtimeID: "runtime-1", runtimeEpoch: 1, running: make(map[state.RunKey]*runningRun), slots: make(chan struct{}, 1)}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "g"}})
	<-entered
	daemon.stopAll()
	close(gate)
	daemon.workers.Wait()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.PendingTransitions) != 0 || len(journal.PendingCommandAcknowledgements) != 0 || journal.LocalState == "terminal_pending" {
		t.Fatalf("shutdown journal = %#v", journal)
	}
}

func TestRenewLeasesDoesNotSeriallyBlockOtherRuns(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, first := claimedStore(t)
	defer store.Close()
	second := state.RunKey{RunID: "run-2", Generation: 1}
	_, err := store.SaveClaimIntent(state.ClaimIntent{Key: second, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-2", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveClaimGrant(second, protocol.ClaimResponse{RunID: second.RunID, Generation: second.Generation, ClaimID: "claim-2", LeaseToken: "lease-2", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, key := range []state.RunKey{first, second} {
		if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	commandWake := make(chan struct{}, 1)
	api := &parallelRenewControl{
		started: make(chan string, 2),
		release: release,
		secondCommands: []protocol.Command{{
			CommandID:  "input-2",
			RunID:      second.RunID,
			Generation: second.Generation,
			Kind:       "provide_input",
			Payload:    json.RawMessage(`{}`),
		}},
	}
	daemon := &daemon{
		store:         store,
		control:       api,
		options:       options{clock: func() time.Time { return now }},
		leaseDuration: 10 * time.Second,
		slots:         make(chan struct{}, 2),
		running:       map[state.RunKey]*runningRun{first: {process: fakeProcess{}}, second: {process: fakeProcess{}}},
		commandWake:   commandWake,
		commands:      newCommandQueue(),
	}
	done := make(chan struct{})
	go func() { daemon.renewLeases(context.Background()); close(done) }()
	seen := make(map[string]bool)
	for range 2 {
		select {
		case runID := <-api.started:
			seen[runID] = true
		case <-time.After(testHangGuard):
			t.Fatal("a hung renewal blocked another run")
		}
	}
	if !seen[first.RunID] || !seen[second.RunID] {
		t.Fatalf("renewals started = %#v", seen)
	}
	secondProcessed := false
	select {
	case <-commandWake:
		secondProcessed = true
	case <-time.After(time.Second):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(testHangGuard):
		t.Fatal("renewal loop did not complete")
	}
	if !secondProcessed {
		t.Fatal("completed renewal waited for an unrelated stalled renewal")
	}
}

func TestRenewLeasesJoinsWorkersAfterShutdown(t *testing.T) {
	verifyNoLeakedGoroutines(t)
	store, first := claimedStore(t)
	defer store.Close()
	second := state.RunKey{RunID: "run-2", Generation: 1}
	if _, err := store.SaveClaimIntent(state.ClaimIntent{Key: second, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-2", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveClaimGrant(second, protocol.ClaimResponse{RunID: second.RunID, Generation: second.Generation, ClaimID: "claim-2", LeaseToken: "lease-2", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, key := range []state.RunKey{first, second} {
		if _, err := store.UpdateLeaseExpiry(key, now.Add(leaseSafetyMargin+time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	api := &shutdownRenewControl{
		started:         make(chan string, 2),
		firstReturned:   make(chan struct{}, 1),
		secondCancelled: make(chan struct{}, 1),
		releaseSecond:   make(chan struct{}),
	}
	daemon := &daemon{
		store:         store,
		control:       api,
		options:       options{clock: func() time.Time { return now }},
		leaseDuration: 10 * time.Second,
		slots:         make(chan struct{}, 2),
		running:       map[state.RunKey]*runningRun{first: {process: fakeProcess{}}, second: {process: fakeProcess{}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { daemon.renewLeases(ctx); close(done) }()
	for range 2 {
		select {
		case <-api.started:
		case <-time.After(testHangGuard):
			cancel()
			close(api.releaseSecond)
			t.Fatal("renewal worker did not start")
		}
	}
	cancel()
	<-api.firstReturned
	<-api.secondCancelled
	// run-2 is parked inside its call and run-1's barrier is released by the drain loop, not its worker:
	// poll the count down to 1 while probing the loop has not returned; report the last sampled count, never a re-read.
	observedRequestBarriers := 0
	drained := awaitTestCondition(func() bool {
		select {
		case <-done:
			t.Fatal("renewal loop returned before cancelled workers joined")
		default:
		}
		requests, _ := commandRequestCounts(daemon)
		observedRequestBarriers = requests
		return requests == 1
	})
	if !drained {
		t.Fatalf("renewal loop did not drain the completed renewal while a worker was parked, request barriers = %d, want 1", observedRequestBarriers)
	}
	close(api.releaseSecond)
	select {
	case <-done:
	case <-time.After(testHangGuard):
		t.Fatal("renewal loop did not join cancelled workers")
	}
	if requests, _ := commandRequestCounts(daemon); requests != 0 {
		t.Fatalf("command request barriers after shutdown = %d, want 0", requests)
	}
}

func TestDelayedReconcileCannotRegressRenewedLease(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	initialExpiry := now.Add(leaseSafetyMargin + time.Second)
	if _, err := store.UpdateLeaseExpiry(key, initialExpiry); err != nil {
		t.Fatal(err)
	}
	oldReconcileExpiry := now.Add(10 * time.Second)
	renewedExpiry := now.Add(time.Minute)
	api := &reconcileRenewalRaceControl{
		reconcileStarted: make(chan struct{}, 1),
		releaseReconcile: make(chan struct{}),
		reconcileExpiry:  oldReconcileExpiry,
		renewedExpiry:    renewedExpiry,
	}
	daemon := &daemon{
		store:         store,
		control:       api,
		log:           slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:       options{clock: func() time.Time { return now }},
		runtimeID:     "runtime-1",
		runtimeEpoch:  1,
		leaseDuration: 10 * time.Second,
		slots:         make(chan struct{}, 1),
		running:       map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
	}
	reconciled := make(chan struct{})
	go func() {
		daemon.reconcile(context.Background())
		close(reconciled)
	}()
	<-api.reconcileStarted
	daemon.renewLeases(context.Background())
	close(api.releaseReconcile)
	<-reconciled

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !journal.LeaseExpiresAt.Equal(renewedExpiry) {
		t.Fatalf("lease expiry = %s, want renewed expiry %s", journal.LeaseExpiresAt, renewedExpiry)
	}
}

func TestDelayedReconcileCannotAdvanceTerminalLease(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()
	now := time.Date(2026, 9, 3, 1, 2, 3, 0, time.UTC)
	originalExpiry := now.Add(time.Minute)
	if _, err := store.UpdateLeaseExpiry(key, originalExpiry); err != nil {
		t.Fatal(err)
	}
	api := &reconcileRenewalRaceControl{
		reconcileStarted: make(chan struct{}, 1),
		releaseReconcile: make(chan struct{}),
		reconcileExpiry:  now.Add(time.Hour),
	}
	daemon := &daemon{
		store:        store,
		control:      api,
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options:      options{clock: func() time.Time { return now }, newID: ids()},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      map[state.RunKey]*runningRun{key: {process: fakeProcess{}}},
		slots:        make(chan struct{}, 1),
	}
	reconciled := make(chan struct{})
	go func() {
		daemon.reconcile(context.Background())
		close(reconciled)
	}()
	<-api.reconcileStarted
	if err := daemon.queueTerminalTransition(key, "completed", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	terminal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	close(api.releaseReconcile)
	<-reconciled

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if !journal.LeaseExpiresAt.Equal(originalExpiry) || !journal.TerminalPendingAt.Equal(terminal.TerminalPendingAt) {
		t.Fatalf("delayed reconcile advanced terminal lease: %#v", journal)
	}
}

func terminalStore(t *testing.T) (*state.Store, state.RunKey) {
	t.Helper()
	store, key := claimedStore(t)
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	journal.WorkspacePath = "C:\\workspace"
	journal.WorkspaceBindingKey = "local"
	if err := store.SaveJournal(journal); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueTerminalTransition(key, protocol.StateTransitionRequest{TransitionID: "completed-1", State: "completed", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	return store, key
}

func startupTestDaemon(t *testing.T, store journalStore, service workspace.Service) *daemon {
	t.Helper()
	return &daemon{
		config:       testConfig(t),
		store:        store,
		control:      &fakeControl{},
		log:          slog.New(slog.NewJSONHandler(io.Discard, nil)),
		workspace:    service,
		start:        failStart,
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
}

// testHangGuard bounds how long a test waits for an in-process, fully scripted
// daemon to reach the state the test asserts - stopping, starting, publishing a
// terminal, or releasing a returned process. It only turns a hung harness into
// a failure; it is never a statement about how fast the product should be, so
// it sits far above any real scheduling delay, race instrumentation included.
const testHangGuard = 30 * time.Second

// The convention for waits whose completion has no signal channel (a durable journal, a released
// in-flight request): poll here; the interval only bounds discovery latency.
func awaitTestCondition(condition func() bool) bool {
	deadline := time.Now().Add(testHangGuard)
	for {
		if condition() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stopTestDaemon performs the daemon's own shutdown ordering for a test-built
// daemon: cancel the run's background context, cancel the active runs, then
// join the assignment workers. The reactor does the same before it joins them
// (app.go: stopBackground, stopAll, workers.Wait). Without it a worker that can
// no longer make its terminal transition durable - for example because the test
// released its Store with a deferred Close, which runs before t.Cleanup -
// retries against the daemon's uncancellable fallback context and the package
// dies at the go-test timeout with the test's own failure unrecorded.
func stopTestDaemon(t *testing.T, app *daemon) {
	t.Helper()
	app.mu.Lock()
	if app.background == nil {
		background, cancel := context.WithCancel(context.Background())
		app.background, app.backgroundCancel = background, cancel
	}
	app.backgroundStop = true
	cancel := app.backgroundCancel
	app.mu.Unlock()
	cancel()
	app.stopAll()
	stopped := make(chan struct{})
	go func() {
		app.workers.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(testHangGuard):
		t.Fatal("daemon assignment workers did not stop after the daemon's root context was cancelled")
	}
}

func claimedStore(t *testing.T) (*state.Store, state.RunKey) {
	t.Helper()
	return claimedStoreAt(t, t.TempDir())
}

func claimedStoreAt(t *testing.T, directory string) (*state.Store, state.RunKey) {
	t.Helper()
	store, err := state.New(directory)
	if err != nil {
		t.Fatal(err)
	}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	_, err = store.SaveClaimIntent(state.ClaimIntent{Key: key, RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1, ClaimID: "claim-1", Work: protocol.Work{Goal: "g"}, WorkspaceBindingKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveClaimGrant(key, protocol.ClaimResponse{RunID: key.RunID, Generation: key.Generation, ClaimID: "claim-1", LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetLocalState(key, "waiting_for_input"); err != nil {
		t.Fatal(err)
	}
	return store, key
}

func persistWorkspacePath(t *testing.T, store *state.Store, key state.RunKey, path string) {
	t.Helper()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	journal.WorkspacePath = path
	if err := store.SaveJournal(journal); err != nil {
		t.Fatal(err)
	}
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{ControlPlaneURL: "https://control.example.test/api", StateDir: t.TempDir(), MachineName: "machine", AgentProfiles: map[string]config.AgentProfile{"local": {Command: "agent", InputMode: config.InputModeGoal, EventFormat: config.EventFormatRaw}}, Workspaces: map[string]config.Workspace{"local": {Policy: config.WorkspacePolicyExistingCheckout, Path: t.TempDir(), Cleanup: config.CleanupNever}}, Runtime: config.Runtime{RuntimeKey: "default", Name: "runtime", Capacity: 1, AgentProfile: "local", Workspace: "local"}}
}

func ids() func() (string, error) {
	var mutex sync.Mutex
	value := 0
	return func() (string, error) {
		mutex.Lock()
		defer mutex.Unlock()
		value++
		return "id-" + string(rune('0'+value)), nil
	}
}
func failStart(context.Context, execution.Invocation, execution.Sink) (Process, error) {
	return nil, errors.New("unexpected start")
}

func transportError(message string) error {
	return &url.Error{Op: "POST", URL: "https://control.example.test", Err: &net.DNSError{Err: message, IsTemporary: true}}
}

type fakeEnrollment struct {
	calls         int
	beforeReturn  func()
	responseToken string
}

func (client *fakeEnrollment) Enroll(_ context.Context, _, _ string, request protocol.EnrollRequest) (protocol.EnrollResponse, error) {
	client.calls++
	if client.beforeReturn != nil {
		client.beforeReturn()
	}
	responseToken := request.MachineToken
	if client.responseToken != "" {
		responseToken = client.responseToken
	}
	return protocol.EnrollResponse{MachineID: "machine-1", MachineToken: responseToken}, nil
}

type enrollmentCall struct {
	idempotencyKey string
	request        protocol.EnrollRequest
}

type replayEnrollment struct {
	requests chan enrollmentCall
	fail     func() error
}

func (client *replayEnrollment) Enroll(_ context.Context, _ string, idempotencyKey string, request protocol.EnrollRequest) (protocol.EnrollResponse, error) {
	client.requests <- enrollmentCall{idempotencyKey: idempotencyKey, request: request}
	if client.fail != nil {
		fail := client.fail
		client.fail = nil
		return protocol.EnrollResponse{}, fail()
	}
	return protocol.EnrollResponse{MachineID: "machine-1", MachineToken: request.MachineToken}, nil
}

type contextRecorder struct {
	contexts []context.Context
	observed []time.Time
	limits   []time.Duration
}

func (recorder *contextRecorder) record(ctx context.Context, limit time.Duration) {
	recorder.contexts = append(recorder.contexts, ctx)
	recorder.observed = append(recorder.observed, time.Now())
	recorder.limits = append(recorder.limits, limit)
}

func (recorder *contextRecorder) assertBoundedAndCancelled(t *testing.T) {
	t.Helper()
	if len(recorder.contexts) == 0 {
		t.Fatal("no control request contexts were recorded")
	}
	for index, ctx := range recorder.contexts {
		deadline, ok := ctx.Deadline()
		remaining := deadline.Sub(recorder.observed[index])
		limit := recorder.limits[index]
		if !ok || remaining > limit || remaining < limit-time.Second {
			t.Fatalf("request %d deadline = %v, want a fresh deadline no later than %s", index, deadline, limit)
		}
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("request %d context error = %v, want context cancellation after call", index, ctx.Err())
		}
	}
}

type deadlineRecordingEnrollment struct{ contextRecorder }

func (client *deadlineRecordingEnrollment) Enroll(ctx context.Context, _, _ string, request protocol.EnrollRequest) (protocol.EnrollResponse, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.EnrollResponse{MachineID: "machine-1", MachineToken: request.MachineToken}, nil
}

type manualDeadlineTimer struct {
	channel chan time.Time
	delay   time.Duration
}

func (timer *manualDeadlineTimer) Chan() <-chan time.Time { return timer.channel }
func (*manualDeadlineTimer) Stop()                        {}

type recordingDeadlineTimer struct {
	channel chan time.Time
	delay   time.Duration

	mutex       sync.Mutex
	fired       bool
	stopInvoked bool
	stoppedChan chan struct{}
	stopOnce    sync.Once
}

func (timer *recordingDeadlineTimer) Chan() <-chan time.Time { return timer.channel }
func (timer *recordingDeadlineTimer) Stop() {
	timer.mutex.Lock()
	timer.stopInvoked = true
	timer.mutex.Unlock()
	timer.stopOnce.Do(func() { close(timer.stoppedChan) })
}

type recordingTimerFactory struct {
	mutex   sync.Mutex
	timers  []*recordingDeadlineTimer
	changed chan struct{}
}

func newRecordingTimerFactory() *recordingTimerFactory {
	return &recordingTimerFactory{changed: make(chan struct{}, 1)}
}

func (factory *recordingTimerFactory) new(delay time.Duration) deadlineTimer {
	timer := &recordingDeadlineTimer{channel: make(chan time.Time, 1), delay: delay, stoppedChan: make(chan struct{})}
	factory.mutex.Lock()
	factory.timers = append(factory.timers, timer)
	factory.mutex.Unlock()
	select {
	case factory.changed <- struct{}{}:
	default:
	}
	return timer
}

func (factory *recordingTimerFactory) await(t *testing.T, delay time.Duration) *recordingDeadlineTimer {
	t.Helper()
	timeout := time.NewTimer(testHangGuard)
	defer timeout.Stop()
	for {
		if timer := factory.next(delay); timer != nil {
			return timer
		}
		select {
		case <-factory.changed:
		case <-timeout.C:
			t.Fatalf("timer with delay %s was not created", delay)
		}
	}
}

func (factory *recordingTimerFactory) fireUntil(t *testing.T, delay time.Duration, calls <-chan int, want int) {
	t.Helper()
	timeout := time.NewTimer(testHangGuard)
	defer timeout.Stop()
	for {
		if timer := factory.next(delay); timer != nil {
			timer.channel <- time.Now()
		}
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("Reconcile call = %d, want %d", got, want)
			}
			return
		case <-factory.changed:
		case <-timeout.C:
			t.Fatalf("Reconcile call %d did not occur after firing %s timer", want, delay)
		}
	}
}

func (factory *recordingTimerFactory) next(delay time.Duration) *recordingDeadlineTimer {
	factory.mutex.Lock()
	defer factory.mutex.Unlock()
	for _, timer := range factory.timers {
		if timer.delay == delay && !timer.fired {
			timer.fired = true
			return timer
		}
	}
	return nil
}

func awaitReconcileCall(t *testing.T, calls <-chan int, want int) {
	t.Helper()
	select {
	case got := <-calls:
		if got != want {
			t.Fatalf("Reconcile call = %d, want %d", got, want)
		}
	case <-time.After(testHangGuard):
		t.Fatalf("Reconcile call %d did not occur", want)
	}
}

type blockingInputProcess struct {
	entered       chan struct{}
	release       chan struct{}
	waitEntered   chan struct{}
	terminated    chan struct{}
	terminateOnce sync.Once
	writes        int
}

type inputTimeoutProcess struct {
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
	once    sync.Once
}

func newInputTimeoutProcess() *inputTimeoutProcess {
	return &inputTimeoutProcess{entered: make(chan struct{}, 1), release: make(chan struct{}), done: make(chan struct{})}
}

func (process *inputTimeoutProcess) WriteInputContext(ctx context.Context, _ []byte) error {
	process.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-process.release:
		return errors.New("standard input was closed after write timeout")
	}
}

func (process *inputTimeoutProcess) Terminate(context.Context, time.Duration) error {
	process.once.Do(func() {
		close(process.release)
		close(process.done)
	})
	return nil
}

func (process *inputTimeoutProcess) Wait() execution.Result {
	<-process.done
	return execution.Result{Terminated: true}
}

func (*inputTimeoutProcess) ProcessDetails() (int, string) { return 46, "test:46" }

// heldReturnInputProcess blocks inside WriteInputContext until the test
// releases it, so a joined caller cannot return before that release.
type heldReturnInputProcess struct {
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func newHeldReturnInputProcess() *heldReturnInputProcess {
	return &heldReturnInputProcess{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
}

func (process *heldReturnInputProcess) WriteInputContext(ctx context.Context, _ []byte) error {
	close(process.entered)
	<-ctx.Done()
	close(process.cancelled)
	<-process.release
	return ctx.Err()
}

func (*heldReturnInputProcess) Terminate(context.Context, time.Duration) error { return nil }
func (*heldReturnInputProcess) Wait() execution.Result                         { return execution.Result{} }
func (*heldReturnInputProcess) ProcessDetails() (int, string)                  { return 47, "test:47" }

func (process *blockingInputProcess) WriteInputContext(ctx context.Context, _ []byte) error {
	process.writes++
	process.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-process.release:
		return nil
	}
}

func (process *blockingInputProcess) Terminate(context.Context, time.Duration) error {
	if process.terminated != nil {
		process.terminateOnce.Do(func() { close(process.terminated) })
	}
	return nil
}
func (process *blockingInputProcess) Wait() execution.Result {
	if process.waitEntered != nil {
		process.waitEntered <- struct{}{}
	}
	return execution.Result{}
}
func (*blockingInputProcess) ProcessDetails() (int, string) { return 44, "test:44" }

func blockedTimerFactory(time.Duration) deadlineTimer {
	return &manualDeadlineTimer{channel: make(chan time.Time)}
}

type fakeControl struct {
	registerCalls     int
	machineIDs        []string
	daemonInstanceIDs []string
	claimCalls        int
	eventCalls        int
	assignment        protocol.Assignment
	beforeClaim       func()
	cancel            context.CancelFunc
	claimErr          error
	claimErrors       []error
	claimIDs          []string
	workEnabled       <-chan struct{}
	claimBlock        <-chan struct{}
	claimEntered      chan<- struct{}
	renewCalls        int
	heartbeat         protocol.RuntimeHeartbeatRequest
	registrations     []protocol.SessionRegistrationRequest
	providerAccess    *protocol.ProviderAccess
}

type fixedClaimControl struct {
	*fakeControl
	response protocol.ClaimResponse
}

func (client *fixedClaimControl) Claim(_ context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.claimCalls++
	response := client.response
	response.RunID = runID
	response.Generation = request.Generation
	response.ClaimID = request.ClaimID
	if response.TaskID == "" {
		response.TaskID = "task-1"
	}
	if response.LeaseToken == "" {
		response.LeaseToken = "lease"
	}
	return response, nil
}

type restartRecoveryControl struct {
	mutex                sync.Mutex
	calls                []string
	registeredEpoch      int64
	ordinaryErr          error
	ordinaryErrors       []error
	terminalErr          error
	claimCalls           int
	ordinaryTransitions  []protocol.StateTransitionRequest
	failedTransition     protocol.StateTransitionRequest
	inputAcknowledgement protocol.CommandAcknowledgement
}

type retryReconcileControl struct {
	fakeControl
	failures int
	calls    int
	response protocol.ReconcileResponse
}

func (client *retryReconcileControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	client.calls++
	if client.calls <= client.failures {
		return protocol.ReconcileResponse{}, transportError("temporary reconcile outage")
	}
	return client.response, nil
}

type runRetryReconcileControl struct {
	fakeControl
	mutex    sync.Mutex
	failures int
	count    int
	calls    chan int
	response protocol.ReconcileResponse
}

func (client *runRetryReconcileControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	client.mutex.Lock()
	client.count++
	call := client.count
	client.mutex.Unlock()
	client.calls <- call
	if call <= client.failures {
		return protocol.ReconcileResponse{}, transportError("temporary reconcile outage")
	}
	return client.response, nil
}

type gatedAppendControl struct {
	fakeControl
	mutex    sync.Mutex
	release  chan struct{}
	accepted []protocol.RunEvent
}

type markerInterleavingControl struct {
	fakeControl
	mutex         sync.Mutex
	afterAccepted func() error
	accepted      []protocol.RunEvent
}

func (client *markerInterleavingControl) AppendEvents(_ context.Context, _ string, request protocol.AppendEventsRequest) error {
	client.mutex.Lock()
	client.accepted = append(client.accepted, request.Events...)
	afterAccepted := client.afterAccepted
	client.afterAccepted = nil
	client.mutex.Unlock()
	if afterAccepted != nil {
		return afterAccepted()
	}
	return nil
}

func (client *markerInterleavingControl) acceptedEventIDCount(eventID string) int {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	count := 0
	for _, event := range client.accepted {
		if event.EventID == eventID {
			count++
		}
	}
	return count
}

func (client *markerInterleavingControl) acceptedEventKindCount(kind string) int {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	count := 0
	for _, event := range client.accepted {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func (client *markerInterleavingControl) acceptedEvents() []protocol.RunEvent {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return append([]protocol.RunEvent(nil), client.accepted...)
}

func (client *gatedAppendControl) AppendEvents(_ context.Context, _ string, request protocol.AppendEventsRequest) error {
	select {
	case <-client.release:
		client.mutex.Lock()
		client.accepted = append(client.accepted, request.Events...)
		client.mutex.Unlock()
		return nil
	default:
		return transportError("control is unavailable")
	}
}

func (client *gatedAppendControl) acceptedEventKindCount(kind string) int {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	count := 0
	for _, event := range client.accepted {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func (client *gatedAppendControl) acceptedEvents() []protocol.RunEvent {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return append([]protocol.RunEvent(nil), client.accepted...)
}

type commandTerminalControl struct {
	fakeControl
	mutex            sync.Mutex
	acknowledgements []protocol.CommandAcknowledgement
	transitions      []protocol.StateTransitionRequest
}

func (client *commandTerminalControl) AcknowledgeCommand(_ context.Context, _ string, acknowledgement protocol.CommandAcknowledgement) error {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.acknowledgements = append(client.acknowledgements, acknowledgement)
	return nil
}

func (client *commandTerminalControl) Transition(_ context.Context, _ string, transition protocol.StateTransitionRequest) error {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.transitions = append(client.transitions, transition)
	return nil
}

func (client *commandTerminalControl) hasFailedAcknowledgement(commandID string) bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	for _, acknowledgement := range client.acknowledgements {
		if acknowledgement.CommandID == commandID && acknowledgement.Outcome == "failed" {
			return true
		}
	}
	return false
}

func (client *commandTerminalControl) hasFailedTerminal() bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	for _, transition := range client.transitions {
		if transition.State == "failed" {
			return true
		}
	}
	return false
}

type clockSnapshotControl struct {
	fakeControl
	heartbeat protocol.RuntimeSnapshot
	dispatch  protocol.RuntimeSnapshot
}

func (client *clockSnapshotControl) Heartbeat(context.Context, string, protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	return client.heartbeat, nil
}

func (client *clockSnapshotControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	return client.dispatch, nil
}

func journalHasEvent(journal state.RunJournal, kind string) bool {
	for _, event := range journal.PendingEvents {
		if event.Kind == kind {
			return true
		}
	}
	return false
}

func journalEventKinds(journal state.RunJournal) []string {
	kinds := make([]string, len(journal.PendingEvents))
	for index, event := range journal.PendingEvents {
		kinds[index] = event.Kind
	}
	return kinds
}

func journalHasFailedAcknowledgement(journal state.RunJournal, commandID string) bool {
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		if acknowledgement.CommandID == commandID && acknowledgement.Outcome == "failed" {
			return true
		}
	}
	return false
}

func journalHasTerminalFailure(journal state.RunJournal) bool {
	for _, transition := range journal.PendingTransitions {
		if transition.State == "failed" {
			return true
		}
	}
	return false
}

func journalTerminalFailureContains(journal state.RunJournal, text string) bool {
	for _, transition := range journal.PendingTransitions {
		if transition.State == "failed" && strings.Contains(string(transition.Payload), text) {
			return true
		}
	}
	return false
}

func (client *restartRecoveryControl) record(call string) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.calls = append(client.calls, call)
}

func (client *restartRecoveryControl) callsSnapshot() []string {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return append([]string(nil), client.calls...)
}

func (client *restartRecoveryControl) ordinaryTransitionsSnapshot() []protocol.StateTransitionRequest {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return append([]protocol.StateTransitionRequest(nil), client.ordinaryTransitions...)
}

func (client *restartRecoveryControl) nextOrdinaryError() error {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if len(client.ordinaryErrors) == 0 {
		return client.ordinaryErr
	}
	err := client.ordinaryErrors[0]
	client.ordinaryErrors = client.ordinaryErrors[1:]
	return err
}

func (client *restartRecoveryControl) RegisterSession(context.Context, string, string, protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	client.record("register")
	return protocol.SessionRegistrationResponse{Runtimes: []protocol.RegisteredRuntime{{RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: client.registeredEpoch}}, LeaseDurationMS: protocol.MinimumLeaseDurationMS}, nil
}

func (client *restartRecoveryControl) Heartbeat(context.Context, string, protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	return protocol.RuntimeSnapshot{}, nil
}

func (client *restartRecoveryControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	return protocol.RuntimeSnapshot{}, nil
}

func (client *restartRecoveryControl) Claim(context.Context, string, protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.mutex.Lock()
	client.claimCalls++
	client.mutex.Unlock()
	return protocol.ClaimResponse{}, errors.New("restart recovery must not claim")
}

func (client *restartRecoveryControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	return protocol.LeaseHeartbeatResponse{}, errors.New("restart recovery must not renew")
}

func (client *restartRecoveryControl) AppendEvents(_ context.Context, _ string, request protocol.AppendEventsRequest) error {
	for _, event := range request.Events {
		client.record("event:" + event.EventID)
	}
	return client.nextOrdinaryError()
}

func (client *restartRecoveryControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.record("transition:" + request.State)
	if request.State == "failed" {
		client.mutex.Lock()
		client.failedTransition = request
		err := client.terminalErr
		client.mutex.Unlock()
		return err
	}
	client.mutex.Lock()
	client.ordinaryTransitions = append(client.ordinaryTransitions, request)
	client.mutex.Unlock()
	return client.nextOrdinaryError()
}

func (client *restartRecoveryControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	return protocol.ReconcileResponse{}, nil
}

func (client *restartRecoveryControl) AcknowledgeCommand(_ context.Context, _ string, acknowledgement protocol.CommandAcknowledgement) error {
	client.record("ack:" + acknowledgement.CommandID + ":" + acknowledgement.Outcome + ":" + acknowledgement.AckID)
	if acknowledgement.CommandID == "input-1" {
		client.mutex.Lock()
		client.inputAcknowledgement = acknowledgement
		client.mutex.Unlock()
	}
	return client.nextOrdinaryError()
}

type restartRecoveryWorkspace struct {
	store    *state.Store
	key      state.RunKey
	cancel   context.CancelFunc
	observed chan state.RunJournal
}

func (*restartRecoveryWorkspace) Prepare(context.Context, string, workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("restart recovery must not prepare a workspace")
}

func (*restartRecoveryWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}

func (service *restartRecoveryWorkspace) Cleanup(context.Context, workspace.Prepared, bool) error {
	journal, err := service.store.LoadJournal(service.key)
	if err != nil {
		return err
	}
	service.observed <- journal
	service.cancel()
	return nil
}

type deadlineRecordingControl struct {
	contextRecorder
}

type zeroRetryClaimControl struct {
	client *control.Client
	calls  int
}

func (client *zeroRetryClaimControl) RegisterSession(context.Context, string, string, protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	return protocol.SessionRegistrationResponse{}, errors.New("unexpected RegisterSession")
}

func (client *zeroRetryClaimControl) Heartbeat(context.Context, string, protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	return protocol.RuntimeSnapshot{}, errors.New("unexpected Heartbeat")
}

func (client *zeroRetryClaimControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	return protocol.RuntimeSnapshot{}, errors.New("unexpected Dispatch")
}

func (client *zeroRetryClaimControl) Claim(ctx context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.calls++
	if client.calls == 1 {
		_, err := client.client.Dispatch(ctx, "runtime-1", 1)
		return protocol.ClaimResponse{}, err
	}
	return protocol.ClaimResponse{RunID: runID, Generation: request.Generation, ClaimID: request.ClaimID, LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}}, nil
}

func (client *zeroRetryClaimControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	return protocol.LeaseHeartbeatResponse{}, errors.New("unexpected RenewLease")
}

func (client *zeroRetryClaimControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	return errors.New("unexpected AppendEvents")
}

func (client *zeroRetryClaimControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	return errors.New("unexpected Transition")
}

func (client *zeroRetryClaimControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	return protocol.ReconcileResponse{}, errors.New("unexpected Reconcile")
}

func (client *zeroRetryClaimControl) AcknowledgeCommand(context.Context, string, protocol.CommandAcknowledgement) error {
	return errors.New("unexpected AcknowledgeCommand")
}

type terminalRetryControl struct {
	fakeControl
	transitionErr   error
	transitionCalls int
}

type shortLeaseRegistrationControl struct {
	fakeControl
	leaseDurationMS int64
}

func (client *shortLeaseRegistrationControl) RegisterSession(context.Context, string, string, protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	return protocol.SessionRegistrationResponse{
		Runtimes:        []protocol.RegisteredRuntime{{RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1}},
		LeaseDurationMS: client.leaseDurationMS,
	}, nil
}

type staleTerminalFailureControl struct {
	fakeControl
	completedStarted chan struct{}
	releaseCompleted chan struct{}
	completedErr     error
	calls            []string
}

type terminalAfterEventControl struct {
	fakeControl
	afterEvent      func()
	transitionErr   error
	transitionCalls int
}

func (client *terminalAfterEventControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	if client.afterEvent != nil {
		afterEvent := client.afterEvent
		client.afterEvent = nil
		afterEvent()
	}
	return nil
}

func (client *terminalAfterEventControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	client.transitionCalls++
	return client.transitionErr
}

func (client *staleTerminalFailureControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.calls = append(client.calls, "transition:"+request.State)
	if request.State == "completed" {
		close(client.completedStarted)
		<-client.releaseCompleted
		return client.completedErr
	}
	return nil
}

func (client *staleTerminalFailureControl) AcknowledgeCommand(_ context.Context, commandID string, _ protocol.CommandAcknowledgement) error {
	client.calls = append(client.calls, "ack:"+commandID)
	return nil
}

type renewalCommandControl struct {
	fakeControl
	command      protocol.Command
	renewEntered chan struct{}
}

type failingRenewControl struct {
	fakeControl
	err     error
	entered chan<- struct{}
	release <-chan struct{}
}

func (client *failingRenewControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	if client.entered != nil {
		client.entered <- struct{}{}
	}
	if client.release != nil {
		<-client.release
	}
	return protocol.LeaseHeartbeatResponse{}, client.err
}

func (client *renewalCommandControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.renewEntered <- struct{}{}
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute), Commands: []protocol.Command{client.command}}, nil
}

func (client *terminalRetryControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	client.transitionCalls++
	return client.transitionErr
}

type responseErrorTerminalControl struct {
	fakeControl
	client                  *control.Client
	transitionFailures      int
	acknowledgementFailures int
	transitionCalls         int
	acknowledgementCalls    int
	transitionIDs           []string
	acknowledgementIDs      []string
}

func (client *responseErrorTerminalControl) Transition(ctx context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.transitionCalls++
	client.transitionIDs = append(client.transitionIDs, request.TransitionID)
	if client.transitionFailures == 0 {
		return nil
	}
	client.transitionFailures--
	_, err := client.client.Dispatch(ctx, "runtime-1", 1)
	return err
}

func (client *responseErrorTerminalControl) AcknowledgeCommand(ctx context.Context, _ string, acknowledgement protocol.CommandAcknowledgement) error {
	client.acknowledgementCalls++
	client.acknowledgementIDs = append(client.acknowledgementIDs, acknowledgement.AckID)
	if client.acknowledgementFailures == 0 {
		return nil
	}
	client.acknowledgementFailures--
	_, err := client.client.Dispatch(ctx, "runtime-1", 1)
	return err
}

type ordinaryOutboxFailureControl struct{ fakeControl }

func (client *ordinaryOutboxFailureControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	client.eventCalls++
	return &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}
}

func (client *deadlineRecordingControl) RegisterSession(ctx context.Context, _, _ string, _ protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.SessionRegistrationResponse{Runtimes: []protocol.RegisteredRuntime{{RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1}}, LeaseDurationMS: 120_000}, nil
}

func (client *deadlineRecordingControl) Heartbeat(ctx context.Context, _ string, _ protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.RuntimeSnapshot{}, nil
}

func (client *deadlineRecordingControl) Dispatch(ctx context.Context, _ string, _ int64) (protocol.RuntimeSnapshot, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.RuntimeSnapshot{}, nil
}

func (client *deadlineRecordingControl) Claim(ctx context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.ClaimResponse{RunID: runID, Generation: request.Generation, ClaimID: request.ClaimID, LeaseToken: "lease-claim", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "work"}}, nil
}

func (client *deadlineRecordingControl) RenewLease(ctx context.Context, _ string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.record(ctx, time.Second)
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute)}, nil
}

func (client *deadlineRecordingControl) AppendEvents(ctx context.Context, _ string, _ protocol.AppendEventsRequest) error {
	client.record(ctx, controlRequestLimit)
	return nil
}

func (client *deadlineRecordingControl) Transition(ctx context.Context, _ string, _ protocol.StateTransitionRequest) error {
	client.record(ctx, controlRequestLimit)
	return nil
}

func (client *deadlineRecordingControl) Reconcile(ctx context.Context, _ string, _ protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	client.record(ctx, controlRequestLimit)
	return protocol.ReconcileResponse{}, nil
}

func (client *deadlineRecordingControl) AcknowledgeCommand(ctx context.Context, _ string, _ protocol.CommandAcknowledgement) error {
	client.record(ctx, controlRequestLimit)
	return nil
}

type orderingControl struct {
	fakeControl
	calls                   []string
	recordEvents            bool
	terminal                bool
	failCancelledOnce       bool
	failAcknowledgementOnce bool
}

type payloadValidatingControl struct{ orderingControl }

func (client *payloadValidatingControl) AppendEvents(ctx context.Context, runID string, request protocol.AppendEventsRequest) error {
	for _, event := range request.Events {
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}
		}
	}
	return client.orderingControl.AppendEvents(ctx, runID, request)
}

type terminalEventRetryControl struct {
	fakeControl
	failOnce      bool
	eventIDs      [][]string
	terminalCalls int
}

func (client *terminalEventRetryControl) AppendEvents(_ context.Context, _ string, request protocol.AppendEventsRequest) error {
	ids := make([]string, len(request.Events))
	for index, event := range request.Events {
		ids[index] = event.EventID
	}
	client.eventIDs = append(client.eventIDs, ids)
	if client.failOnce {
		client.failOnce = false
		return transportError("temporary event failure")
	}
	return nil
}

func (client *terminalEventRetryControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	if isTerminalTransition(request.State) {
		client.terminalCalls++
	}
	return nil
}

type retryTransitionControl struct {
	fakeControl
	requests  []protocol.StateTransitionRequest
	failFirst bool
}

func (client *retryTransitionControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.requests = append(client.requests, request)
	if client.failFirst {
		client.failFirst = false
		return errors.New("unknown transition result")
	}
	return nil
}

type lateRenewalControl struct {
	fakeControl
	started    chan struct{}
	cancelled  chan struct{}
	release    chan struct{}
	lateExpiry time.Time
}

func (client *lateRenewalControl) RenewLease(ctx context.Context, _ string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.renewCalls++
	client.started <- struct{}{}
	<-ctx.Done()
	client.cancelled <- struct{}{}
	<-client.release
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: client.lateExpiry}, nil
}

type terminalVerdictControl struct {
	fakeControl
	transitionErr error
}

func (client *terminalVerdictControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	return client.transitionErr
}

type terminalAcknowledgementControl struct {
	fakeControl
	transitionErr error
}

func (client *terminalAcknowledgementControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	return client.transitionErr
}

type permanentTerminalAcknowledgementControl struct {
	fakeControl
	transitionCalls      int
	acknowledgementCalls int
}

func (client *permanentTerminalAcknowledgementControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	client.transitionCalls++
	return nil
}

func (client *permanentTerminalAcknowledgementControl) AcknowledgeCommand(context.Context, string, protocol.CommandAcknowledgement) error {
	client.acknowledgementCalls++
	return &control.APIError{StatusCode: http.StatusBadRequest, Code: control.InvalidRequest}
}

type atomicCancelDeliveryControl struct {
	fakeControl
	cancel context.CancelFunc
	calls  []string
}

func (client *atomicCancelDeliveryControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.calls = append(client.calls, "transition:"+request.State)
	return nil
}

func (client *atomicCancelDeliveryControl) AcknowledgeCommand(_ context.Context, commandID string, _ protocol.CommandAcknowledgement) error {
	client.calls = append(client.calls, "ack:"+commandID)
	client.cancel()
	return nil
}

type terminalOutboxOwnershipControl struct {
	fakeControl
	nonTerminalTransitionCalls int
}

func (client *terminalOutboxOwnershipControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	client.eventCalls++
	return &control.APIError{Code: control.OwnershipLost}
}

func (client *terminalOutboxOwnershipControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	if !isTerminalTransition(request.State) {
		client.nonTerminalTransitionCalls++
		return errors.New("ordinary transitions must not be sent after terminal entry")
	}
	return nil
}

type terminalAcceptedAcknowledgementControl struct {
	fakeControl
	acknowledgementErr error
}

func (*terminalAcceptedAcknowledgementControl) Transition(context.Context, string, protocol.StateTransitionRequest) error {
	return nil
}

func (client *terminalAcceptedAcknowledgementControl) AcknowledgeCommand(context.Context, string, protocol.CommandAcknowledgement) error {
	return client.acknowledgementErr
}

type overlappingRenewalControl struct {
	fakeControl
	mu              sync.Mutex
	calls           int
	firstStarted    chan struct{}
	firstRelease    chan struct{}
	secondStarted   chan struct{}
	secondCancelled chan struct{}
}

type expiringRenewalControl struct {
	fakeControl
	advance           func()
	deadlineRemaining time.Duration
}

type unsafeRenewalControl struct {
	fakeControl
	expiry time.Time
}

func (client *unsafeRenewalControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: client.expiry}, nil
}

type lateSuccessfulClaimControl struct {
	fakeControl
	advance func()
	calls   int
}

func (client *lateSuccessfulClaimControl) Claim(_ context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.calls++
	client.advance()
	return protocol.ClaimResponse{RunID: runID, Generation: request.Generation, ClaimID: request.ClaimID, LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "g"}}, nil
}

func (client *expiringRenewalControl) RenewLease(ctx context.Context, _ string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	deadline, ok := ctx.Deadline()
	if ok {
		client.deadlineRemaining = time.Until(deadline)
	}
	client.advance()
	return protocol.LeaseHeartbeatResponse{}, context.DeadlineExceeded
}

func (client *overlappingRenewalControl) RenewLease(ctx context.Context, _ string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.mu.Lock()
	client.calls++
	call := client.calls
	client.mu.Unlock()
	if call == 1 {
		client.firstStarted <- struct{}{}
		<-client.firstRelease
		return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute)}, nil
	}
	client.secondStarted <- struct{}{}
	<-ctx.Done()
	client.secondCancelled <- struct{}{}
	return protocol.LeaseHeartbeatResponse{}, ctx.Err()
}

type ownershipLossControl struct{ fakeControl }

func (*ownershipLossControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	return &control.APIError{Code: control.OwnershipLost}
}

type terminalRecoveryControl struct {
	fakeControl
	cancel               context.CancelFunc
	cancelAfterFlush     bool
	transitionErr        error
	failOnce             bool
	transitionCalls      int
	flushed              bool
	registeredAfterFlush bool
}

func (client *terminalRecoveryControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.transitionCalls++
	if request.State == "completed" {
		client.flushed = true
		if client.cancelAfterFlush && client.registerCalls > 0 && client.cancel != nil {
			client.cancel()
		}
	}
	if client.failOnce {
		client.failOnce = false
		return transportError("temporary failure")
	}
	return client.transitionErr
}

func (client *terminalRecoveryControl) RegisterSession(_ context.Context, _, _ string, _ protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	client.registerCalls++
	client.registeredAfterFlush = client.flushed
	if !client.cancelAfterFlush && client.cancel != nil {
		client.cancel()
	}
	return protocol.SessionRegistrationResponse{Runtimes: []protocol.RegisteredRuntime{{RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1}}, LeaseDurationMS: 120_000}, nil
}

type reconcileControl struct {
	fakeControl
	response protocol.ReconcileResponse
}

func (client *reconcileControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	return client.response, nil
}

type reconcileCaptureControl struct {
	fakeControl
	request protocol.ReconcileRequest
}

type parallelRenewControl struct {
	fakeControl
	started        chan string
	release        <-chan struct{}
	secondCommands []protocol.Command
}

type shutdownRenewControl struct {
	fakeControl
	started         chan string
	firstReturned   chan struct{}
	secondCancelled chan struct{}
	releaseSecond   chan struct{}
}

type reconcileRenewalRaceControl struct {
	fakeControl
	reconcileStarted chan struct{}
	releaseReconcile chan struct{}
	reconcileExpiry  time.Time
	renewedExpiry    time.Time
}

func (client *reconcileRenewalRaceControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	client.reconcileStarted <- struct{}{}
	<-client.releaseReconcile
	return protocol.ReconcileResponse{Decisions: []protocol.ReconcileDecision{{RunID: "run-1", Generation: 1, Decision: protocol.ReconcileContinue, LeaseExpiresAt: &client.reconcileExpiry}}}, nil
}

func (client *reconcileRenewalRaceControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: client.renewedExpiry}, nil
}

func (client *shutdownRenewControl) RenewLease(ctx context.Context, runID string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.started <- runID
	<-ctx.Done()
	if runID == "run-1" {
		client.firstReturned <- struct{}{}
		// Return a completed renewal: its in-flight request barrier is then released only by
		// renewLeases' drain loop, the fence the test waits on while the other worker stays parked here.
		return protocol.LeaseHeartbeatResponse{}, nil
	}
	client.secondCancelled <- struct{}{}
	<-client.releaseSecond
	return protocol.LeaseHeartbeatResponse{}, ctx.Err()
}

type blockingReactorControl struct {
	fakeControl
	dispatchEntered  chan struct{}
	dispatchRelease  chan struct{}
	reconcileEntered chan struct{}
	reconcileRelease chan struct{}
	renewEntered     chan struct{}
}

type lateCommandControl struct {
	fakeControl
	method         string
	entered        chan struct{}
	release        chan struct{}
	releases       []<-chan struct{}
	command        protocol.Command
	leaseExpiresAt time.Time
	err            error
	mu             sync.Mutex
	calls          int
}

func (control *lateCommandControl) wait(method string) error {
	if control.method != method {
		return nil
	}
	var release <-chan struct{} = control.release
	control.mu.Lock()
	if control.calls < len(control.releases) {
		release = control.releases[control.calls]
	}
	control.calls++
	control.mu.Unlock()
	control.entered <- struct{}{}
	<-release
	return control.err
}

func (control *lateCommandControl) Heartbeat(context.Context, string, protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	if err := control.wait("heartbeat"); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	if control.method == "heartbeat" {
		return protocol.RuntimeSnapshot{Commands: []protocol.Command{control.command}}, nil
	}
	return protocol.RuntimeSnapshot{}, nil
}

func (control *lateCommandControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	if err := control.wait("dispatch"); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	if control.method == "dispatch" {
		return protocol.RuntimeSnapshot{Commands: []protocol.Command{control.command}}, nil
	}
	return protocol.RuntimeSnapshot{}, nil
}

func (control *lateCommandControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	if err := control.wait("reconcile"); err != nil {
		return protocol.ReconcileResponse{}, err
	}
	if control.method == "reconcile" {
		return protocol.ReconcileResponse{Commands: []protocol.Command{control.command}}, nil
	}
	return protocol.ReconcileResponse{}, nil
}

func (control *lateCommandControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	if err := control.wait("renew"); err != nil {
		return protocol.LeaseHeartbeatResponse{}, err
	}
	if control.method == "renew" {
		return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: control.leaseExpiresAt, Commands: []protocol.Command{control.command}}, nil
	}
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute)}, nil
}

func hasCommandRequestTombstone(daemon *daemon, key commandKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	for _, tombstones := range daemon.commands.receipts.requests {
		if _, exists := tombstones[key]; exists {
			return true
		}
	}
	return false
}

func commandRequestHasTombstone(daemon *daemon, requestID uint64, key commandKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	_, exists := daemon.commands.receipts.requests[requestID][key]
	return exists
}

func commandRequestCounts(daemon *daemon) (int, int) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	return len(daemon.commands.receipts.requests), len(daemon.commands.byKey)
}

func (client *blockingReactorControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	if client.dispatchEntered != nil {
		client.dispatchEntered <- struct{}{}
	}
	if client.dispatchRelease != nil {
		<-client.dispatchRelease
	}
	return protocol.RuntimeSnapshot{}, nil
}

func (client *blockingReactorControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	if client.reconcileEntered != nil {
		client.reconcileEntered <- struct{}{}
	}
	if client.reconcileRelease != nil {
		<-client.reconcileRelease
	}
	return protocol.ReconcileResponse{}, nil
}

func (client *blockingReactorControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	if client.renewEntered != nil {
		client.renewEntered <- struct{}{}
	}
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute)}, nil
}

func (client *parallelRenewControl) RenewLease(_ context.Context, runID string, _ protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.started <- runID
	if runID == "run-1" {
		<-client.release
	}
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute), Commands: client.secondCommands}, nil
}

func (client *reconcileCaptureControl) Reconcile(_ context.Context, _ string, request protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	client.request = request
	return protocol.ReconcileResponse{}, nil
}

func (client *orderingControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	client.calls = append(client.calls, "transition:"+request.State)
	if request.State == "cancelled" && client.failCancelledOnce {
		client.failCancelledOnce = false
		return errors.New("temporary transition failure")
	}
	if request.State == "cancelled" {
		client.terminal = true
	}
	return nil
}

func (client *orderingControl) AppendEvents(ctx context.Context, runID string, request protocol.AppendEventsRequest) error {
	if client.recordEvents {
		for _, event := range request.Events {
			client.calls = append(client.calls, "event:"+event.Kind)
		}
	}
	return client.fakeControl.AppendEvents(ctx, runID, request)
}

func (client *orderingControl) AcknowledgeCommand(_ context.Context, commandID string, _ protocol.CommandAcknowledgement) error {
	client.calls = append(client.calls, "ack:"+commandID)
	if client.failAcknowledgementOnce {
		client.failAcknowledgementOnce = false
		return errors.New("temporary acknowledgement failure")
	}
	if client.terminal {
		return &control.APIError{Code: control.OwnershipLost}
	}
	return nil
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func sameBools(left, right []bool) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func (client *fakeControl) RegisterSession(_ context.Context, machineID, daemonInstanceID string, request protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	client.registerCalls++
	client.machineIDs = append(client.machineIDs, machineID)
	client.daemonInstanceIDs = append(client.daemonInstanceIDs, daemonInstanceID)
	client.registrations = append(client.registrations, request)
	if client.cancel != nil && client.assignment.RunID == "" {
		client.cancel()
	}
	return protocol.SessionRegistrationResponse{Runtimes: []protocol.RegisteredRuntime{{RuntimeKey: "default", RuntimeID: "runtime-1", RuntimeEpoch: 1}}, LeaseDurationMS: 120_000}, nil
}
func (client *fakeControl) Heartbeat(_ context.Context, _ string, request protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	client.heartbeat = request
	return protocol.RuntimeSnapshot{}, nil
}
func (client *fakeControl) Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error) {
	if client.workEnabled != nil {
		select {
		case <-client.workEnabled:
		default:
			return protocol.RuntimeSnapshot{}, nil
		}
	}
	if client.assignment.RunID == "" {
		return protocol.RuntimeSnapshot{}, nil
	}
	assignment := client.assignment
	client.assignment = protocol.Assignment{}
	return protocol.RuntimeSnapshot{Assignments: []protocol.Assignment{assignment}}, nil
}
func (client *fakeControl) Claim(_ context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	client.claimCalls++
	client.claimIDs = append(client.claimIDs, request.ClaimID)
	if client.claimEntered != nil {
		client.claimEntered <- struct{}{}
	}
	if client.claimBlock != nil {
		<-client.claimBlock
	}
	if client.beforeClaim != nil {
		client.beforeClaim()
	}
	if client.claimErr != nil {
		return protocol.ClaimResponse{}, client.claimErr
	}
	if len(client.claimErrors) > 0 {
		err := client.claimErrors[0]
		client.claimErrors = client.claimErrors[1:]
		return protocol.ClaimResponse{}, err
	}
	return protocol.ClaimResponse{RunID: runID, Generation: request.Generation, ClaimID: request.ClaimID, LeaseToken: "lease", LeaseExpiresAt: time.Now().Add(time.Minute), Work: protocol.Work{Goal: "work"}, ProviderAccess: client.providerAccess}, nil
}
func (client *fakeControl) RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	client.renewCalls++
	return protocol.LeaseHeartbeatResponse{LeaseExpiresAt: time.Now().Add(time.Minute)}, nil
}
func (client *fakeControl) AppendEvents(context.Context, string, protocol.AppendEventsRequest) error {
	client.eventCalls++
	return nil
}
func (client *fakeControl) Transition(_ context.Context, _ string, request protocol.StateTransitionRequest) error {
	if request.State == "completed" && client.cancel != nil {
		client.cancel()
	}
	return nil
}
func (client *fakeControl) Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	return protocol.ReconcileResponse{}, nil
}
func (client *fakeControl) AcknowledgeCommand(context.Context, string, protocol.CommandAcknowledgement) error {
	return nil
}

type fakeWorkspace struct {
	subject               protocol.Subject
	derivedSubject        protocol.Subject
	deriveErr             error
	prepareCalls          int
	recoverCalls          int
	recoveredRun          workspace.RunRef
	recoveredPath         string
	prepareSubjectEntered chan<- struct{}
	prepareSubjectRelease <-chan struct{}
}

type countingWorkspace struct {
	prepareCalls int
}

func (service *countingWorkspace) Prepare(_ context.Context, key string, run workspace.RunRef) (workspace.Prepared, error) {
	service.prepareCalls++
	return workspace.Prepared{Path: "C:\\workspace", BindingKey: key, Run: run}, nil
}

func (*countingWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}

func (*countingWorkspace) Cleanup(context.Context, workspace.Prepared, bool) error { return nil }

func (*fakeWorkspace) Prepare(_ context.Context, key string, run workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{Path: "C:\\workspace", BindingKey: key, Run: run}, nil
}
func (*fakeWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}
func (fake *fakeWorkspace) PrepareSubject(_ context.Context, key string, run workspace.RunRef, subject protocol.Subject) (workspace.SubjectWorkspace, error) {
	if fake.deriveErr != nil {
		return workspace.SubjectWorkspace{}, fake.deriveErr
	}
	fake.prepareCalls++
	fake.subject = subject
	if fake.prepareSubjectEntered != nil {
		fake.prepareSubjectEntered <- struct{}{}
	}
	if fake.prepareSubjectRelease != nil {
		<-fake.prepareSubjectRelease
	}
	return workspace.SubjectWorkspace{Prepared: workspace.Prepared{Path: "C:\\workspace", BindingKey: key, Run: run}, Subject: subject}, nil
}
func (fake *fakeWorkspace) RecoverSubject(_ context.Context, key string, run workspace.RunRef, path string, subject protocol.Subject) (workspace.SubjectWorkspace, error) {
	if fake.deriveErr != nil {
		return workspace.SubjectWorkspace{}, fake.deriveErr
	}
	fake.recoverCalls++
	fake.recoveredRun = run
	fake.recoveredPath = path
	fake.subject = subject
	return workspace.SubjectWorkspace{Prepared: workspace.Prepared{Path: path, BindingKey: key, Run: run}, Subject: subject}, nil
}
func (fake *fakeWorkspace) DeriveSubject(_ context.Context, _ workspace.Prepared, resourceID string) (protocol.Subject, error) {
	if fake.deriveErr != nil {
		return protocol.Subject{}, fake.deriveErr
	}
	subject := fake.derivedSubject
	if subject.ResourceID == "" {
		subject = fake.subject
	}
	if subject.ResourceID != resourceID {
		return protocol.Subject{}, errors.New("fake workspace resource does not match subject")
	}
	return subject, nil
}
func (*fakeWorkspace) Cleanup(context.Context, workspace.Prepared, bool) error { return nil }

func (*fakeWorkspace) PlanLinuxCloneIntent(bindingKey string, run workspace.RunRef, subject protocol.Subject) (authority.LinuxCloneIntent, error) {
	intent := authority.LinuxCloneIntent{
		Version: authority.LinuxCloneVersion, RunID: run.RunID, Generation: run.Generation,
		BindingKey: bindingKey, ResourceID: subject.ResourceID, BaseCommit: subject.Commit,
		BaseTreeDigest: subject.TreeDigest, Nonce: strings.Repeat("a", authority.LinuxCloneNonceBytes*2),
		SeedPath: filepath.Join("/tmp", "symmetry-app-test-seeds", bindingKey, "run-"+run.RunID+"-generation-"+strconv.FormatInt(run.Generation, 10)+".bundle"),
		Target:   filepath.Join("/tmp", "symmetry-app-test-clones", bindingKey, run.RunID, "generation-"+strconv.FormatInt(run.Generation, 10)),
	}
	if err := intent.Validate(); err != nil {
		return authority.LinuxCloneIntent{}, err
	}
	return intent, nil
}

func (*fakeWorkspace) PrepareLinuxCloneSeed(_ context.Context, intent authority.LinuxCloneIntent) (authority.LinuxCloneSeedReceipt, error) {
	return authority.LinuxCloneSeedReceipt{
		Version: authority.LinuxCloneVersion, BaseCommit: intent.BaseCommit,
		Digest: "sha256:" + strings.Repeat("b", 64), Size: 128, Device: 1, Inode: 2,
	}, nil
}

func (*fakeWorkspace) PrepareLinuxClone(_ context.Context, grant authority.LinuxCloneGrant) (workspace.Prepared, error) {
	if err := grant.Validate(); err != nil {
		return workspace.Prepared{}, err
	}
	return workspace.Prepared{
		Path: grant.Intent.Target, BindingKey: grant.Intent.BindingKey,
		Run: workspace.RunRef{RunID: grant.Intent.RunID, Generation: grant.Intent.Generation},
	}, nil
}

func (*fakeWorkspace) RecoverLinuxCloneReuse(context.Context, authority.LinuxCloneReuseGrant) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("test fake does not recover retained Linux clones")
}

func (*fakeWorkspace) ValidateLinuxCloneCheckout(authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt) error {
	return errors.New("test fake does not create Linux clone checkouts")
}

func (*fakeWorkspace) PromoteLinuxClone(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, authority.LinuxClonePromotionIntent, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error) {
	return authority.LinuxClonePromotionReceipt{}, errors.New("test fake does not promote Linux clone candidates")
}

func (*fakeWorkspace) ReadExistingLinuxClonePromotion(context.Context, authority.LinuxCloneIntent, authority.LinuxClonePromotionIntent, state.RunJournal, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error) {
	return authority.LinuxClonePromotionReceipt{}, errors.New("test fake does not reconcile Linux clone promotion refs")
}

func (*fakeWorkspace) RemoveLinuxCloneTarget(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, state.RunJournal, workspace.LinuxCloneTargetDeleter) (authority.LinuxCloneTargetRemovalProof, error) {
	return authority.LinuxCloneTargetRemovalProof{}, errors.New("test fake does not remove B-owned Linux clone targets")
}

func (*fakeWorkspace) CleanupLinuxClone(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, state.RunJournal) (authority.LinuxCloneCleanupProof, error) {
	return authority.LinuxCloneCleanupProof{}, errors.New("test fake does not clean B-owned Linux clone targets")
}

func (*fakeWorkspace) AbortLinuxCloneBeforeCheckout(
	_ context.Context,
	intent authority.LinuxCloneIntent,
	seed *authority.LinuxCloneSeedReceipt,
	preGate *authority.LinuxCgroupPreGateReleaseProof,
	cgroupAbort *authority.LinuxCgroupReservationAbortProof,
	normalRelease *authority.SupervisorHandoffReleaseProof,
) (authority.LinuxCloneAbortProof, error) {
	if (preGate != nil && cgroupAbort != nil) || (normalRelease != nil && (preGate != nil || cgroupAbort != nil)) {
		return authority.LinuxCloneAbortProof{}, errors.New("conflicting test abort proof variants")
	}
	baseRef, err := authority.LinuxCloneBaseRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	promotionRef, err := authority.LinuxClonePromotionRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	proof := authority.LinuxCloneAbortProof{
		Version: authority.LinuxCloneVersion, Intent: intent.Clone(),
		BaseRef: baseRef, PromotionRef: promotionRef, TargetAbsent: true, SeedAbsent: true,
		BaseRefAbsent: true, PromotionRefAbsent: true,
	}
	if seed != nil {
		copy := seed.Clone()
		proof.SeedReceipt = &copy
	}
	if preGate != nil {
		copy := preGate.Clone()
		proof.PreGateReleaseProof = &copy
	}
	if cgroupAbort != nil {
		copy := cgroupAbort.Clone()
		proof.CgroupAbortProof = &copy
	}
	if normalRelease != nil {
		copy := normalRelease.Clone()
		proof.NormalReleaseProof = &copy
	}
	if err := proof.Validate(); err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	return proof, nil
}

type trackingWorkspace struct{ cleaned chan<- bool }

func (*trackingWorkspace) Prepare(_ context.Context, key string, run workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{Path: "C:\\workspace", BindingKey: key, Run: run}, nil
}
func (*trackingWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}

func (workspace *trackingWorkspace) Cleanup(_ context.Context, _ workspace.Prepared, succeeded bool) error {
	workspace.cleaned <- succeeded
	return nil
}

type blockingWorkspace struct {
	entered   chan struct{}
	cancelled chan struct{}
	cleaned   chan bool
}

type failingRecoverWorkspace struct{}

func (failingRecoverWorkspace) Prepare(context.Context, string, workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("unexpected prepare")
}
func (failingRecoverWorkspace) Recover(context.Context, string, workspace.RunRef, string) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("recovery failed")
}
func (failingRecoverWorkspace) Cleanup(context.Context, workspace.Prepared, bool) error { return nil }

type failingCleanupWorkspace struct{}

func (failingCleanupWorkspace) Prepare(context.Context, string, workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("unexpected prepare")
}
func (failingCleanupWorkspace) Recover(context.Context, string, workspace.RunRef, string) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("unexpected recover")
}
func (failingCleanupWorkspace) Cleanup(context.Context, workspace.Prepared, bool) error {
	return errors.New("cleanup failed")
}

type retryCleanupWorkspace struct {
	remainingFailures int
	outcomes          []bool
}

func (*retryCleanupWorkspace) Prepare(context.Context, string, workspace.RunRef) (workspace.Prepared, error) {
	return workspace.Prepared{}, errors.New("unexpected prepare")
}
func (*retryCleanupWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}
func (workspace *retryCleanupWorkspace) Cleanup(_ context.Context, _ workspace.Prepared, succeeded bool) error {
	workspace.outcomes = append(workspace.outcomes, succeeded)
	if workspace.remainingFailures > 0 {
		workspace.remainingFailures--
		return errors.New("cleanup failed")
	}
	return nil
}

func newBlockingWorkspace() *blockingWorkspace {
	return &blockingWorkspace{entered: make(chan struct{}, 1), cancelled: make(chan struct{}, 1), cleaned: make(chan bool, 1)}
}

func (service *blockingWorkspace) Prepare(ctx context.Context, key string, run workspace.RunRef) (workspace.Prepared, error) {
	service.entered <- struct{}{}
	<-ctx.Done()
	service.cancelled <- struct{}{}
	return workspace.Prepared{Path: "C:\\workspace", BindingKey: key, Run: run}, nil
}
func (*blockingWorkspace) Recover(_ context.Context, key string, run workspace.RunRef, path string) (workspace.Prepared, error) {
	return workspace.Prepared{Path: path, BindingKey: key, Run: run}, nil
}

func (service *blockingWorkspace) Cleanup(_ context.Context, _ workspace.Prepared, succeeded bool) error {
	service.cleaned <- succeeded
	return nil
}

type fakeNotifier struct {
	before func()
	hints  []notification.Hint
}

func (client fakeNotifier) Run(ctx context.Context, hints chan<- notification.Hint) error {
	if client.before != nil {
		client.before()
	}
	for _, hint := range client.hints {
		hints <- hint
	}
	<-ctx.Done()
	return ctx.Err()
}

type fakeProcess struct{ result execution.Result }

func TestStartFailureRetainsReturnedProcessUntilItExits(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	process := newStartFailureProcess()
	startErr := errors.New("initial stdin write failed")
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		control:   &fakeControl{},
		workspace: &fakeWorkspace{},
		start: func(_ context.Context, invocation execution.Invocation, _ execution.Sink) (Process, error) {
			if invocation.PersistProcess != nil {
				if err := invocation.PersistProcess(42, "test:42"); err != nil {
					return nil, err
				}
			}
			return process, startErr
		},
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	var releaseWait sync.Once
	releaseProcessWait := func() {
		releaseWait.Do(func() { close(process.releaseWait) })
	}
	t.Cleanup(func() {
		releaseProcessWait()
		stopTestDaemon(t, daemon)
		daemon.failedStartWatchWG.Wait()
	})
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "work"}})
	select {
	case <-process.detailsEntered:
	case <-time.After(testHangGuard):
		t.Fatal("returned process identity was not observed")
	}
	active := daemon.runningRun(key)
	if active == nil || active.process != process {
		t.Fatalf("start failure dropped returned process ownership: active=%#v", active)
	}
	if got := process.waitCalls.Load(); got != 0 {
		t.Fatalf("Process.Wait calls before ResultDone = %d, want zero", got)
	}
	releaseProcessWait()
	daemon.workers.Wait()
	daemon.failedStartWatchWG.Wait()
	if got := process.waitCalls.Load(); got != 1 {
		t.Fatalf("Process.Wait calls = %d, want exactly one", got)
	}
	if process.terminations != 0 {
		t.Fatalf("app retried process termination after Start returned ownership: %d", process.terminations)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || len(journal.PendingTransitions) != 2 || journal.PendingTransitions[len(journal.PendingTransitions)-1].State != "failed" {
		t.Fatalf("start failure terminal journal = %#v", journal)
	}
}

func TestStartAssignedRejectsTypedNilProcess(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var process *typedNilProcess
	daemon := &daemon{
		config:       testConfig(t),
		store:        store,
		control:      &fakeControl{},
		workspace:    &fakeWorkspace{},
		start:        func(context.Context, execution.Invocation, execution.Sink) (Process, error) { return process, nil },
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "work"}})
	daemon.workers.Wait()

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || journal.PID != 0 || journal.ProcessIdentity != "" {
		t.Fatalf("typed nil process journal = %#v", journal)
	}
}

func TestProcessDetailsRejectsTypedNilProcess(t *testing.T) {
	var process *typedNilProcess
	if _, _, err := processDetails(process); err == nil {
		t.Fatal("processDetails() error = nil, want typed-nil process failure")
	}
}

func TestRunShutdownDoesNotWaitForUnresolvedProcessReturnedWithStartError(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveIdentity(state.MachineIdentity{MachineID: "machine-1", MachineToken: "machine-token"}); err != nil {
		t.Fatal(err)
	}
	process := newStartFailureProcess()
	started := make(chan struct{})
	recorded := make(chan struct{})
	var startOnce, recordOnce sync.Once
	control := &fakeControl{assignment: protocol.Assignment{RunID: "run-1", Generation: 1, Work: protocol.Work{Goal: "work"}}}
	value := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, value, withStore(store), withControl(control), withWorkspace(&fakeWorkspace{}), withStartProcess(func(_ context.Context, invocation execution.Invocation, _ execution.Sink) (Process, error) {
			startOnce.Do(func() { close(started) })
			if invocation.PersistProcessWithAuthority == nil {
				return nil, errors.New("atomic process persistence callback is missing")
			}
			authorityValue := testRecoverySupervisorAuthority()
			authorityValue.TargetPID = 42
			authorityValue.TargetIdentity = "test:42"
			if persistErr := invocation.PersistProcessWithAuthority(42, "test:42", &authorityValue); persistErr != nil {
				return nil, persistErr
			}
			return process, errors.New("initial input cleanup could not terminate process")
		}), WithLogWriter(io.Discard), func(settings *options) {
			settings.newID = ids()
			settings.processObserver = func(state.RunKey, int, string, time.Time) {
				recordOnce.Do(func() { close(recorded) })
			}
		})
	}()
	select {
	case <-started:
	case <-time.After(testHangGuard):
		t.Fatal("assignment did not reach Start")
	}
	select {
	case <-recorded:
	case <-time.After(testHangGuard):
		t.Fatal("returned process identity was not persisted")
	}
	select {
	case <-process.detailsEntered:
	case <-time.After(testHangGuard):
		t.Fatal("returned process identity was not observed")
	}
	if got := process.waitCalls.Load(); got != 0 {
		t.Fatalf("shutdown Process.Wait calls before ResultDone = %d, want zero", got)
	}

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("Run() error = %v", runErr)
		}
	case <-time.After(testHangGuard):
		t.Fatal("Run() waited for unresolved Process.Wait")
	}
	journal, err := store.LoadJournal(state.RunKey{RunID: "run-1", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if journal.PID != 42 || journal.ProcessIdentity != "test:42" || journal.LocalState == "cleanup_pending" {
		t.Fatalf("unresolved process did not retain durable recovery ownership: %#v", journal)
	}
	close(process.releaseWait)
	select {
	case <-process.waitReturned:
		t.Fatal("shutdown watcher called Process.Wait after finalization context cancellation")
	default:
	}
	if got := process.waitCalls.Load(); got != 0 {
		t.Fatalf("shutdown Process.Wait calls = %d, want zero", got)
	}
}

func TestFailedStartWithoutResultCompletionWitnessRetainsRecoveryMarker(t *testing.T) {
	store, err := state.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	process := &unsupportedCompletionProcess{}
	startErr := errors.New("start returned an unsupported completion process")
	daemon := &daemon{
		config:    testConfig(t),
		store:     store,
		control:   &fakeControl{},
		workspace: &fakeWorkspace{},
		start: func(_ context.Context, invocation execution.Invocation, _ execution.Sink) (Process, error) {
			if invocation.PersistProcess != nil {
				if err := invocation.PersistProcess(42, "unsupported:42"); err != nil {
					return nil, err
				}
			}
			return process, startErr
		},
		options:      options{newID: ids(), clock: time.Now},
		runtimeID:    "runtime-1",
		runtimeEpoch: 1,
		running:      make(map[state.RunKey]*runningRun),
		slots:        make(chan struct{}, 1),
	}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	daemon.startAssignment(context.Background(), protocol.Assignment{RunID: key.RunID, Generation: key.Generation, Work: protocol.Work{Goal: "work"}})
	daemon.workers.Wait()
	daemon.failedStartWatchWG.Wait()
	if got := process.waitCalls.Load(); got != 0 {
		t.Fatalf("unsupported completion process Wait calls = %d, want zero", got)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.PID != 42 || journal.ProcessIdentity != "unsupported:42" || journal.LocalState == "cleanup_pending" {
		t.Fatalf("unsupported completion process lost recovery marker: %#v", journal)
	}
}

type startFailureProcess struct {
	waitStarted    chan struct{}
	detailsEntered chan struct{}
	waitReturned   chan struct{}
	releaseWait    chan struct{}
	waitOnce       sync.Once
	detailsOnce    sync.Once
	returnOnce     sync.Once
	waitCalls      atomic.Int32
	terminations   int
}

type unsupportedCompletionProcess struct {
	waitCalls atomic.Int32
}

type typedNilProcess struct{}

func (*typedNilProcess) WriteInputContext(context.Context, []byte) error {
	panic("unexpected WriteInputContext")
}
func (*typedNilProcess) Terminate(context.Context, time.Duration) error {
	panic("unexpected Terminate")
}
func (*typedNilProcess) Wait() execution.Result        { panic("unexpected Wait") }
func (*typedNilProcess) ProcessDetails() (int, string) { panic("unexpected ProcessDetails") }

func newStartFailureProcess() *startFailureProcess {
	return &startFailureProcess{waitStarted: make(chan struct{}), detailsEntered: make(chan struct{}), waitReturned: make(chan struct{}), releaseWait: make(chan struct{})}
}

func (*startFailureProcess) WriteInputContext(context.Context, []byte) error { return nil }
func (process *startFailureProcess) Terminate(context.Context, time.Duration) error {
	process.terminations++
	return errors.New("termination failed")
}
func (process *startFailureProcess) Wait() execution.Result {
	process.waitCalls.Add(1)
	process.waitOnce.Do(func() { close(process.waitStarted) })
	<-process.releaseWait
	process.returnOnce.Do(func() { close(process.waitReturned) })
	return execution.Result{ExitCode: 1, WaitError: errors.New("exit status 1")}
}
func (process *startFailureProcess) ResultDone() <-chan struct{} { return process.releaseWait }
func (process *startFailureProcess) ProcessDetails() (int, string) {
	process.detailsOnce.Do(func() { close(process.detailsEntered) })
	return 42, "test:42"
}

func (*unsupportedCompletionProcess) WriteInputContext(context.Context, []byte) error { return nil }
func (*unsupportedCompletionProcess) Terminate(context.Context, time.Duration) error {
	return nil
}
func (process *unsupportedCompletionProcess) Wait() execution.Result {
	process.waitCalls.Add(1)
	return execution.Result{ExitCode: 1, WaitError: errors.New("unsupported completion process waited")}
}
func (*unsupportedCompletionProcess) ProcessDetails() (int, string) { return 42, "unsupported:42" }

func (process fakeProcess) WriteInputContext(context.Context, []byte) error { return nil }
func (process fakeProcess) Terminate(context.Context, time.Duration) error  { return nil }
func (process fakeProcess) Wait() execution.Result                          { return process.result }
func (fakeProcess) ProcessDetails() (int, string)                           { return 42, "test:42" }

type recordingProcess struct {
	input        []byte
	writes       int
	beforeWrite  func()
	afterWrite   func()
	onTerminate  func()
	terminations int
}

func (process *recordingProcess) WriteInputContext(_ context.Context, input []byte) error {
	if process.beforeWrite != nil {
		process.beforeWrite()
	}
	process.writes++
	process.input = append(process.input, input...)
	if process.afterWrite != nil {
		process.afterWrite()
	}
	return nil
}
func (process *recordingProcess) Terminate(context.Context, time.Duration) error {
	process.terminations++
	if process.onTerminate != nil {
		process.onTerminate()
	}
	return nil
}
func (*recordingProcess) Wait() execution.Result        { return execution.Result{} }
func (*recordingProcess) ProcessDetails() (int, string) { return 43, "test:43" }

type failingTerminateProcess struct {
	writes       int
	terminations int
}

func (process *failingTerminateProcess) WriteInputContext(context.Context, []byte) error {
	process.writes++
	return nil
}
func (process *failingTerminateProcess) Terminate(context.Context, time.Duration) error {
	process.terminations++
	return errors.New("injected process termination failure")
}
func (*failingTerminateProcess) Wait() execution.Result        { return execution.Result{} }
func (*failingTerminateProcess) ProcessDetails() (int, string) { return 99, "test:99" }

type terminatingInputProcess struct {
	done         chan struct{}
	writes       int
	terminations int
	once         sync.Once
}

func newTerminatingInputProcess() *terminatingInputProcess {
	return &terminatingInputProcess{done: make(chan struct{})}
}

func (process *terminatingInputProcess) WriteInputContext(context.Context, []byte) error {
	process.writes++
	return nil
}
func (process *terminatingInputProcess) Terminate(context.Context, time.Duration) error {
	process.terminations++
	process.once.Do(func() { close(process.done) })
	return nil
}
func (process *terminatingInputProcess) Wait() execution.Result {
	<-process.done
	return execution.Result{Terminated: true}
}
func (*terminatingInputProcess) ProcessDetails() (int, string) { return 77, "test:77" }

type blockingProcess struct {
	done         chan struct{}
	terminations int
}

func newBlockingProcess() *blockingProcess                               { return &blockingProcess{done: make(chan struct{})} }
func (*blockingProcess) WriteInputContext(context.Context, []byte) error { return nil }
func (process *blockingProcess) Terminate(context.Context, time.Duration) error {
	process.terminations++
	close(process.done)
	return nil
}
func (process *blockingProcess) Wait() execution.Result {
	<-process.done
	return execution.Result{Terminated: true}
}
func (*blockingProcess) ProcessDetails() (int, string) { return 44, "test:44" }

type deferredExitProcess struct {
	terminated   chan struct{}
	exit         chan struct{}
	once         sync.Once
	terminations int
}

func newDeferredExitProcess() *deferredExitProcess {
	return &deferredExitProcess{terminated: make(chan struct{}), exit: make(chan struct{})}
}

func (*deferredExitProcess) WriteInputContext(context.Context, []byte) error { return nil }
func (process *deferredExitProcess) Terminate(context.Context, time.Duration) error {
	process.once.Do(func() {
		process.terminations++
		close(process.terminated)
	})
	return nil
}
func (process *deferredExitProcess) Wait() execution.Result {
	<-process.exit
	return execution.Result{Terminated: true}
}
func (*deferredExitProcess) ProcessDetails() (int, string) { return 45, "test:45" }

func TestNativeUsageRetryExhaustionAcknowledgesOriginalCancellation(t *testing.T) {
	store, key := claimedGoalDeliveryStore(t)
	usage := protocol.Usage{
		SchemaVersion: protocol.UsageSchemaVersion,
		UsageID:       "00000000-0000-4000-8000-000000000010",
		RunID:         key.RunID,
		UsageKey:      nativeGoalUsageKey,
		Provider:      "openai",
		Model:         "gpt-test",
		CostBasis:     protocol.CostUnknown,
		ObservedAt:    "2026-09-16T01:00:00Z",
	}
	result := harness.TaskResult{Kind: harness.ResultCancelled}
	active := &runningRun{
		nativeFinalResult: &result,
		nativeFinalUsage:  &usage,
		runLifecycle: runLifecycle{
			nativeCancelCommandID:     "cancel-1",
			nativeTerminalOwner:       true,
			terminalizing:             1,
			nativeUsageRetryExhausted: true,
		},
	}
	daemon := &daemon{
		config:  testConfig(t),
		store:   store,
		running: map[state.RunKey]*runningRun{key: active},
		options: options{newID: ids(), clock: time.Now},
	}

	daemon.exhaustNativeUsageRetry(context.Background(), key, active, errors.New("usage retries exhausted"))

	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if daemon.runningRun(key) != nil {
		t.Fatal("usage retry exhaustion released the run before cancellation acknowledgement")
	}
	if journal.TerminalState != "cancelled" || journal.LocalState != "terminal_pending" || len(journal.PendingTransitions) != 1 {
		t.Fatalf("usage retry exhaustion terminal evidence = %#v", journal)
	}
	if len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != "cancel-1" || journal.PendingCommandAcknowledgements[0].Outcome != "applied" {
		t.Fatalf("usage retry exhaustion cancellation acknowledgement = %#v", journal.PendingCommandAcknowledgements)
	}
}

type terminalObservedStagedSession struct {
	*fakeNativeGoalSession
	terminalObserved      atomic.Bool
	waitTurnCalls         atomic.Int32
	terminalObservedReady chan struct{}
	releaseFirstWaitTurn  chan struct{}
}

func (session *terminalObservedStagedSession) WaitTurn(ctx context.Context) error {
	if session.waitTurnCalls.Add(1) == 1 {
		session.terminalObserved.Store(true)
		close(session.terminalObservedReady)
		select {
		case <-session.releaseFirstWaitTurn:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (session *terminalObservedStagedSession) Control(ctx context.Context, request harness.ControlRequest) (harness.ControlReceipt, error) {
	if request.Kind == harness.ControlCancel && session.terminalObserved.Load() {
		session.recordCall("control:" + string(request.Kind))
		return harness.ControlReceipt{
			CommandID: request.CommandID,
			Kind:      request.Kind,
			Outcome:   harness.ControlRejected,
			Message:   "native turn already terminal",
		}, nil
	}
	return session.fakeNativeGoalSession.Control(ctx, request)
}

type terminalObservedFailureStagedSession struct {
	*terminalObservedStagedSession
	waitErr error
}

func (session *terminalObservedFailureStagedSession) WaitTurn(ctx context.Context) error {
	if session.waitTurnCalls.Add(1) == 1 {
		session.terminalObserved.Store(true)
		close(session.terminalObservedReady)
		select {
		case <-session.releaseFirstWaitTurn:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return session.waitErr
}

func TestLateCancelAfterStagedTerminalObservationCannotWin(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	app, store, _, _ := nativeAdmissionDaemon(t, admission, validNativeTaskResult(t, admission), nil)
	defer store.Close()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	saveClaimedGoalRun(t, store, key)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	semantic := validNativeTaskResult(t, admission)
	base := &fakeNativeGoalSession{
		handle:      harness.NativeSessionHandle{ID: "native-thread-1"},
		result:      harness.TaskResult{Kind: harness.ResultSucceeded, Summary: "terminal result", Semantic: &semantic},
		turnStarted: make(chan struct{}),
	}
	session := &terminalObservedStagedSession{
		fakeNativeGoalSession: base,
		terminalObservedReady: make(chan struct{}),
		releaseFirstWaitTurn:  make(chan struct{}),
	}
	app.workspace.(*fakeWorkspace).subject = admission.Subject
	active := &runningRun{
		runLifecycle:  runLifecycle{claimed: true},
		nativeSession: session,
		goalSession:   &sessionKey,
		goalAdmission: &admission,
		prepared:      workspace.Prepared{Path: "C:\\workspace"},
	}
	app.running = map[state.RunKey]*runningRun{key: active}
	app.log = slog.New(slog.NewJSONHandler(io.Discard, nil))

	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		app.waitForNativeRun(context.Background(), key, active, session)
	}()
	select {
	case <-session.terminalObservedReady:
	case <-time.After(testHangGuard):
		t.Fatal("native terminal observation did not reach the waiter")
	}

	command := protocol.Command{RunID: key.RunID, Generation: key.Generation, CommandID: "cancel-late", Kind: "cancel"}
	if !app.handleCommand(context.Background(), command) {
		t.Fatal("late cancellation was not rejected after native terminal observation")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState == "cancelled" {
		t.Fatalf("late cancellation won native terminal observation: %#v", journal.PendingTransitions)
	}
	if journal.TerminalState != "completed" {
		t.Fatalf("native terminal state = %q, want completed", journal.TerminalState)
	}
	if len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != command.CommandID || journal.PendingCommandAcknowledgements[0].Outcome != "rejected" {
		t.Fatalf("late cancellation acknowledgement = %#v, want rejected", journal.PendingCommandAcknowledgements)
	}

	close(session.releaseFirstWaitTurn)
	waitGroup.Wait()
}

func TestObservedNativeFailureWinsLateCancel(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	app, store, _, _ := nativeAdmissionDaemon(t, admission, validNativeTaskResult(t, admission), nil)
	defer store.Close()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	saveClaimedGoalRun(t, store, key)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	semantic := validNativeTaskResult(t, admission)
	base := &fakeNativeGoalSession{
		handle:      harness.NativeSessionHandle{ID: "native-thread-1"},
		result:      harness.TaskResult{Kind: harness.ResultSucceeded, Summary: "terminal result", Semantic: &semantic},
		turnStarted: make(chan struct{}),
	}
	nativeFailure := errors.New("native terminal observation failed")
	session := &terminalObservedFailureStagedSession{
		terminalObservedStagedSession: &terminalObservedStagedSession{
			fakeNativeGoalSession: base,
			terminalObservedReady: make(chan struct{}),
			releaseFirstWaitTurn:  make(chan struct{}),
		},
		waitErr: nativeFailure,
	}
	app.workspace.(*fakeWorkspace).subject = admission.Subject
	active := &runningRun{
		runLifecycle:  runLifecycle{claimed: true},
		nativeSession: session,
		goalSession:   &sessionKey,
		goalAdmission: &admission,
		prepared:      workspace.Prepared{Path: "C:\\workspace"},
	}
	app.running = map[state.RunKey]*runningRun{key: active}
	app.log = slog.New(slog.NewJSONHandler(io.Discard, nil))

	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		app.waitForNativeRun(context.Background(), key, active, session)
	}()
	select {
	case <-session.terminalObservedReady:
	case <-time.After(testHangGuard):
		t.Fatal("native terminal observation did not reach the waiter")
	}

	command := protocol.Command{RunID: key.RunID, Generation: key.Generation, CommandID: "cancel-after-failure", Kind: "cancel"}
	if !app.handleCommand(context.Background(), command) {
		t.Fatal("late cancellation was not durably rejected after native observation failure")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" {
		t.Fatalf("late cancellation replaced observed failure: terminal state = %q, journal = %#v", journal.TerminalState, journal)
	}
	if len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].CommandID != command.CommandID || journal.PendingCommandAcknowledgements[0].Outcome != "failed" {
		t.Fatalf("late cancellation acknowledgement = %#v, want failed", journal.PendingCommandAcknowledgements)
	}

	close(session.releaseFirstWaitTurn)
	waitGroup.Wait()
}

func TestCancelledNativeStartCloseFailureSettlesBeforeCleanupRetry(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	store, key := claimedGoalDeliveryStore(t)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	if _, err := store.SetProcessDetails(key, 71, "native:71", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	session := &fakeNativeGoalSession{
		handle:          harness.NativeSessionHandle{ID: "native-thread-1"},
		result:          harness.TaskResult{Kind: harness.ResultCancelled},
		closeErr:        errors.New("injected close failure"),
		processPID:      71,
		processIdentity: "native:71",
	}
	active := &runningRun{
		runLifecycle: runLifecycle{
			starting:        true,
			claimed:         true,
			cancelled:       true,
			cancelCommandID: "cancel-1",
		},
		nativeSession: session,
		goalSession:   &sessionKey,
		goalAdmission: &admission,
	}
	daemon := &daemon{
		config:  testConfig(t),
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{key: active},
		options: options{newID: ids(), clock: time.Now},
	}

	settled, err := daemon.settleCancelledNativeStart(context.Background(), key, sessionKey, sessionKey.LocalHandleID, session, false, false)
	if !settled || err != nil {
		t.Fatalf("cancelled native start settlement = settled:%t error:%v", settled, err)
	}
	daemon.mu.Lock()
	if active.nativeTerminalOwner || active.terminalizing != 0 || !active.nativeCloseRetryRequired || !active.cleanupBlocked {
		daemon.mu.Unlock()
		t.Fatalf("cancelled native start state after close failure = %#v", active)
	}
	daemon.mu.Unlock()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "failed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "failed" {
		t.Fatalf("cancelled native start durable settlement = %#v", journal)
	}
	usageFound := false
	for _, delivery := range journal.PendingGoalDeliveries {
		if delivery.Kind == state.GoalDeliveryUsage && delivery.DeliveryID == nativeGoalUsageKey {
			usageFound = true
		}
	}
	if !usageFound {
		t.Fatalf("cancelled native start did not persist usage before terminal: %#v", journal.PendingGoalDeliveries)
	}

	session.closeErr = nil
	daemon.retryBlockedNativeSessionCloses()
	daemon.mu.Lock()
	nativeOwner, terminalizing := active.nativeTerminalOwner, active.terminalizing
	remainingSession := active.nativeSession
	daemon.mu.Unlock()
	if nativeOwner || terminalizing != 0 || remainingSession != nil {
		t.Fatalf("cancelled native start owner after close retry = owner:%t terminalizing:%d session:%v", nativeOwner, terminalizing, remainingSession)
	}
}

func TestNativeStartPublicationDefersCancellationUntilSettlement(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	store, key := claimedGoalDeliveryStore(t)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	session := &fakeNativeGoalSession{
		handle: harness.NativeSessionHandle{ID: "native-thread-1"},
		result: harness.TaskResult{Kind: harness.ResultCancelled},
	}
	active := &runningRun{runLifecycle: runLifecycle{starting: true, claimed: true}}
	daemon := &daemon{
		config:  testConfig(t),
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		running: map[state.RunKey]*runningRun{key: active},
		options: options{newID: ids(), clock: time.Now},
	}
	if !daemon.beginNativeStart(key) {
		t.Fatal("beginNativeStart() rejected the test start")
	}
	daemon.publishNativeStartResult(key, session, sessionKey, admission, workspace.Prepared{Path: `C:\workspace`})
	if acknowledged := daemon.handleCommand(context.Background(), protocol.Command{RunID: key.RunID, Generation: key.Generation, CommandID: "cancel-1", Kind: "cancel"}); acknowledged {
		t.Fatal("cancellation was acknowledged before native start settlement")
	}
	for _, call := range session.callsSnapshot() {
		if call == "control:cancel" {
			t.Fatalf("cancellation crossed the publication barrier: %#v", session.callsSnapshot())
		}
	}
	settled, err := daemon.settleCancelledNativeStart(context.Background(), key, sessionKey, sessionKey.LocalHandleID, session, false, false)
	if err != nil || !settled {
		t.Fatalf("settleCancelledNativeStart() = settled:%t error:%v", settled, err)
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "cancelled" || len(journal.PendingCommandAcknowledgements) != 1 {
		t.Fatalf("publication barrier cancellation evidence = %#v", journal)
	}
	if active.nativeStartInFlight || active.nativeTerminalOwner || active.terminalizing != 0 {
		t.Fatalf("publication barrier was not released after settlement: %#v", active)
	}
}

func TestCancelledNativeStartLeaseExpiryPreservesAcknowledgement(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	app, store, session, controlClient := nativeAdmissionDaemon(t, admission, validNativeTaskResult(t, admission), nil)
	defer store.Close()
	adapterValue, err := app.harnessRegistry.Lookup(harness.KindCodex)
	if err != nil {
		t.Fatal(err)
	}
	adapter := adapterValue.(*fakeNativeGoalAdapter)
	startEntered := make(chan struct{}, 1)
	startRelease := make(chan struct{})
	adapter.startEntered = startEntered
	adapter.startRelease = startRelease
	t.Cleanup(func() {
		select {
		case <-startRelease:
		default:
			close(startRelease)
		}
		stopTestDaemon(t, app)
	})
	app.startAssignment(context.Background(), protocol.Assignment{RunID: "run-1", Generation: 1, Work: controlClient.work})
	select {
	case <-startEntered:
	case <-time.After(testHangGuard):
		t.Fatal("native Adapter.Start did not enter")
	}
	key := state.RunKey{RunID: "run-1", Generation: 1}
	if app.handleCommand(context.Background(), protocol.Command{RunID: key.RunID, Generation: key.Generation, CommandID: "cancel-during-start", Kind: "cancel"}) {
		t.Fatal("cancellation was acknowledged before native start settled")
	}
	app.mu.Lock()
	active := app.running[key]
	if active == nil || !active.nativeStartInFlight || !active.cancelled {
		app.mu.Unlock()
		t.Fatalf("cancelled native start state = %#v", active)
	}
	active.localLeaseDeadlineAt = time.Now().UTC().Add(-time.Second)
	app.mu.Unlock()
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	app.terminateForLease(journal, "lease expired after cancellation during native start")
	close(startRelease)
	app.workers.Wait()

	journal, err = store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.LocalState != "stale" || !hasPendingCommandAcknowledgement(journal, "cancel-during-start") {
		t.Fatalf("cancel plus lease expiry lost stale resolution or acknowledgement: %#v", journal)
	}
	for _, call := range session.callsSnapshot() {
		if call == "open" || call == "start_turn" {
			t.Fatalf("cancel plus lease expiry crossed the native Open/StartTurn boundary: %#v", session.callsSnapshot())
		}
	}
}

type terminalObservedResponseLossSession struct {
	*terminalObservedStagedSession
}

func (session *terminalObservedResponseLossSession) Control(_ context.Context, request harness.ControlRequest) (harness.ControlReceipt, error) {
	session.recordCall("control:" + string(request.Kind))
	return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlFailed}, errors.New("native cancel response lost")
}

func TestCancelResponseLossAfterTerminalObservationIsFailedNotRejected(t *testing.T) {
	admission, present, err := parseAdmissionInput(validAdmissionInput())
	if err != nil || !present {
		t.Fatalf("parse admission = %+v, %t, %v", admission, present, err)
	}
	app, store, _, _ := nativeAdmissionDaemon(t, admission, validNativeTaskResult(t, admission), nil)
	defer store.Close()
	key := state.RunKey{RunID: "run-1", Generation: 1}
	saveClaimedGoalRun(t, store, key)
	sessionKey := state.GoalSessionKey{GoalID: admission.GoalID, LocalHandleID: "00000000-0000-4000-8000-000000000007"}
	saveAttachedGoalSession(t, store, key, admission, sessionKey)
	semantic := validNativeTaskResult(t, admission)
	session := &terminalObservedResponseLossSession{terminalObservedStagedSession: &terminalObservedStagedSession{
		fakeNativeGoalSession: &fakeNativeGoalSession{
			result:      harness.TaskResult{Kind: harness.ResultSucceeded, Summary: "terminal result", Semantic: &semantic},
			turnStarted: make(chan struct{}),
		},
		terminalObservedReady: make(chan struct{}),
		releaseFirstWaitTurn:  make(chan struct{}),
	}}
	app.workspace.(*fakeWorkspace).subject = admission.Subject
	active := &runningRun{runLifecycle: runLifecycle{claimed: true}, nativeSession: session, goalSession: &sessionKey, goalAdmission: &admission, prepared: workspace.Prepared{Path: "C:\\workspace"}}
	app.running = map[state.RunKey]*runningRun{key: active}
	app.log = slog.New(slog.NewJSONHandler(io.Discard, nil))

	done := make(chan struct{})
	go func() {
		app.waitForNativeRun(context.Background(), key, active, session)
		close(done)
	}()
	select {
	case <-session.terminalObservedReady:
	case <-time.After(testHangGuard):
		t.Fatal("native terminal observation did not reach the waiter")
	}
	command := protocol.Command{RunID: key.RunID, Generation: key.Generation, CommandID: "cancel-response-lost", Kind: "cancel"}
	if !app.handleCommand(context.Background(), command) {
		t.Fatal("lost cancel response did not persist a terminal acknowledgement")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatal(err)
	}
	if journal.TerminalState != "completed" || len(journal.PendingCommandAcknowledgements) != 1 || journal.PendingCommandAcknowledgements[0].Outcome != "failed" {
		t.Fatalf("lost cancel response settlement = %#v", journal)
	}
	close(session.releaseFirstWaitTurn)
	<-done
}

func TestNativeCloseRetrySuccessDoesNotReleaseObservedTerminalOwner(t *testing.T) {
	key := state.RunKey{RunID: "run-1", Generation: 1}
	session := &fakeNativeGoalSession{turnStarted: make(chan struct{})}
	active := &runningRun{
		nativeSession: session,
		runLifecycle: runLifecycle{
			nativeTerminalOwner:      true,
			terminalizing:            1,
			nativeCloseRetryRequired: true,
			nativeCloseRetrying:      true,
		},
	}
	app := &daemon{running: map[state.RunKey]*runningRun{key: active}}
	app.publishNativeCloseRetrySuccess(key, active, session)
	if !active.nativeTerminalOwner || active.terminalizing != 1 {
		t.Fatalf("close retry released another terminal owner: %#v", active)
	}
	if active.nativeSession != nil || active.nativeCloseRetryRequired || active.nativeCloseRetrying || !active.cleanupBlocked {
		t.Fatalf("close retry publication state = %#v", active)
	}
}
