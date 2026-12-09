package agentswitch

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// GitSnapshot is the post-stop worktree state captured before seeding.
type GitSnapshot struct {
	HEAD      string
	Dirty     int
	Porcelain string
}

// GitStatus captures HEAD and dirty state with optional locks disabled.
func GitStatus(ctx context.Context, dir string) (GitSnapshot, error) {
	head, err := runGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return GitSnapshot{}, err
	}
	status, err := runGit(ctx, dir, "status", "--porcelain=v2", "--branch")
	if err != nil {
		return GitSnapshot{}, err
	}

	dirty := 0
	for _, line := range strings.Split(status, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		dirty++
	}

	return GitSnapshot{HEAD: strings.TrimSpace(head), Dirty: dirty, Porcelain: status}, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	command.Env = append(command.Env, "GIT_OPTIONAL_LOCKS=0")

	output, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(output), nil
}
