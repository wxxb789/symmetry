package control_test

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestScrubberCoversContentButNotEnrollmentCredentials(t *testing.T) {
	t.Parallel()
	fake := controltest.New(t)
	fake.HandleJSON(http.MethodPut, "/api/v2/tasks/task-1/diff", "diff-projection-request", 200,
		map[string]any{"schema_version": "symmetry.v2.diff_projection_receipt"})
	fake.HandleJSON(http.MethodPost, "/api/v2/instances/enroll", "enroll-request", 200, grant)
	client, err := control.New(fake.URL())
	must(t, err)
	client.SetScrubber(func(body []byte) ([]byte, error) {
		return bytes.ReplaceAll(body, []byte("aaaa"), []byte("[redacted]")), nil
	})
	diff := []byte(`{"claim_id":"` + claimID + `","run_id":"` + runID + `","local_worktree_id":"` + localID + `","patch_preview":"token aaaa"}`)

	// The fake's receipt body is irrelevant here; only the request matters.
	_ = client.UpdateDiffProjection(ctx, instanceToken, "task-1", diff)
	_, err = client.Enroll(ctx, accessToken, attrs)
	must(t, err)

	sent := fake.Requests()
	if !bytes.Contains(sent[0].Body, []byte("token [redacted]")) {
		t.Errorf("diff projection left unscrubbed: %s", sent[0].Body)
	}
	if !bytes.Contains(sent[1].Body, []byte(accessToken)) {
		t.Errorf("enrollment credential was scrubbed: %s", sent[1].Body)
	}

	failure := errors.New("scrubber unavailable")
	client.SetScrubber(func([]byte) ([]byte, error) { return nil, failure })
	if err := client.UpdateDiffProjection(ctx, instanceToken, "task-1", diff); !errors.Is(err, failure) {
		t.Errorf("err = %v", err)
	}
	if got := len(fake.Requests()); got != 2 {
		t.Errorf("a scrubber failure still sent: %d requests", got)
	}
}
