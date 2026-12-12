package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func pgBinary(name string) string { return filepath.Join(pgBinDir, name) }

func clusterExists(dataDir string) bool {
	_, err := os.Stat(filepath.Join(dataDir, "PG_VERSION"))
	return err == nil
}

// cleanIncompleteInit removes partial initdb artifacts when PG_VERSION was never written,
// so a container restarted after an interrupted first boot can initialize cleanly.
func cleanIncompleteInit(dataDir string) error {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dataDir, err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dataDir, entry.Name())); err != nil {
			return fmt.Errorf("clean incomplete data directory %s: %w", dataDir, err)
		}
	}
	return nil
}

// initCluster creates the cluster with trust on the container-local Unix socket and SCRAM over
// loopback TCP, so the control release never needs an operator-supplied database password.
func initCluster(cfg config, password string) error {
	if err := cleanIncompleteInit(cfg.PGDataDir); err != nil {
		return err
	}
	pwfile, err := os.CreateTemp(cfg.SocketDir, "initdb-password-")
	if err != nil {
		return fmt.Errorf("create initdb password file: %w", err)
	}
	path := pwfile.Name()
	defer os.Remove(path)
	if _, err := pwfile.WriteString(password + "\n"); err != nil {
		pwfile.Close()
		return fmt.Errorf("write initdb password file: %w", err)
	}
	if err := pwfile.Close(); err != nil {
		return fmt.Errorf("close initdb password file: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("restrict initdb password file: %w", err)
	}
	return runToCompletion("initdb", pgBinary("initdb"), []string{
		"-D", cfg.PGDataDir,
		"--username=" + pgUser,
		"--pwfile=" + path,
		"--auth-local=trust",
		"--auth-host=scram-sha-256",
		"--encoding=UTF8",
		"--locale=C.UTF-8",
	}, strippedDatabaseEnvironment(os.Environ()))
}

func startPostgres(cfg config) (*child, error) {
	return startChild("postgres", pgBinary("postgres"), []string{
		"-D", cfg.PGDataDir,
		"-c", "listen_addresses=127.0.0.1",
		"-c", "port=" + pgPort,
		"-c", "unix_socket_directories=" + cfg.SocketDir,
	}, strippedDatabaseEnvironment(os.Environ()))
}

var errShutdownRequested = errors.New("shutdown requested")

func waitForPostgres(pg *child, signals <-chan os.Signal, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		select {
		case <-pg.exited:
			return fmt.Errorf("PostgreSQL %s exited during startup (%v)", pgMajor, <-pg.done)
		case sig := <-signals:
			return fmt.Errorf("%w (%s while waiting for PostgreSQL %s)", errShutdownRequested, sig, pgMajor)
		default:
		}
		cmd := exec.Command(pgBinary("pg_isready"), "-h", "127.0.0.1", "-p", pgPort, "-q")
		cmd.Env = strippedDatabaseEnvironment(os.Environ())
		output, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		last = strings.TrimSpace(string(output))
		select {
		case <-pg.exited:
			return fmt.Errorf("PostgreSQL %s exited during startup (%v)", pgMajor, <-pg.done)
		case sig := <-signals:
			return fmt.Errorf("%w (%s while waiting for PostgreSQL %s)", errShutdownRequested, sig, pgMajor)
		case <-time.After(500 * time.Millisecond):
		}
	}
	if last == "" {
		return fmt.Errorf("PostgreSQL %s did not accept connections within %s", pgMajor, timeout)
	}
	return fmt.Errorf("PostgreSQL %s did not accept connections within %s: %s", pgMajor, timeout, last)
}

func ensureDatabase(cfg config) error {
	exists, err := psqlOutput(cfg, "postgres", "SELECT 1 FROM pg_database WHERE datname = '"+pgDatabase+"'")
	if err != nil {
		return err
	}
	if strings.TrimSpace(exists) == "1" {
		return nil
	}
	logger.Printf("creating database %s", pgDatabase)
	_, err = psqlOutput(cfg, "postgres", "CREATE DATABASE "+pgDatabase)
	return err
}

func psqlOutput(cfg config, database, sql string) (string, error) {
	cmd := exec.Command(
		pgBinary("psql"),
		"-h", cfg.SocketDir,
		"-p", pgPort,
		"-U", pgUser,
		"-d", database,
		"-v", "ON_ERROR_STOP=1",
		"-tAc", sql,
	)
	cmd.Env = strippedDatabaseEnvironment(os.Environ())
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("psql %q: %w%s", sql, err, exitStderr(err))
	}
	return string(output), nil
}

func exitStderr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return ": " + strings.TrimSpace(string(exit.Stderr))
	}
	return ""
}

func databaseURL(password string) string {
	dsn := url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(pgUser, password),
		Host:     "127.0.0.1:" + pgPort,
		Path:     "/" + pgDatabase,
		RawQuery: "sslmode=disable",
	}
	return dsn.String()
}

func childEnvironment(environ []string, databaseURL string) []string {
	env := strippedDatabaseEnvironment(environ)
	return append(env, "DATABASE_URL="+databaseURL)
}

func strippedDatabaseEnvironment(environ []string) []string {
	env := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		name, _, found := strings.Cut(entry, "=")
		if found && isManagedDatabaseSetting(name) {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func isManagedDatabaseSetting(name string) bool {
	for _, setting := range databaseSettings {
		if name == setting {
			return true
		}
	}
	return false
}

func runToCompletion(name, binary string, args, env []string) error {
	cmd := exec.Command(binary, args...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
