package collector

import (
	"context"
	"strings"
	"testing"
)

func TestSecretsRegisteredDuringAPassAreRedactedBeforeStaging(t *testing.T) {
	t.Parallel()
	for name, register := range map[string]func(*rig, func()){
		"during the parse of the same source": func(r *rig, add func()) {
			r.provider.parse = func(ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
				add()
				return DecodeLines(context.Background(), ref, cursor, lineDecoder{}, nil)
			}
		},
		"during the upload of an earlier source": func(r *rig, add func()) {
			r.provider.add(newSource(t, "a-first", user("harmless")))
			r.uploader.fail = func(int, EncodedBatch) error { add(); return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const secret = "sk-late-registered"
			r := newRig(t)
			scrubber := &secretScrubber{}
			registered := false
			register(r, func() { registered = true })
			r.provider.add(newSource(t, "b-second", user("token "+secret)))
			r.sync(func(o *EngineOptions) {
				o.Scrubber = scrubber
				o.RefreshSecrets = func() error {
					if registered {
						scrubber.add(secret)
					}
					return nil
				}
			})
			got := strings.Join(contentsOf(t, r.uploader.acked), "\n")
			if strings.Contains(got, secret) || !strings.Contains(got, "token [REDACTED]") {
				t.Fatalf("uploaded %q", got)
			}
		})
	}
}
