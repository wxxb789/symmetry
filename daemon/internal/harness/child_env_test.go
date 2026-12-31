package harness_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

const teamValue = "sk-team-canary-0042"

func teamSecret(t *testing.T) harness.TeamSecret {
	t.Helper()
	secret, err := harness.NewTeamSecret("OPENAI_API_KEY", teamValue)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// memberEnv is a member's personal environment: start-up variables, local CLI
// OAuth and provider credentials.
var memberEnv = []string{
	"PATH=/usr/bin",
	"LANG=C.UTF-8",
	"HOME=/home/member",
	"USERPROFILE=C:/Users/member",
	"OPENAI_API_KEY=sk-member",
	"ANTHROPIC_API_KEY=sk-member-anthropic",
	"AWS_SECRET_ACCESS_KEY=aws-member",
	"CLAUDE_CODE_OAUTH_TOKEN=oauth-member",
}

func TestTeamCredentialChildEnvIsMinimalPlusTheTeamKey(t *testing.T) {
	t.Parallel()
	secret := teamSecret(t)
	env, err := harness.BuildChildEnv(harness.TeamCredential, &secret, memberEnv, "/run/home")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"HOME=/run/home", "LANG=C.UTF-8", "OPENAI_API_KEY=" + teamValue, "PATH=/usr/bin", "USERPROFILE=/run/home"}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

func TestInstanceLocalChildEnvKeepsTheMemberEnvironment(t *testing.T) {
	t.Parallel()
	env, err := harness.BuildChildEnv(harness.InstanceLocal, nil, memberEnv, "/run/home")
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values(memberEnv))
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

func TestChildEnvRefusesIncompleteOrUnknownCredentialSelection(t *testing.T) {
	t.Parallel()
	secret := teamSecret(t)
	tests := []struct {
		name   string
		source harness.CredentialSource
		secret *harness.TeamSecret
		home   string
	}{
		{"team without secret", harness.TeamCredential, nil, "/run/home"},
		{"team without run home", harness.TeamCredential, &secret, ""},
		{"team with blank run home", harness.TeamCredential, &secret, "  "},
		{"local with a team secret", harness.InstanceLocal, &secret, ""},
		{"unknown source", "shared_keychain", &secret, "/run/home"},
		{"empty source", "", nil, "/run/home"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env, err := harness.BuildChildEnv(test.source, test.secret, memberEnv, test.home)
			if !errors.Is(err, harness.ErrCredentialSource) || env != nil {
				t.Fatalf("env = %q, err = %v, want ErrCredentialSource", env, err)
			}
			if strings.Contains(err.Error(), teamValue) {
				t.Fatalf("error carries the secret: %v", err)
			}
		})
	}
}

func TestChildEnvDoesNotDependOnEntryOrder(t *testing.T) {
	t.Parallel()
	secret := teamSecret(t)
	random := rand.New(rand.NewPCG(1, 2))
	for _, source := range []harness.CredentialSource{harness.InstanceLocal, harness.TeamCredential} {
		var selected *harness.TeamSecret
		if source == harness.TeamCredential {
			selected = &secret
		}
		build := func(base []string) string {
			env, err := harness.BuildChildEnv(source, selected, base, "/run/home")
			if err != nil {
				t.Fatal(err)
			}
			return strings.Join(env, "\x00")
		}
		want := build(memberEnv)
		shuffled := slices.Clone(memberEnv)
		for range 25 {
			random.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			if got := build(shuffled); got != want {
				t.Fatalf("%s: env for %q = %q, want %q", source, shuffled, got, want)
			}
		}
	}
}

func TestTeamSecretNeverRendersItsValue(t *testing.T) {
	t.Parallel()
	secret := teamSecret(t)
	rendered := map[string]string{"Redacted": secret.Redacted()}
	// The formats are not constants, so vet does not reject the mismatched
	// verbs that fmt answers by dumping the operand.
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%f", "%c", "%p", "%w"} {
		rendered[format] = fmt.Sprintf(format, secret)
		rendered["pointer "+format] = fmt.Sprintf(format, &secret)
		rendered["nested "+format] = fmt.Sprintf(format, []any{secret, struct{ s harness.TeamSecret }{secret}})
	}
	encoded, err := json.Marshal(map[string]any{"secret": secret, "pointer": &secret})
	if err != nil {
		t.Fatal(err)
	}
	rendered["json"] = string(encoded)
	text, err := secret.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	rendered["text"] = string(text)

	hexValue := fmt.Sprintf("%x", teamValue)
	for how, output := range rendered {
		if strings.Contains(output, teamValue) || strings.Contains(strings.ToLower(output), hexValue) {
			t.Errorf("%s renders the value: %s", how, output)
		}
	}
	if !strings.Contains(secret.Redacted(), "OPENAI_API_KEY") {
		t.Errorf("redacted form %q does not name the provider key", secret.Redacted())
	}
	if secret.ChildEnvValue() != teamValue {
		t.Errorf("ChildEnvValue = %q", secret.ChildEnvValue())
	}
}

func TestNewTeamSecretRejectsUnsafeKeysAndValues(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, key, value string }{
		{"empty key", "", teamValue},
		{"lower-case key", "openai_api_key", teamValue},
		{"key with equals", "OPENAI=KEY", teamValue},
		{"PATH", "PATH", teamValue},
		{"loader preload", "LD_PRELOAD", teamValue},
		{"node options", "NODE_OPTIONS", teamValue},
		{"git askpass", "GIT_ASKPASS", teamValue},
		{"blank value", "OPENAI_API_KEY", " \t"},
		{"newline in value", "OPENAI_API_KEY", teamValue + "\nPATH=/evil"},
		{"carriage return in value", "OPENAI_API_KEY", teamValue + "\r"},
		{"NUL in value", "OPENAI_API_KEY", teamValue + "\x00"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := harness.NewTeamSecret(test.key, test.value)
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), teamValue) {
				t.Fatalf("error carries the secret: %v", err)
			}
		})
	}
}
