package enroll_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/enroll"
)

type approvedDevice struct{}

func (approvedDevice) RequestDeviceCode(context.Context) (*enroll.DeviceCode, error) {
	return &enroll.DeviceCode{
		UserCode:                "ABCD-EFGH",
		VerificationURI:         "https://example.com/device",
		VerificationURIComplete: "https://example.com/device?code=ABCD-EFGH",
	}, nil
}

func (approvedDevice) PollAccessToken(context.Context, *enroll.DeviceCode) (string, error) {
	return "delegated-access-token", nil
}

func TestFlowEnrollsWithTheDelegatedTokenAndSavesTheResult(t *testing.T) {
	t.Parallel()
	issued := &control.EnrollResult{
		InstanceID:     "instance-1",
		InstanceToken:  "sym_inst_secret",
		TokenExpiresAt: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	var redeemed string
	var saved *control.EnrollResult
	var out bytes.Buffer
	flow := &enroll.Flow{
		Device: approvedDevice{},
		Enroll: func(_ context.Context, token string) (*control.EnrollResult, error) {
			redeemed = token
			return issued, nil
		},
		Save: func(_ context.Context, result *control.EnrollResult) error {
			saved = result
			return nil
		},
		Out: &out,
	}

	if err := flow.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if redeemed != "delegated-access-token" || saved != issued {
		t.Fatalf("redeemed %q, saved %+v", redeemed, saved)
	}
	want := "Open https://example.com/device?code=ABCD-EFGH and enter code ABCD-EFGH\n" +
		"Enrolled instance instance-1; token expires 2027-01-02T03:04:05Z\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}
