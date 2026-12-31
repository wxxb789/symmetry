package gdd

import (
	"context"
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

type countingJournal struct{ calls int }

func (j *countingJournal) GetExternalEffectJournal(context.Context, string) (*state.ExternalEffectJournal, error) {
	j.calls++
	return nil, nil
}

func (j *countingJournal) ClaimFreshSend(context.Context, state.ExternalEffectJournal) (bool, string, error) {
	j.calls++
	return true, "", nil
}

func (j *countingJournal) UpsertExternalEffectJournal(context.Context, state.ExternalEffectJournal) error {
	j.calls++
	return nil
}

func TestFreshPublishRequiresADurableJournal(t *testing.T) {
	t.Parallel()
	git, github := &fakeGit{}, newFakeGitHub()
	result, err := publish(t, Publisher{Runner: git, Provider: github.provider()}, publicationRequest(t))
	if err == nil {
		t.Fatal("published without a journal")
	}
	requireOutcome(t, result, StateAbortedBeforeSend, "aborted_before_send")
	if len(git.calls) != 0 || github.requests != 0 {
		t.Fatalf("side effects: git %d, provider %d", len(git.calls), github.requests)
	}
}

func TestLostPushAcknowledgementIsOnlyEverReadBack(t *testing.T) {
	t.Parallel()
	git, github := &fakeGit{pushErr: errors.New("connection reset")}, newFakeGitHub()
	publisher := Publisher{Runner: git, Provider: github.provider(), Journal: statetest.Open(t)}
	req := publicationRequest(t)
	result, err := publish(t, publisher, req)
	if err == nil {
		t.Fatal("lost acknowledgement reported no error")
	}
	requireOutcome(t, result, StateUnknownNeedsReadback, "transport_failed")

	git.pushErr = nil
	replayed, err := publish(t, publisher, req)
	if err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, replayed, StateUnknownNeedsReadback, "unverified")
	if len(git.pushes()) != 1 || github.posts != 0 {
		t.Fatalf("pushes %d, creates %d", len(git.pushes()), github.posts)
	}
}

func TestCreateFailureAfterPushIsNeverAbortedBeforeSend(t *testing.T) {
	t.Parallel()
	tests := map[int][2]string{
		422: {StateFailed, "rejected"},
		500: {StateUnknownNeedsReadback, "transport_failed"},
	}
	for status, want := range tests {
		github := newFakeGitHub()
		github.createStatus = status
		result, err := publish(t, Publisher{Runner: &fakeGit{}, Provider: github.provider(), Journal: statetest.Open(t)}, publicationRequest(t))
		if err == nil {
			t.Fatalf("status %d reported no error", status)
		}
		requireOutcome(t, result, want[0], want[1])
	}
}
