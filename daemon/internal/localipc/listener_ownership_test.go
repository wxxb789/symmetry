package localipc_test

import (
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
)

// Holding a valid lock is not enough to take over a live endpoint.
func TestALiveEndpointRefusesASecondOwner(t *testing.T) {
	t.Parallel()
	endpoint, _ := newEndpoint(t)
	listener, err := endpoint.Listen(leader(t))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if second, err := endpoint.Listen(leader(t)); !errors.Is(err, localipc.ErrInUse) {
		t.Fatalf("second Listen = %v, %v; want ErrInUse", second, err)
	}
}
