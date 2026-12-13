package supervise

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// EnvPolicy is the single child-environment policy for every coding turn.
// Ambient VCS publication tokens never reach a child; readonly turns also drop
// live-checkout path leaks. Exactly one credential origin applies per run.
type EnvPolicy struct {
	AccessMode       string
	LiveWorktreeDir  string
	ExecDir          string
	CredentialSource harness.CredentialSource
	TeamSecret       *harness.TeamSecret
	RunHome          string
	// PreserveAmbientVCS skips stripping ambient VCS tokens/askpass variables
	// for trusted non-coding commands (e.g. GDD git/gh publication runners)
	// that intentionally pass pinned publication credentials via base env.
	PreserveAmbientVCS bool
	Extra              []string
}

var strippedAmbientKeys = map[string]struct{}{
	"GH_TOKEN": {}, "GITHUB_TOKEN": {}, "AZURE_DEVOPS_EXT_PAT": {},
	"GIT_ASKPASS": {}, "SSH_ASKPASS": {},
	"SYMMETRY_GDD_GITHUB_TOKEN": {}, "SYMMETRY_GDD_AZURE_TOKEN": {},
}

var readonlyDroppedKeys = map[string]struct{}{
	"PWD": {}, "OLDPWD": {}, "GIT_DIR": {}, "GIT_WORK_TREE": {},
	"GIT_INDEX_FILE": {}, "GIT_COMMON_DIR": {},
}

// BuildEnv returns the exact child environment for one supervised turn. The
// credential source is the single dispatch key: a team secret never upgrades an
// instance-local run, it fails closed through harness.BuildChildEnv instead.
func BuildEnv(base []string, policy EnvPolicy) ([]string, error) {
	sanitized := sanitizeAmbient(base, policy)
	var (
		env []string
		err error
	)
	switch policy.CredentialSource {
	case harness.TeamCredential:
		env, err = harness.BuildChildEnv(harness.TeamCredential, policy.TeamSecret, sanitized, policy.RunHome)
	case "", harness.InstanceLocal:
		// The empty source defaults to instance-local; passing the team secret
		// through makes that combination fail closed rather than silently
		// overriding the caller's declared source.
		env, err = harness.BuildChildEnv(harness.InstanceLocal, policy.TeamSecret, sanitized, "")
	default:
		return nil, fmt.Errorf("%w: %q", harness.ErrCredentialSource, policy.CredentialSource)
	}
	if err != nil {
		return nil, err
	}
	if policy.AccessMode == "readonly" {
		env = append(env, "PWD="+policy.ExecDir, "SYMMETRY_READONLY=1")
	}
	return harness.MergeEnv(env, policy.Extra), nil
}

func sanitizeAmbient(base []string, policy EnvPolicy) []string {
	cleanLive := filepath.Clean(policy.LiveWorktreeDir)
	lowerLive := strings.ToLower(cleanLive)
	slashLive := strings.ToLower(filepath.ToSlash(cleanLive))
	out := make([]string, 0, len(base))
	for _, entry := range base {
		index := strings.IndexByte(entry, '=')
		if index <= 0 {
			continue
		}
		key := entry[:index]
		if strings.TrimSpace(key) == "" {
			continue
		}
		upperKey := strings.ToUpper(key)
		if !policy.PreserveAmbientVCS {
			if _, stripped := strippedAmbientKeys[upperKey]; stripped {
				continue
			}
		}
		if policy.AccessMode == "readonly" {
			if _, dropped := readonlyDroppedKeys[upperKey]; dropped {
				continue
			}
			if policy.LiveWorktreeDir != "" {
				value := strings.ToLower(entry[index+1:])
				if strings.Contains(value, lowerLive) || strings.Contains(strings.ToLower(filepath.ToSlash(entry[index+1:])), slashLive) {
					continue
				}
			}
		}
		out = append(out, entry)
	}
	return out
}
