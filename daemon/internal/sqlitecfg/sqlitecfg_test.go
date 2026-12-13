package sqlitecfg

import (
	"strings"
	"testing"
)

func TestDSNsPinDurabilityAndImmediateWrites(t *testing.T) {
	writeDSN := DSN("C:/state/state.db")
	for _, pragma := range []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(FULL)",
		"_pragma=foreign_keys(ON)",
		"_txlock=immediate",
	} {
		if !strings.Contains(writeDSN, pragma) {
			t.Fatalf("write DSN %q is missing %q", writeDSN, pragma)
		}
	}
	if !strings.HasPrefix(writeDSN, "file:C:/state/state.db?") {
		t.Fatalf("DSN path is not slash-normalized: %q", writeDSN)
	}

	readDSN := ReadDSN("C:/state/state.db")
	if strings.Contains(readDSN, "_txlock") {
		t.Fatalf("read DSN must stay deferred: %q", readDSN)
	}
	for _, pragma := range []string{"_pragma=busy_timeout(5000)", "_pragma=journal_mode(WAL)", "_pragma=synchronous(FULL)", "_pragma=foreign_keys(ON)"} {
		if !strings.Contains(readDSN, pragma) {
			t.Fatalf("read DSN %q is missing %q", readDSN, pragma)
		}
	}
}
