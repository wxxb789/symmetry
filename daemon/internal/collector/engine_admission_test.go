package collector

import (
	"context"
	"errors"
	"testing"
)

func TestNewEngineRefusesIncompleteConfiguration(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for name, edit := range map[string]func(*EngineOptions){
		"providers":   func(o *EngineOptions) { o.Providers = nil },
		"authority":   func(o *EngineOptions) { o.Authority = nil },
		"scrubber":    func(o *EngineOptions) { o.Scrubber = nil },
		"uploader":    func(o *EngineOptions) { o.Uploader = nil },
		"cursors":     func(o *EngineOptions) { o.Cursors = nil },
		"instance id": func(o *EngineOptions) { o.InstanceID = "not-a-uuid" },
	} {
		options := EngineOptions{
			Providers: []Provider{r.provider}, Authority: r.auth, Scrubber: identityScrubber{},
			Uploader: r.uploader, Cursors: r.store,
		}
		edit(&options)
		if _, err := NewEngine(options); !errors.Is(err, ErrEngineConfig) {
			t.Errorf("missing or invalid %s: %v", name, err)
		}
	}
}

func TestUnauthorizedSourceIsNeverParsedOrUploaded(t *testing.T) {
	t.Parallel()
	r := newRig(t, newSource(t, "s", user("private")))
	r.auth.deny = true
	r.sync()
	if parsed := r.provider.parsedSources(); len(parsed) != 0 || r.uploader.attemptCount() != 0 {
		t.Fatalf("parsed %v, uploads %d", parsed, r.uploader.attemptCount())
	}
}

func TestRecordsWithoutTurnsAdvanceTheCursorWithoutUpload(t *testing.T) {
	t.Parallel()
	ref := newSource(t, "s", line{Title: "header only"})
	r := newRig(t, ref)
	r.sync()
	cursor, ok := r.cursor(ref.SourceID)
	if !ok || cursor.CommittedOffset == 0 || r.uploader.attemptCount() != 0 {
		t.Fatalf("cursor %+v, uploads %d", cursor, r.uploader.attemptCount())
	}
}

func TestMalformedAndUnsupportedRecordsAreReported(t *testing.T) {
	t.Parallel()
	good := jsonLine(t, user("good"))
	ref := newSource(t, "s", good, "{broken\n")
	r := newRig(t, ref)
	r.sync()
	if !errors.As(r.errs.all(), new(*MalformedRecord)) {
		t.Fatalf("malformed record not reported: %v", r.errs.all())
	}
	if cursor, _ := r.cursor(ref.SourceID); cursor.CommittedOffset != int64(len(good)) {
		t.Fatalf("malformed record committed: offset %d", cursor.CommittedOffset)
	}

	r.provider.parse = func(SourceRef, SourceCursor) (ParseDelta, error) { return ParseDelta{Unsupported: 2}, nil }
	r.errs.errs = nil
	if err := r.engine().Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(r.errs.all(), ErrUnsupportedRecord) {
		t.Fatalf("unsupported records not reported: %v", r.errs.all())
	}
}
