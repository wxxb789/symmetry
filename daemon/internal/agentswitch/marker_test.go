package agentswitch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallMarkerIsBoundToItsSwitch(t *testing.T) {
	t.Parallel()
	const switchID, otherID = "0193ad10-0000-7000-8000-00000000000a", "0193ad10-0000-7000-8000-00000000000b"
	dir := t.TempDir()
	if _, err := Reconcile(dir, switchID); !errors.Is(err, ErrNoMarker) {
		t.Fatalf("absent marker: %v", err)
	}
	path, err := WriteMarker(dir, Marker{SwitchID: switchID, SeededTargetSession: "seeded-1", Losses: Losses{RoleFlattened: 1}})
	if err != nil {
		t.Fatal(err)
	}
	marker, err := Reconcile(dir, switchID)
	if err != nil || marker.SeededTargetSession != "seeded-1" || marker.Losses.RoleFlattened != 1 {
		t.Fatalf("marker = %+v, %v", marker, err)
	}
	if _, err := Reconcile(dir, otherID); !errors.Is(err, ErrForeignMarker) {
		t.Fatalf("another switch: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, MarkerName), []byte(strings.Replace(string(raw), "seeded-1", "seeded-2", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Reconcile(dir, switchID); err == nil {
		t.Fatal("tampered marker was accepted")
	}
}
