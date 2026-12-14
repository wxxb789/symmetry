package collector

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxContentTextBytes       = 32 << 10
	MaxStructuredPayloadBytes = 16 << 10
	MaxFilesTouched           = 128
	MaxPathBytes              = 1 << 10
	MaxFileMetadataBytes      = 16 << 10
	MaxFilesTouchedTextBytes  = 4 << 10
	MaxToolNameBytes          = 256
	MaxEntryIDBytes           = 256
	MaxModelBytes             = 128
	MaxHarnessKindBytes       = 64
	MaxHarnessVersionBytes    = 64
	MaxNativeSessionIDBytes   = 256
	MaxRepositorySlugBytes    = 256
	MaxRunIDBytes             = 128
	MaxGitBranchBytes         = 256
	MaxTitleBytes             = 512
	MaxSwitchIDBytes          = 128
	MaxSeedEntryDigests       = 512
	MaxGitProbeOutputBytes    = 64 << 10
	MaxTurnsPerBatch          = 100
	MaxBatchDecompressedBytes = 2 << 20
	MaxBatchCompressedBytes   = 512 << 10
	ToolOutputExcerptBytes    = 4 << 10
	// MaxPGInt32 is the PostgreSQL 32-bit signed integer ceiling (2^31 - 1)
	// enforced on incarnation_seq, turn_seq, seeded_from_incarnation_seq,
	// seeded_up_to_turn_seq, and omitted_bytes.
	MaxPGInt32 = 2147483647
	// MaxSafeWireInteger is the JSON Schema / JS IEEE-754 safe integer ceiling (2^53 - 1).
	MaxSafeWireInteger          = 9007199254740991
	contentTruncationMarker     = "\n[TRUNCATED]\n"
	OmittedStructuredPayloadRaw = `{"omitted":true,"marker":"[OMITTED:OVERSIZED_STRUCTURED_PAYLOAD]"}`
)

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func truncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func tailUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return ""
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// headTailExcerpt returns a head/tail excerpt whose length, marker included,
// never exceeds budget, plus the number of source bytes it dropped.
func headTailExcerpt(s string, budget int) (string, int) {
	if len(s) <= budget {
		return s, 0
	}
	remaining := budget - len(contentTruncationMarker)
	if remaining < 0 {
		remaining = 0
	}
	head := truncateUTF8(s, remaining/2)
	tail := tailUTF8(s, remaining-len(head))
	return head + contentTruncationMarker + tail, len(s) - len(head) - len(tail)
}

// compactJSON is the canonical serialized form of a structured value. The wire
// encoder emits raw payloads with HTML escaping disabled, so these bytes are
// exactly the bytes the decoder measures.
func compactJSON(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return nil, false
	}
	return buffer.Bytes(), true
}

// normalizeTimestamp guarantees that any timestamp emitted into JSON fits
// RFC 3339 year bounds [0000, 9999]; out-of-range native timestamps fall back
// to the provided deterministic fallback (or Unix epoch).
func normalizeTimestamp(ts, fallback time.Time) time.Time {
	if isMarshalableTime(ts) {
		return ts.UTC()
	}
	if isMarshalableTime(fallback) {
		return fallback.UTC()
	}
	return time.Unix(0, 0).UTC()
}

func isMarshalableTime(ts time.Time) bool {
	if ts.IsZero() {
		return false
	}
	year := ts.UTC().Year()
	return year >= 0 && year <= 9999
}

// encodedPayloadBytes is the exact wire length of a structured payload field.
func encodedPayloadBytes(raw json.RawMessage) int {
	compacted, ok := compactJSON(raw)
	if !ok {
		return -1
	}
	return pgJSONBTextBytes(compacted)
}

// pgJSONBTextBytes computes the conservative PostgreSQL `jsonb::text` byte
// length of a validated compact JSON value, matching Control's
// `SymmetryControl.Archive.Wire.pg_jsonb_text_bytes/1`:
//   - PostgreSQL `jsonb::text` inserts a single space after every `:` and `,`
//     separator in objects and arrays (unlike compact JSON).
//   - PostgreSQL `numeric_out` formats IEEE-754 exponent-form floats (e.g.
//     `1e20` -> `100000000000000000000`, `1e-10` -> `0.0000000001`) as plain
//     decimal digits rather than scientific notation.
//
// Returns -1 if raw is not valid JSON.
func pgJSONBTextBytes(raw []byte) int {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	total, err := measurePGJSONBValue(dec)
	if err != nil {
		return -1
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return -1
	}
	return total
}

func measurePGJSONBValue(dec *json.Decoder) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	return measurePGJSONBToken(dec, tok)
}

func measurePGJSONBToken(dec *json.Decoder, tok json.Token) (int, error) {
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			count := 0
			inner := 0
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return 0, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return 0, io.ErrUnexpectedEOF
				}
				keyBytes, err := encodeJSONStringBytes(key)
				if err != nil {
					return 0, err
				}
				valBytes, err := measurePGJSONBValue(dec)
				if err != nil {
					return 0, err
				}
				inner += keyBytes + 2 + valBytes // `key` + `: ` + value
				count++
			}
			endTok, err := dec.Token()
			if err != nil {
				return 0, err
			}
			if d, ok := endTok.(json.Delim); !ok || d != '}' {
				return 0, io.ErrUnexpectedEOF
			}
			if count == 0 {
				return 2, nil
			}
			return 2 + inner + (count-1)*2, nil // `{` + inner + `, `*(count-1) + `}`
		case '[':
			count := 0
			inner := 0
			for dec.More() {
				elemBytes, err := measurePGJSONBValue(dec)
				if err != nil {
					return 0, err
				}
				inner += elemBytes
				count++
			}
			endTok, err := dec.Token()
			if err != nil {
				return 0, err
			}
			if d, ok := endTok.(json.Delim); !ok || d != ']' {
				return 0, io.ErrUnexpectedEOF
			}
			if count == 0 {
				return 2, nil
			}
			return 2 + inner + (count-1)*2, nil // `[` + inner + `, `*(count-1) + `]`
		default:
			return 0, io.ErrUnexpectedEOF
		}
	case string:
		return encodeJSONStringBytes(v)
	case json.Number:
		return pgJSONBNumberBytes(string(v)), nil
	case bool:
		if v {
			return 4, nil
		}
		return 5, nil
	case nil:
		return 4, nil
	default:
		return 0, io.ErrUnexpectedEOF
	}
}

func encodeJSONStringBytes(s string) (int, error) {
	encoded, err := encodeJSON(s)
	if err != nil {
		return 0, err
	}
	return len(encoded), nil
}

func pgJSONBNumberBytes(num string) int {
	// Plain JSON integers (no `.` and no `e`/`E`) are decoded as exact integers
	// by Jason and stay their exact literal length in PostgreSQL jsonb::text
	// (except `-0` which Jason decodes as integer `0` -> 1 byte).
	if !strings.ContainsAny(num, ".eE") {
		if num == "-0" {
			return 1
		}
		return len(num)
	}
	// Any JSON number containing `.` or `e`/`E` is decoded by Control's Jason
	// into an IEEE-754 float64, re-encoded via OTP `:erlang.float_to_binary(f, [:short])`,
	// and stored into PostgreSQL 18 `jsonb` (`numeric_out`). Compute that exact
	// PostgreSQL 18 `jsonb::text` byte width to stay in 1:1 parity with Control
	// (`Wire.pg_jsonb_text_bytes/1`) and live PG 18.6.
	if f, err := strconv.ParseFloat(num, 64); err == nil {
		return pgErlangShortFloatPGBytes(f)
	}
	idx := strings.IndexAny(num, "eE")
	if idx < 0 {
		return len(num)
	}
	exp, err := strconv.Atoi(num[idx+1:])
	if err != nil {
		return len(num)
	}
	return pgDecimalExpandedBytes(num[:idx], exp)
}

// pgErlangShortFloatPGBytes returns the exact PostgreSQL 18 `jsonb::text` byte
// width produced after Control round-trips float64 `f` through Jason
// (`:erlang.float_to_binary(f, [:short])`, OTP 29 Ryu) and PostgreSQL `numeric_out`:
//   - `0.0` / `-0.0` -> PG `0.0` (3 bytes)
//   - `1e1` -> OTP `10.0` -> PG `10.0` (4 bytes)
//   - `1e3` -> OTP `1.0e3` -> PG `1000` (4 bytes)
//   - `1e-3` -> OTP `0.001` -> PG `0.001` (5 bytes)
//   - `1e-20` -> OTP `1.0e-20` -> PG `0.000000000000000000010` (23 bytes)
func pgErlangShortFloatPGBytes(f float64) int {
	if f == 0 {
		// OTP emits `0.0` or `-0.0`; PostgreSQL numeric_out normalizes both to `0.0`.
		return 3
	}
	signBytes := 0
	if f < 0 {
		signBytes = 1
		f = -f
	}
	// Extract shortest decimal significand digits and base-10 exponent from Ryu.
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	eIdx := strings.IndexByte(sci, 'e')
	if eIdx < 0 {
		return signBytes + len(sci)
	}
	exp, err := strconv.Atoi(sci[eIdx+1:])
	if err != nil {
		return signBytes + len(sci)
	}
	mant := sci[:eIdx]
	digits := strings.Replace(mant, ".", "", 1)
	sigLen := len(digits)

	// Replicate OTP `:erlang.float_to_binary(f, [:short])` plain vs scientific
	// selection (erts/emulator/ryu/d2s.c):
	// OTP chooses plain decimal iff `f < 2^53` (9007199254740992.0) AND
	// `plainLen <= sciLen`, where:
	//   - `sciLen = (4 if sigLen==1 else sigLen+2) + len(strconv.Itoa(exp))`
	//     (OTP emits `d.0e<exp>` for 1-digit significand, `d.ddde<exp>` otherwise)
	//   - `plainLen`:
	//     * `exp >= 0` and `exp+1 < sigLen`: `sigLen + 1` (`<int>.<frac>`)
	//     * `exp >= 0` and `exp+1 >= sigLen`: `exp + 3` (`<digits><zeros>.0`)
	//     * `exp < 0`: `2 + (-exp - 1) + sigLen` (`0.<zeros><digits>`)
	// Verified 1:1 against Erlang/OTP 29 across 30,000+ float boundary samples
	// (e.g., `1.2e3`: plain `1200.0`=6 > sci `1.2e3`=5 -> sci -> PG `1200`=4B;
	// `1.2e2`: plain `120.0`=5 == sci `1.2e2`=5 -> plain -> PG `120.0`=5B;
	// `1.0e2`: plain `100.0`=5 == sci `1.0e2`=5 -> plain -> PG `100.0`=5B;
	// `1.0e3`: plain `1000.0`=6 > sci `1.0e3`=5 -> sci -> PG `1000`=4B).
	expLen := len(strconv.Itoa(exp))
	sciLen := sigLen + 2 + expLen
	if sigLen == 1 {
		sciLen = 4 + expLen
	}
	if exp >= 0 {
		if exp+1 < sigLen {
			// Digits span the decimal point (e.g. `12.34`): plain `<int>.<frac>`
			// with no trailing zeros, preserved identically by PG numeric_out.
			return signBytes + sigLen + 1
		}
		plainLen := (exp + 1) + 2
		if f < 9007199254740992.0 && plainLen <= sciLen {
			// OTP emits `<digits><zeros>.0`, preserved identically by PG numeric_out.
			return signBytes + plainLen
		}
		// OTP emits scientific notation (`1.0e3`, `1.2e3`, `1.0e20`, `9.007199254740992e15`);
		// PG numeric_out expands it to exact integer digits without `.0`.
		return signBytes + (exp + 1)
	}

	// Negative exponent (`exp < 0`):
	plainLen := 2 + (-exp - 1) + sigLen
	if plainLen <= sciLen {
		// OTP emits `0.` + (-exp-1) leading zeros + digits; PG preserves verbatim.
		return signBytes + plainLen
	}
	// OTP emits scientific notation:
	// - single significand digit (e.g. `1.0e-20`) has frac_len=1, so PG scale = 1 - exp = -exp + 1
	// - multi-digit significand (e.g. `1.2e-4`) has frac_len=sigLen-1, so PG scale = (sigLen-1) - exp
	fracDigits := sigLen - 1
	if sigLen == 1 {
		fracDigits = 1
	}
	fracScale := fracDigits - exp
	return signBytes + 2 + fracScale
}

func pgDecimalExpandedBytes(mantissa string, exp int) int {
	signBytes := 0
	unsigned := mantissa
	if strings.HasPrefix(unsigned, "-") {
		signBytes = 1
		unsigned = unsigned[1:]
	} else if strings.HasPrefix(unsigned, "+") {
		unsigned = unsigned[1:]
	}
	intPart, fracPart, _ := strings.Cut(unsigned, ".")
	fracScale := len(fracPart) - exp
	if fracScale < 0 {
		fracScale = 0
	}
	allDigits := strings.TrimLeft(intPart+fracPart, "0")
	if allDigits == "" {
		if fracScale > 0 {
			return 2 + fracScale
		}
		return 1
	}
	leadingZeros := len(intPart+fracPart) - len(allDigits)
	decimalPos := len(intPart) + exp - leadingZeros
	if decimalPos <= 0 {
		return signBytes + 2 + fracScale
	}
	if fracScale == 0 {
		return signBytes + decimalPos
	}
	return signBytes + decimalPos + 1 + fracScale
}

func hashHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// normalizeNativeID validates an untrusted native session or owner identifier
// before it enters wire envelopes, outbox stages, or cursor persistence.
// Ordinary provider IDs pass through intact only when they contain no
// whitespace/control/secret-bearing characters and do not change under the
// scrubber; transient scrubber errors propagate so the pass halts cleanly,
// while deterministic failures or modified IDs map to a stable opaque digest.
func normalizeNativeID(scrubber Scrubber, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) <= MaxNativeSessionIDBytes && isSafeNativeID(raw) {
		if scrubber == nil {
			return raw, nil
		}
		scrubbed, err := scrubber.ScrubText(raw)
		if err != nil {
			if errors.Is(err, ErrScrubTransient) {
				return "", err
			}
		} else if scrubbed == raw {
			return raw, nil
		}
	}
	return "id_" + hashHex([]byte("native_id\x00" + raw))[:32], nil
}

func isSafeNativeID(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':', c == '#':
		default:
			return false
		}
	}
	return true
}
