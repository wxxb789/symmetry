// Command symmetry-solo is the PID 1 supervisor of the symmetry-solo image: it owns the bundled
// PostgreSQL 18 cluster, runs the release migrations once, and stops children in dependency order.
package main

import (
	"errors"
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
	// No timestamp flags: the container log driver already stamps every line, and the stable
	// "solo: <event>" prefix keeps shutdown and crash sentinels greppable.
	logger = log.New(os.Stderr, "solo: ", 0)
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

func run() (code int) {
	cfg, err := loadConfig(envMap(os.Environ()))
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	if err := ensureLayout(cfg); err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	if err := removeStaleClusterStages(filepath.Dir(cfg.PGDataDir), pgMajor); err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	password, err := ensurePassword(filepath.Join(cfg.VolumeRoot, passwordName))
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	if clusterExists(cfg.PGDataDir) {
		logger.Printf("reusing PostgreSQL %s data directory %s", pgMajor, cfg.PGDataDir)
	} else {
		logger.Printf("initializing PostgreSQL %s data directory %s", pgMajor, cfg.PGDataDir)
		if err := initCluster(cfg, password); err != nil {
			logger.Printf("fatal: %v", err)
			return 1
		}
	}

	// Every return path below unwinds through this cleanup: stop the managed children in
	// dependency order, drain reparented orphans, and report an unclean stop as a failed exit.
	children := &processSet{}
	defer func() {
		if children.shutdown() != 0 {
			code = 1
		}
		if code == 0 {
			logger.Printf("shutdown complete")
		}
	}()

	select {
	case sig := <-signals:
		logger.Printf("received %s before PostgreSQL start; exiting", sig)
		return 0
	default:
	}

	postgres, err := startPostgres(cfg)
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	children.postgres = postgres
	if err := waitForPostgres(postgres, signals, readyTimeout); err != nil {
		if errors.Is(err, errShutdownRequested) {
			logger.Printf("%v; stopping PostgreSQL", err)
			return 0
		}
		logger.Printf("fatal: %v", err)
		return 1
	}
	if err := ensureDatabase(cfg); err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	logger.Printf("PostgreSQL %s ready on 127.0.0.1:%s (socket %s)", pgMajor, pgPort, cfg.SocketDir)

	env := childEnvironment(os.Environ(), databaseURL(password))
	migration, err := startMigration(env)
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	children.migration = migration
	select {
	case <-migration.exited:
		if err := <-migration.done; err != nil {
			logger.Printf("fatal: Release.migrate() failed (%v)", err)
			return 1
		}
		children.migration = nil
		logger.Printf("database migrations complete")
	case sig := <-signals:
		logger.Printf("received %s during migrations; stopping migrations then PostgreSQL", sig)
		return 0
	}
	select {
	case sig := <-signals:
		logger.Printf("received %s before control start; stopping PostgreSQL", sig)
		return 0
	default:
	}

	control, err := startControl(env)
	if err != nil {
		logger.Printf("fatal: %v", err)
		return 1
	}
	children.control = control
	logger.Printf("symmetry_control started on port %s", cfg.Port)

	stopReaper := startOrphanReaper(postgres.cmd.Process.Pid, control.cmd.Process.Pid)
	defer stopReaper()

	select {
	case <-control.exited:
		logger.Printf("symmetry_control exited (%v); stopping PostgreSQL", <-control.done)
		return 1
	case <-postgres.exited:
		logger.Printf("PostgreSQL exited (%v); stopping symmetry_control", <-postgres.done)
		return 1
	case sig := <-signals:
		logger.Printf("received %s; stopping symmetry_control then PostgreSQL", sig)
		return 0
	}
}

// processSet owns the managed children and stops them in dependency order. A child that ignored its
// stop signal and had to be killed marks the container exit non-zero.
type processSet struct {
	migration *child
	control   *child
	postgres  *child
	forced    bool
}

func (p *processSet) shutdown() int {
	p.stop(p.migration, syscall.SIGTERM, ctlStopTimeout)
	p.stop(p.control, syscall.SIGTERM, ctlStopTimeout)
	p.stop(p.postgres, syscall.SIGINT, pgStopTimeout)
	reapOrphans(reapTimeout)
	if p.forced {
		return 1
	}
	return 0
}

func (p *processSet) stop(c *child, signal os.Signal, timeout time.Duration) {
	if c == nil {
		return
	}
	if err := stop(c, signal, timeout); err != nil {
		logger.Printf("warning: %v", err)
		p.forced = true
	}
}
