package main

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// clockedRegistry has a manual clock and a mutable set of live runs.
func clockedRegistry(active map[string]struct{}, lookupErr *error) (*scrubRegistry, *time.Time) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	registry := newScrubRegistry()
	registry.now = func() time.Time { return now }
	registry.bindActiveRunIDs(func() (map[string]struct{}, error) {
		if lookupErr != nil && *lookupErr != nil {
			return nil, *lookupErr
		}
		return active, nil
	})
	return registry, &now
}

func TestSecretsExpireUnlessAReferencingRunIsActive(t *testing.T) {
	t.Parallel()
	active := map[string]struct{}{"run-b": {}}
	registry, now := clockedRegistry(active, nil)
	registry.Record([]string{"unpinned", "renewed"}, time.Hour)
	registry.RecordForRun("run-a", []string{"shared"}, time.Hour)
	registry.RecordForRun("run-b", []string{"shared"}, time.Hour)
	*now = now.Add(50 * time.Minute)
	registry.Record([]string{"renewed"}, time.Hour)
	*now = now.Add(20 * time.Minute)

	if got, want := registry.ActiveValues(), []string{"renewed", "shared"}; !slices.Equal(got, want) {
		t.Fatalf("after expiry = %v, want %v", got, want)
	}
	delete(active, "run-b")
	if got, want := registry.ActiveValues(), []string{"renewed"}; !slices.Equal(got, want) {
		t.Fatalf("after the run ended = %v, want %v", got, want)
	}
}

func TestSecretsAreNotEvictedWhenLivenessIsUnknown(t *testing.T) {
	t.Parallel()
	var lookupErr error
	registry, now := clockedRegistry(nil, &lookupErr)
	registry.RecordForRun("run-a", []string{"secret"}, time.Hour)
	*now = now.Add(2 * time.Hour)
	lookupErr = errors.New("database busy")
	if got := registry.ActiveValues(); !slices.Equal(got, []string{"secret"}) {
		t.Fatalf("values = %v", got)
	}
}

func TestOverCapacityEvictsTheOldestInactiveSecrets(t *testing.T) {
	t.Parallel()
	registry, now := clockedRegistry(map[string]struct{}{"run-a": {}}, nil)
	registry.RecordForRun("run-a", []string{"pinned-oldest"}, time.Hour)
	*now = now.Add(time.Second)
	registry.Record([]string{"inactive-oldest"}, time.Hour)
	*now = now.Add(time.Second)
	batch := make([]string, teamScrubRegistryMaxValues-1)
	for i := range batch {
		batch[i] = fmt.Sprintf("value-%05d", i)
	}
	registry.Record(batch, time.Hour)
	values := registry.ActiveValues()
	if len(values) != teamScrubRegistryMaxValues || !slices.Contains(values, "pinned-oldest") ||
		slices.Contains(values, "inactive-oldest") {
		t.Fatalf("kept %d values, pinned=%v inactive-oldest=%v", len(values),
			slices.Contains(values, "pinned-oldest"), slices.Contains(values, "inactive-oldest"))
	}
}

func TestConcurrentRecordsLoseNoSecret(t *testing.T) {
	t.Parallel()
	registry := newScrubRegistry()
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			registry.Record([]string{fmt.Sprint("secret-", i), "common"}, time.Hour)
			registry.ActiveValues()
		})
	}
	wg.Wait()
	if got := len(registry.ActiveValues()); got != 33 {
		t.Fatalf("kept %d of 33 secrets", got)
	}
}
