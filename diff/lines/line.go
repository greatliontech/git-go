package lines

import (
	"bytes"
	"hash/maphash"
	"strings"
)

// DefaultMaxComparisonSize is the default maximum byte size (1023 MiB =
// 1072693248 bytes) bounding text line comparison.
const DefaultMaxComparisonSize int64 = 1024 * 1024 * 1023

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

var lineHashSeed = maphash.MakeSeed()

// WhitespaceFlags configures line-identity whitespace normalization and
// blank-line suppression.
type WhitespaceFlags uint32

const (
	// WhitespaceNone performs exact byte comparison including terminal LF.
	WhitespaceNone WhitespaceFlags = 0
	// IgnoreAllSpace (-w / --ignore-all-space) ignores all ASCII whitespace
	// bytes (' ', '\t', '\r', '\n') when comparing line identities.
	IgnoreAllSpace WhitespaceFlags = 1 << 0
	// IgnoreSpaceChange (-b / --ignore-space-change) equates non-empty interior
	// runs of ASCII whitespace bytes and ignores trailing whitespace.
	IgnoreSpaceChange WhitespaceFlags = 1 << 1
	// IgnoreSpaceAtEOL (--ignore-space-at-eol) ignores trailing ASCII
	// whitespace bytes while keeping interior bytes unchanged.
	IgnoreSpaceAtEOL WhitespaceFlags = 1 << 2
	// IgnoreCRAtEOL (--ignore-cr-at-eol) ignores a CR immediately preceding a
	// terminal LF and equates a missing final LF when comparing line identities,
	// while keeping a lone CR at the end of an incomplete line significant.
	IgnoreCRAtEOL WhitespaceFlags = 1 << 3
	// IgnoreBlankLines (--ignore-blank-lines) marks edits whose added and
	// removed lines are all blank as ignorable during hunk construction.
	IgnoreBlankLines WhitespaceFlags = 1 << 4

	whitespaceIdentityMask = IgnoreAllSpace | IgnoreSpaceChange | IgnoreSpaceAtEOL | IgnoreCRAtEOL
	whitespaceKnownMask    = whitespaceIdentityMask | IgnoreBlankLines
)

// HasIdentityFlags reports whether f includes any identity-comparison
// whitespace flag (IgnoreAllSpace, IgnoreSpaceChange, IgnoreSpaceAtEOL, or
// IgnoreCRAtEOL).
func (f WhitespaceFlags) HasIdentityFlags() bool {
	return f&whitespaceIdentityMask != 0
}

// EffectiveIdentityFlag returns the single strongest identity flag in f
// following Git's precedence: IgnoreAllSpace > IgnoreSpaceChange >
// IgnoreSpaceAtEOL > IgnoreCRAtEOL.
func (f WhitespaceFlags) EffectiveIdentityFlag() WhitespaceFlags {
	switch {
	case f&IgnoreAllSpace != 0:
		return IgnoreAllSpace
	case f&IgnoreSpaceChange != 0:
		return IgnoreSpaceChange
	case f&IgnoreSpaceAtEOL != 0:
		return IgnoreSpaceAtEOL
	case f&IgnoreCRAtEOL != 0:
		return IgnoreCRAtEOL
	default:
		return WhitespaceNone
	}
}

// Line represents a single diff line from an input byte sequence, retaining its
// original raw bytes, whether it ends in LF, its computed 64-bit identity hash,
// and its assigned equivalence class.
type Line struct {
	// Raw holds the exact original bytes of the line, including its terminal
	// '\n' when present.
	Raw string
	// Hash is the 64-bit identity hash computed by the active IdentityRule.
	Hash uint64
	// Class is the zero-based equivalence class assigned across the old and new
	// line sequences in first-seen order.
	Class int
	// classifyDigest records the deterministic non-zero digest of the joint
	// ClassifyLines invocation that populated Hash and Class across old and new.
	classifyDigest uint64
}

// HasFinalLF reports whether l ends with a terminal '\n' byte.
func (l Line) HasFinalLF() bool {
	return len(l.Raw) > 0 && l.Raw[len(l.Raw)-1] == '\n'
}

// ContentWithoutLF returns l.Raw without its terminal '\n' when present.
func (l Line) ContentWithoutLF() string {
	if l.HasFinalLF() {
		return l.Raw[:len(l.Raw)-1]
	}
	return l.Raw
}

// IdentityRule defines the equivalence relation and hash function used to
// classify lines before running a line-diff Algorithm.
type IdentityRule interface {
	// Hash returns a 64-bit hash of line consistent with Equal (Equal(a, b)
	// implies Hash(a) == Hash(b)).
	Hash(line string) uint64
	// Equal reports whether lines a and b belong to the same equivalence class.
	Equal(a, b string) bool
}

// ExactIdentity returns the default IdentityRule where line identity is exact
// byte equality including the terminal LF.
func ExactIdentity() IdentityRule {
	return whitespaceIdentityRule{flag: WhitespaceNone}
}

// IsExactIdentity reports whether rule is nil or the standard [ExactIdentity]
// rule (`WhitespaceIdentity(WhitespaceNone)`).
func IsExactIdentity(rule IdentityRule) bool {
	if rule == nil {
		return true
	}
	r, ok := rule.(whitespaceIdentityRule)
	return ok && r.flag == WhitespaceNone
}

// WhitespaceIdentity returns the standard whitespace [IdentityRule] for flags,
// using [WhitespaceFlags.EffectiveIdentityFlag] when multiple flags are combined.
func WhitespaceIdentity(flags WhitespaceFlags) IdentityRule {
	return whitespaceIdentityRule{flag: flags.EffectiveIdentityFlag()}
}

// WhitespaceFlagsOf reports the effective [WhitespaceFlags] of rule when rule
// is nil or was constructed by [ExactIdentity] or [WhitespaceIdentity].
func WhitespaceFlagsOf(rule IdentityRule) (WhitespaceFlags, bool) {
	if rule == nil {
		return WhitespaceNone, true
	}
	r, ok := rule.(whitespaceIdentityRule)
	if !ok {
		return 0, false
	}
	return r.flag, true
}

type whitespaceIdentityRule struct {
	flag WhitespaceFlags
}

func (r whitespaceIdentityRule) Hash(line string) uint64 {
	return hashLineForFlag(line, r.flag)
}

func (r whitespaceIdentityRule) Equal(a, b string) bool {
	return RecordsMatch(a, b, r.flag)
}

// IsGitSpace reports whether b is in Git's 4-byte ASCII whitespace set: HT
// ('\t'), LF ('\n'), CR ('\r'), or space (' '), excluding VT ('\v'), FF ('\f'),
// and Unicode whitespace.
func IsGitSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// IsBlankLine reports whether line is blank under flags: length at most 1 when
// no identity whitespace flag is set, or consisting entirely of bytes in
// IsGitSpace when any identity whitespace flag is set.
func IsBlankLine(line string, flags WhitespaceFlags) bool {
	if !flags.HasIdentityFlags() {
		return len(line) <= 1
	}
	return IsWhitespaceOnlyLine(line)
}

// IsWhitespaceOnlyLine reports whether line consists solely of Git whitespace
// bytes (' ', '\t', '\r', '\n') used by --function-context.
func IsWhitespaceOnlyLine(line string) bool {
	for i := 0; i < len(line); i++ {
		if !IsGitSpace(line[i]) {
			return false
		}
	}
	return true
}

// SplitLines splits data into diff lines in byte order, where each line is a
// non-empty byte sequence ending at and including its first '\n', or the final
// non-empty byte sequence without '\n'. Empty input yields nil and a final '\n'
// produces no extra empty line.
func SplitLines(data []byte) []Line {
	if len(data) == 0 {
		return nil
	}
	all := string(data)
	n := strings.Count(all, "\n")
	if all[len(all)-1] != '\n' {
		n++
	}
	out := make([]Line, 0, n)
	for len(all) > 0 {
		if idx := strings.IndexByte(all, '\n'); idx >= 0 {
			out = append(out, Line{Raw: all[:idx+1]})
			all = all[idx+1:]
		} else {
			out = append(out, Line{Raw: all})
			break
		}
	}
	return out
}

// SplitAndClassifyLines splits oldBytes and newBytes into diff lines and
// assigns Hash and sequential equivalence Class IDs across both sequences using
// rule (or ExactIdentity when rule is nil).
func SplitAndClassifyLines(oldBytes, newBytes []byte, rule IdentityRule) (oldLines, newLines []Line) {
	oldLines = SplitLines(oldBytes)
	newLines = SplitLines(newBytes)
	ClassifyLines(oldLines, newLines, rule)
	return oldLines, newLines
}

// ClassifyLines populates Hash and sequential first-seen equivalence Class IDs
// on oldLines and newLines using rule (or ExactIdentity() when rule is nil).
func ClassifyLines(oldLines, newLines []Line, rule IdentityRule) {
	if rule == nil {
		rule = ExactIdentity()
	}
	total := len(oldLines) + len(newLines)
	if total == 0 {
		return
	}

	digest := fnvOffset64
	mixUint64 := func(v uint64) {
		digest ^= v
		digest ^= digest >> 33
		digest *= fnvPrime64
		digest ^= digest >> 33
	}
	mixUint64(uint64(len(oldLines)))
	mixUint64(uint64(len(newLines)))

	capHint := max(len(oldLines), len(newLines))
	if IsExactIdentity(rule) {
		type exactClass struct {
			class int
			hash  uint64
		}
		byRaw := make(map[string]exactClass, capHint)
		nextClass := 0
		classifyExact := func(seq []Line) {
			for i := range seq {
				raw := seq[i].Raw
				ec, exists := byRaw[raw]
				if !exists {
					ec = exactClass{
						class: nextClass,
						hash:  maphash.String(lineHashSeed, raw),
					}
					nextClass++
					byRaw[raw] = ec
				}
				seq[i].Hash = ec.hash
				seq[i].Class = ec.class
				mixUint64(uint64(len(raw)))
				mixUint64(ec.hash)
				mixUint64(uint64(ec.class))
			}
		}
		classifyExact(oldLines)
		classifyExact(newLines)
	} else {
		type classEntry struct {
			raw   string
			class int
			next  int
		}
		firstByHash := make(map[uint64]int, capHint)
		entries := make([]classEntry, 0, capHint/2+1)
		nextClass := 0
		classifySlice := func(seq []Line) {
			for i := range seq {
				raw := seq[i].Raw
				h := rule.Hash(raw)
				seq[i].Hash = h

				foundClass := -1
				head, exists := firstByHash[h]
				if exists {
					for idx := head; idx >= 0; idx = entries[idx].next {
						if rule.Equal(entries[idx].raw, raw) {
							foundClass = entries[idx].class
							break
						}
					}
				}
				if foundClass < 0 {
					foundClass = nextClass
					nextClass++
					prev := -1
					if exists {
						prev = head
					}
					entries = append(entries, classEntry{
						raw:   raw,
						class: foundClass,
						next:  prev,
					})
					firstByHash[h] = len(entries) - 1
				}

				seq[i].Class = foundClass
				mixUint64(uint64(len(raw)))
				mixUint64(maphash.String(lineHashSeed, raw))
				mixUint64(h)
				mixUint64(uint64(foundClass))
			}
		}
		classifySlice(oldLines)
		classifySlice(newLines)
	}

	if digest == 0 {
		digest = 1
	}
	for i := range oldLines {
		oldLines[i].classifyDigest = digest
	}
	for i := range newLines {
		newLines[i].classifyDigest = digest
	}
}

// TrimCommonTail removes an identical trailing complete-line suffix beyond a
// 4 KiB safety margin (preserving trailing lines immediately after the last
// change for boundary compaction and indentation heuristics), retaining bytes
// through the first '\n' inside the trimmed region so both retained prefixes
// end on a complete line boundary and preserve original 0-based line
// coordinates.
func TrimCommonTail(a, b []byte) (aRetained, bRetained []byte) {
	const blockSize = 4096
	maxCommon := min(len(a), len(b))
	if maxCommon <= blockSize {
		return a, b
	}

	// Scan backwards in 4 KiB chunks to measure the identical trailing byte suffix.
	common := 0
	for common+blockSize <= maxCommon &&
		bytes.Equal(a[len(a)-common-blockSize:len(a)-common], b[len(b)-common-blockSize:len(b)-common]) {
		common += blockSize
	}
	for common < maxCommon && a[len(a)-1-common] == b[len(b)-1-common] {
		common++
	}
	// Preserve one 4 KiB safety margin of common suffix so downstream boundary
	// compaction and indent heuristics still see lines immediately following edits.
	if common <= blockSize {
		return a, b
	}
	trimmable := common - blockSize

	// Keep bytes through the first '\n' inside the trimmable tail so the cut
	// lands cleanly on a complete line boundary on both sides.
	tailStart := len(a) - trimmable
	nl := bytes.IndexByte(a[tailStart:], '\n')
	if nl < 0 || nl+1 >= trimmable {
		return a, b
	}
	cut := trimmable - (nl + 1)
	return a[:len(a)-cut], b[:len(b)-cut]
}

// RecordsMatch compares two raw line strings under flags, preserving the
// distinction between a trailing carriage return at LF and a lone carriage
// return on an incomplete final line.
func RecordsMatch(a, b string, flags WhitespaceFlags) bool {
	if a == b {
		return true
	}
	switch flags.EffectiveIdentityFlag() {
	case WhitespaceNone:
		return false
	case IgnoreCRAtEOL:
		return stripCRLFEOL(a) == stripCRLFEOL(b)
	case IgnoreSpaceAtEOL:
		return stripTrailingGitSpace(a) == stripTrailingGitSpace(b)
	case IgnoreSpaceChange:
		return matchIgnoreSpaceChange(a, b)
	case IgnoreAllSpace:
		return matchIgnoreAllSpace(a, b)
	default:
		return false
	}
}

func stripCRLFEOL(s string) string {
	if len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
		if len(s) > 0 && s[len(s)-1] == '\r' {
			s = s[:len(s)-1]
		}
	}
	return s
}

func stripTrailingGitSpace(s string) string {
	end := len(s)
	for end > 0 && IsGitSpace(s[end-1]) {
		end--
	}
	return s[:end]
}

func matchIgnoreSpaceChange(a, b string) bool {
	a = stripTrailingGitSpace(a)
	b = stripTrailingGitSpace(b)
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		if IsGitSpace(a[ia]) && IsGitSpace(b[ib]) {
			for ia < len(a) && IsGitSpace(a[ia]) {
				ia++
			}
			for ib < len(b) && IsGitSpace(b[ib]) {
				ib++
			}
			continue
		}
		if a[ia] != b[ib] {
			return false
		}
		ia++
		ib++
	}
	return ia == len(a) && ib == len(b)
}

func matchIgnoreAllSpace(a, b string) bool {
	ia, ib := 0, 0
	for {
		for ia < len(a) && IsGitSpace(a[ia]) {
			ia++
		}
		for ib < len(b) && IsGitSpace(b[ib]) {
			ib++
		}
		if ia == len(a) || ib == len(b) {
			return ia == len(a) && ib == len(b)
		}
		if a[ia] != b[ib] {
			return false
		}
		ia++
		ib++
	}
}

func hashLineForFlag(s string, flag WhitespaceFlags) uint64 {
	switch flag {
	case WhitespaceNone:
		return maphash.String(lineHashSeed, s)
	case IgnoreCRAtEOL:
		return maphash.String(lineHashSeed, stripCRLFEOL(s))
	case IgnoreSpaceAtEOL:
		return maphash.String(lineHashSeed, stripTrailingGitSpace(s))
	case IgnoreSpaceChange:
		trimmed := stripTrailingGitSpace(s)
		h := fnvOffset64
		for i := 0; i < len(trimmed); {
			if IsGitSpace(trimmed[i]) {
				for i < len(trimmed) && IsGitSpace(trimmed[i]) {
					i++
				}
				h ^= uint64(' ')
				h *= fnvPrime64
				continue
			}
			h ^= uint64(trimmed[i])
			h *= fnvPrime64
			i++
		}
		return h
	case IgnoreAllSpace:
		h := fnvOffset64
		for i := 0; i < len(s); i++ {
			if IsGitSpace(s[i]) {
				continue
			}
			h ^= uint64(s[i])
			h *= fnvPrime64
		}
		return h
	default:
		return maphash.String(lineHashSeed, s)
	}
}
