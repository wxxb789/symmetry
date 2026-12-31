package localipc_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
)

func TestServeStreamsLiveFramesAndDrainsOnCancel(t *testing.T) {
	t.Parallel()
	endpoint, _ := newEndpoint(t)
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frames := localipc.NewFrameWriter(w, http.NewResponseController(w).Flush)
		_, _ = frames.Write("stdout", []byte("live"))
		<-release
		_ = frames.Exit(0, "")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	served := make(chan error, 1)
	lock := leader(t)
	go func() {
		served <- localipc.Serve(ctx, endpoint, lock, handler, 30*time.Second, func() { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-served:
		t.Fatalf("serve: %v", err)
	}

	response, err := endpoint.Client().Get("http://symmetryd/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	frames := localipc.NewFrameReader(response.Body)
	if frame, err := frames.Next(); err != nil || string(frame.Data) != "live" {
		t.Fatalf("first frame = %+v, %v", frame, err)
	}
	cancel()
	close(release)
	if frame, err := frames.Next(); err != nil || frame.Exit == nil {
		t.Fatalf("terminal frame = %+v, %v; want the in-flight request to finish", frame, err)
	}
	if err := <-served; err != nil {
		t.Fatalf("serve: %v", err)
	}
}
