package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// CredentialSource selects exactly one child credential origin per run.
type CredentialSource string

const (
	// TeamCredential injects one decrypted Control-held provider secret that
	// lives only in daemon memory for the duration of a run.
	TeamCredential CredentialSource = "team_credential"
	// InstanceLocal preserves the member's local CLI OAuth and provider env.
	InstanceLocal CredentialSource = "instance_local"
)

var providerKeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)

// processControlKeys would let a secret redefine daemon-visible process
// behavior, so a team credential may never target them.
var processControlKeys = map[string]struct{}{
	"PATH": {}, "HOME": {}, "USERPROFILE": {}, "SYSTEMROOT": {}, "WINDIR": {},
	"COMSPEC": {}, "PATHEXT": {}, "TEMP": {}, "TMP": {}, "TMPDIR": {},
	"LD_PRELOAD": {}, "LD_LIBRARY_PATH": {}, "DYLD_INSERT_LIBRARIES": {},
	"DYLD_LIBRARY_PATH": {}, "NODE_OPTIONS": {}, "PYTHONPATH": {},
	"PYTHONSTARTUP": {}, "GIT_CONFIG": {}, "GIT_CONFIG_GLOBAL": {},
	"GIT_CONFIG_SYSTEM": {}, "GIT_ASKPASS": {}, "SSH_ASKPASS": {},
	"BASH_ENV": {}, "ENV": {}, "SHELLOPTS": {}, "PROMPT_COMMAND": {},
}

// TeamSecret is a decrypted Control-held provider credential. Its value is
// reachable only through ChildEnvValue and is redacted from every formatter,
// JSON encoder, and error path so it can never reach logs or SQLite. The value
// sits behind a pointer because fmt dumps struct fields without calling String
// for mismatched verbs and unexported fields, and then prints only an address.
type TeamSecret struct {
	providerKey string
	value       *string
}

// NewTeamSecret validates the provider key a team credential may target.
func NewTeamSecret(providerKey, value string) (TeamSecret, error) {
	if !providerKeyPattern.MatchString(providerKey) {
		return TeamSecret{}, errors.New("harness: team credential provider key is not an upper-case env name")
	}
	if _, reserved := processControlKeys[providerKey]; reserved {
		return TeamSecret{}, fmt.Errorf("harness: team credential may not target process-control variable %s", providerKey)
	}
	if strings.TrimSpace(value) == "" {
		return TeamSecret{}, errors.New("harness: team credential value is empty")
	}
	if strings.ContainsAny(value, "\x00\n\r") {
		return TeamSecret{}, errors.New("harness: team credential value contains control characters")
	}
	return TeamSecret{providerKey: providerKey, value: &value}, nil
}

// ProviderKey names the child environment variable the secret occupies.
func (secret TeamSecret) ProviderKey() string { return secret.providerKey }

// ChildEnvValue returns the raw value for building a child environment. It is
// the only accessor; callers must never persist the result.
func (secret TeamSecret) ChildEnvValue() string {
	if secret.value == nil {
		return ""
	}
	return *secret.value
}

// Redacted renders a log-safe identity.
func (secret TeamSecret) Redacted() string {
	if secret.providerKey == "" {
		return "team_credential(<unset>)"
	}
	return "team_credential(" + secret.providerKey + ":<redacted>)"
}

func (secret TeamSecret) String() string { return secret.Redacted() }

func (secret TeamSecret) GoString() string { return "harness." + secret.Redacted() }

// MarshalJSON keeps an accidental structured log from carrying the value.
func (secret TeamSecret) MarshalJSON() ([]byte, error) {
	return json.Marshal(secret.Redacted())
}

// MarshalText keeps text encoders from carrying the value.
func (secret TeamSecret) MarshalText() ([]byte, error) {
	return []byte(secret.Redacted()), nil
}

// ErrCredentialSource reports an invalid or incomplete credential selection.
var ErrCredentialSource = errors.New("harness: invalid credential source")

// teamHomeVariables point a CLI's own state directory at the run namespace, so
// team mode never reads — or falls back to — the member's personal CLI OAuth.
var teamHomeVariables = []string{"HOME", "USERPROFILE"}

// BuildChildEnv returns the exact child environment for one run.
//
//   - team_credential: starts from the minimal start-up allowlist with the
//     personal home variables removed, redirects the CLI's state directory to
//     the run-scoped home, and sets exactly one provider key.
//   - instance_local: preserves the member's own environment, including local
//     CLI OAuth variables, untouched.
//
// homeDir is the daemon-owned per-run directory. Team mode requires it; local
// mode ignores it.
func BuildChildEnv(source CredentialSource, secret *TeamSecret, base []string, homeDir string) ([]string, error) {
	switch source {
	case InstanceLocal:
		if secret != nil {
			return nil, fmt.Errorf("%w: instance_local forbids a team credential", ErrCredentialSource)
		}
		return normalizeEnv(base), nil
	case TeamCredential:
		if secret == nil {
			return nil, fmt.Errorf("%w: team_credential requires a decrypted secret", ErrCredentialSource)
		}
		if strings.TrimSpace(homeDir) == "" {
			return nil, fmt.Errorf("%w: team_credential requires a run-scoped home directory", ErrCredentialSource)
		}
		env := MinimalEnv(base)
		env = append(env, secret.providerKey+"="+secret.ChildEnvValue())
		// normalizeEnv collapses duplicates last-wins, so the run home replaces
		// any inherited personal home.
		for _, variable := range teamHomeVariables {
			env = append(env, variable+"="+homeDir)
		}
		return normalizeEnv(env), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrCredentialSource, source)
	}
}

func normalizeEnv(entries []string) []string {
	seen := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, found := strings.Cut(entry, "=")
		if !found || key == "" {
			continue
		}
		seen[key] = value
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+seen[key])
	}
	return env
}
