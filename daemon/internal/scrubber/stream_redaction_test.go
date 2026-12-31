package scrubber_test

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestKnownSecretClassesRedactIdenticallyForEveryChunkPartition(t *testing.T) {
	t.Parallel()
	github := "ghp_" + strings.Repeat("aB3", 12)
	cases := []struct{ name, text, want string }{
		{"anthropic", "sk-ant-api03-" + strings.Repeat("Q7x", 12), "[REDACTED:ANTHROPIC_KEY]"},
		{"openai", "sk-proj-" + strings.Repeat("Kp9", 12), "[REDACTED:OPENAI_KEY]"},
		{"github", github, "[REDACTED:GITHUB_TOKEN]"},
		{"github_pat", "github_pat_" + strings.Repeat("cD4", 10), "[REDACTED:GITHUB_TOKEN]"},
		{"gitlab", "glpat-" + strings.Repeat("eF5", 8), "[REDACTED:GITLAB_TOKEN]"},
		{"slack", "xoxb-" + strings.Repeat("9gH6", 5), "[REDACTED:SLACK_TOKEN]"},
		{"aws", "AKIA" + strings.Repeat("Q7RT", 4), "[REDACTED:AWS_ACCESS_KEY]"},
		{"azure_sas", "sig=" + strings.Repeat("Az9%2F", 8), "[REDACTED:AZURE_SAS]"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U", "[REDACTED:JWT]"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA7Canary\n-----END RSA PRIVATE KEY-----", "[REDACTED:PEM_PRIVATE_KEY]"},
		{"uri_userinfo", "https://deploy:SuperSecretPass@example.test/repo?x=1", uriCred},
		// Glued to word characters; the trailing one belongs to the token.
		{"word_adjacent", "xa" + github + "z", "xa[REDACTED:GITHUB_TOKEN]"},
	}
	redactedOnce := scrubber.ScrubStats{RedactedCount: 1}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text, want := "pre "+tc.text+" post", "pre "+tc.want+" post"
			assertEverySplit(t, nil, text, want, redactedOnce)

			random := rand.New(rand.NewPCG(uint64(len(text)), 42))
			for range 8 {
				var chunks []string
				for rest := text; rest != ""; {
					step := min(1+random.IntN(17), len(rest))
					chunks, rest = append(chunks, rest[:step]), rest[step:]
				}
				if got, stats := feed(scrubber.NewStreamScrubber(nil), chunks...); got != want || stats != redactedOnce {
					t.Fatalf("chunks %q: got %q %+v", chunks, got, stats)
				}
			}
		})
	}
}

func TestOverlappingDetectionsCoalesceIntoOneRedaction(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, credential, text, want string }{
		{
			name:       "starter truncating a longer credential with spaces",
			credential: "sk-ant-prefix1234567890123456 trailing secret tail",
			text:       "hdr sk-ant-prefix1234567890123456 trailing secret tail end",
			want:       "hdr " + teamCred + " end",
		},
		{
			name:       "starter beginning just before a credential",
			credential: "prefix1234567890123456 secret tail value",
			text:       "hdr sk-ant-prefix1234567890123456 secret tail value end",
			want:       "hdr " + teamCred + " end",
		},
		{
			name:       "credential running past the end of a URI",
			credential: "example.test/repo with secret tail",
			text:       "url https://u:pw@example.test/repo with secret tail end",
			want:       "url " + teamCred + " end",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := registryOf(t, tc.credential)
			assertEverySplit(t, registry, tc.text, tc.want, scrubber.ScrubStats{RedactedCount: 1})

			raw, err := json.Marshal(map[string]string{"msg": tc.text})
			if err != nil {
				t.Fatal(err)
			}
			encoded, _, err := scrubber.New(registry).ScrubEnvelopeJSON(raw)
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"msg":"` + tc.want + `"}`; string(encoded) != want {
				t.Fatalf("complete JSON = %s, want %s", encoded, want)
			}
		})
	}
}
