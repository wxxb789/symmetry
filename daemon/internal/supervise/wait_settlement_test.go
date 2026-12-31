package supervise

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestAbandonedWaitIsJoinedOrReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := settleWait(cancelled, nil, time.Second); err != nil {
			t.Errorf("no abandoned wait: %v", err)
		}

		late := make(chan error)
		go func() {
			time.Sleep(time.Second / 2) // virtual time
			late <- nil
		}()
		if err := settleWait(cancelled, late, time.Second); err != nil {
			t.Errorf("wait settling within grace: %v", err)
		}

		if err := settleWait(cancelled, make(chan error), time.Second); err == nil {
			t.Error("a wait that never settles must be reported")
		}
	})
}
