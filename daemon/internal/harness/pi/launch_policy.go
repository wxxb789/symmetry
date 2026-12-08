package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// ErrResumeRejected identifies a local pi resume that cannot safely bind to
// the retained native session selected by the daemon.
var ErrResumeRejected = errors.New("pi native resume rejected")

// ResumeRejectedError preserves the native or local validation cause while
// allowing the caller to classify the admission as resume_rejected.
type ResumeRejectedError struct {
	Cause error
}

func (err *ResumeRejectedError) Error() string {
	if err == nil || err.Cause == nil {
		return ErrResumeRejected.Error()
	}
	return fmt.Sprintf("%s: %v", ErrResumeRejected, err.Cause)
}

func (err *ResumeRejectedError) Unwrap() []error {
	if err == nil || err.Cause == nil {
		return []error{ErrResumeRejected}
	}
	return []error{ErrResumeRejected, err.Cause}
}

func resumeRejected(cause error) error {
	if cause == nil {
		return &ResumeRejectedError{}
	}
	var rejected *ResumeRejectedError
	if errors.As(cause, &rejected) {
		return cause
	}
	return &ResumeRejectedError{Cause: cause}
}

type linuxV2ProviderBridgeBinder interface {
	BindLinuxV2Process(*execution.LinuxV2Peer) error
}

func closeProviderBridgeAfterStartFailure(ctx context.Context, lifecycle harness.ProviderBridgeLifecycle) error {
	if lifecycle == nil {
		return nil
	}
	closeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), processCleanupTimeout)
	defer cancel()
	return lifecycle.Close(closeContext)
}

func bindProviderBridgeProcess(process nativeProcess, lifecycle harness.ProviderBridgeLifecycle) error {
	pid, identity := process.ProcessDetails()
	if runtime.GOOS != "linux" {
		if err := lifecycle.BindProcess(pid, identity); err != nil {
			return fmt.Errorf("bind pi provider bridge process identity: %w", err)
		}
		return nil
	}
	peer, err := process.DuplicateLinuxV2Peer()
	if err != nil {
		return errors.Join(fmt.Errorf("%w: duplicate native Linux pi v2 TCP peer capability: %v", errors.ErrUnsupported, err), peer.Close())
	}
	if peer == nil {
		return fmt.Errorf("%w: native Linux pi process returned no v2 TCP peer capability", errors.ErrUnsupported)
	}
	if peer.PID != pid || peer.Identity != identity || peer.PIDFD == nil || peer.UserNamespace.Device == 0 || peer.UserNamespace.Inode == 0 {
		return errors.Join(fmt.Errorf("%w: native Linux pi v2 TCP peer capability does not match the launched process", errors.ErrUnsupported), peer.Close())
	}
	binder, ok := lifecycle.(linuxV2ProviderBridgeBinder)
	if !ok {
		return errors.Join(fmt.Errorf("%w: provider bridge does not support native Linux v2 TCP peer binding", errors.ErrUnsupported), peer.Close())
	}
	if err := binder.BindLinuxV2Process(peer); err != nil {
		return errors.Join(fmt.Errorf("bind pi provider bridge v2 process identity: %w", err), peer.Close())
	}
	return nil
}

// piRPCArgs preserves profile flags while preventing transport and retained
// session overrides before Open establishes a native session handle.
// A resume session path is daemon-owned and cannot be supplied by a profile.
// execution.Runner launches argv directly, never through a command shell.
func piRPCArgs(profileArgs []string, resumeState *SessionState) ([]string, error) {
	if err := ValidateRPCProfileArgs(profileArgs); err != nil {
		return nil, err
	}
	args := make([]string, 0, len(profileArgs)+4)
	args = append(args, "--mode", "rpc")
	if resumeState != nil {
		args = append(args, "--session", resumeState.SessionFile)
	}
	return append(args, profileArgs...), nil
}

// ValidateRPCProfileArgs limits profiles to Pi's audited configuration options.
// Both admission and direct adapter callers use it before their side effects.
// Option values are preserved, but cannot introduce commands or extension flags.
func ValidateRPCProfileArgs(profileArgs []string) error {
	for _, argument := range profileArgs {
		if strings.IndexByte(argument, 0) >= 0 {
			return errors.New("pi invocation argument contains NUL")
		}
	}
	for index := 0; index < len(profileArgs); index++ {
		argument := profileArgs[index]
		if argument == "--mode" || strings.HasPrefix(argument, "--mode=") {
			return errors.New("pi invocation must not override required --mode rpc transport")
		}
		switch argument {
		case "--provider", "--model", "--models", "--thinking", "--session-dir",
			"--tools", "-t", "--exclude-tools", "-xt", "--name", "-n":
			if index+1 == len(profileArgs) || strings.TrimSpace(profileArgs[index+1]) == "" ||
				strings.HasPrefix(profileArgs[index+1], "-") {
				return fmt.Errorf("pi RPC configuration option at argument %d requires a non-option value", index+1)
			}
			index++
		case "--no-tools", "-nt", "--no-builtin-tools", "-nbt", "--no-extensions", "-ne",
			"--no-skills", "-ns", "--no-prompt-templates", "-np", "--no-themes",
			"--no-context-files", "-nc", "--no-approve", "-na", "--offline", "--verbose":
		default:
			return fmt.Errorf("pi invocation argument %d is not allowed for RPC transport", index+1)
		}
	}
	return nil
}

// piResumeState validates the daemon-local handle before pi is launched. pi
// remains responsible for loading the session, and Open then binds the exact
// returned session ID and file through a correlated get_state response.
func piResumeState(resume *harness.ResumeHandle, profileArgs []string) (*SessionState, error) {
	if resume == nil {
		return nil, nil
	}
	if strings.TrimSpace(resume.LocalHandleID) == "" {
		return nil, resumeRejected(errors.New("local handle ID is missing"))
	}
	if strings.TrimSpace(resume.NativeSessionID) == "" {
		return nil, resumeRejected(errors.New("native session ID is missing"))
	}
	if strings.TrimSpace(resume.NativeSessionFilename) == "" {
		return nil, resumeRejected(errors.New("native session filename is missing"))
	}
	if !filepath.IsAbs(resume.NativeSessionFilename) {
		return nil, resumeRejected(errors.New("native session filename must be absolute"))
	}
	if strings.IndexByte(resume.NativeSessionFilename, 0) >= 0 {
		return nil, resumeRejected(errors.New("native session filename contains NUL"))
	}
	info, err := os.Stat(resume.NativeSessionFilename)
	if err != nil {
		return nil, resumeRejected(fmt.Errorf("native session file is unavailable: %w", err))
	}
	if !info.Mode().IsRegular() {
		return nil, resumeRejected(errors.New("native session filename is not a regular file"))
	}
	if strings.TrimSpace(resume.WorkspaceFingerprint) == "" {
		return nil, resumeRejected(errors.New("workspace fingerprint is missing"))
	}
	if resume.NativeVersion != TestedVersion {
		return nil, resumeRejected(fmt.Errorf("native version %q is not compatible with pi %s transport", resume.NativeVersion, TestedVersion))
	}
	if err := validatePiResumeSessionDirectory(resume.NativeSessionFilename, profileArgs); err != nil {
		return nil, resumeRejected(err)
	}
	return &SessionState{SessionID: resume.NativeSessionID, SessionFile: resume.NativeSessionFilename}, nil
}

// validatePiResumeSessionDirectory checks, at this instant, that a retained
// native file and its configured session directory resolve to a contained
// path. It is not a durable binding: Pi 1.5.2 accepts only a path, re-resolves
// it, and later reopens it for append, so a writer with access to the session
// directory can replace the leaf, an ancestor, or the content after this
// check. Pi exposes no fd/import API that would close that window. An
// unconfigured profile preserves Pi's native default directory behavior.
func validatePiResumeSessionDirectory(filename string, profileArgs []string) error {
	sessionDirectory, configured, err := piProfileSessionDirectory(profileArgs)
	if err != nil {
		return err
	}
	if !configured {
		return nil
	}
	if !filepath.IsAbs(sessionDirectory) {
		return errors.New("pi session directory must be absolute")
	}
	resolvedDirectory, err := filepath.EvalSymlinks(sessionDirectory)
	if err != nil {
		return fmt.Errorf("resolve pi session directory: %w", err)
	}
	directoryInfo, err := os.Stat(resolvedDirectory)
	if err != nil {
		return fmt.Errorf("stat pi session directory: %w", err)
	}
	if !directoryInfo.IsDir() {
		return errors.New("pi session directory is not a directory")
	}
	resolvedFile, err := filepath.EvalSymlinks(filename)
	if err != nil {
		return fmt.Errorf("resolve retained pi session file: %w", err)
	}
	relative, err := filepath.Rel(resolvedDirectory, resolvedFile)
	if err != nil {
		return fmt.Errorf("compare retained pi session directory: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return errors.New("retained pi session file is outside the configured session directory")
	}
	return nil
}

func piProfileSessionDirectory(profileArgs []string) (string, bool, error) {
	sessionDirectory := ""
	configured := false
	for index := 0; index < len(profileArgs); index++ {
		if profileArgs[index] != "--session-dir" {
			continue
		}
		if index+1 >= len(profileArgs) || strings.TrimSpace(profileArgs[index+1]) == "" ||
			strings.HasPrefix(profileArgs[index+1], "-") {
			return "", false, errors.New("pi --session-dir requires a non-option value")
		}
		if configured {
			return "", false, errors.New("pi --session-dir must be configured at most once")
		}
		sessionDirectory = profileArgs[index+1]
		configured = true
		index++
	}
	return sessionDirectory, configured, nil
}

// Only the witness decoder observes tool metadata. Pi 1.5.2 emits start
// before tool lookup/validation and includes durationMs only after execution.
func (diagnostic *providerBridgeDiagnostics) decodeProviderBridgeRecord(sequence uint64, line []byte) Record {
	record := decodeRecord(sequence, line)
	if record.Event == nil {
		return record
	}
	switch record.Event.Type {
	case EventExtensionError:
		diagnostic.log("adapter_native_extension_error")
	case EventToolExecutionStart, EventToolExecutionEnd:
		var tool struct {
			Name     string         `json:"toolName"`
			IsError  bool           `json:"isError"`
			Duration piFieldPresent `json:"durationMs"`
		}
		if json.Unmarshal(record.Raw, &tool) != nil || tool.Name != "symmetry_resource_sync" {
			return record
		}
		if record.Event.Type == EventToolExecutionStart {
			diagnostic.log("adapter_sync_tool_attempted")
		} else if tool.IsError && !bool(tool.Duration) {
			diagnostic.log("adapter_sync_tool_refused_before_execution")
		}
	}
	return record
}

type piFieldPresent bool

func (present *piFieldPresent) UnmarshalJSON([]byte) error {
	*present = true
	return nil
}

// The execution sink receives arbitrary chunks. Match only complete markers
// and the pinned loader's error prefix for the exact generated extension.
type providerBridgeStderr struct {
	diagnostic   *providerBridgeDiagnostics
	loaderPrefix []byte
	line         []byte
	used         int
	discarded    bool
}

const piLoaderErrorColor = "\x1b[31m"

func newProviderBridgeStderr(diagnostic *providerBridgeDiagnostics, extensionPath string) *providerBridgeStderr {
	prefix := []byte(`Error: Failed to load extension "` + extensionPath + `": `)
	return &providerBridgeStderr{
		diagnostic: diagnostic, loaderPrefix: prefix,
		line: make([]byte, max(96, len(piLoaderErrorColor)+len(prefix))),
	}
}

func (stderr *providerBridgeStderr) observe(chunk []byte) {
	for len(chunk) != 0 {
		part, rest, complete := bytes.Cut(chunk, []byte("\n"))
		n := copy(stderr.line[stderr.used:], part)
		stderr.used += n
		if n < len(part) {
			stderr.discarded = true
		}
		if complete {
			stderr.flush()
			stderr.discarded, stderr.used = false, 0
		}
		chunk = rest
	}
}

func (stderr *providerBridgeStderr) flush() {
	line := stderr.line[:stderr.used]
	if bytes.HasPrefix(bytes.TrimPrefix(line, []byte(piLoaderErrorColor)), stderr.loaderPrefix) {
		stderr.diagnostic.log("adapter_native_extension_load_failed")
		return
	}
	const prefix = "symmetry-pi-bridge "
	if stderr.discarded || !bytes.HasPrefix(line, []byte(prefix)) {
		return
	}
	step := line[len(prefix):]
	switch string(step) {
	case "extension_initializing", "extension_config_valid", "extension_sync_not_granted", "extension_sync_registered",
		"extension_tool_entered", "extension_fetch_started", "extension_fetch_failed", "extension_http_accepted", "extension_http_rejected":
		stderr.diagnostic.log(string(step))
	}
}
