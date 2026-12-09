package main

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestVersionOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.Contains(stdout.String(), "symmetryd 2.0.0") {
		t.Fatalf("unexpected version output %q", stdout.String())
	}
}

func TestMissingSubcommandFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(nil, &stdout, &stderr); err == nil {
		t.Fatal("expected usage error")
	}
	if !strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("expected usage text, got %q", stderr.String())
	}
}

func TestStatusReportsNotEnrolled(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"status", "--state", statePath}, &stdout, &stderr); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(stdout.String(), "not enrolled") {
		t.Fatalf("unexpected status output %q", stdout.String())
	}
}

func TestMachineFingerprintMatchesContractPattern(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-Za-z0-9:_-]{8,256}$`)
	fingerprint := machineFingerprint("eng-ws", "windows", "amd64")
	if !pattern.MatchString(fingerprint) {
		t.Fatalf("fingerprint %q does not match the wire contract", fingerprint)
	}
	second := machineFingerprint("eng-ws", "windows", "amd64")
	if fingerprint != second {
		t.Fatal("fingerprint must be stable for the same machine identity")
	}
}

func TestUnknownSubcommandFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"nope"}, &stdout, &stderr); err == nil {
		t.Fatal("expected unknown subcommand error")
	}
}

func TestRecoverReportsNotEnrolled(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")

	var stdout, stderr bytes.Buffer
	err := run([]string{"recover", "--state", statePath, "--control", "http://127.0.0.1:4000"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "not enrolled") {
		t.Fatalf("expected a not-enrolled error, got %v", err)
	}
}

func TestUsageMentionsRecover(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"help"}, &stdout, &stderr); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(stdout.String(), "symmetryd recover") {
		t.Fatalf("usage must document recovery: %q", stdout.String())
	}
}
