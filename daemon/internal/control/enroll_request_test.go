package control_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

var (
	accessToken = strings.Repeat("a", 64)
	attrs       = control.EnrollAttrs{InstanceKind: "member", Hostname: "host", OS: "linux", Arch: "amd64", MachineFingerprint: "fingerprint-1"}
	grant       = map[string]any{
		"schema_version": "symmetry.v2.enroll_response", "instance_id": instanceID,
		"instance_token": "sym_inst_" + strings.Repeat("t", 32), "token_expires_at": "2027-01-01T00:00:00Z",
	}
)

func TestEnrollAndReEnrollRequests(t *testing.T) {
	t.Parallel()
	fake := controltest.New(t)
	client, err := control.New(fake.URL())
	must(t, err)
	enroll := map[string]func() (*control.EnrollResult, error){
		"/api/v2/instances/enroll": func() (*control.EnrollResult, error) { return client.Enroll(ctx, accessToken, attrs) },
		"/api/v2/instances/" + instanceID + "/re-enroll": func() (*control.EnrollResult, error) {
			return client.ReEnroll(ctx, instanceID, accessToken, attrs)
		},
	}
	for path, call := range enroll {
		fake.Handle(http.MethodPost, path, "enroll-request", controltest.Script(controltest.JSON(200, grant)))

		result, err := call()
		must(t, err)

		if result.InstanceID != instanceID || result.InstanceToken != grant["instance_token"] {
			t.Errorf("%s: result = %+v", path, result)
		}
		requests := fake.Requests()
		sent := requests[len(requests)-1]
		var body map[string]any
		must(t, json.Unmarshal(sent.Body, &body))
		want := map[string]any{"schema_version": "symmetry.v2.enroll_request", "access_token": accessToken,
			"instance_kind": "member", "hostname": "host", "os": "linux", "arch": "amd64", "machine_fingerprint": "fingerprint-1"}
		if sent.Path != path || !reflect.DeepEqual(body, want) {
			t.Errorf("sent %s %v", sent.Path, body)
		}
		if sent.Header.Get("content-type") != "application/json" || sent.Header.Get(gen.ProtocolVersionHeader) != gen.ProtocolVersion {
			t.Errorf("%s: headers = %v", path, sent.Header)
		}
	}
}
