// Command symmetry-solo is the PID 1 supervisor of the symmetry-solo image: it owns the bundled
// PostgreSQL 18 cluster, runs the release migrations once, and stops children in dependency order.
package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const (
	volumeRoot     = "/var/lib/symmetry"
	pgMajor        = "18"
	pgUser         = "symmetry"
	pgDatabase     = "symmetry_control"
	pgPort         = "5432"
	releaseBinary  = "/app/bin/symmetry_control"
	passwordName   = "pgpassword"
	readyTimeout   = 90 * time.Second
	pgStopTimeout  = 30 * time.Second
	ctlStopTimeout = 15 * time.Second
	reapTimeout    = 5 * time.Second
)

var (
	pgBinDir = filepath.Join("/usr/lib/postgresql", pgMajor, "bin")
	logger   = log.New(os.Stderr, "solo: ", log.LstdFlags|log.LUTC)
)

func main() {
	switch args := os.Args[1:]; {
	case len(args) == 0, len(args) == 1 && args[0] == "run":
		os.Exit(run())
	case len(args) == 1 && args[0] == "healthcheck":
		os.Exit(healthcheck())
	default:
		fmt.Fprintln(os.Stderr, "usage: symmetry-solo [run|healthcheck]")
		os.Exit(2)
	}
}

func run() int {
	cfg, err := loadConfig(envMap(os.Environ()))
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	if err := ensureLayout(cfg); err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	password, err := ensurePassword(filepath.Join(cfg.VolumeRoot, passwordName))
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	if err := prepareCluster(cfg, password); err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}

	postgres, err := startPostgres(cfg)
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	if err := waitForPostgres(readyTimeout); err != nil {
		logger.Printf("fatal: %v", err)
		stopQuietly(postgres, syscall.SIGINT, pgStopTimeout)
		return 1
	}
	if err := ensureDatabase(cfg); err != nil {
		logger.Printf("fatal: %v", err)
		stopQuietly(postgres, syscall.SIGINT, pgStopTimeout)
		return 1
	}
	logger.Printf("PostgreSQL %s ready on 127.0.0.1:%s (socket %s)", pgMajor, pgPort, cfg.SocketDir)

	env := childEnvironment(os.Environ(), databaseURL(password))
	if err := migrate(env); err != nil {
		logger.Printf("fatal: %v", err)
		stopQuietly(postgres, syscall.SIGINT, pgStopTimeout)
		return 1
	}
	control, err := startControl(env)
	if err != nil {
		logger.Printf("fatal: %v", err)
		stopQuietly(postgres, syscall.SIGINT, pgStopTimeout)
		return 1
	}
	logger.Printf("symmetry_control started on port %s", cfg.Port)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	code := supervise(control, postgres, signals)
	reapOrphans(reapTimeout)
	return code
}

func prepareCluster(cfg config, password string) error {
	if clusterExists(cfg.PGDataDir) {
		logger.Printf("reusing PostgreSQL %s data directory %s", pgMajor, cfg.PGDataDir)
		return nil
	}
	logger.Printf("initializing PostgreSQL %s data directory %s", pgMajor, cfg.PGDataDir)
	return initCluster(cfg, password)
}

// supervise returns only when a managed child died or the container was asked to stop.
func supervise(control, postgres *child, signals <-chan os.Signal) int {
	select {
	case <-control.exited:
		logger.Printf("symmetry_control exited (%v); stopping PostgreSQL", <-control.done)
		stopQuietly(postgres, syscall.SIGINT, pgStopTimeout)
		return 1
	case <-postgres.exited:
		logger.Printf("PostgreSQL exited (%v); stopping symmetry_control", <-postgres.done)
		stopQuietly(control, syscall.SIGTERM, ctlStopTimeout)
		return 1
	case sig := <-signals:
		logger.Printf("received %s; stopping symmetry_control then PostgreSQL", sig)
		if err := stop(control, syscall.SIGTERM, ctlStopTimeout); err != nil {
			logger.Printf("warning: %v", err)
		}
		if err := stop(postgres, syscall.SIGINT, pgStopTimeout); err != nil {
			logger.Printf("warning: %v", err)
		}
		logger.Printf("shutdown complete")
		return 0
	}
}
