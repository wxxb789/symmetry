package main

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestScrubRegistryTTLAndRunPinning(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	active := map[string]struct{}{"run-live": {}}
	registry := newScrubRegistry()
	registry.now = func() time.Time { return now }
	registry.activeRunIDs = func() (map[string]struct{}, error) { return active, nil }

	registry.Record([]string{"rotated-unpinned"}, time.Minute)
	registry.RecordForRun("run-live", []string{"pinned-live"}, time.Minute)
	registry.RecordForRun("run-stopped", []string{"pinned-stopped"}, time.Minute)
	if values := registry.ActiveValues(); len(values) != 3 {
		t.Fatalf("registered values = %v", values)
	}

	now = now.Add(2 * time.Hour)
	values := registry.ActiveValues()
	if len(values) != 1 || values[0] != "pinned-live" {
		t.Fatalf("expired values survived or live-run credential was evicted: %v", values)
	}

	delete(active, "run-live")
	if values := registry.ActiveValues(); len(values) != 0 {
		t.Fatalf("credential past TTL survived after its run stopped: %v", values)
	}

	registry.RecordForRun("run-stopped", []string{"recently-rotated"}, time.Hour)
	if values := registry.ActiveValues(); len(values) != 1 || values[0] != "recently-rotated" {
		t.Fatalf("recently rotated credential removed before its TTL: %v", values)
	}
	now = now.Add(2 * time.Hour)
	if values := registry.ActiveValues(); len(values) != 0 {
		t.Fatalf("stopped run credential survived TTL: %v", values)
	}
}

func TestScrubRegistryFailsClosedOnLivenessError(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var livenessErr error
	registry := newScrubRegistry()
	registry.now = func() time.Time { return now }
	registry.activeRunIDs = func() (map[string]struct{}, error) {
		if livenessErr != nil {
			return nil, livenessErr
		}
		return map[string]struct{}{"run-live": {}}, nil
	}
	registry.RecordForRun("run-live", []string{"pinned_secret_must_survive_db_err"}, time.Minute)
	registry.Record([]string{"expired_unpinned_secret"}, time.Minute)

	now = now.Add(2 * time.Hour)
	livenessErr = errors.New("sqlite read failure")
	values := registry.ActiveValues()
	if len(values) != 2 {
		t.Fatalf("fail-closed pruning evicted values: %v", values)
	}
}

func TestScrubRegistrySharedCredentialRetainsEveryRunReference(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	active := map[string]struct{}{"run-a": {}, "run-b": {}}
	registry := newScrubRegistry()
	registry.now = func() time.Time { return now }
	registry.activeRunIDs = func() (map[string]struct{}, error) { return active, nil }

	registry.RecordForRun("run-a", []string{"shared_team_secret_ab"}, time.Minute)
	registry.RecordForRun("run-b", []string{"shared_team_secret_ab"}, time.Minute)
	delete(active, "run-b")
	now = now.Add(2 * time.Hour)
	values := registry.ActiveValues()
	if len(values) != 1 || values[0] != "shared_team_secret_ab" {
		t.Fatalf("shared credential evicted while run-a is live: %v", values)
	}
}

func TestScrubRegistryCapKeepsActiveRunsAndNewestInactive(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	active := map[string]struct{}{"run-active": {}}
	registry := newScrubRegistry()
	registry.now = func() time.Time { return now }
	registry.activeRunIDs = func() (map[string]struct{}, error) { return active, nil }

	registry.RecordForRun("run-active", []string{"active_secret"}, 24*time.Hour)
	overflow := teamScrubRegistryMaxValues + 32
	for index := range overflow {
		now = now.Add(time.Millisecond)
		registry.Record([]string{fmt.Sprintf("inactive_secret_%05d", index)}, 24*time.Hour)
	}
	values := registry.ActiveValues()
	if len(values) > teamScrubRegistryMaxValues {
		t.Fatalf("registry kept %d values over the cap", len(values))
	}
	foundActive := false
	for _, value := range values {
		if value == "active_secret" {
			foundActive = true
		}
	}
	if !foundActive {
		t.Fatal("cap eviction dropped a live-run credential")
	}
	newest := fmt.Sprintf("inactive_secret_%05d", overflow-1)
	oldest := "inactive_secret_00000"
	hasNewest, hasOldest := false, false
	for _, value := range values {
		if value == newest {
			hasNewest = true
		}
		if value == oldest {
			hasOldest = true
		}
	}
	if !hasNewest || hasOldest {
		t.Fatalf("cap kept newest=%v oldest=%v", hasNewest, hasOldest)
	}
}

func TestScrubRegistryConcurrentUpdatesPreserveEveryCredential(t *testing.T) {
	registry := newScrubRegistry()
	const workers = 64
	var group sync.WaitGroup
	for index := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			registry.RecordForRun(fmt.Sprintf("run-%02d", index), []string{fmt.Sprintf("opaque_team_secret_worker_%02d", index)}, time.Hour)
		}()
	}
	group.Wait()
	values := registry.ActiveValues()
	if len(values) != workers {
		t.Fatalf("registry kept %d of %d concurrently registered credentials", len(values), workers)
	}
	registry.Purge()
	if values := registry.ActiveValues(); len(values) != 0 {
		t.Fatalf("purge left values: %v", values)
	}
}
