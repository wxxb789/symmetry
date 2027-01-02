package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

// ErrCCCMissing reports that the packaged local ccc binary is unavailable.
var ErrCCCMissing = errors.New("local ccc binary is unavailable")

// ErrNoTransferableConversation reports that ccc could not transfer the source conversation
// and the caller should fall back cleanly to Constructed Context (P2-05).
var ErrNoTransferableConversation = errors.New("no_transferable_conversation")

// evidencedCCC reports whether a canonical harness kind publishes a verified
// ccc target (and therefore may act as a ccc source or destination).
func evidencedCCC(kind string) bool {
	_, evidenced := cccTarget(kind)
	return evidenced
}

// cccTarget is the provider token the adapter of kind documents for ccc.
func cccTarget(kind string) (string, bool) {
	adapter, ok := registry.Default().Adapter(harness.Kind(strings.TrimSpace(kind)))
	if !ok {
		return "", false
	}
	target := adapter.Describe().CccName
	return target, target != ""
}

// supportsCCC reports whether an explicit `(source_provider, target_harness)`
// conversion direction is evidenced independently of binary PATH lookup (P2-05).
func supportsCCC(source, target string) bool {
	return evidencedCCC(source) && evidencedCCC(target)
}

// Source identifies the prior session handed to ccc.
type Source struct {
	Provider string
	ID       string
	Offset   int64
}

// cccProviderName translates a canonical HarnessKind into the provider token the
// external `ccc` binary documents on its command line.
func cccProviderName(kind string) string {
	if target, evidenced := cccTarget(kind); evidenced {
		return target
	}
	return kind
}

// Losses are honest itemized conversion losses.
type Losses struct {
	EncryptedThinkingStripped int `json:"encrypted_thinking_stripped"`
	RoleFlattened             int `json:"role_flattened"`
	AbortedPartialTool        int `json:"aborted_partial_tool"`
	TruncatedToolOutput       int `json:"truncated_tool_output"`
	FallbackConstructed       int `json:"fallback_constructed_context"`
}

// Conversion is one verified ccc result.
type Conversion struct {
	Converted           bool
	Installed           bool
	Loaded              bool
	SeededTargetSession string
	Losses              Losses
}

// CommandRunner executes ccc without shell interpolation.
type CommandRunner interface {
	LookPath(name string) (string, error)
	Run(ctx context.Context, dir, name string, args []string) ([]byte, error)
}

// ExecRunner runs the real local binary.
type ExecRunner struct{}

// LookPath resolves the executable from PATH.
func (ExecRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

// Run executes the command in dir and returns stdout. ccc loads the target CLI
// in the worktree, so it gets no VCS publication credentials.
func (ExecRunner) Run(ctx context.Context, dir, name string, args []string) ([]byte, error) {
	env, err := supervise.BuildEnv(os.Environ(), supervise.EnvPolicy{})
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	command.Env = env
	output, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return output, fmt.Errorf("ccc exited with status %d: %s", exitErr.ExitCode(), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return output, err
	}
	return output, nil
}

// Client invokes `ccc continue ... --verify load --json`.
type Client struct {
	Runner       CommandRunner
	Binary       string
	TargetBinary string
	Timeout      time.Duration
}

// NewClient builds a ccc client from PATH.
func NewClient() *Client {
	return &Client{Runner: ExecRunner{}, Binary: "ccc", Timeout: 2 * time.Minute}
}

// Available reports whether the local binary resolves and the target is evidenced.
func (c *Client) Available(target string) bool {
	if !evidencedCCC(target) {
		return false
	}
	_, err := c.Runner.LookPath(c.Binary)
	return err == nil
}

// SupportsPair reports whether the explicit `(sourceProvider, target)` pair is
// supported independently of binary PATH lookup (P2-05).
func (c *Client) SupportsPair(sourceProvider, target string) bool {
	return supportsCCC(sourceProvider, target)
}

// SupportsDirection reports whether the specific `(sourceProvider, target)` conversion
// pair is evidenced and `ccc` is available locally (P2-05).
func (c *Client) SupportsDirection(sourceProvider, target string) bool {
	return c.SupportsPair(sourceProvider, target) && c.Available(target)
}

// Continue converts one source session into the switch staging home.
func (c *Client) Continue(ctx context.Context, dir string, source Source, target, stagingDir string) (Conversion, error) {
	if !evidencedCCC(target) {
		return Conversion{}, fmt.Errorf("target %q is not an evidenced ccc target", target)
	}
	if !c.SupportsPair(source.Provider, target) {
		return Conversion{}, fmt.Errorf("%w: unsupported conversion pair (%q -> %q)", ErrNoTransferableConversation, source.Provider, target)
	}
	if source.Provider == "" || source.ID == "" {
		return Conversion{}, fmt.Errorf("%w: ccc source provider and session id are required", ErrNoTransferableConversation)
	}
	if _, err := c.Runner.LookPath(c.Binary); err != nil {
		return Conversion{}, ErrCCCMissing
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	provider := cccProviderName(source.Provider)
	args := []string{
		"continue",
		provider + ":" + source.ID,
		"--to", cccProviderName(target),
		"--target-home", stagingDir,
	}
	if strings.TrimSpace(c.TargetBinary) != "" {
		args = append(args, "--target-binary", strings.TrimSpace(c.TargetBinary))
	}
	args = append(args,
		"--verify", "load",
		"--json",
	)

	output, runErr := c.Runner.Run(runCtx, dir, c.Binary, args)
	conversion, decodeErr := decodeCCCReport(output)
	if errors.Is(decodeErr, ErrNoTransferableConversation) {
		return Conversion{}, ErrNoTransferableConversation
	}
	// Load/installation failures can emit a report before exiting. Keep the
	// partial result, but never allow a process error to publish a seed.
	if runErr != nil {
		return conversion, runErr
	}
	return conversion, decodeErr
}

func decodeCCCReport(output []byte) (Conversion, error) {
	type stage struct {
		State string `json:"state"`
	}
	var wire struct {
		State        string `json:"state"`
		Conversion   *stage `json:"conversion"`
		Installation *stage `json:"installation"`
		Verification *struct {
			Load stage `json:"load"`
		} `json:"verification"`
		TargetSession *struct {
			ID string `json:"session_id"`
		} `json:"target_session"`

		// Keep supporting deployments whose executable override emits
		// Symmetry's original flat response.
		Converted           *bool   `json:"converted"`
		Installed           *bool   `json:"installed"`
		Loaded              *bool   `json:"loaded"`
		SeededTargetSession string  `json:"seeded_target_session_id"`
		Error               string  `json:"error"`
		Losses              *Losses `json:"losses"`
	}
	if err := json.Unmarshal(output, &wire); err != nil {
		return Conversion{}, fmt.Errorf("decode ccc json: %w", err)
	}
	if wire.State == "no-transferable-conversation" || wire.Error == "no_transferable_conversation" {
		return Conversion{}, ErrNoTransferableConversation
	}
	if wire.Conversion != nil || wire.Installation != nil || wire.Verification != nil || wire.TargetSession != nil {
		var result Conversion
		if wire.Conversion != nil {
			result.Converted = wire.Conversion.State == "converted"
		}
		if wire.Installation != nil {
			result.Installed = wire.Installation.State == "installed"
		}
		if wire.Verification != nil {
			result.Loaded = wire.Verification.Load.State == "verified"
		}
		if wire.TargetSession != nil {
			result.SeededTargetSession = wire.TargetSession.ID
		}
		// Upstream loss categories do not have a one-to-one mapping to the
		// fixed Symmetry receipt counters. Do not relabel them.
		if strings.TrimSpace(result.SeededTargetSession) == "" {
			result.SeededTargetSession = ""
			return result, errors.New("ccc json is missing target_session.session_id")
		}
		return result, nil
	}

	if wire.Converted == nil || wire.Installed == nil || wire.Loaded == nil {
		return Conversion{}, errors.New("ccc json is missing converted/installed/loaded")
	}
	if strings.TrimSpace(wire.SeededTargetSession) == "" {
		return Conversion{}, errors.New("ccc json is missing seeded_target_session_id")
	}
	conversion := Conversion{
		Converted:           *wire.Converted,
		Installed:           *wire.Installed,
		Loaded:              *wire.Loaded,
		SeededTargetSession: wire.SeededTargetSession,
	}
	if wire.Losses != nil {
		conversion.Losses = *wire.Losses
	}
	return conversion, nil
}
