package scrubber

import (
	"bytes"
	"regexp"
)

const (
	kindAnthropic = "ANTHROPIC_KEY"
	kindOpenAI    = "OPENAI_KEY"
	kindGitHub    = "GITHUB_TOKEN"
	kindGitLab    = "GITLAB_TOKEN"
	kindSlack     = "SLACK_TOKEN"
	kindAWS       = "AWS_ACCESS_KEY"
	kindAzureSAS  = "AZURE_SAS"
	kindJWT       = "JWT"
	kindPEM       = "PEM_PRIVATE_KEY"
	kindURI       = "URI_USERINFO"
	kindTeamCred  = "TEAM_CREDENTIAL"
)

type secretRule struct {
	kind string
	re   *regexp.Regexp
}

var secretRules = []secretRule{
	{kind: kindPEM, re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)},
	{kind: kindAnthropic, re: regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{16,}`)},
	{kind: kindOpenAI, re: regexp.MustCompile(`sk-proj-[A-Za-z0-9_\-]{16,}`)},
	{kind: kindGitHub, re: regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`)},
	{kind: kindGitHub, re: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
	{kind: kindGitLab, re: regexp.MustCompile(`glpat-[A-Za-z0-9_\-]{16,}`)},
	{kind: kindSlack, re: regexp.MustCompile(`xox[baprs]-[A-Za-z0-9\-]{10,}`)},
	{kind: kindAWS, re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{kind: kindAzureSAS, re: regexp.MustCompile(`sig=[A-Za-z0-9%+/=_\-]{20,}`)},
	{kind: kindJWT, re: regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`)},
	{kind: kindURI, re: regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^/\s:@]+:[^/\s@]+@[^\s"'<>]*`)},
}

type literalStarter struct {
	literal string
	kind    string
}

// Longest literals first so overlapping prefixes resolve to the most specific
// redaction kind.
var literalStarters = []literalStarter{
	{literal: "-----BEGIN", kind: kindPEM},
	{literal: "github_pat_", kind: kindGitHub},
	{literal: "sk-ant-", kind: kindAnthropic},
	{literal: "sk-proj-", kind: kindOpenAI},
	{literal: "glpat-", kind: kindGitLab},
	{literal: "ghp_", kind: kindGitHub},
	{literal: "gho_", kind: kindGitHub},
	{literal: "ghu_", kind: kindGitHub},
	{literal: "ghs_", kind: kindGitHub},
	{literal: "ghr_", kind: kindGitHub},
	{literal: "xoxb-", kind: kindSlack},
	{literal: "xoxa-", kind: kindSlack},
	{literal: "xoxp-", kind: kindSlack},
	{literal: "xoxr-", kind: kindSlack},
	{literal: "xoxs-", kind: kindSlack},
	{literal: "AKIA", kind: kindAWS},
	{literal: "eyJ", kind: kindJWT},
	{literal: "sig=", kind: kindAzureSAS},
}

// partialStarters are held when they are a suffix of the pending buffer so a
// starter split across chunks is still recognized. "://" is included because
// emitting a trailing colon would hide the URI scheme boundary from the next
// chunk.
var partialStarters = []string{
	"-----BEGIN",
	"github_pat_",
	"sk-ant-",
	"sk-proj-",
	"glpat-",
	"ghp_", "gho_", "ghu_", "ghs_", "ghr_",
	"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-",
	"AKIA",
	"eyJ",
	"sig=",
	"://",
}

type match struct {
	start int
	end   int
	kind  string
}

type candidate struct {
	start int
	end   int
	kind  string
	open  bool
}

func firstMatch(buf []byte, set *credentialSet) (match, bool) {
	var best match
	found := false
	for _, rule := range secretRules {
		loc := rule.re.FindIndex(buf)
		if loc == nil {
			continue
		}
		if !found || loc[0] < best.start || (loc[0] == best.start && loc[1] > best.end) {
			best = match{start: loc[0], end: loc[1], kind: rule.kind}
			found = true
		}
	}
	if set != nil {
		for _, value := range set.values {
			index := bytes.Index(buf, []byte(value))
			if index < 0 {
				continue
			}
			end := index + len(value)
			if !found || index < best.start || (index == best.start && end > best.end) {
				best = match{start: index, end: end, kind: kindTeamCred}
				found = true
			}
		}
	}
	return best, found
}

func firstCandidate(buf []byte, final bool) (candidate, bool) {
	for index := range buf {
		if bytes.HasPrefix(buf[index:], []byte("-----BEGIN")) && boundaryBefore(buf, index) {
			if candidate, ok := parsePEMCandidate(buf, index); ok {
				return candidate, true
			}
		}
		if boundaryBefore(buf, index) {
			for _, starter := range literalStarters {
				if !bytes.HasPrefix(buf[index:], []byte(starter.literal)) {
					continue
				}
				end := tokenSpanEnd(buf, index)
				return candidate{
					start: index,
					end:   end,
					kind:  starter.kind,
					open:  end == len(buf) && !final,
				}, true
			}
		}
		if buf[index] == ':' && index+2 < len(buf) && buf[index+1] == '/' && buf[index+2] == '/' {
			if candidate, ok := parseURICandidate(buf, index, final); ok {
				return candidate, true
			}
		}
	}
	return candidate{}, false
}

func parsePEMCandidate(buf []byte, start int) (candidate, bool) {
	const begin = "-----BEGIN "
	headerStart := start + len(begin)
	if headerStart > len(buf) {
		return candidate{}, false
	}
	closeOffset := bytes.Index(buf[headerStart:], []byte("-----"))
	if closeOffset < 0 {
		if bytes.IndexAny(buf[headerStart:], "\r\n") >= 0 {
			return candidate{}, false
		}
		return candidate{start: start, end: len(buf), kind: kindPEM, open: true}, true
	}
	headerEnd := headerStart + closeOffset
	header := buf[headerStart:headerEnd]
	if bytes.IndexAny(header, "\r\n") >= 0 {
		return candidate{}, false
	}
	if !bytes.Contains(header, []byte("PRIVATE KEY")) {
		return candidate{}, false
	}
	const endMarker = "-----END "
	if relative := bytes.Index(buf[headerEnd:], []byte(endMarker)); relative >= 0 {
		endStart := headerEnd + relative
		rest := buf[endStart+len(endMarker):]
		if closeOffset := bytes.Index(rest, []byte("-----")); closeOffset >= 0 &&
			bytes.IndexAny(rest[:closeOffset], "\r\n") < 0 {
			end := endStart + len(endMarker) + closeOffset + 5
			return candidate{start: start, end: end, kind: kindPEM, open: false}, true
		}
	}
	return candidate{start: start, end: len(buf), kind: kindPEM, open: true}, true
}

func parseURICandidate(buf []byte, colon int, final bool) (candidate, bool) {
	schemeStart := colon
	for schemeStart > 0 && isSchemeByte(buf[schemeStart-1]) {
		schemeStart--
	}
	if schemeStart < colon && !isASCIILetter(buf[schemeStart]) {
		return candidate{}, false
	}
	authorityStart := colon + 3
	authorityEnd := authorityStart
	for authorityEnd < len(buf) {
		current := buf[authorityEnd]
		if current == '/' || current == '?' || current == '#' || isURITerminator(current) {
			break
		}
		authorityEnd++
	}
	authority := buf[authorityStart:authorityEnd]
	at := bytes.LastIndexByte(authority, '@')
	if at < 0 {
		if authorityEnd == len(buf) && !final {
			return candidate{start: schemeStart, end: len(buf), kind: kindURI, open: true}, true
		}
		return candidate{}, false
	}
	if bytes.IndexByte(authority[:at], ':') < 0 {
		return candidate{}, false
	}
	end := authorityEnd
	for end < len(buf) && !isURITerminator(buf[end]) {
		end++
	}
	if end == len(buf) && !final {
		return candidate{start: schemeStart, end: len(buf), kind: kindURI, open: true}, true
	}
	return candidate{start: schemeStart, end: end, kind: kindURI, open: false}, true
}

func suffixHold(buf []byte, set *credentialSet) int {
	hold := 0
	for _, starter := range partialStarters {
		if prefix := suffixPrefix(buf, []byte(starter)); prefix > hold {
			hold = prefix
		}
	}
	if set != nil {
		for _, value := range set.values {
			if prefix := suffixPrefix(buf, []byte(value)); prefix > hold {
				hold = prefix
			}
		}
	}
	return hold
}

func suffixPrefix(buf, literal []byte) int {
	limit := len(literal) - 1
	if limit > len(buf) {
		limit = len(buf)
	}
	for length := limit; length > 0; length-- {
		if bytes.Equal(buf[len(buf)-length:], literal[:length]) {
			return length
		}
	}
	return 0
}

func boundaryBefore(buf []byte, index int) bool {
	return index == 0 || !isWordByte(buf[index-1])
}

func tokenSpanEnd(buf []byte, start int) int {
	for index := start; index < len(buf); index++ {
		if !isSpanByte(buf[index]) {
			return index
		}
	}
	return len(buf)
}

func isWordByte(value byte) bool {
	return isASCIILetter(value) || (value >= '0' && value <= '9') || value == '_'
}

func isASCIILetter(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z')
}

func isSchemeByte(value byte) bool {
	return isASCIILetter(value) || (value >= '0' && value <= '9') || value == '+' || value == '.' || value == '-'
}

func isSpanByte(value byte) bool {
	switch value {
	case '-', '_', '.', '+', '=', '/', '%', ':', '@', '~':
		return true
	}
	return isASCIILetter(value) || (value >= '0' && value <= '9')
}

func isURITerminator(value byte) bool {
	switch value {
	case ' ', '\t', '\r', '\n', '"', '\'', '<', '>', '`', ')', ']', '}', ',', ';':
		return true
	}
	return false
}
