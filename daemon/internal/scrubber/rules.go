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

// scanMode controls how unresolved trailing prefixes are handled.
type scanMode uint8

const (
	// scanStream is mid-stream Feed: open prefixes stay buffered.
	scanStream scanMode = iota
	// scanFlush is FlushIncomplete / FlushOnShutdown: unresolved open prefixes
	// (including exact-credential prefixes held during Feed) stay open so they
	// are withheld rather than emitted raw.
	scanFlush
	// scanComplete is a complete non-streaming string (e.g. a JSON string).
	scanComplete
)

type credContinuation struct {
	value  []byte
	offset int
}

// uriPhase tracks the exact state of the unified URI userinfo authority
// state machine across both pre-overflow scanning and post-overflow withheld
// consumption.
type uriPhase uint8

const (
	uriPhaseNone      uriPhase = iota
	uriPhaseAuthority          // scanning authority before '@': ';' is allowed inside userinfo
	uriPhasePostAt             // '@' observed: ';' and authority stops terminate the URI
)

// uriPhaseMask tracks active URI phases independently as a bitmask so an open
// pre-'@' URI (which allows ';') and an open post-'@' URI (which allows '/')
// never collapse into one another when they overlap at overflow.
type uriPhaseMask uint8

const (
	uriMaskAuthority uriPhaseMask = 1 << iota
	uriMaskPostAt
)

func phaseToMask(phase uriPhase) uriPhaseMask {
	switch phase {
	case uriPhaseAuthority:
		return uriMaskAuthority
	case uriPhasePostAt:
		return uriMaskPostAt
	default:
		return 0
	}
}

// maxPendingPEMHeaderBytes bounds a partial "-----BEGIN ...-----" header
// buffered while waiting for its closing dashes or newline after overflow.
const maxPendingPEMHeaderBytes = len("-----BEGIN ") + 64 + len("-----") + 2

// pemTrack holds one open PEM private key continuation.
type pemTrack struct {
	label      []byte
	headerDone bool
	partialHdr []byte // bounded partial header bytes from "-----BEGIN" when !headerDone
	bodyStart  int    // byte offset right after the closing "-----" of this BEGIN header (when headerDone)
}

// candidate is an unresolved prefix that a complete detector could still
// extend into a secret. When multiple open detectors overlap (e.g. an open
// exact credential overlapping an open PEM block or URI authority), ALL open
// detector continuations are preserved so no secret tail can leak if one
// detector ends before another.
type candidate struct {
	start      int
	end        int
	kind       string
	open       bool
	conts      []credContinuation
	label      []byte
	headerDone bool
	partialHdr []byte
	bodyStart  int
	uriState   uriPhase
	uriMask    uriPhaseMask
	openPEMs   []pemTrack
	openToken  bool
}

func firstMatch(buf []byte, set *credentialSet) (match, bool) {
	var best match
	found := false
	consider := func(m match) {
		if !found || m.start < best.start || (m.start == best.start && m.end > best.end) {
			best = m
			found = true
		}
	}
	for _, rule := range secretRules {
		loc := rule.re.FindIndex(buf)
		if loc == nil {
			continue
		}
		consider(match{start: loc[0], end: loc[1], kind: rule.kind})
	}
	for offset := 0; offset < len(buf); {
		rel := bytes.Index(buf[offset:], uriSchemeSep)
		if rel < 0 {
			break
		}
		colon := offset + rel
		if cand, ok := parseURICandidate(buf, colon, scanComplete); ok && !cand.open {
			consider(match{start: cand.start, end: cand.end, kind: kindURI})
			break
		}
		offset = colon + len(uriSchemeSep)
	}
	if set != nil {
		for _, value := range set.values {
			index := bytes.Index(buf, value)
			if index < 0 {
				continue
			}
			consider(match{start: index, end: index + len(value), kind: kindTeamCred})
		}
	}
	return best, found
}

// candidateAt collects the strongest candidate starting at index (or whose
// URI scheme separator is at index, yielding start < index).
func candidateAt(buf []byte, index int, mode scanMode, set *credentialSet) (candidate, bool) {
	var best candidate
	found := false
	consider := func(next candidate) {
		if !found {
			best = next
			found = true
			return
		}
		if next.start != best.start {
			if next.start < best.start {
				best = next
			}
			return
		}
		if next.kind == kindTeamCred && best.kind != kindTeamCred {
			if next.open || next.end > best.end || (!best.open && next.end >= best.end) {
				prev := best
				best = next
				if prev.open {
					recordOpenDetector(&best, best)
					recordOpenDetector(&best, prev)
				}
			} else if next.open {
				recordOpenDetector(&best, best)
				recordOpenDetector(&best, next)
			}
			return
		}
		if best.kind == kindTeamCred && next.kind != kindTeamCred {
			if !best.open && (next.open || next.end > best.end) {
				best = next
			} else if best.open && next.open {
				recordOpenDetector(&best, best)
				recordOpenDetector(&best, next)
			}
			return
		}
		if next.end > best.end || (next.end == best.end && next.open && !best.open) {
			prev := best
			best = next
			if prev.open {
				recordOpenDetector(&best, best)
				recordOpenDetector(&best, prev)
			}
		} else if best.open && next.open {
			recordOpenDetector(&best, best)
			recordOpenDetector(&best, next)
		}
	}

	if set != nil {
		if credCand, ok := matchExactCandidate(buf, index, mode, set); ok {
			consider(credCand)
		}
	}
	if buf[index] == ':' && index+2 < len(buf) && buf[index+1] == '/' && buf[index+2] == '/' {
		if foundURI, ok := parseURICandidate(buf, index, mode); ok {
			consider(foundURI)
		}
	}
	if buf[index] == '-' && bytes.HasPrefix(buf[index:], pemBeginBytes) {
		if foundPEM, ok := parsePEMCandidate(buf, index); ok {
			consider(foundPEM)
		}
	}
	for _, starter := range starterIndex[buf[index]] {
		if !hasStart(buf, index, starter.sets) {
			continue
		}
		end := tokenSpanEnd(buf, index)
		open := mode == scanStream && end == len(buf)
		consider(candidate{start: index, end: end, kind: starter.kind, open: open, openToken: open})
		break
	}
	return best, found
}

// firstCandidate returns the earliest span a complete detector could still
// accept once more bytes arrive, coalescing any overlapping spans that begin
// strictly inside it so a heuristic starting just before a registered exact
// credential can never consume its prefix and release its tail.
func firstCandidate(buf []byte, mode scanMode, set *credentialSet) (candidate, bool) {
	var best candidate
	found := false
	for index := range len(buf) {
		if cand, ok := candidateAt(buf, index, mode, set); ok {
			best = cand
			found = true
			break
		}
	}
	if !found {
		return candidate{}, false
	}
	return coalesceOverlaps(buf, best, mode, set), true
}

// resolveNextSpan chooses the earliest match or candidate in buf and resolves
// all overlapping spans across start offsets before any bytes are committed.
func resolveNextSpan(buf []byte, mode scanMode, set *credentialSet) (candidate, bool) {
	foundMatch, hasMatch := firstMatch(buf, set)
	foundCandidate, hasCandidate := firstCandidate(buf, mode, set)
	if !hasMatch && !hasCandidate {
		return candidate{}, false
	}
	var chosen candidate
	if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start ||
		(foundCandidate.start == foundMatch.start && (foundCandidate.open || foundCandidate.end >= foundMatch.end))) {
		chosen = foundCandidate
	} else {
		chosen = candidate{
			start: foundMatch.start,
			end:   foundMatch.end,
			kind:  foundMatch.kind,
			open:  false,
		}
	}
	return coalesceOverlaps(buf, chosen, mode, set), true
}

// coalesceOverlaps scans every start offset strictly inside [best.start, best.end)
// so an overlapping exact credential, PEM block, URI authority, or token
// starter starting after best.start extends best AND preserves every still-open
// detector continuation simultaneously.
func coalesceOverlaps(buf []byte, best candidate, mode scanMode, set *credentialSet) candidate {
	if best.end <= best.start {
		best.end = len(buf)
	}
	if best.end > len(buf) {
		best.end = len(buf)
	}
	if best.open {
		recordOpenDetector(&best, best)
	}
	// Also check same-start overlapping detectors (e.g. a URI whose scheme
	// starts at best.start and an exact credential starting at best.start).
	for _, ov := range overlapCandidatesAt(buf, best.start, mode, set) {
		if ov.open {
			if !best.open {
				best.open = true
				best.kind = ov.kind
				if ov.end > best.end {
					best.end = ov.end
				}
			}
			recordOpenDetector(&best, ov)
		}
	}
	for pos := best.start + 1; pos < best.end; pos++ {
		overlaps := overlapCandidatesAt(buf, pos, mode, set)
		if len(overlaps) == 0 {
			continue
		}
		for _, ov := range overlaps {
			if ov.end > best.end {
				best.end = ov.end
				if ov.kind == kindTeamCred {
					best.kind = kindTeamCred
				}
			}
			if ov.open {
				if !best.open {
					best.open = true
					best.kind = ov.kind
					if ov.end > best.end {
						best.end = ov.end
					}
				}
				recordOpenDetector(&best, ov)
			}
		}
	}
	return best
}

// recordOpenDetector merges src's open detector state into dst without
// discarding any already-open detector tracked by dst.
func recordOpenDetector(dst *candidate, src candidate) {
	switch src.kind {
	case kindTeamCred:
		dst.conts = append(dst.conts, src.conts...)
	case kindPEM:
		addPEMTrack(dst, pemTrack{
			label:      src.label,
			headerDone: src.headerDone,
			partialHdr: src.partialHdr,
			bodyStart:  src.bodyStart,
		})
		if dst.kind == kindPEM && src.headerDone && (!dst.headerDone || src.bodyStart > dst.bodyStart) {
			dst.label = src.label
			dst.headerDone = true
			dst.partialHdr = nil
			dst.bodyStart = src.bodyStart
		}
	case kindURI:
		dst.uriMask |= src.uriMask | phaseToMask(src.uriState)
		if dst.uriState == uriPhaseNone {
			dst.uriState = src.uriState
		}
	default:
		dst.openToken = true
	}
}

func addPEMTrack(dst *candidate, track pemTrack) {
	for i := range dst.openPEMs {
		existing := dst.openPEMs[i]
		if existing.headerDone && track.headerDone && bytes.Equal(existing.label, track.label) {
			if track.bodyStart > existing.bodyStart {
				dst.openPEMs[i].bodyStart = track.bodyStart
			}
			return
		}
		if !existing.headerDone && !track.headerDone && bytes.Equal(existing.partialHdr, track.partialHdr) {
			return
		}
	}
	dst.openPEMs = append(dst.openPEMs, track)
}

// overlapCandidatesAt collects EVERY overlapping credential/detector starting
// at pos inside an already-selected span so an exact credential match cannot
// hide an overlapping PEM or URI detector at the same offset.
func overlapCandidatesAt(buf []byte, pos int, mode scanMode, set *credentialSet) []candidate {
	var found []candidate
	if set != nil {
		if credCand, ok := matchExactCandidate(buf, pos, mode, set); ok {
			found = append(found, credCand)
		}
	}
	if buf[pos] == '-' && bytes.HasPrefix(buf[pos:], pemBeginBytes) {
		if foundPEM, ok := parsePEMCandidate(buf, pos); ok {
			found = append(found, foundPEM)
		}
	}
	if buf[pos] == ':' && pos+2 < len(buf) && buf[pos+1] == '/' && buf[pos+2] == '/' {
		if foundURI, ok := parseURICandidate(buf, pos, mode); ok {
			found = append(found, foundURI)
		}
	}
	for _, starter := range starterIndex[buf[pos]] {
		if !hasStart(buf, pos, starter.sets) {
			continue
		}
		end := tokenSpanEnd(buf, pos)
		found = append(found, candidate{start: pos, end: end, kind: starter.kind, open: mode == scanStream && end == len(buf), openToken: mode == scanStream && end == len(buf)})
		break
	}
	return found
}

// matchExactCandidate finds all exact credentials starting at index: complete
// matches and/or open prefixes. During streaming (scanStream) and stream flush
// (scanFlush), open prefixes stay open so a shorter complete credential or
// literal starter cannot cut off a longer credential, and a shutdown flush
// withholds any active exact-credential prefix held during Feed.
func matchExactCandidate(buf []byte, index int, mode scanMode, set *credentialSet) (candidate, bool) {
	remainder := buf[index:]
	var openConts []credContinuation
	longestComplete := 0
	for _, valueIndex := range set.starts[buf[index]] {
		value := set.values[valueIndex]
		if len(remainder) < len(value) {
			if bytes.Equal(remainder, value[:len(remainder)]) {
				openConts = append(openConts, credContinuation{value: value, offset: len(remainder)})
			}
			continue
		}
		if bytes.HasPrefix(remainder, value) && len(value) > longestComplete {
			longestComplete = len(value)
		}
	}
	if len(openConts) > 0 && mode != scanComplete {
		return candidate{
			start: index,
			end:   len(buf),
			kind:  kindTeamCred,
			open:  true,
			conts: openConts,
		}, true
	}
	if longestComplete > 0 {
		return candidate{
			start: index,
			end:   index + longestComplete,
			kind:  kindTeamCred,
			open:  false,
		}, true
	}
	return candidate{}, false
}

func parsePEMCandidate(buf []byte, start int) (candidate, bool) {
	headerStart := start + len(pemBeginBytes)
	if headerStart >= len(buf) {
		return candidate{
			start:      start,
			end:        len(buf),
			kind:       kindPEM,
			open:       true,
			partialHdr: bytes.Clone(buf[start:]),
		}, true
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
		// Reject impossible labels that already exceed the bounded header length
		// or contain invalid label characters.
		partialLabel := buf[headerStart:]
		if len(partialLabel) > maxPEMLabelBytes+len(pemDashBytes) {
			return candidate{}, false
		}
		return candidate{
			start:      start,
			end:        len(buf),
			kind:       kindPEM,
			open:       true,
			partialHdr: bytes.Clone(buf[start:]),
		}, true
	}
	headerEnd := headerStart + closeOffset
	label := buf[headerStart:headerEnd]
	if bytes.IndexAny(label, "\r\n") >= 0 || !bytes.Contains(label, pemPrivateKey) || len(label) > maxPEMLabelBytes {
		return candidate{}, false
	}
	if !validPEMLabel(label) {
		return candidate{}, false
	}
	endMarker := buildPEMEndMarker(label)
	searchFrom := headerEnd + len(pemDashBytes)
	if relative := bytes.Index(buf[searchFrom:], endMarker); relative >= 0 {
		end := searchFrom + relative + len(endMarker)
		return candidate{start: start, end: end, kind: kindPEM, label: bytes.Clone(label), headerDone: true, bodyStart: searchFrom}, true
	}
	return candidate{start: start, end: len(buf), kind: kindPEM, open: true, label: bytes.Clone(label), headerDone: true, bodyStart: searchFrom}, true
}

func validPEMLabel(label []byte) bool {
	for _, b := range label {
		if !((b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == ' ') {
			return false
		}
	}
	return true
}

func buildPEMEndMarker(label []byte) []byte {
	marker := make([]byte, 0, len(pemEndPrefix)+len(label)+len(pemDashBytes))
	marker = append(marker, pemEndPrefix...)
	marker = append(marker, label...)
	marker = append(marker, pemDashBytes...)
	return marker
}

// stepURIState advances the single unified URI authority state machine by one
// byte. It is shared by pre-overflow candidate scanning (parseURICandidate)
// AND post-overflow withheld consumption (advanceWithheld), guaranteeing that
// ';' inside userinfo before '@' never prematurely terminates the URI.
func stepURIState(phase uriPhase, value byte) (next uriPhase, done bool) {
	switch phase {
	case uriPhaseAuthority:
		if value == '/' || isURIAuthorityStop(value) {
			return uriPhaseNone, true
		}
		if value == '@' {
			return uriPhasePostAt, false
		}
		return uriPhaseAuthority, false
	case uriPhasePostAt:
		if isURITerminator(value) {
			return uriPhaseNone, true
		}
		return uriPhasePostAt, false
	default:
		return uriPhaseNone, true
	}
}

// trailingURISchemeStart scans backward over the contiguous scheme-byte run
// ending at end (exclusive) and returns the start index of the earliest valid
// RFC 3986 letter-led URI scheme suffix within that run. Leading non-letter
// scheme-class punctuation or digits (such as diff prefixes "+https", "-https",
// or prose punctuation ".https") are skipped rather than invalidating the
// letter-led scheme suffix that follows. Returns (0, false) if no ASCII letter
// appears in the trailing scheme-byte run.
func trailingURISchemeStart(buf []byte, end int) (int, bool) {
	start := end
	for start > 0 && isSchemeByte(buf[start-1]) {
		start--
	}
	for start < end && !isASCIILetter(buf[start]) {
		start++
	}
	if start < end {
		return start, true
	}
	return 0, false
}

// parseURICandidate implements the single unified URI userinfo grammar shared
// by complete matching (firstMatch), streaming candidate scanning, and
// post-overflow withheld consumption via stepURIState.
func parseURICandidate(buf []byte, colon int, mode scanMode) (candidate, bool) {
	schemeStart, ok := trailingURISchemeStart(buf, colon)
	if !ok {
		return candidate{}, false
	}
	authorityStart := colon + 3
	lastAt := -1
	pos := authorityStart
	phase := uriPhaseAuthority
	for pos < len(buf) {
		current := buf[pos]
		if current == '/' || isURIAuthorityStop(current) {
			break
		}
		if current == '@' {
			lastAt = pos
			phase = uriPhasePostAt
			pos++
			continue
		}
		if lastAt >= 0 {
			nextPhase, done := stepURIState(phase, current)
			if done {
				break
			}
			phase = nextPhase
		}
		pos++
	}
	if lastAt < 0 {
		authority := buf[authorityStart:pos]
		if pos == len(buf) && bytes.IndexByte(authority, ':') >= 0 {
			return candidate{start: schemeStart, end: len(buf), kind: kindURI, open: true, uriState: uriPhaseAuthority, uriMask: uriMaskAuthority}, true
		}
		if pos == len(buf) && mode == scanStream {
			return candidate{start: schemeStart, end: len(buf), kind: kindURI, open: true, uriState: uriPhaseAuthority, uriMask: uriMaskAuthority}, true
		}
		return candidate{}, false
	}
	userinfo := buf[authorityStart:lastAt]
	colonIdx := bytes.IndexByte(userinfo, ':')
	if colonIdx <= 0 || colonIdx+1 >= len(userinfo) {
		return candidate{}, false
	}
	end := pos
	for end < len(buf) {
		_, done := stepURIState(uriPhasePostAt, buf[end])
		if done {
			break
		}
		end++
	}
	open := mode == scanStream && end == len(buf)
	state := uriPhaseNone
	var mask uriPhaseMask
	if open {
		state = uriPhasePostAt
		mask = uriMaskPostAt
	}
	return candidate{start: schemeStart, end: end, kind: kindURI, open: open, uriState: state, uriMask: mask}, true
}

// suffixHold reports how many trailing bytes could still begin a detector.
// For URIs, the scheme before "://" can precede the separator, so a trailing
// ASCII scheme followed by a partial "://" (including zero bytes of "://") is
// held as one unit to preserve deterministic output across chunk splits.
func suffixHold(buf []byte) int {
	hold := uriSuffixHold(buf)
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

func uriSuffixHold(buf []byte) int {
	sepHold := suffixPrefix(buf, uriSchemeSep)
	schemeEnd := len(buf) - sepHold
	if schemeStart, ok := trailingURISchemeStart(buf, schemeEnd); ok {
		return len(buf) - schemeStart
	}
	return sepHold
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

func isURIAuthorityStop(value byte) bool {
	switch value {
	case ' ', '\t', '\r', '\n', '"', '\'', '<', '>', '`', ')', ']', '}', ',':
		return true
	}
	return false
}

func isURITerminator(value byte) bool {
	return value == ';' || isURIAuthorityStop(value)
}
