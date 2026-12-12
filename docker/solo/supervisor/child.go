package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

type child struct {
	name   string
	cmd    *exec.Cmd
	done   chan error
	exited chan struct{}
}

func startChild(name, binary string, args, env []string) (*child, error) {
	cmd := exec.Command(binary, args...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	started := &child{name: name, cmd: cmd, done: make(chan error, 1), exited: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		started.done <- err
		close(started.exited)
	}()
	return started, nil
}

// stop signals a managed process and waits for it, escalating to SIGKILL after timeout.
func stop(c *child, signal os.Signal, timeout time.Duration) error {
	select {
	case <-c.exited:
		return nil
	default:
	}
	if err := c.cmd.Process.Signal(signal); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("signal %s: %w", c.name, err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.exited:
		return nil
	case <-timer.C:
		if err := c.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill %s: %w", c.name, err)
		}
		<-c.exited
		return fmt.Errorf("%s did not exit within %s", c.name, timeout)
	}
}

func stopQuietly(c *child, signal os.Signal, timeout time.Duration) {
	if err := stop(c, signal, timeout); err != nil {
		logger.Printf("warning: %v", err)
	}
}
