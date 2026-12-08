package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const (
	scissorsDashLine = "------------------------ >8 ------------------------"
	signoffPrefix    = "Signed-off-by: "
	cherryPickPrefix = "(cherry picked from commit "
)

// CleanupMode selects commit or annotated-tag message cleanup behavior.
type CleanupMode uint8

const (
	// CleanupVerbatim (the plain zero value) preserves message bytes unchanged,
	// including whether the message ends with LF.
	CleanupVerbatim CleanupMode = 0
	// CleanupWhitespace strips trailing SP/HT/CR/LF per line, removes leading
	// and trailing empty lines, collapses consecutive empty lines to one, and
	// terminates non-empty output with LF.
	CleanupWhitespace CleanupMode = 1
	// CleanupStrip applies CleanupWhitespace while dropping lines starting at
	// byte 0 with the resolved comment prefix.
	CleanupStrip CleanupMode = 2
	// CleanupScissors discards the first complete scissors cut line and
	// everything after it before applying CleanupWhitespace.
	CleanupScissors CleanupMode = 3
	// CleanupDefault resolves to CleanupWhitespace when no interactive editor
	// participates.
	CleanupDefault CleanupMode = 4
)

// Valid reports whether m is a defined commit [CleanupMode].
func (m CleanupMode) Valid() bool {
	return m <= CleanupDefault
}

// ValidForTag reports whether m is admitted for annotated-tag creation
// (`verbatim`, `whitespace`, or `strip`).
func (m CleanupMode) ValidForTag() bool {
	switch m {
	case CleanupVerbatim, CleanupWhitespace, CleanupStrip:
		return true
	default:
		return false
	}
}

// String returns the canonical name of m.
func (m CleanupMode) String() string {
	switch m {
	case CleanupVerbatim:
		return "verbatim"
	case CleanupWhitespace:
		return "whitespace"
	case CleanupStrip:
		return "strip"
	case CleanupScissors:
		return "scissors"
	case CleanupDefault:
		return "default"
	default:
		return fmt.Sprintf("CleanupMode(%d)", uint8(m))
	}
}

// ParseCleanupMode parses a Git cleanup mode name (`verbatim`, `whitespace`,
// `strip`, `scissors`, or `default`).
func ParseCleanupMode(raw string) (CleanupMode, bool) {
	switch raw {
	case "verbatim":
		return CleanupVerbatim, true
	case "whitespace":
		return CleanupWhitespace, true
	case "strip":
		return CleanupStrip, true
	case "scissors":
		return CleanupScissors, true
	case "default":
		return CleanupDefault, true
	default:
		return 0, false
	}
}

// ValidateCommentPrefix checks that prefix is non-empty and contains neither
// NUL nor LF.
func ValidateCommentPrefix(prefix string) error {
	if prefix == "" {
		return &InvalidCommitOptionsError{
			Option: "CommentPrefix",
			Reason: "comment prefix must not be empty",
		}
	}
	if strings.ContainsAny(prefix, "\x00\n") {
		return &InvalidCommitOptionsError{
			Option: "CommentPrefix",
			Value:  prefix,
			Reason: "comment prefix must not contain NUL or LF",
		}
	}
	return nil
}

// MessageCleanup transforms commit or tag message bytes under mode and
// commentPrefix without publication authority.
type MessageCleanup interface {
	CleanMessage(ctx context.Context, msg []byte, mode CleanupMode, commentPrefix string) ([]byte, error)
}

// MessageCleanupFunc adapts an ordinary function to [MessageCleanup].
type MessageCleanupFunc func(ctx context.Context, msg []byte, mode CleanupMode, commentPrefix string) ([]byte, error)

// CleanMessage invokes f(ctx, msg, mode, commentPrefix), or fails with
// [ErrInvalidCommitOptions] when f is nil.
func (f MessageCleanupFunc) CleanMessage(ctx context.Context, msg []byte, mode CleanupMode, commentPrefix string) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in MessageCleanupFunc.CleanMessage is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{
			Option: "Cleanup",
			Reason: "nil MessageCleanupFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := f(ctx, msg, mode, commentPrefix)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if errors.Is(err, ErrInvalidCommitOptions) || errors.Is(err, ErrMessageFuncFailed) {
			return nil, err
		}
		return nil, &MessageFuncFailedError{
			Role:  "cleanup",
			Cause: err,
		}
	}
	return out, nil
}

func isGitTrailingSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isASCIISpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

func locateScissorsCutOffset(msg []byte, commentPrefix string) int {
	if commentPrefix == "" {
		return len(msg)
	}
	cutLine := commentPrefix + " " + scissorsDashLine + "\n"
	if bytes.HasPrefix(msg, []byte(cutLine)) {
		return 0
	}
	needle := []byte("\n" + cutLine)
	if idx := bytes.Index(msg, needle); idx >= 0 {
		return idx + 1
	}
	return len(msg)
}

func stripspaceBytes(msg []byte, commentPrefix string, dropComments bool) []byte {
	var out []byte
	empties := 0
	for i := 0; i < len(msg); {
		nl := bytes.IndexByte(msg[i:], '\n')
		var line []byte
		if nl >= 0 {
			line = msg[i : i+nl+1]
			i += nl + 1
		} else {
			line = msg[i:]
			i = len(msg)
		}
		if dropComments && len(line) > 0 && bytes.HasPrefix(line, []byte(commentPrefix)) {
			continue
		}
		end := len(line)
		for end > 0 && isGitTrailingSpace(line[end-1]) {
			end--
		}
		if end > 0 {
			if empties > 0 && len(out) > 0 {
				out = append(out, '\n')
			}
			empties = 0
			out = append(out, line[:end]...)
			out = append(out, '\n')
		} else {
			empties++
		}
	}
	return out
}

// CleanMessageBytes applies the built-in [CleanupMode] rules to msg using
// commentPrefix.
func CleanMessageBytes(msg []byte, mode CleanupMode, commentPrefix string) ([]byte, error) {
	if !mode.Valid() {
		return nil, &InvalidCommitOptionsError{
			Option: "CleanupMode",
			Value:  mode.String(),
			Reason: "unknown cleanup mode",
		}
	}
	if mode == CleanupDefault {
		mode = CleanupWhitespace
	}
	switch mode {
	case CleanupVerbatim:
		return bytes.Clone(msg), nil
	case CleanupWhitespace:
		return stripspaceBytes(msg, "", false), nil
	case CleanupStrip:
		if err := ValidateCommentPrefix(commentPrefix); err != nil {
			return nil, err
		}
		return stripspaceBytes(msg, commentPrefix, true), nil
	case CleanupScissors:
		if err := ValidateCommentPrefix(commentPrefix); err != nil {
			return nil, err
		}
		cut := locateScissorsCutOffset(msg, commentPrefix)
		return stripspaceBytes(msg[:cut], "", false), nil
	default:
		return bytes.Clone(msg), nil
	}
}

// IsMessageEmpty reports whether msg is empty under mode: in [CleanupVerbatim]
// mode, any non-zero byte length is non-empty; in all other modes, a message
// containing only ASCII whitespace and `"Signed-off-by: "` lines is empty.
func IsMessageEmpty(msg []byte, mode CleanupMode) bool {
	if mode == CleanupVerbatim {
		return len(msg) == 0
	}
	for i := 0; i < len(msg); {
		nl := bytes.IndexByte(msg[i:], '\n')
		var line []byte
		if nl >= 0 {
			line = msg[i : i+nl]
			i += nl + 1
		} else {
			line = msg[i:]
			i = len(msg)
		}
		if bytes.HasPrefix(line, []byte(signoffPrefix)) {
			continue
		}
		for _, b := range line {
			if !isASCIISpace(b) {
				return false
			}
		}
	}
	return true
}

func isBlankLineBytes(line []byte) bool {
	for _, b := range line {
		if !isASCIISpace(b) {
			return false
		}
	}
	return true
}

func commitSubjectLength(msg []byte) int {
	pos := 0
	for pos < len(msg) {
		nl := bytes.IndexByte(msg[pos:], '\n')
		var line []byte
		var next int
		if nl >= 0 {
			line = msg[pos : pos+nl]
			next = pos + nl + 1
		} else {
			line = msg[pos:]
			next = len(msg)
		}
		if isBlankLineBytes(line) {
			// Subject ends at the start of the first blank line.
			break
		}
		pos = next
	}
	return pos
}

// CheckAmendBody refuses fixup-message creation whose final subject starts with
// `"amend! "` when empty messages are disallowed and the body following the
// subject is empty under [IsMessageEmpty].
func CheckAmendBody(msg []byte, mode CleanupMode, fixupMessage, allowEmptyMessage bool) error {
	if !fixupMessage || allowEmptyMessage || !bytes.HasPrefix(msg, []byte("amend! ")) {
		return nil
	}
	subjLen := commitSubjectLength(msg)
	body := msg[subjLen:]
	if IsMessageEmpty(body, mode) {
		return &EmptyMessageRefusedError{
			MessageKind: EmptyAmendBody,
			Reason:      "empty commit message body for amend! fixup",
		}
	}
	return nil
}

// IgnoredLogMessageBytes returns the count of trailing bytes in msg consisting
// solely of blank lines, comment-prefixed lines, legacy `Conflicts:\n\t...`
// blocks, and any scissors cut-line suffix, used by trailer splicing and
// `core.commentChar=auto` selection.
func IgnoredLogMessageBytes(msg []byte, commentPrefix string) int {
	return ignoredLogMessageBytes(msg, commentPrefix)
}

func ignoredLogMessageBytes(msg []byte, commentPrefix string) int {
	cutoff := locateScissorsCutOffset(msg, commentPrefix)
	boc := -1
	inOldConflicts := false

	for bol := 0; bol < cutoff; {
		nl := bytes.IndexByte(msg[bol:], '\n')
		nextLine := len(msg)
		if nl >= 0 {
			nextLine = bol + nl + 1
		}
		remToCutoff := msg[bol:cutoff]
		if (commentPrefix != "" && bytes.HasPrefix(remToCutoff, []byte(commentPrefix))) || msg[bol] == '\n' {
			if boc < 0 {
				boc = bol
			}
		} else if bytes.HasPrefix(msg[bol:], []byte("Conflicts:\n")) {
			inOldConflicts = true
			if boc < 0 {
				boc = bol
			}
		} else if inOldConflicts && msg[bol] == '\t' {
			// Retained inside trailing legacy Conflicts block.
		} else if boc >= 0 {
			boc = -1
			inOldConflicts = false
		}
		bol = nextLine
	}
	if boc >= 0 {
		return len(msg) - boc
	}
	return len(msg) - cutoff
}

func isTrailerTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-'
}

func findTrailerSeparator(line []byte) int {
	wsFound := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == ':' {
			if !wsFound && bytes.HasPrefix(line[i:], []byte("://")) {
				return -1
			}
			return i
		}
		if !wsFound && isTrailerTokenChar(c) {
			continue
		}
		if i > 0 && (c == ' ' || c == '\t') {
			wsFound = true
			continue
		}
		break
	}
	return -1
}

type msgLineSpan struct {
	start int
	end   int // includes trailing '\n' when present
}

func splitLineSpans(buf []byte) []msgLineSpan {
	var spans []msgLineSpan
	for i := 0; i < len(buf); {
		nl := bytes.IndexByte(buf[i:], '\n')
		if nl >= 0 {
			spans = append(spans, msgLineSpan{start: i, end: i + nl + 1})
			i += nl + 1
		} else {
			spans = append(spans, msgLineSpan{start: i, end: len(buf)})
			i = len(buf)
		}
	}
	return spans
}

// checkConformingFooter returns:
//   - 0: no conforming footer
//   - 1: conforming footer without matching sobLine
//   - 2: conforming footer containing sobLine (not last)
//   - 3: conforming footer whose final trailer equals sobLine
func checkConformingFooter(prefix []byte, sobLine string, commentPrefix string) int {
	if sobLine != "" && len(prefix) == len(sobLine) && string(prefix) == sobLine {
		return 3
	}
	spans := splitLineSpans(prefix)
	if len(spans) == 0 {
		return 0
	}

	// First paragraph is the title and cannot be trailers.
	endOfTitleIdx := len(spans)
	for i, sp := range spans {
		raw := prefix[sp.start:sp.end]
		if commentPrefix != "" && bytes.HasPrefix(raw, []byte(commentPrefix)) {
			continue
		}
		trimmed := bytes.TrimSuffix(raw, []byte("\n"))
		if isBlankLineBytes(trimmed) {
			endOfTitleIdx = i
			break
		}
	}
	if endOfTitleIdx >= len(spans) {
		return 0
	}

	onlySpaces := true
	recognizedPrefix := false
	trailerLines := 0
	nonTrailerLines := 0
	possibleContinuations := 0
	trailerStartSpan := -1

	for idx := len(spans) - 1; idx >= endOfTitleIdx; idx-- {
		raw := prefix[spans[idx].start:spans[idx].end]
		if commentPrefix != "" && bytes.HasPrefix(raw, []byte(commentPrefix)) {
			nonTrailerLines += possibleContinuations
			possibleContinuations = 0
			continue
		}
		trimmed := bytes.TrimSuffix(raw, []byte("\n"))
		if isBlankLineBytes(trimmed) {
			if onlySpaces {
				continue
			}
			nonTrailerLines += possibleContinuations
			if (recognizedPrefix && trailerLines*3 >= nonTrailerLines) ||
				(trailerLines > 0 && nonTrailerLines == 0) {
				trailerStartSpan = idx + 1
			}
			break
		}
		onlySpaces = false

		if bytes.HasPrefix(raw, []byte(signoffPrefix)) || bytes.HasPrefix(raw, []byte(cherryPickPrefix)) {
			trailerLines++
			possibleContinuations = 0
			recognizedPrefix = true
			continue
		}
		if len(trimmed) > 0 && !isASCIISpace(trimmed[0]) && findTrailerSeparator(trimmed) >= 1 {
			trailerLines++
			possibleContinuations = 0
			continue
		}
		if len(trimmed) > 0 && isASCIISpace(trimmed[0]) {
			possibleContinuations++
			continue
		}
		nonTrailerLines += 1 + possibleContinuations
		possibleContinuations = 0
	}

	if trailerStartSpan < 0 || trailerStartSpan >= len(spans) {
		return 0
	}

	// Group folded trailers from trailerStartSpan..len(spans)-1.
	var logicalTrailers []string
	lastWasKeyVal := false
	for idx := trailerStartSpan; idx < len(spans); idx++ {
		raw := prefix[spans[idx].start:spans[idx].end]
		if commentPrefix != "" && bytes.HasPrefix(raw, []byte(commentPrefix)) {
			continue
		}
		trimmed := bytes.TrimSuffix(raw, []byte("\n"))
		if isBlankLineBytes(trimmed) {
			continue
		}
		if lastWasKeyVal && len(raw) > 0 && isASCIISpace(raw[0]) {
			logicalTrailers[len(logicalTrailers)-1] += string(raw)
			continue
		}
		logicalTrailers = append(logicalTrailers, string(raw))
		lastWasKeyVal = findTrailerSeparator(trimmed) >= 1
	}
	if len(logicalTrailers) == 0 {
		return 0
	}
	if sobLine == "" {
		return 1
	}
	foundIdx := -1
	for i, tr := range logicalTrailers {
		if tr == sobLine {
			foundIdx = i
		}
	}
	if foundIdx == len(logicalTrailers)-1 {
		return 3
	}
	if foundIdx >= 0 {
		return 2
	}
	return 1
}

// AppendSignoff appends `"Signed-off-by: Name <Email>\n"` before any trailing
// comment/cut block ignored by cleanup, inserting blank-line separators only
// when no conforming footer exists and avoiding duplicate final identical
// signoff lines.
func AppendSignoff(msg []byte, committer object.Identity, commentPrefix string) []byte {
	sobLine := signoffPrefix + committer.Name + " <" + committer.Email + ">\n"
	out := bytes.Clone(msg)
	ignoreLen := ignoredLogMessageBytes(out, commentPrefix)
	if ignoreLen == 0 && len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	ins := len(out) - ignoreLen
	if ins > 0 && out[ins-1] != '\n' {
		out = spliceAt(out, ins, []byte{'\n'})
		ins++
	}

	footerState := checkConformingFooter(out[:ins], sobLine, commentPrefix)
	var insertBytes []byte
	if footerState == 0 {
		switch {
		case ins == 0:
			insertBytes = append(insertBytes, '\n', '\n')
		case ins == 1 || out[ins-2] != '\n':
			insertBytes = append(insertBytes, '\n')
		}
	}
	if footerState != 3 {
		insertBytes = append(insertBytes, sobLine...)
	}
	if len(insertBytes) == 0 {
		return out
	}
	return spliceAt(out, ins, insertBytes)
}

// AppendOriginLine appends an origin trailer line (such as `"(cherry picked
// from commit <id>)"`) at the end of msg, completing any incomplete final line
// with LF and adding a blank separator line only when no conforming footer
// exists.
func AppendOriginLine(msg []byte, originLine string, commentPrefix string) []byte {
	cleanLine := strings.TrimSuffix(originLine, "\n") + "\n"
	out := bytes.Clone(msg)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	if checkConformingFooter(out, "", commentPrefix) == 0 {
		out = append(out, '\n')
	}
	out = append(out, cleanLine...)
	return out
}

func spliceAt(buf []byte, pos int, insert []byte) []byte {
	res := make([]byte, 0, len(buf)+len(insert))
	res = append(res, buf[:pos]...)
	res = append(res, insert...)
	res = append(res, buf[pos:]...)
	return res
}

// IsUTF8CommitEncoding reports whether encoding denotes UTF-8 (`""`, `"utf-8"`,
// or `"utf8"`, case-insensitively).
func IsUTF8CommitEncoding(encoding string) bool {
	if encoding == "" {
		return true
	}
	if len(encoding) >= 3 && strings.EqualFold(encoding[:3], "utf") {
		rest := encoding[3:]
		rest = strings.TrimPrefix(rest, "-")
		return strings.EqualFold(rest, "8")
	}
	return false
}

func decodeStrictUTF8Rune(b []byte) (cp uint32, width int, valid bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	b0 := b[0]
	switch {
	case b0 < 0x80:
		return uint32(b0), 1, true
	case (b0 & 0xe0) == 0xc0:
		if len(b) < 2 || (b[1]&0xc0) != 0x80 || (b0&0xfe) == 0xc0 {
			return 0, 0, false
		}
		cp = (uint32(b0&0x1f) << 6) | uint32(b[1]&0x3f)
		return cp, 2, !isUnicodeNoncharacter(cp)
	case (b0 & 0xf0) == 0xe0:
		if len(b) < 3 ||
			(b[1]&0xc0) != 0x80 ||
			(b[2]&0xc0) != 0x80 ||
			(b0 == 0xe0 && (b[1]&0xe0) == 0x80) ||
			(b0 == 0xed && (b[1]&0xe0) == 0xa0) {
			return 0, 0, false
		}
		cp = (uint32(b0&0x0f) << 12) | (uint32(b[1]&0x3f) << 6) | uint32(b[2]&0x3f)
		return cp, 3, !isUnicodeNoncharacter(cp)
	case (b0 & 0xf8) == 0xf0:
		if len(b) < 4 ||
			(b[1]&0xc0) != 0x80 ||
			(b[2]&0xc0) != 0x80 ||
			(b[3]&0xc0) != 0x80 ||
			(b0 == 0xf0 && (b[1]&0xf0) == 0x80) ||
			(b0 == 0xf4 && b[1] > 0x8f) ||
			b0 > 0xf4 {
			return 0, 0, false
		}
		cp = (uint32(b0&0x07) << 18) | (uint32(b[1]&0x3f) << 12) | (uint32(b[2]&0x3f) << 6) | uint32(b[3]&0x3f)
		return cp, 4, !isUnicodeNoncharacter(cp)
	default:
		return 0, 0, false
	}
}

func isUnicodeNoncharacter(cp uint32) bool {
	if (cp & 0xfffe) == 0xfffe {
		return true
	}
	return cp >= 0xfdd0 && cp <= 0xfdef
}

// RepairUTF8Bytes validates data against strict UTF-8 (rejecting surrogates,
// overlong sequences, and Unicode noncharacters) and replaces each offending
// byte by its Latin-1 code point encoded as two-byte UTF-8, repeating
// validation across the repaired buffer.
func RepairUTF8Bytes(data []byte) (repaired []byte, changed bool) {
	buf := bytes.Clone(data)
	for pos := 0; pos < len(buf); {
		_, width, ok := decodeStrictUTF8Rune(buf[pos:])
		if ok {
			pos += width
			continue
		}
		changed = true
		c := buf[pos]
		rep := [2]byte{0xc0 + (c >> 6), 0x80 + (c & 0x3f)}
		next := make([]byte, 0, len(buf)+1)
		next = append(next, buf[:pos]...)
		next = append(next, rep[0], rep[1])
		next = append(next, buf[pos+1:]...)
		buf = next
		pos += 2
	}
	return buf, changed
}

// NormalizeHistoryMessage trims leading and trailing Git whitespace (`SP`,
// `HT`, `LF`, `CR`, excluding `VT` and `FF`) and collapses each internal run of
// those four bytes to a single space.
func NormalizeHistoryMessage(raw string) string {
	start := 0
	for start < len(raw) && isGitTrailingSpace(raw[start]) {
		start++
	}
	end := len(raw)
	for end > start && isGitTrailingSpace(raw[end-1]) {
		end--
	}
	if start >= end {
		return ""
	}
	var sb strings.Builder
	sb.Grow(end - start)
	inSpace := false
	for i := start; i < end; i++ {
		b := raw[i]
		if isGitTrailingSpace(b) {
			if !inSpace {
				sb.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		sb.WriteByte(b)
	}
	return sb.String()
}

// CommitContextKind classifies the operation context of a commit for hook
// invocation and generated reflog wording.
type CommitContextKind uint8

const (
	// CommitContextOrdinary selects ordinary commit (`"commit"`, including manual revert conclusion).
	CommitContextOrdinary CommitContextKind = 0
	// CommitContextInitial selects root/initial commit (`"commit (initial)"`).
	CommitContextInitial CommitContextKind = 1
	// CommitContextAmend selects commit amendment (`"commit (amend)"`).
	CommitContextAmend CommitContextKind = 2
	// CommitContextMerge selects manual merge conclusion (`"commit (merge)"`).
	CommitContextMerge CommitContextKind = 3
	// CommitContextCherryPick selects manual cherry-pick conclusion (`"commit (cherry-pick)"`).
	CommitContextCherryPick CommitContextKind = 4
	// CommitContextRebasePick selects manual rebase-pick conclusion (`"commit (rebase)"`).
	CommitContextRebasePick CommitContextKind = 5
)

// Valid reports whether k is a defined [CommitContextKind].
func (k CommitContextKind) Valid() bool {
	return k <= CommitContextRebasePick
}

// DefaultHistoryPrefix returns the native reflog action prefix for k.
func (k CommitContextKind) DefaultHistoryPrefix() string {
	switch k {
	case CommitContextInitial:
		return "commit (initial)"
	case CommitContextAmend:
		return "commit (amend)"
	case CommitContextMerge:
		return "commit (merge)"
	case CommitContextCherryPick:
		return "commit (cherry-pick)"
	case CommitContextRebasePick:
		return "commit (rebase)"
	default:
		return "commit"
	}
}

// String returns the canonical name of k.
func (k CommitContextKind) String() string {
	switch k {
	case CommitContextOrdinary:
		return "ordinary"
	case CommitContextInitial:
		return "initial"
	case CommitContextAmend:
		return "amend"
	case CommitContextMerge:
		return "merge"
	case CommitContextCherryPick:
		return "cherry-pick"
	case CommitContextRebasePick:
		return "rebase"
	default:
		return fmt.Sprintf("CommitContextKind(%d)", uint8(k))
	}
}

// FormatCommitHistoryMessage constructs the reflog message for a commit:
// returning explicitMessage verbatim when non-empty, and otherwise combining
// actionOverride (or kind's default prefix) with `": "` and the first line of
// commitMsg normalized via [NormalizeHistoryMessage].
func FormatCommitHistoryMessage(
	kind CommitContextKind,
	commitMsg []byte,
	actionOverride string,
	explicitMessage string,
) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	prefix := kind.DefaultHistoryPrefix()
	if actionOverride != "" {
		prefix = actionOverride
	}
	firstLine, _, _ := strings.Cut(string(commitMsg), "\n")
	return NormalizeHistoryMessage(prefix + ": " + firstLine)
}

// ReplayHistoryKind identifies the sequencer action recorded in reflog history
// for a created or fast-forward-reused replay commit.
type ReplayHistoryKind string

const (
	// ReplayHistoryCherryPick formats `"cherry-pick: <S>"` (or `"cherry-pick: fast-forward"`).
	ReplayHistoryCherryPick ReplayHistoryKind = "cherry-pick"
	// ReplayHistoryRevert formats `"revert: <S>"`.
	ReplayHistoryRevert ReplayHistoryKind = "revert"
	// ReplayHistoryRebasePick formats `"rebase (pick): <S>"` (or `"rebase: fast-forward"`).
	ReplayHistoryRebasePick ReplayHistoryKind = "rebase (pick)"
	// ReplayHistoryRebaseReword formats `"rebase (reword): <S>"`.
	ReplayHistoryRebaseReword ReplayHistoryKind = "rebase (reword)"
	// ReplayHistoryRebaseEdit formats `"rebase (edit): <S>"`.
	ReplayHistoryRebaseEdit ReplayHistoryKind = "rebase (edit)"
	// ReplayHistoryRebaseSquash formats `"rebase (squash): <S>"`.
	ReplayHistoryRebaseSquash ReplayHistoryKind = "rebase (squash)"
	// ReplayHistoryRebaseFixup formats `"rebase (fixup): <S>"`.
	ReplayHistoryRebaseFixup ReplayHistoryKind = "rebase (fixup)"
	// ReplayHistoryRebaseMerge formats `"rebase (merge): <S>"`.
	ReplayHistoryRebaseMerge ReplayHistoryKind = "rebase (merge)"
	// ReplayHistoryRebaseContinue formats `"rebase (continue): <S>"`.
	ReplayHistoryRebaseContinue ReplayHistoryKind = "rebase (continue)"
	// ReplayHistoryAM formats `"am: <S>"`.
	ReplayHistoryAM ReplayHistoryKind = "am"
)

// FormatReplayHistoryMessage formats the reflog history string for a sequencer
// step.
func FormatReplayHistoryMessage(
	kind ReplayHistoryKind,
	commitMsg []byte,
	fastForward bool,
	actionOverride string,
	explicitMessage string,
) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	if fastForward {
		prefix := string(kind)
		if strings.HasPrefix(prefix, "rebase") {
			prefix = "rebase"
		}
		if actionOverride != "" {
			prefix = actionOverride
		}
		return NormalizeHistoryMessage(prefix + ": fast-forward")
	}
	prefix := string(kind)
	if actionOverride != "" {
		prefix = actionOverride
	}
	firstLine, _, _ := strings.Cut(string(commitMsg), "\n")
	return NormalizeHistoryMessage(prefix + ": " + firstLine)
}

// FormatRebaseStartHistoryMessage formats `"rebase (start): checkout
// <ontoSpelling>"`.
func FormatRebaseStartHistoryMessage(ontoSpelling, actionOverride, explicitMessage string) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	prefix := "rebase (start)"
	if actionOverride != "" {
		prefix = actionOverride + " (start)"
	}
	return NormalizeHistoryMessage(prefix + ": checkout " + ontoSpelling)
}

// FormatRebaseResetHistoryMessage formats `"rebase (reset): '<label>'"`.
func FormatRebaseResetHistoryMessage(resetArg, actionOverride, explicitMessage string) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	prefix := "rebase (reset)"
	if actionOverride != "" {
		prefix = actionOverride + " (reset)"
	}
	return NormalizeHistoryMessage(prefix + ": '" + resetArg + "'")
}

// FormatRebaseLabelHistoryMessage formats `"rebase (label) '<label>'"`.
func FormatRebaseLabelHistoryMessage(labelName, actionOverride, explicitMessage string) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	prefix := "rebase (label)"
	if actionOverride != "" {
		prefix = actionOverride + " (label)"
	}
	return NormalizeHistoryMessage(prefix + " '" + labelName + "'")
}

// FormatRebaseFinishHistoryMessages returns the separate branch reflog message
// (`"rebase (finish): <fullBranch> onto <fullOntoID>"`) and HEAD reflog message
// (`"rebase (finish): returning to <fullBranch>"`) for a completed rebase.
func FormatRebaseFinishHistoryMessages(
	fullBranchName string,
	ontoID object.ID,
	actionOverride string,
	explicitMessage string,
) (branchMsg string, headMsg string) {
	if explicitMessage != "" {
		return explicitMessage, explicitMessage
	}
	prefix := "rebase (finish)"
	if actionOverride != "" {
		prefix = actionOverride + " (finish)"
	}
	branchMsg = NormalizeHistoryMessage(prefix + ": " + fullBranchName + " onto " + ontoID.String())
	headMsg = NormalizeHistoryMessage(prefix + ": returning to " + fullBranchName)
	return branchMsg, headMsg
}

// FormatRebaseUpdateRefHistoryMessage returns `"rewritten during rebase"` (or
// explicitMessage when non-empty) for an `update-ref` target.
func FormatRebaseUpdateRefHistoryMessage(explicitMessage string) string {
	if explicitMessage != "" {
		return explicitMessage
	}
	return "rewritten during rebase"
}

// FormatRevertMessage constructs the default commit message for reverting
// revertedID: `"Revert \"<S>\"\n\nThis reverts commit <H>.\n"`, substituting
// `"Reapply \""` when subject starts with a single non-nested `"Revert \""`,
// and appending `", reversing\nchanges made to <P>.\n"` when reverting a merge
// commit against mainlineParentID.
func FormatRevertMessage(subject string, revertedID object.ID, isMerge bool, mainlineParentID object.ID) []byte {
	var buf bytes.Buffer
	if after, ok := strings.CutPrefix(subject, `Revert "`); ok && !strings.HasPrefix(after, `Revert "`) {
		buf.WriteString(`Reapply "`)
		buf.WriteString(after)
		buf.WriteByte('\n')
	} else {
		buf.WriteString(`Revert "`)
		buf.WriteString(subject)
		buf.WriteString("\"\n")
	}
	buf.WriteString("\nThis reverts commit ")
	buf.WriteString(revertedID.String())
	if isMerge {
		buf.WriteString(", reversing\nchanges made to ")
		buf.WriteString(mainlineParentID.String())
	}
	buf.WriteString(".\n")
	return buf.Bytes()
}

// SquashTemplateEntry describes one commit's message contribution to a combined
// squash/fixup template buffer.
type SquashTemplateEntry struct {
	Message  []byte
	IsSquash bool
	// ReplaceAll (-C / -c on fixup) skips all preceding non-squash messages
	// unless a squash already appeared earlier in the chain.
	ReplaceAll bool
	// SkipPlain marks a plain fixup whose message is skipped from the combined
	// result.
	SkipPlain bool
}

func appendCommentedLinesAvoidDouble(buf *bytes.Buffer, data []byte, commentPrefix string) {
	s := data
	cpBytes := []byte(commentPrefix)
	for len(s) > 0 && bytes.HasPrefix(s, cpBytes) {
		nl := bytes.IndexByte(s, '\n')
		if nl < 0 {
			buf.Write(s)
			return
		}
		buf.Write(s[:nl+1])
		s = s[nl+1:]
	}
	for len(s) > 0 {
		nl := bytes.IndexByte(s, '\n')
		var line []byte
		hasLF := false
		if nl < 0 {
			line = s
			s = nil
		} else {
			line = s[:nl]
			s = s[nl+1:]
			hasLF = true
		}
		buf.WriteString(commentPrefix)
		if len(line) > 0 {
			buf.WriteByte(' ')
			buf.Write(line)
		}
		if hasLF {
			buf.WriteByte('\n')
		}
	}
}

// FormatSquashTemplateMessage constructs the C-locale `message-squash` buffer
// for a chain of combined commits (`# This is a combination of N commits.`, `#
// This is the 1st commit message:` / `# The 1st commit message will be
// skipped:`, `# This is the commit message #k:` / `# The commit message #k will
// be skipped:`), commenting out skipped sections and
// `fixup!`/`squash!`/`amend!` subjects before strip cleanup.
func FormatSquashTemplateMessage(entries []SquashTemplateEntry, commentPrefix string) []byte {
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	if len(entries) == 0 {
		return nil
	}
	skipEntry := make([]bool, len(entries))
	seenSquash := false
	for i, e := range entries {
		if i == 0 {
			continue
		}
		if e.IsSquash {
			seenSquash = true
			continue
		}
		if e.SkipPlain {
			skipEntry[i] = true
			continue
		}
		if e.ReplaceAll && !seenSquash {
			for j := 0; j < i; j++ {
				skipEntry[j] = true
			}
		}
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s This is a combination of %d commits.\n", commentPrefix, len(entries))
	seenSquashSoFar := false
	for i, e := range entries {
		if i > 0 {
			buf.WriteByte('\n')
		}
		if i == 0 {
			if skipEntry[0] {
				fmt.Fprintf(&buf, "%s The 1st commit message will be skipped:\n\n", commentPrefix)
			} else {
				fmt.Fprintf(&buf, "%s This is the 1st commit message:\n\n", commentPrefix)
			}
		} else {
			if skipEntry[i] {
				fmt.Fprintf(&buf, "%s The commit message #%d will be skipped:\n\n", commentPrefix, i+1)
			} else {
				fmt.Fprintf(&buf, "%s This is the commit message #%d:\n\n", commentPrefix, i+1)
			}
		}

		body := e.Message
		if skipEntry[i] {
			appendCommentedLinesAvoidDouble(&buf, body, commentPrefix)
		} else {
			commentSubjLen := 0
			if i > 0 {
				if bytes.HasPrefix(body, []byte("amend!")) ||
					((e.IsSquash || seenSquashSoFar) &&
						(bytes.HasPrefix(body, []byte("squash!")) || bytes.HasPrefix(body, []byte("fixup!")))) {
					commentSubjLen = commitSubjectLength(body)
				}
			}
			if commentSubjLen > 0 {
				appendCommentedLinesAvoidDouble(&buf, body[:commentSubjLen], commentPrefix)
				buf.Write(body[commentSubjLen:])
			} else {
				buf.Write(body)
			}
		}
		if len(body) > 0 && body[len(body)-1] != '\n' {
			buf.WriteByte('\n')
		}
		if i > 0 && e.IsSquash {
			seenSquashSoFar = true
		}
	}
	return buf.Bytes()
}

// AppendConflictsHint formats `MERGE_MSG` bytes by ensuring trailing LF
// termination on non-empty msg and appending, when conflictPaths is non-empty,
// the commented scissors cut-line block (when cleanupMode == [CleanupScissors])
// followed by `<commentPrefix> Conflicts:\n` and `<commentPrefix>\t<path>\n`
// lines in sorted index byte order.
func AppendConflictsHint(
	msg []byte,
	conflictPaths []string,
	commentPrefix string,
	cleanupMode CleanupMode,
) []byte {
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	var buf bytes.Buffer
	buf.Write(msg)
	if len(msg) > 0 && msg[len(msg)-1] != '\n' {
		buf.WriteByte('\n')
	}
	if len(conflictPaths) == 0 {
		return buf.Bytes()
	}
	sorted := slices.Clone(conflictPaths)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	if cleanupMode == CleanupScissors {
		buf.WriteByte('\n')
		fmt.Fprintf(&buf, "%s %s\n", commentPrefix, scissorsDashLine)
		fmt.Fprintf(&buf, "%s Do not modify or remove the line above.\n", commentPrefix)
		fmt.Fprintf(&buf, "%s Everything below it will be ignored.\n", commentPrefix)
		buf.WriteString(commentPrefix)
	}
	buf.WriteByte('\n')
	fmt.Fprintf(&buf, "%s Conflicts:\n", commentPrefix)
	for _, p := range sorted {
		if p == "" {
			continue
		}
		raw := "\t" + p + "\n"
		for len(raw) > 0 {
			nl := strings.IndexByte(raw, '\n')
			var chunk string
			if nl >= 0 {
				chunk = raw[:nl+1]
				raw = raw[nl+1:]
			} else {
				chunk = raw + "\n"
				raw = ""
			}
			buf.WriteString(commentPrefix)
			if chunk[0] != '\n' && chunk[0] != '\t' {
				buf.WriteByte(' ')
			}
			buf.WriteString(chunk)
		}
	}
	return buf.Bytes()
}
