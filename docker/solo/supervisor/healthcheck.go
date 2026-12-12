package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const healthTimeout = 3 * time.Second

// healthcheck is the container HEALTHCHECK: PostgreSQL 18 must accept connections and the control
// release must answer /healthz with status ok.
func healthcheck() int {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "4000"
	}
	if _, err := parsePort(port); err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	if err := postgresReady(); err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	body, err := fetchHealthz(port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	if err := verifyHealthz(body); err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		return 1
	}
	return 0
}

func postgresReady() error {
	cmd := exec.Command(
		filepath.Join(pgBinDir, "pg_isready"),
		"-h", "127.0.0.1",
		"-p", pgPort,
		"-U", pgUser,
		"-d", pgDatabase,
		"-q",
	)
	cmd.Env = strippedDatabaseEnvironment(os.Environ())
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("PostgreSQL %s is not ready: %s", pgMajor, strings.TrimSpace(string(output)))
	}
	return nil
}

func fetchHealthz(port string) ([]byte, error) {
	client := &http.Client{Timeout: healthTimeout}
	response, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return nil, fmt.Errorf("control /healthz: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("control /healthz: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("control /healthz answered %d", response.StatusCode)
	}
	return body, nil
}

func verifyHealthz(body []byte) error {
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("control /healthz returned invalid JSON: %w", err)
	}
	if payload.Status != "ok" {
		return fmt.Errorf("control /healthz reported status %q, want \"ok\"", payload.Status)
	}
	return nil
}
