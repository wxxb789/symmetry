package supervise_test

import (
	"errors"
	"runtime"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

func TestBuildEnv(t *testing.T) {
	t.Parallel()
	vcs := []string{
		"GH_TOKEN=a", "gh_token=b", "GITHUB_TOKEN=c", "AZURE_DEVOPS_EXT_PAT=d",
		"GIT_ASKPASS=e", "SSH_ASKPASS=f",
		"SYMMETRY_GDD_GITHUB_TOKEN=g", "SYMMETRY_GDD_AZURE_TOKEN=h",
		"GH_ENTERPRISE_TOKEN=i", "GITHUB_ENTERPRISE_TOKEN=j",
		"SYMMETRY_GDD_ISOLATED_TOKEN_FILE=k", "SYMMETRY_GDD_ISOLATED_GIT_CONFIG=l",
		"SYMMETRY_GDD_ISOLATED_CREDENTIAL_HELPER=m",
	}
	tests := []struct {
		name   string
		base   []string
		policy supervise.EnvPolicy
		want   []string
	}{
		{
			name: "ambient VCS credentials never reach a turn",
			base: append([]string{"KEEP=1", "=C:=C:\\foo"}, vcs...),
			want: []string{"KEEP=1"},
		},
		{
			name:   "a publication command keeps its pinned credentials",
			base:   []string{"GH_TOKEN=a", "GIT_ASKPASS=e"},
			policy: supervise.EnvPolicy{PreserveAmbientVCS: true},
			want:   []string{"GH_TOKEN=a", "GIT_ASKPASS=e"},
		},
		{
			name:   "a publication command never sees the daemon's custody variables",
			base:   []string{"GH_TOKEN=a", "SYMMETRY_GDD_GITHUB_TOKEN=g", "symmetry_gdd_azure_token=h", "Symmetry_Gdd_Isolated_Token_File=k"},
			policy: supervise.EnvPolicy{PreserveAmbientVCS: true},
			want:   []string{"GH_TOKEN=a"},
		},
		{
			name: "readonly drops every path back to the live checkout",
			base: []string{
				"PWD=/live", "OLDPWD=/old", "GIT_DIR=x", "Git_Work_Tree=x", "GIT_INDEX_FILE=x", "GIT_COMMON_DIR=x",
				"SLASH=C:/work/live/sub", "KEEP=C:/other",
			},
			policy: supervise.EnvPolicy{AccessMode: "readonly", LiveWorktreeDir: "C:/Work/Live", ExecDir: "/exec"},
			want:   []string{"KEEP=C:/other", "PWD=/exec", "SYMMETRY_READONLY=1"},
		},
		{
			name:   "an unknown live checkout strips no dotted values",
			base:   []string{"VERSION=1.2.3", "REL=./x"},
			policy: supervise.EnvPolicy{AccessMode: "readonly", ExecDir: "/exec"},
			want:   []string{"PWD=/exec", "REL=./x", "SYMMETRY_READONLY=1", "VERSION=1.2.3"},
		},
		{
			name:   "the default source without a secret keeps the base environment",
			base:   []string{"HOME=/me", "OPENAI_API_KEY=personal"},
			policy: supervise.EnvPolicy{},
			want:   []string{"HOME=/me", "OPENAI_API_KEY=personal"},
		},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, struct {
			name   string
			base   []string
			policy supervise.EnvPolicy
			want   []string
		}{
			name:   "readonly matches a backslash path to the live checkout",
			base:   []string{`LIVE=c:\WORK\Live\sub`},
			policy: supervise.EnvPolicy{AccessMode: "readonly", LiveWorktreeDir: "C:/Work/Live", ExecDir: "/exec"},
			want:   []string{"PWD=/exec", "SYMMETRY_READONLY=1"},
		})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			env, err := supervise.BuildEnv(test.base, test.policy)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(env, test.want) {
				t.Fatalf("env = %q, want %q", env, test.want)
			}
		})
	}
}

func TestBuildEnvTeamCredentialReplacesPersonalIdentity(t *testing.T) {
	t.Parallel()
	secret, err := harness.NewTeamSecret("ANTHROPIC_API_KEY", "team-value")
	if err != nil {
		t.Fatal(err)
	}
	env, err := supervise.BuildEnv(
		[]string{"HOME=/me", "OPENAI_API_KEY=personal", "ANTHROPIC_API_KEY=personal"},
		supervise.EnvPolicy{CredentialSource: harness.TeamCredential, TeamSecret: &secret, RunHome: "/run", Extra: []string{"EXTRA=1"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ANTHROPIC_API_KEY=team-value", "EXTRA=1", "HOME=/run", "USERPROFILE=/run"}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

func TestBuildEnvRejectsAnInconsistentCredentialSelection(t *testing.T) {
	t.Parallel()
	secret, err := harness.NewTeamSecret("ANTHROPIC_API_KEY", "team-value")
	if err != nil {
		t.Fatal(err)
	}
	for name, policy := range map[string]supervise.EnvPolicy{
		"team without a secret":        {CredentialSource: harness.TeamCredential, RunHome: "/run"},
		"instance-local with a secret": {CredentialSource: harness.InstanceLocal, TeamSecret: &secret},
		"defaulted source with secret": {TeamSecret: &secret},
		"unknown source":               {CredentialSource: "ambient"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, err := supervise.BuildEnv([]string{"KEEP=1"}, policy)
			if !errors.Is(err, harness.ErrCredentialSource) || env != nil {
				t.Fatalf("env = %q, err = %v; want ErrCredentialSource", env, err)
			}
		})
	}
}
