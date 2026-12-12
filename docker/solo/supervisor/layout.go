package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type layoutDir struct {
	path string
	mode os.FileMode
}

func ensureLayout(cfg config) error {
	dirs := []layoutDir{
		{cfg.VolumeRoot, 0o750},
		{filepath.Dir(cfg.PGDataDir), 0o700},
		{cfg.PGDataDir, 0o700},
		{cfg.SocketDir, 0o700},
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir.path, dir.mode); err != nil {
			return fmt.Errorf("prepare %s: %w; the persistent volume must be writable by uid 65532", dir.path, err)
		}
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return fmt.Errorf("set permissions on %s: %w; the persistent volume must be owned by uid 65532", dir.path, err)
		}
	}
	return nil
}

func ensurePassword(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		password := strings.TrimSpace(string(raw))
		if password == "" {
			return "", fmt.Errorf("%s is empty", path)
		}
		if chmodErr := os.Chmod(path, 0o600); chmodErr != nil {
			return "", fmt.Errorf("restrict %s: %w", path, chmodErr)
		}
		return password, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", fmt.Errorf("generate database password: %w", err)
	}
	password := hex.EncodeToString(secret)
	tmp, err := os.CreateTemp(filepath.Dir(path), passwordName+".tmp-")
	if err != nil {
		return "", fmt.Errorf("create temp password file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("restrict %s: %w", path, err)
	}
	if _, err := tmp.WriteString(password + "\n"); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("install %s: %w", path, err)
	}
	cleanup = false
	return password, nil
}
