package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func (p *plane) serveRegistration(localID string, replies ...controltest.Reply) {
	if len(replies) == 0 {
		replies = []controltest.Reply{controltest.JSON(200, p.worktreeAck(localID, "unclaimed", "created"))}
	}
	p.Handle("PUT", "/api/v2/instances/"+p.instance+"/worktrees/"+localID, "worktree-registration", controltest.Script(replies...))
}

func TestWorktreeRegistrationSendsTheScrubbedPhysicalIdentity(t *testing.T) {
	t.Parallel()
	const secret = "ghp_123456789012345678901234567890123456"
	p := newPlane(t)
	rt := p.newRuntime("member")
	repo := gitrepo.New(t)
	repo.Git(t, "checkout", "-q", "-b", secret)
	identity := statetest.RegisterWorktree(t, rt.store, repo.Dir)
	p.serveRegistration(identity.WorktreeID)

	var out bytes.Buffer
	if err := runWorktree(withRuntime(testContext(t), rt), []string{"register", "--path", repo.Dir}, &out); err != nil {
		t.Fatal(err)
	}
	calls := p.Calls("/worktrees/")
	if len(calls) != 1 {
		t.Fatalf("registrations = %d", len(calls))
	}
	var body struct {
		GitCommonDirFSID string `json:"git_common_dir_fs_id"`
	}
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.GitCommonDirFSID != identity.CommonDirFSID {
		t.Errorf("git_common_dir_fs_id = %q", body.GitCommonDirFSID)
	}
	if strings.Contains(string(calls[0].Body), secret) {
		t.Errorf("credential-shaped branch left the host: %s", calls[0].Body)
	}
}

func TestHeartbeatOmitsOnlyTheCheckoutWhoseRegistrationFails(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	rt := p.newRuntime("member")
	healthy := statetest.RegisterWorktree(t, rt.store, gitrepo.New(t).Dir)
	broken := statetest.RegisterWorktree(t, rt.store, gitrepo.New(t).Dir)
	p.serveRegistration(healthy.WorktreeID)
	p.serveRegistration(broken.WorktreeID, controltest.Reply{Status: 500})

	body, reported, err := buildHeartbeat(testContext(t), rt)
	if err != nil {
		t.Fatal(err)
	}
	if len(reported) != 1 || reported[0] != healthy.WorktreeID ||
		!strings.Contains(string(body), healthy.WorktreeID) || strings.Contains(string(body), broken.WorktreeID) {
		t.Fatalf("reported %v: %s", reported, body)
	}
}
