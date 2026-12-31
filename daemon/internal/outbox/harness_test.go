package outbox_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const (
	runID   = "0193ad10-0000-7000-8000-0000000000b1"
	claimID = "0193ad10-0000-7000-8000-0000000000c1"
	taskID  = "0193ad10-0000-7000-8000-0000000000d1"
	// runToken is the credential of the live Run; replays use the instance token.
	runToken = "run-token"
)

// The receipt kinds, named as the outbox persists them.
const (
	terminal   = "terminal_transition"
	turnStart  = "turn_start"
	publish    = "turn_publish"
	hold       = "turn_hold"
	stopProof  = "stop_proof"
	effect     = "external_effect"
	completion = "switch_completion"
	resumed    = "switch_resumed"
)

var allKinds = []string{terminal, turnStart, publish, hold, stopProof, effect, completion, resumed}

// fixture is an outbox over a real state store and a contract-checked Control.
type fixture struct {
	t      *testing.T
	store  *state.Store
	ctl    *controltest.Control
	client *control.Client
	box    *outbox.Outbox
	paths  map[string]string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store, ctl := statetest.Open(t), controltest.New(t)
	client, err := control.New(ctl.URL())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: store, ctl: ctl, client: client, paths: map[string]string{}}
	f.box = &outbox.Outbox{Store: store, Client: client, Token: statetest.InstanceToken,
		SettleSwitchStop: func(context.Context, string, []byte) error { return nil }}
	return f
}

// restart reopens the database as a new daemon process would.
func (f *fixture) restart() {
	f.t.Helper()
	path := f.store.Path()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.store = statetest.OpenAt(f.t, path)
	f.box.Store = f.store
}

// add returns a contract-valid receipt of kind, named name, and routes Control
// to answer its deliveries with replies in order and then accept it.
func (f *fixture) add(kind, name string, replies ...controltest.Reply) outbox.Message {
	f.t.Helper()
	switchID := uuid.NewSHA1(uuid.Nil, []byte(name)).String()
	turnBody := map[string]any{"claim_id": claimID, "workroom_id": taskID, "turn_id": name, "body": "reply"}
	stop := map[string]any{"run_id": runID, "claim_id": claimID, "os_mechanism": "windows_job_object", "wait_stopped": true}
	var (
		message          outbox.Message
		method, path     string
		schema           string
		body, acceptance map[string]any
	)
	switch kind {
	case terminal:
		method, path, schema = "PUT", "/api/v2/runs/"+runID+"/terminal/"+name, "terminal-transition"
		body = map[string]any{"schema_version": "symmetry.v2.terminal_transition", "claim_id": claimID, "transition_id": name, "state": "succeeded"}
		acceptance = terminalReceipt(name, "succeeded", false)
		message = outbox.Terminal(runID, name, marshal(body))
	case turnStart:
		method, path, schema = "POST", "/api/v2/runs/"+runID+"/turns", "start-turn-request"
		body = map[string]any{"claim_id": claimID, "turn_id": name, "redaction_version": 0}
		acceptance = map[string]any{"replayed": false, "run_id": runID, "turn_id": name, "observed_room_seq": 1, "room_seq": 1,
			"state_version": 1, "redaction_version": 0, "canonical_seed_json": "{}", "seed_sha256": strings.Repeat("a", 64)}
		message = outbox.TurnStart(runID, name, marshal(body))
	case publish:
		method, path, schema = "POST", "/api/v2/runs/"+runID+"/room-messages", "room-message-request"
		body, acceptance = turnBody, map[string]any{"silent": false, "seq": 1, "event": nil, "wakeups": []any{}, "room_seq": 1}
		message = outbox.TurnPublish(runID, name, marshal(body))
	case hold:
		method, path, schema = "POST", "/api/v2/runs/"+runID+"/room-held-drafts", "room-held-draft-request"
		body, acceptance = turnBody, map[string]any{"seq": 1, "state": "held"}
		message = outbox.TurnHold(runID, name, marshal(body))
	case stopProof:
		method, path, schema = "PUT", "/api/v2/receipts/stop-proof/"+switchID, "receipts"
		body = map[string]any{"schema_version": "symmetry.v2.switch_receipt", "switch_id": switchID, "stop_proof": stop,
			"fidelity": map[string]any{"converted": false, "installed": false, "loaded": false, "losses": []any{}}}
		acceptance = receiptAck(stopProof, switchID, false)
		message = outbox.StopProof(switchID, marshal(body))
	case effect:
		method, path, schema = "PUT", "/api/v2/receipts/effects/"+name, "receipts"
		body = map[string]any{"schema_version": "symmetry.v2.gdd_stage_receipt", "task_id": taskID, "stage": "implement",
			"subject_commit_oid": strings.Repeat("a", 40), "state": "succeeded", "action_key": name}
		acceptance = receiptAck(effect, name, false)
		message = outbox.Effect(name, marshal(body))
	case completion:
		method, path, schema = "PUT", "/api/v2/receipts/switch-completion/"+switchID, "switch-completion"
		body = map[string]any{"schema_version": "symmetry.v2.switch_completion", "switch_id": switchID,
			"outcome": "completed", "stop_proof": stop, "fidelity": fidelity()}
		acceptance = map[string]any{"switch_id": switchID, "replayed": false, "state": "completed", "fidelity": fidelity()}
		message = outbox.SwitchCompletion(switchID, marshal(body))
	case resumed:
		method, path, schema = "PUT", "/api/v2/switches/"+switchID+"/resumed", "switch-resumed-request"
		body = map[string]any{"resumed": true, "run_id": runID, "turn_id": name, "native_session_id": "session"}
		acceptance = map[string]any{"switch_id": switchID, "run_id": runID, "turn_id": name, "resumed": true,
			"replayed": false, "observed_native_session_id": "session", "fidelity": fidelity()}
		message = outbox.SwitchResumed(switchID, marshal(body))
	default:
		f.t.Fatalf("unknown kind %q", kind)
	}
	f.paths[name] = path
	f.ctl.Handle(method, path, schema, controltest.Script(append(replies, controltest.JSON(200, acceptance))...))
	return message
}

func (f *fixture) journal(messages ...outbox.Message) []outbox.Entry {
	f.t.Helper()
	var entries []outbox.Entry
	for _, message := range messages {
		entry, err := f.box.Journal(context.Background(), message)
		if err != nil {
			f.t.Fatal(err)
		}
		entries = append(entries, entry...)
	}
	return entries
}

func (f *fixture) drain(policy outbox.Policy) (outbox.Report, error) {
	f.t.Helper()
	return f.box.Drain(context.Background(), policy)
}

// pending lists the unacknowledged rows in sequence order.
func (f *fixture) pending() []state.OutboxItem {
	f.t.Helper()
	items, err := f.store.PendingOutboxAfter(context.Background(), 0, 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	return items
}

// sent returns the deliveries of the receipt added under name. Turn receipts
// of one kind share a path, so name them apart by their turn id.
func (f *fixture) sent(name string) []contractfake.Request {
	var out []contractfake.Request
	for _, request := range f.ctl.Requests() {
		if request.Path == f.paths[name] {
			out = append(out, request)
		}
	}
	return out
}

// paths of every request made, in arrival order.
func (f *fixture) requested() []string {
	var out []string
	for _, request := range f.ctl.Requests() {
		out = append(out, request.Path)
	}
	return out
}

func (f *fixture) exec(statement string, args ...any) {
	f.t.Helper()
	write, _ := f.store.Pools()
	if _, err := write.Exec(statement, args...); err != nil {
		f.t.Fatal(err)
	}
}

func marshal(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func terminalReceipt(transitionID, terminalState string, replayed bool) map[string]any {
	return map[string]any{"run_id": runID, "transition_id": transitionID, "state": terminalState,
		"replayed": replayed, "outcome": outcome(replayed)}
}

func receiptAck(kind, id string, replayed bool) map[string]any {
	return map[string]any{"kind": kind, "id": id, "replayed": replayed, "outcome": outcome(replayed)}
}

func outcome(replayed bool) string {
	if replayed {
		return "replayed"
	}
	return "accepted"
}

func fidelity() map[string]any {
	return map[string]any{"converted": false, "installed": false, "loaded": false, "resumed": nil, "seeded_target_session_id": nil,
		"losses": map[string]any{"encrypted_thinking_stripped": 0, "role_flattened": 0, "aborted_partial_tool": 0,
			"truncated_tool_output": 0, "fallback_constructed_context": 0}}
}
