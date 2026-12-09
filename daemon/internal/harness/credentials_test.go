package harness

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestTeamSecretRedactsEveryFormatter(t *testing.T) {
	secret, err := NewTeamSecret("ANTHROPIC_API_KEY", "sk-ant-canary-value")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}

	renderings := []string{
		fmt.Sprintf("%v", secret),
		fmt.Sprintf("%s", secret),
		fmt.Sprintf("%+v", secret),
		fmt.Sprintf("%#v", secret),
		secret.Redacted(),
		secret.ProviderKey(),
	}
	encoded, err := json.Marshal(struct {
		Secret TeamSecret `json:"secret"`
	}{Secret: secret})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	renderings = append(renderings, string(encoded))

	text, err := secret.MarshalText()
	if err != nil {
		t.Fatalf("marshal text: %v", err)
	}
	renderings = append(renderings, string(text))

	for _, rendering := range renderings {
		if strings.Contains(rendering, "sk-ant-canary-value") {
			t.Fatalf("rendering leaked the credential value: %q", rendering)
		}
	}
	if !strings.Contains(renderings[0], "ANTHROPIC_API_KEY") {
		t.Fatalf("redacted form should name the provider key: %q", renderings[0])
	}
}

func TestNewTeamSecretRejectsUnsafeKeys(t *testing.T) {
	for _, key := range []string{"", "anthropic_api_key", "1KEY", "PATH", "LD_PRELOAD", "NODE_OPTIONS", "GIT_ASKPASS"} {
		if _, err := NewTeamSecret(key, "value"); err == nil {
			t.Fatalf("key %q was accepted", key)
		}
	}
	if _, err := NewTeamSecret("ANTHROPIC_API_KEY", "   "); err == nil {
		t.Fatal("blank value was accepted")
	}
	if _, err := NewTeamSecret("ANTHROPIC_API_KEY", "line\nbreak"); err == nil {
		t.Fatal("control characters were accepted")
	}
}

func TestBuildChildEnvTeamCredentialStripsLocalProviderKeys(t *testing.T) {
	secret, err := NewTeamSecret("ANTHROPIC_API_KEY", "sk-ant-team")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}

	base := []string{
		"PATH=/usr/bin",
		"HOME=/home/dev",
		"ANTHROPIC_API_KEY=sk-ant-local",
		"OPENAI_API_KEY=sk-openai-local",
		"ANTHROPIC_AUTH_TOKEN=local-oauth",
		"AWS_ACCESS_KEY_ID=aws-local",
	}
	env, err := BuildChildEnv(TeamCredential, &secret, base, "/run/home")
	if err != nil {
		t.Fatalf("build env: %v", err)
	}

	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "sk-ant-local") || strings.Contains(joined, "sk-openai-local") ||
		strings.Contains(joined, "local-oauth") || strings.Contains(joined, "aws-local") {
		t.Fatalf("team credential kept conflicting local provider env: %v", env)
	}
	if !contains(env, "ANTHROPIC_API_KEY=sk-ant-team") {
		t.Fatalf("team credential not injected: %v", env)
	}
	if !contains(env, "PATH=/usr/bin") {
		t.Fatalf("team credential env lost PATH: %v", env)
	}
	// Team mode must not fall back to the member's personal CLI state.
	if contains(env, "HOME=/home/dev") || contains(env, "USERPROFILE=/home/dev") {
		t.Fatalf("team credential env kept the personal home: %v", env)
	}
	if !contains(env, "HOME=/run/home") || !contains(env, "USERPROFILE=/run/home") {
		t.Fatalf("team credential env did not bind the run home: %v", env)
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "OPENAI") || strings.HasPrefix(key, "AWS") {
			t.Fatalf("team credential env kept provider key %s", key)
		}
	}
}

func TestBuildChildEnvInstanceLocalPreservesOAuth(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=sk-ant-local",
		"OPENAI_API_KEY=sk-openai-local",
		"CLAUDE_CODE_OAUTH_TOKEN=local-oauth",
	}
	env, err := BuildChildEnv(InstanceLocal, nil, base, "/run/home")
	if err != nil {
		t.Fatalf("build env: %v", err)
	}
	for _, expected := range base {
		if !contains(env, expected) {
			t.Fatalf("instance_local dropped %q: %v", expected, env)
		}
	}

	if _, err := BuildChildEnv(InstanceLocal, &TeamSecret{providerKey: "ANTHROPIC_API_KEY", value: "x"}, base, "/run/home"); err == nil {
		t.Fatal("instance_local accepted a team credential")
	}
}

func TestBuildChildEnvTeamCredentialRequiresSecret(t *testing.T) {
	if _, err := BuildChildEnv(TeamCredential, nil, []string{"PATH=/usr/bin"}, "/run/home"); err == nil {
		t.Fatal("team_credential without a secret was accepted")
	}

	secret, err := NewTeamSecret("ANTHROPIC_API_KEY", "sk-ant-team")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}
	if _, err := BuildChildEnv(TeamCredential, &secret, []string{"PATH=/usr/bin"}, ""); err == nil {
		t.Fatal("team_credential without a run home was accepted")
	}
	if _, err := BuildChildEnv("other", nil, nil, "/run/home"); err == nil {
		t.Fatal("unknown credential source was accepted")
	}
}

func TestBuildChildEnvErrorsNeverCarrySecretValues(t *testing.T) {
	secret, err := NewTeamSecret("ANTHROPIC_API_KEY", "sk-ant-canary-error")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}
	_, err = BuildChildEnv("bogus", &secret, nil, "/run/home")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "sk-ant-canary-error") {
		t.Fatalf("error leaked the secret: %v", err)
	}
}

func TestBuildChildEnvIsDeterministic(t *testing.T) {
	secret, err := NewTeamSecret("ANTHROPIC_API_KEY", "sk-ant-team")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}
	first, err := BuildChildEnv(TeamCredential, &secret, []string{"PATH=/bin", "HOME=/home/a"}, "/run/home")
	if err != nil {
		t.Fatalf("build env: %v", err)
	}
	second, err := BuildChildEnv(TeamCredential, &secret, []string{"HOME=/home/a", "PATH=/bin"}, "/run/home")
	if err != nil {
		t.Fatalf("build env: %v", err)
	}
	if strings.Join(first, "\x00") != strings.Join(second, "\x00") {
		t.Fatalf("env is not deterministic:\n%v\n%v", first, second)
	}
}
