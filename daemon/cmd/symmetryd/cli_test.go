package main

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// Not parallel: it overrides the linker-injected build metadata.
func TestVersionOutputNamesOnlyKnownBuildMetadata(t *testing.T) {
	previous := [3]string{version, commit, buildDate}
	t.Cleanup(func() { version, commit, buildDate = previous[0], previous[1], previous[2] })
	version = "1.2.3"
	cases := []struct{ commit, date, want string }{
		{"unknown", "unknown", "symmetryd 1.2.3\n"},
		{"", "", "symmetryd 1.2.3\n"},
		{"abc", "unknown", "symmetryd 1.2.3 (commit abc)\n"},
		{"abc", "2026-12-01", "symmetryd 1.2.3 (commit abc, built 2026-12-01)\n"},
	}
	for _, test := range cases {
		commit, buildDate = test.commit, test.date
		for _, spelling := range []string{"version", "--version"} {
			var out strings.Builder
			if err := run([]string{spelling}, &out, &out); err != nil || out.String() != test.want {
				t.Errorf("%s %q %q = %q %v", spelling, test.commit, test.date, out.String(), err)
			}
		}
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"frobnicate"}} {
		var stdout, stderr strings.Builder
		if err := run(args, &stdout, &stderr); err == nil || !strings.Contains(stderr.String(), "Usage:") || stdout.Len() != 0 {
			t.Errorf("%v: err=%v stdout=%q", args, err, stdout.String())
		}
	}
	var help strings.Builder
	if err := run([]string{"help"}, &help, &help); err != nil ||
		!strings.Contains(help.String(), "symmetryd recover") || !strings.Contains(help.String(), "--re-enroll") {
		t.Errorf("help = %q %v", help.String(), err)
	}
}

func TestCommandsOnAnUnenrolledDaemon(t *testing.T) {
	t.Parallel()
	statePath := statetest.Open(t).Path()
	var out strings.Builder
	if err := run([]string{"status", "--state", statePath}, &out, &out); err != nil || !strings.Contains(out.String(), "not enrolled") {
		t.Errorf("status = %q %v", out.String(), err)
	}
	if err := run([]string{"recover", "--state", statePath}, &out, &out); err == nil || !strings.Contains(err.Error(), "not enrolled") {
		t.Errorf("recover = %v", err)
	}
}

// Not parallel: one case reads SYMMETRY_CONTROL_URL.
func TestRecoverOnlyTalksToTheEnrolledControl(t *testing.T) {
	enrolled, other := newPlane(t), newPlane(t)
	store := statetest.Open(t)
	statetest.Enroll(t, store, enrolled.URL())
	for name, args := range map[string][]string{"flag": {"--control", other.URL()}, "environment": nil} {
		t.Run(name, func(t *testing.T) {
			if args == nil {
				t.Setenv("SYMMETRY_CONTROL_URL", other.URL())
			}
			var out strings.Builder
			err := run(append([]string{"recover", "--state", store.Path()}, args...), &out, &out)
			if err == nil || !strings.Contains(err.Error(), "does not match enrolled control URL") {
				t.Fatalf("err = %v", err)
			}
			if len(enrolled.Calls())+len(other.Calls()) != 0 {
				t.Fatal("recover sent a request")
			}
		})
	}
}

func TestReEnrollDefaultsToThePersistedControl(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	// An unavailable auth config ends the flow before the identity provider.
	p.HandleJSON("GET", "/api/v2/auth/config", "", 503, nil)
	store := statetest.Open(t)
	statetest.Enroll(t, store, p.URL())
	var out strings.Builder
	if err := run([]string{"enroll", "--re-enroll", "--state", store.Path()}, &out, &out); err == nil {
		t.Fatal("enroll succeeded without an auth config")
	}
	if len(p.Calls("/api/v2/auth/config")) == 0 {
		t.Fatal("re-enroll did not target the persisted Control URL")
	}
}

func TestReEnrollKeepsPersistedValuesUnlessFlagsReplaceThem(t *testing.T) {
	t.Parallel()
	persisted := &state.Enrollment{InstanceID: "old-id", InstanceKind: "automation", ControlURL: "https://old.example"}
	yes, no := true, false
	for name, test := range map[string]struct {
		existing         *state.Enrollment
		instanceID       string
		automation       *bool
		control          string
		wantID, wantKind string
		wantControl      string
	}{
		"no flags":             {persisted, "", nil, "", "old-id", "automation", "https://old.example"},
		"every flag":           {persisted, "new-id", &no, "https://new.example", "new-id", "member", "https://new.example"},
		"member to automation": {&state.Enrollment{InstanceID: "old-id", InstanceKind: "member"}, "", &yes, "", "old-id", "automation", ""},
		"no persisted kind":    {&state.Enrollment{InstanceID: "old-id"}, "", nil, "", "old-id", "member", ""},
		"no local id":          {nil, " new-id ", nil, "", "new-id", "member", ""},
	} {
		id, kind, control, err := reEnrollDefaults(test.existing, test.instanceID, test.automation, test.control)
		got := [3]string{id, kind, control}
		if want := [3]string{test.wantID, test.wantKind, test.wantControl}; err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	if _, _, _, err := reEnrollDefaults(nil, "", nil, ""); err == nil {
		t.Error("re-enroll without any instance identity was accepted")
	}
}

func TestMachineFingerprintIsStableAndWireSafe(t *testing.T) {
	t.Parallel()
	first := machineFingerprint("host name/é", "windows", "amd64")
	if !regexp.MustCompile(`^[A-Za-z0-9:_-]{8,256}$`).MatchString(first) ||
		first != machineFingerprint("host name/é", "windows", "amd64") || first == machineFingerprint("other", "windows", "amd64") {
		t.Fatalf("fingerprint = %q", first)
	}
}

func TestStatusReportsAStrandedWriter(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	statetest.Enroll(t, store, "http://127.0.0.1:1")
	ctx := context.Background()
	dir := t.TempDir()
	const worktreeID, runID = "stranded-worktree", "0193ad10-0000-7000-8000-0000000000b9"
	statetest.RegisterSyntheticWorktree(t, store, worktreeID, dir)
	journal := statetest.AdmitWriter(t, store, state.AdmissionJournal{WorktreeID: worktreeID}, runID)
	if err := store.SetWriterLaunch(ctx, worktreeID, runID, journal.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"status", "--state", store.Path()}, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stranded writer: worktree "+worktreeID+" run "+runID) {
		t.Fatalf("status = %q", out.String())
	}
}
