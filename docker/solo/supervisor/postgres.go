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

// removeStaleClusterStages deletes staging directories left behind when a boot was interrupted
// while initdb was running. initdb never writes into the live data directory, so anything with the
// staging prefix is incomplete by construction and safe to discard.
func removeStaleClusterStages(parent, major string) error {
	matches, err := filepath.Glob(filepath.Join(parent, major+".init-*"))
	if err != nil {
		return fmt.Errorf("scan %s for interrupted initdb directories: %w", parent, err)
	}
	for _, match := range matches {
		if err := os.RemoveAll(match); err != nil {
			return fmt.Errorf("remove interrupted initdb directory %s: %w", match, err)
		}
	}
	return nil
}

// initCluster creates the cluster in a staging directory next to the data directory and renames it
// into place only after initdb exits successfully. initdb writes PG_VERSION before the bootstrap
// database is complete, so a direct write would let a SIGKILL mid-initdb leave a cluster that later
// boots mistake for initialized and refuse to repair.
func initCluster(cfg config, password string) error {
	staging, err := os.MkdirTemp(filepath.Dir(cfg.PGDataDir), pgMajor+".init-")
	if err != nil {
		return fmt.Errorf("create initdb staging directory: %w", err)
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(staging)
		}
	}()
	passwordPath, err := writeInitdbPassword(cfg.SocketDir, password)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(passwordPath) }()
	if err := runToCompletion("initdb", pgBinary("initdb"), []string{
		"-D", staging,
		"--username=" + pgUser,
		"--pwfile=" + passwordPath,
		"--auth-local=trust",
		"--auth-host=scram-sha-256",
		"--encoding=UTF8",
		"--locale=C.UTF-8",
	}, strippedDatabaseEnvironment(os.Environ())); err != nil {
		return err
	}
	if err := commitCluster(staging, cfg.PGDataDir); err != nil {
		return err
	}
	installed = true
	return nil
}

// commitCluster atomically installs a fully initialized staging cluster, refusing to replace a
// cluster whose PG_VERSION already exists.
func commitCluster(staging, dataDir string) error {
	if clusterExists(dataDir) {
		return fmt.Errorf("refusing to replace initialized PostgreSQL cluster at %s", dataDir)
	}
	if err := os.RemoveAll(dataDir); err != nil {
		return fmt.Errorf("clear %s before installing the initialized cluster: %w", dataDir, err)
	}
	if err := os.Rename(staging, dataDir); err != nil {
		return fmt.Errorf("install initialized cluster at %s: %w", dataDir, err)
	}
	return nil
}

// writeInitdbPassword creates a 0600 password file inside the private runtime directory and returns
// its path; the caller removes it after initdb exits.
func writeInitdbPassword(dir, password string) (string, error) {
	file, err := os.CreateTemp(dir, "initdb-password-")
	if err != nil {
		return "", fmt.Errorf("create initdb password file: %w", err)
	}
	path := file.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(path)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("restrict initdb password file: %w", err)
	}
	if _, err := file.WriteString(password + "\n"); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("write initdb password file: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close initdb password file: %w", err)
	}
	keep = true
	return path, nil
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
