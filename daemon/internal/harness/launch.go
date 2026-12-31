package harness

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// accessReadOnly is the access mode that requires an enforced read-only launch.
const accessReadOnly = "readonly"

// LaunchRequest is one caller-supplied turn command before it may run.
type LaunchRequest struct {
	Argv       []string
	AccessMode string
	// LiveWorktreeDir is the writer checkout a read-only turn must not reach.
	LiveWorktreeDir string
}

// Launch is the executable plan for one turn command. Every refusal that does
// not depend on the seed bytes has already happened when a Launch exists, so a
// caller may commit the turn start before binding the seed.
type Launch struct {
	// Executable is the trusted PATH binary, or the caller's argv[0] otherwise.
	Executable string
	// Trusted reports that Executable is the adapter's binary resolved from PATH.
	Trusted bool
	// SeedBound reports that ChildArgs carries the seed to a trusted CLI, so the
	// caller does not deliver it over stdin.
	SeedBound bool
	SteerMode SteerMode

	adapter    Adapter
	accessMode string
	args       []string
}

// PlanLaunch plans request for the adapter owning argv[0]; registry.Plan
// resolves that adapter. A nil adapter yields an unverified pass-through, which
// a read-only turn refuses.
//
// Trust is never claimed on a PATH miss or a basename match alone. A bare name
// that does not resolve fails; an explicit path that is not the PATH binary
// still binds the seed but stays untrusted.
func PlanLaunch(adapter Adapter, request LaunchRequest) (*Launch, error) {
	if len(request.Argv) == 0 {
		return nil, errors.New("turn requires a non-empty command")
	}
	command := request.Argv[0]
	launch := &Launch{
		Executable: command,
		SteerMode:  SteerUnsupported,
		adapter:    adapter,
		accessMode: request.AccessMode,
		args:       append([]string(nil), request.Argv[1:]...),
	}
	var resolveErr error
	if adapter != nil {
		var resolved string
		if resolved, resolveErr = trustedExecutable(adapter.Describe().Binary, command); resolveErr == nil {
			launch.Executable, launch.Trusted = resolved, true
		}
	}
	if request.AccessMode == accessReadOnly {
		if adapter == nil {
			return nil, fmt.Errorf("readonly boundary violation: refusing arbitrary unrestricted binary %q in readonly mode (requires known read-only harness adapter)", command)
		}
		if resolveErr != nil {
			return nil, fmt.Errorf("readonly boundary violation: refusing untrusted/unresolved path %q in readonly mode (%v)", command, resolveErr)
		}
		if err := rejectLivePath(request.Argv, request.LiveWorktreeDir); err != nil {
			return nil, err
		}
		if err := adapter.ValidateReadOnly(request.Argv); err != nil {
			return nil, fmt.Errorf("readonly boundary violation: %w", err)
		}
	}
	if adapter == nil {
		return launch, nil
	}
	if resolveErr != nil && isBareName(command) {
		return nil, resolveErr
	}
	// Argument conflicts and unseedable CLIs do not depend on the seed bytes.
	invocation, err := launch.invoke("", "", nil)
	if err != nil {
		return nil, err
	}
	launch.SeedBound = invocation.SeedBound && launch.Trusted
	if invocation.SteerMode != "" {
		launch.SteerMode = invocation.SteerMode
	}
	return launch, nil
}

// ChildArgs returns the child argv (without argv[0]) with the canonical seed
// bound through the CLI's own input contract.
func (launch *Launch) ChildArgs(execDir, seedFile string, seed []byte) ([]string, error) {
	if launch.adapter == nil {
		return append([]string(nil), launch.args...), nil
	}
	invocation, err := launch.invoke(execDir, seedFile, seed)
	if err != nil {
		return nil, err
	}
	return invocation.Args, nil
}

// Decode translates one native provider frame. Only a trusted launch's frames
// are decoded; false means the caller treats the frame as ordinary output.
func (launch *Launch) Decode(raw map[string]any) (StreamEvent, bool) {
	if !launch.Trusted {
		return StreamEvent{}, false
	}
	return launch.adapter.ParseStreamEvent(raw)
}

func (launch *Launch) invoke(execDir, seedFile string, seed []byte) (Invocation, error) {
	return launch.adapter.Invocation(InvocationRequest{
		AccessMode: launch.accessMode,
		ExecDir:    execDir,
		SeedFile:   seedFile,
		Seed:       seed,
		Args:       append([]string(nil), launch.args...),
	})
}

func isBareName(path string) bool {
	return filepath.Base(path) == path && !strings.ContainsAny(path, `/\`)
}

// trustedExecutable resolves command to binary as found on PATH. An explicit
// path is accepted only when it is that exact file path.
func trustedExecutable(binary, command string) (string, error) {
	found, ok := FindExecutable(binary, nil)
	if isBareName(command) {
		if ok {
			return found, nil
		}
		return "", fmt.Errorf("trusted harness executable %q not found on PATH", binary)
	}
	if ok {
		cleanCaller, callerErr := filepath.Abs(command)
		cleanFound, foundErr := filepath.Abs(found)
		if callerErr == nil && foundErr == nil && strings.EqualFold(cleanCaller, cleanFound) {
			return found, nil
		}
	}
	return "", fmt.Errorf("harness executable %q does not match trusted PATH binary %q", command, binary)
}

// rejectLivePath refuses any read-only argv that names the live checkout.
func rejectLivePath(argv []string, liveWorktreeDir string) error {
	if strings.TrimSpace(liveWorktreeDir) == "" {
		return nil
	}
	clean := filepath.Clean(liveWorktreeDir)
	native, slash := strings.ToLower(clean), strings.ToLower(filepath.ToSlash(clean))
	for _, arg := range argv {
		if strings.Contains(strings.ToLower(arg), native) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slash) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
	}
	return nil
}
