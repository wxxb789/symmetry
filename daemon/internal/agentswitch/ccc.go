package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// ErrCCCMissing reports that the packaged local ccc binary is unavailable.
var ErrCCCMissing = errors.New("local ccc binary is unavailable")

// EvidencedTargets are the ccc-supported target harnesses.
var EvidencedTargets = map[string]bool{
	"codex":    true,
	"claude":   true,
	"pi":       true,
	"omp":      true,
	"opencode": true,
	"dsh":      true,
}

// Source identifies the prior session handed to ccc.
type Source struct {
	Provider string
	ID       string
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

// Run executes the command in dir and returns stdout.
func (ExecRunner) Run(ctx context.Context, dir, name string, args []string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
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
	Runner  CommandRunner
	Binary  string
	Timeout time.Duration
}

// NewClient builds a ccc client from PATH.
func NewClient() *Client {
	return &Client{Runner: ExecRunner{}, Binary: "ccc", Timeout: 2 * time.Minute}
}

// Available reports whether the local binary resolves and the target is evidenced.
func (c *Client) Available(target string) bool {
	if !EvidencedTargets[target] {
		return false
	}
	_, err := c.Runner.LookPath(c.Binary)
	return err == nil
}

// Continue converts one source session into the switch staging home.
func (c *Client) Continue(ctx context.Context, dir string, source Source, target, stagingDir string) (Conversion, error) {
	if !EvidencedTargets[target] {
		return Conversion{}, fmt.Errorf("target %q is not an evidenced ccc target", target)
	}
	if source.Provider == "" || source.ID == "" {
		return Conversion{}, errors.New("ccc source provider and session id are required")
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

	args := []string{
		"continue",
		source.Provider + ":" + source.ID,
		"--to", target,
		"--target-home", stagingDir,
		"--verify", "load",
		"--json",
	}

	output, err := c.Runner.Run(runCtx, dir, c.Binary, args)
	if err != nil {
		return Conversion{}, err
	}

	var wire struct {
		Converted           *bool   `json:"converted"`
		Installed           *bool   `json:"installed"`
		Loaded              *bool   `json:"loaded"`
		SeededTargetSession string  `json:"seeded_target_session_id"`
		Losses              *Losses `json:"losses"`
	}
	if err := json.Unmarshal(output, &wire); err != nil {
		return Conversion{}, fmt.Errorf("decode ccc json: %w", err)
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
