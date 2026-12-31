package localipc

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

const pipeGuard = 10 * time.Second

func pipePairs(t *testing.T) func() (*pipeConn, net.Conn) {
	t.Helper()
	endpoint := Endpoint{Network: "pipe", Address: pipeSerial()}
	listener, err := newPipeListener(endpoint.Address, ownerAttributes(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return func() (*pipeConn, net.Conn) {
		t.Helper()
		client, err := endpoint.Dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		server, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		return client.(*pipeConn), server
	}
}

func await[T any](t *testing.T, what string, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(pipeGuard):
		t.Fatalf("%s did not return", what)
		panic("unreachable")
	}
}

func readAsync(conn net.Conn) <-chan error {
	result := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		result <- err
	}()
	return result
}

func TestPipeReadHonoursItsDeadline(t *testing.T) {
	t.Parallel()
	client, _ := pipePairs(t)()
	if err := client.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := await(t, "read", readAsync(client)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read = %v, want deadline exceeded", err)
	}
}

// Close and an immediate deadline must interrupt a read wherever it is between
// entry and the kernel wait, so both are raced against its start many times.
func TestPipeCloseAndDeadlineAlwaysInterruptARead(t *testing.T) {
	t.Parallel()
	pair := pipePairs(t)
	for name, interrupt := range map[string]func(*pipeConn){
		"close":    func(c *pipeConn) { _ = c.Close() },
		"deadline": func(c *pipeConn) { _ = c.SetReadDeadline(time.Unix(1, 0)) },
	} {
		for range 200 {
			client, server := pair()
			read := readAsync(client)
			interrupted := make(chan struct{})
			go func() {
				interrupt(client)
				close(interrupted)
			}()
			select {
			case err := <-read:
				if err == nil {
					t.Fatalf("%s: interrupted read succeeded", name)
				}
			case <-time.After(pipeGuard):
				_ = server.Close() // release the stuck read before failing
				t.Fatalf("%s: the read was not interrupted", name)
			}
			await(t, name, interrupted)
			_ = client.Close()
			_ = server.Close()
		}
	}
}

// Run with -race: deadline timers must never race CloseHandle.
func TestPipeConcurrentDeadlinesIOAndClose(t *testing.T) {
	t.Parallel()
	pair := pipePairs(t)
	for range 100 {
		client, server := pair()
		var calls sync.WaitGroup
		calls.Go(func() { _, _ = client.Read(make([]byte, 1)) })
		calls.Go(func() { _, _ = client.Write([]byte("x")) })
		calls.Go(func() { _ = client.SetDeadline(time.Now().Add(time.Millisecond)) })
		calls.Go(func() { _ = client.Close() })
		done := make(chan struct{})
		go func() {
			calls.Wait()
			close(done)
		}()
		await(t, "concurrent pipe operations", done)
		_ = server.Close()
	}
}
