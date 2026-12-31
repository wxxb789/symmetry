package ws

import (
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// Nothing reads the server end of these pipes, so every write stalls. Time is
// virtual: elapsed durations are exact.

func TestAWriteToAStalledPeerTimesOut(t *testing.T) {
	for name, test := range map[string]struct{ configured, want time.Duration }{
		"configured":      {time.Minute, time.Minute},
		"zero falls back": {0, defaultWriteTimeout},
		"negative":        {-time.Second, defaultWriteTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, _ := pipeConn(t)
				conn.writeTimeout = test.configured
				started := time.Now()
				if err := conn.WriteText([]byte("stuck")); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("write = %v, want a timeout", err)
				}
				if elapsed := time.Since(started); elapsed != test.want {
					t.Fatalf("write gave up after %s, want %s", elapsed, test.want)
				}
			})
		})
	}
}

func TestCloseBoundsItsCloseFrame(t *testing.T) {
	for name, test := range map[string]struct{ writeTimeout, want time.Duration }{
		"long write timeout":  {time.Minute, closeWriteTimeout},
		"short write timeout": {time.Millisecond, time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, _ := pipeConn(t)
				conn.writeTimeout = test.writeTimeout
				started := time.Now()
				_ = conn.Close()
				if elapsed := time.Since(started); elapsed != test.want {
					t.Fatalf("Close took %s, want %s", elapsed, test.want)
				}
			})
		})
	}
}

func TestCloseInterruptsAnInFlightWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, _ := pipeConn(t)
		written := make(chan error, 1)
		go func() { written <- conn.WriteText([]byte("stuck")) }()
		synctest.Wait()
		started := time.Now()
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-written; err == nil {
			t.Fatal("the interrupted write succeeded")
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("Close waited %s behind the write", elapsed)
		}
	})
}
