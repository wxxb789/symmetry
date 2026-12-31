package scrubber_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestRegisteredCredentialIsRedactedAcrossEverySplit(t *testing.T) {
	t.Parallel()
	const value = "Zx9Qm2Lp0Vb7Nc4K"
	assertEverySplit(t, registryOf(t, value), "token="+value+" end", "token="+teamCred+" end",
		scrubber.ScrubStats{RedactedCount: 1})
}

func TestStreamKeepsItsSnapshotAndLearnsNewValuesAfterReplace(t *testing.T) {
	t.Parallel()
	const retired, fresh = "RetiredSecretValue01", "FreshSecretValue02"
	// The cut is where the rotation happens relative to the first Feed.
	for name, cut := range map[string]int{"rotation before the first feed": 0, "rotation mid-credential": 8} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry := registryOf(t, retired)
			stream := scrubber.NewStreamScrubber(registry)
			text := "a " + retired + " b " + fresh + " c"
			var head []byte
			if cut > 0 {
				head, _ = stream.Feed([]byte(text[:cut]))
			}
			if err := registry.Replace([]string{fresh}); err != nil {
				t.Fatal(err)
			}
			rest, stats := feed(stream, text[cut:])
			want := "a " + teamCred + " b " + teamCred + " c"
			if got := string(head) + rest; got != want || stats.RedactedCount != 2 {
				t.Fatalf("got %q %+v, want %q", got, stats, want)
			}
		})
	}
}

func TestReplaceInstallsOnlyTheNewSetForNewStreams(t *testing.T) {
	t.Parallel()
	registry := registryOf(t, "AlphaSecretValue")
	if err := registry.Replace([]string{"BetaSecretValue", "BetaSecretValue"}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Replace([]string{"Gamma", ""}); err == nil {
		t.Fatal("an empty credential value was accepted")
	}
	if got := registry.Values(); !slices.Equal(got, []string{"BetaSecretValue"}) {
		t.Fatalf("Values() = %q", got)
	}
	got, _ := feed(scrubber.NewStreamScrubber(registry), "AlphaSecretValue BetaSecretValue")
	if want := "AlphaSecretValue " + teamCred; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestConcurrentReplaceNeverExposesAStableCredential(t *testing.T) {
	t.Parallel()
	const stable = "StableSecretValue"
	registry := registryOf(t, stable)
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		for i := range 100 {
			values := []string{stable, "RotatingSecretValue"}
			if err := registry.Replace(values[:1+i%2]); err != nil {
				t.Errorf("Replace: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wait.Done()
		for range 100 {
			if got, _ := feed(scrubber.NewStreamScrubber(registry), stable[:5], stable[5:]); got != teamCred {
				t.Errorf("got %q during rotation", got)
				return
			}
		}
	}()
	wait.Wait()
}
