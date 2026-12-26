package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

const launchStopGrace = 10 * time.Second

// purgeStaleLaunchRunEnv retries cleanup of any disposable launch run-env
// directory left behind after stop proof (both instance_local and
// team_credential subdirectories for the stopped launch incarnation).
func purgeStaleLaunchRunEnv(scope, runID, launchID string) error {
	if scope == "" || runID == "" || launchID == "" {
		return nil
	}
	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range []harness.CredentialSource{harness.InstanceLocal, harness.TeamCredential} {
		if err := harnesssync.PurgeRunEnvUnderRoot(dataRoot, []string{"run-env", scope, runID, string(source), launchID}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func stopMechanism() string {
	return proc.Mechanism()
}

func newLaunchIncarnationID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("launch-%d", time.Now().UTC().UnixNano())
	}
	return "launch-" + hex.EncodeToString(raw[:])
}
