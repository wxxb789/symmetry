package scrubber

import (
	"bytes"
	"regexp"
	"slices"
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

// literalStarter is one detector start encoded as ordered byte alternatives,
// so a class such as gh[pousr]_ is retained for every branch, not only the one
// a single literal spells.
type literalStarter struct {
	kind string
	sets [][]byte
}

func literalSets(value string) [][]byte {
	sets := make([][]byte, len(value))
	for index := range len(value) {
		sets[index] = []byte{value[index]}
	}
	return sets
}

func classSets(prefix string, class []byte, suffix string) [][]byte {
	sets := literalSets(prefix)
	sets = append(sets, slices.Clone(class))
	return append(sets, literalSets(suffix)...)
}

// Longest starts first so overlapping prefixes resolve to the most specific
// redaction kind.
var literalStarters = []literalStarter{
	{kind: kindGitHub, sets: literalSets("github_pat_")},
	{kind: kindAnthropic, sets: literalSets("sk-ant-")},
	{kind: kindOpenAI, sets: literalSets("sk-proj-")},
	{kind: kindGitLab, sets: literalSets("glpat-")},
	{kind: kindGitHub, sets: classSets("gh", []byte("pousr"), "_")},
	{kind: kindSlack, sets: classSets("xox", []byte("baprs"), "-")},
	{kind: kindAWS, sets: literalSets("AKIA")},
	{kind: kindJWT, sets: literalSets("eyJ")},
	{kind: kindAzureSAS, sets: literalSets("sig=")},
}

// starterIndex dispatches a byte to the literal starters that can begin with
// it, so candidate scanning costs one table probe per byte.
var starterIndex = func() [256][]literalStarter {
	var index [256][]literalStarter
	for _, starter := range literalStarters {
		first := starter.sets[0][0]
		index[first] = append(index[first], starter)
	}
	return index
}()

func hasStart(buf []byte, index int, sets [][]byte) bool {
	if len(buf)-index < len(sets) {
		return false
	}
	for offset, alternatives := range sets {
		if !slices.Contains(alternatives, buf[index+offset]) {
			return false
		}
	}
	return true
}

// suffixSetPrefix reports the longest trailing run that a detector start could
// still complete.
func suffixSetPrefix(buf []byte, sets [][]byte) int {
	limit := len(sets) - 1
	if limit > len(buf) {
		limit = len(buf)
	}
	for length := limit; length > 0; length-- {
		matched := true
		for offset := range length {
			if !slices.Contains(sets[offset], buf[len(buf)-length+offset]) {
				matched = false
				break
			}
		}
		if matched {
			return length
		}
	}
	return 0
}

var (
	pemBeginBytes = []byte("-----BEGIN")
	pemDashBytes  = []byte("-----")
	pemPrivateKey = []byte("PRIVATE KEY")
	pemEndPrefix  = []byte("-----END ")
	uriSchemeSep  = []byte("://")
	// maxPEMLabelBytes bounds the retained PEM end marker.
	maxPEMLabelBytes = 64
)

type match struct {
	start int
	end   int
	kind  string
}

// candidate is an unresolved prefix that a complete detector could still
// extend into a secret.
type candidate struct {
	start    int
	end      int
	kind     string
	open     bool
	value    []byte
	label    []byte
	progress int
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
			index := bytes.Index(buf, value)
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

// firstCandidate returns the earliest span a complete detector could still
// accept once more bytes arrive. It deliberately ignores word boundaries:
// the complete regexes do not require them, so a preceding word character can
// never make a live secret safe to emit.
func firstCandidate(buf []byte, final bool, set *credentialSet) (candidate, bool) {
	for index := range len(buf) {
		if buf[index] == ':' && index+2 < len(buf) && buf[index+1] == '/' && buf[index+2] == '/' {
			if found, ok := parseURICandidate(buf, index, final); ok {
				return found, true
			}
		}
		if buf[index] == '-' && bytes.HasPrefix(buf[index:], pemBeginBytes) {
			if found, ok := parsePEMCandidate(buf, index); ok {
				return found, true
			}
		}
		for _, starter := range starterIndex[buf[index]] {
			if !hasStart(buf, index, starter.sets) {
				continue
			}
			end := tokenSpanEnd(buf, index)
			return candidate{start: index, end: end, kind: starter.kind, open: !final && end == len(buf)}, true
		}
		if set != nil {
			for _, valueIndex := range set.starts[buf[index]] {
				value := set.values[valueIndex]
				remainder := buf[index:]
				if len(remainder) < len(value) && bytes.Equal(remainder, value[:len(remainder)]) {
					return candidate{
						start:    index,
						end:      len(buf),
						kind:     kindTeamCred,
						open:     true,
						value:    value,
						progress: len(remainder),
					}, true
				}
			}
		}
	}
	return candidate{}, false
}

func parsePEMCandidate(buf []byte, start int) (candidate, bool) {
	headerStart := start + len(pemBeginBytes)
	if headerStart >= len(buf) {
		return candidate{start: start, end: len(buf), kind: kindPEM, open: true}, true
	}
	if buf[headerStart] != ' ' {
		return candidate{}, false
	}
	headerStart++
	closeOffset := bytes.Index(buf[headerStart:], pemDashBytes)
	if closeOffset < 0 {
		if bytes.IndexAny(buf[headerStart:], "\r\n") >= 0 {
			return candidate{}, false
		}
		return candidate{start: start, end: len(buf), kind: kindPEM, open: true}, true
	}
	headerEnd := headerStart + closeOffset
	label := buf[headerStart:headerEnd]
	if bytes.IndexAny(label, "\r\n") >= 0 || !bytes.Contains(label, pemPrivateKey) || len(label) > maxPEMLabelBytes {
		return candidate{}, false
	}
	if relative := bytes.Index(buf[headerEnd:], pemEndPrefix); relative >= 0 {
		endStart := headerEnd + relative
		rest := buf[endStart+len(pemEndPrefix):]
		if closeOffset := bytes.Index(rest, pemDashBytes); closeOffset >= 0 && bytes.Equal(rest[:closeOffset], label) {
			end := endStart + len(pemEndPrefix) + closeOffset + len(pemDashBytes)
			return candidate{start: start, end: end, kind: kindPEM, label: bytes.Clone(label)}, true
		}
	}
	return candidate{start: start, end: len(buf), kind: kindPEM, open: true, label: bytes.Clone(label)}, true
}

// parseURICandidate reports a userinfo span. An authority that still runs to
// the end of the buffer stays a candidate even for the final chunk: without
// the userinfo separator the password may be complete but unseparated.
func parseURICandidate(buf []byte, colon int, final bool) (candidate, bool) {
	schemeStart := colon
	for schemeStart > 0 && isSchemeByte(buf[schemeStart-1]) {
		schemeStart--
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
		if authorityEnd == len(buf) {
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
	return candidate{start: schemeStart, end: end, kind: kindURI, open: !final && end == len(buf)}, true
}

// suffixHold reports how many trailing bytes could still begin a detector.
func suffixHold(buf []byte) int {
	hold := suffixPrefix(buf, uriSchemeSep)
	for _, starter := range literalStarters {
		if prefix := suffixSetPrefix(buf, starter.sets); prefix > hold {
			hold = prefix
		}
	}
	if prefix := suffixPrefix(buf, pemBeginBytes); prefix > hold {
		hold = prefix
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

func tokenSpanEnd(buf []byte, start int) int {
	for index := start; index < len(buf); index++ {
		if !isSpanByte(buf[index]) {
			return index
		}
	}
	return len(buf)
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
