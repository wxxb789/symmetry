package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

const gitProbeTimeout = 5 * time.Second

type gitWorktreeProbe struct {
	toplevel     string
	gitDir       string
	gitCommonDir string
	originRemote string
	toplevelID   string
	gitDirID     string
	commonDirID  string
}

func (p gitWorktreeProbe) physicalIdentity() PhysicalIdentity {
	return PhysicalIdentity{
		ToplevelID:  p.toplevelID,
		GitDirID:    p.gitDirID,
		CommonDirID: p.commonDirID,
	}
}

// probeGitWorktree queries native git read-only to verify that dir belongs to
// an actual working tree, resolve its toplevel, git-dir, and git-common-dir,
// and read the effective origin remote URL.
// A non-nil error indicates a transient/operational probe failure (e.g. context
// timeout, signal kill, exec failure, or output cap exceeded); a clean Git
// exit saying dir is not a working tree or has no origin remote returns
// (zero, false, nil) so callers distinguish positive non-match from transient
// probe failure.
var runGitReadOnlyFn = runGitReadOnly

func probeGitWorktree(ctx context.Context, dir string) (gitWorktreeProbe, bool, error) {
	out, err := runGitReadOnlyFn(ctx, dir,
		"rev-parse", "--path-format=absolute", "--is-inside-work-tree",
		"--show-toplevel", "--git-dir", "--git-common-dir",
	)
	if err != nil {
		if isGitNegativeDiagnostic(err, 128,
			"fatal: not a git repository",
			"fatal: this operation must be run in a work tree",
		) {
			return gitWorktreeProbe{}, false, nil
		}
		return gitWorktreeProbe{}, false, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return gitWorktreeProbe{}, false, errors.New("collector: incomplete git rev-parse output")
	}
	if strings.TrimSpace(lines[0]) == "false" {
		return gitWorktreeProbe{}, false, nil
	}
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "true" {
		return gitWorktreeProbe{}, false, errors.New("collector: incomplete git rev-parse output")
	}
	toplevel, err := requireProbeDir(lines[1], "git toplevel")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	gitDir, err := requireProbeDir(lines[2], "git-dir")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	gitCommonDir, err := requireProbeDir(lines[3], "git-common-dir")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	remoteOut, err := runGitReadOnlyFn(ctx, toplevel, "config", "--get", "remote.origin.url")
	if err != nil {
		if isGitMissingConfigKey(err) {
			return gitWorktreeProbe{}, false, nil
		}
		return gitWorktreeProbe{}, false, err
	}
	remote := normalizeRemoteURL(remoteOut)
	if remote == "" {
		return gitWorktreeProbe{}, false, nil
	}
	return gitWorktreeProbe{
		toplevel:     toplevel,
		gitDir:       gitDir,
		gitCommonDir: gitCommonDir,
		originRemote: remote,
		toplevelID:   dirFileID(toplevel),
		gitDirID:     dirFileID(gitDir),
		commonDirID:  dirFileID(gitCommonDir),
	}, true, nil
}

func requireProbeDir(raw, label string) (string, error) {
	resolved, ok, err := resolveExistingDirChecked(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("collector: %s disappeared during probe", label)
	}
	return resolved, nil
}

// gitCommandExitError captures a non-zero git exit with bounded stderr to
// distinguish positive negative verdicts from operational/transient errors.
type gitCommandExitError struct {
	code   int
	stderr string
	err    error
}

func (e *gitCommandExitError) Error() string {
	if e.stderr != "" {
		return fmt.Sprintf("%v: %s", e.err, e.stderr)
	}
	return e.err.Error()
}

func (e *gitCommandExitError) Unwrap() error { return e.err }

// isGitNegativeDiagnostic reports whether err is a clean git exit with exact
// exit code wantCode whose diagnostic line starts with a positive negative
// prefix (never matching quoted pathnames in operational errors).
func isGitNegativeDiagnostic(err error, wantCode int, prefixes ...string) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var gitErr *gitCommandExitError
	if !errors.As(err, &gitErr) || gitErr.code != wantCode {
		return false
	}
	for _, line := range strings.Split(gitErr.stderr, "\n") {
		trimmed := strings.ToLower(strings.TrimSpace(line))
		for _, prefix := range prefixes {
			if strings.HasPrefix(trimmed, prefix) {
				return true
			}
		}
	}
	return false
}

// isGitMissingConfigKey reports whether err is a clean `git config --get` exit
// code 1 with no diagnostic error (key not found in config).
func isGitMissingConfigKey(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var gitErr *gitCommandExitError
	return errors.As(err, &gitErr) && gitErr.code == 1 && strings.TrimSpace(gitErr.stderr) == ""
}

type boundedWriter struct {
	buf             bytes.Buffer
	limit           int
	over            bool
	discardOverflow bool
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.buf.Len()
	if remaining > 0 {
		take := len(p)
		if take > remaining {
			take = remaining
		}
		w.buf.Write(p[:take])
	}
	if len(p) > remaining {
		w.over = true
		if w.discardOverflow {
			return len(p), nil
		}
		return 0, errors.New("collector: git probe output exceeds limit")
	}
	return len(p), nil
}

func runGitReadOnly(ctx context.Context, dir string, args ...string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	cmdArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(probeCtx, "git", cmdArgs...)
	cmd.Env = sanitizedGitEnv()
	stdout := &boundedWriter{limit: MaxGitProbeOutputBytes}
	stderr := &boundedWriter{limit: 4096, discardOverflow: true}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if probeCtx.Err() != nil {
			return "", probeCtx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.Exited() {
			return "", &gitCommandExitError{
				code:   exitErr.ExitCode(),
				stderr: strings.TrimSpace(stderr.buf.String()),
				err:    err,
			}
		}
		return "", err
	}
	if stdout.over {
		return "", errors.New("collector: git probe output exceeds limit")
	}
	return strings.TrimSpace(stdout.buf.String()), nil
}

func sanitizedGitEnv() []string {
	filtered := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		switch {
		case upper == "GIT_DIR",
			upper == "GIT_WORK_TREE",
			upper == "GIT_INDEX_FILE",
			upper == "GIT_COMMON_DIR",
			upper == "GIT_OBJECT_DIRECTORY",
			upper == "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			upper == "GIT_OPTIONAL_LOCKS",
			upper == "LC_ALL",
			upper == "LC_MESSAGES",
			upper == "LANG",
			upper == "LANGUAGE",
			strings.HasPrefix(upper, "GIT_CONFIG"):
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return filtered
}

func dirFileID(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	id := sourceFileID(file, info)
	if id == "" {
		return ""
	}
	return id + directoryBirthToken(path)
}

// normalizeRemoteURL makes enrolled and discovered remotes comparable while
// preserving case-sensitive repository path segments. Only scheme and host are
// lowercased; trailing slashes and a trailing .git suffix are stripped.
func normalizeRemoteURL(raw string) string {
	remote := strings.TrimSpace(raw)
	if remote == "" {
		return ""
	}
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err == nil && parsed.Host != "" {
			parsed.Scheme = strings.ToLower(parsed.Scheme)
			parsed.Host = strings.ToLower(parsed.Host)
			parsed.Path = trimRemoteSuffix(parsed.Path)
			return parsed.String()
		}
	}
	// SCP-style git@Host:Org/Repo.git
	if colon := strings.IndexByte(remote, ':'); colon > 0 && !strings.Contains(remote[:colon], "/") {
		hostPart := remote[:colon]
		pathPart := trimRemoteSuffix(remote[colon+1:])
		if at := strings.IndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[:at+1] + strings.ToLower(hostPart[at+1:])
		} else {
			hostPart = strings.ToLower(hostPart)
		}
		return hostPart + ":" + pathPart
	}
	return trimRemoteSuffix(remote)
}

func trimRemoteSuffix(path string) string {
	trimmed := strings.TrimRight(path, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	return strings.TrimRight(trimmed, "/")
}
