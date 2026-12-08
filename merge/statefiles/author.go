package statefiles

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
)

// FormatSequencerAuthorDate formats an [object.RecordedTime] as `"@<seconds>
// <±HHMM>"` for sequencer `author-script` files.
func FormatSequencerAuthorDate(when object.RecordedTime) string {
	sign := '+'
	off := int(when.OffsetMinutes)
	if off < 0 {
		sign = '-'
		off = -off
	}
	hh := off / 60
	mm := off % 60
	return fmt.Sprintf("@%d %c%02d%02d", when.Seconds, sign, hh, mm)
}

// FormatAuthorScript encodes s as the three LF-terminated assignments
// `GIT_AUTHOR_NAME='...'`, `GIT_AUTHOR_EMAIL='...'`, and
// `GIT_AUTHOR_DATE='...'` in exact order, using literal `!` inside single
// quotes when amGrammar is false (sequencer/rebase-merge) and `'\!'` when
// amGrammar is true (`am`/rebase-apply).
func FormatAuthorScript(s AuthorScript, amGrammar bool) ([]byte, error) {
	vals := [3]string{s.Name, s.Email, s.Date}
	for i, v := range vals {
		if strings.IndexByte(v, 0) >= 0 || strings.IndexByte(v, '\n') >= 0 || strings.IndexByte(v, '\r') >= 0 {
			return nil, &InvalidOptionsError{
				Field:  expectedAuthorKeys[i],
				Reason: "author-script value must not contain NUL, CR, or LF bytes",
			}
		}
	}
	var buf bytes.Buffer
	for i, key := range expectedAuthorKeys {
		buf.WriteString(key)
		buf.WriteByte('=')
		if amGrammar {
			buf.WriteString(quote.SQQuote(vals[i]))
		} else {
			buf.WriteString(encodeSequencerSingleQuoted(vals[i]))
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func encodeSequencerSingleQuoted(s string) string {
	var sb strings.Builder
	sb.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			sb.WriteString(`'\''`)
		} else {
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

var expectedAuthorKeys = [3]string{
	"GIT_AUTHOR_NAME",
	"GIT_AUTHOR_EMAIL",
	"GIT_AUTHOR_DATE",
}

// ParseAuthorScript decodes a native author-script state file strictly as data
// without invoking a shell.
//
// The input must consist of the three LF-terminated assignments
// GIT_AUTHOR_NAME='...', GIT_AUTHOR_EMAIL='...', and GIT_AUTHOR_DATE='...' in
// exact order. When amGrammar is false (sequencer/rebase-merge), only `\'`
// single-quote escapes are accepted outside single quotes; when amGrammar is
// true (am/rebase-apply), both `\'` and `\!` escapes are accepted outside
// single quotes. Any unquoted token, double-quoted string, command
// substitution, extra/missing/reordered assignment, NUL byte, or trailing bytes
// fails with [*CorruptStateError].
func ParseAuthorScript(data []byte, amGrammar bool) (AuthorScript, error) {
	if len(data) == 0 {
		return AuthorScript{}, &CorruptStateError{
			Path:   "author-script",
			Offset: 0,
			Reason: "empty author-script",
		}
	}
	if nul := bytes.IndexByte(data, 0); nul >= 0 {
		return AuthorScript{}, &CorruptStateError{
			Path:   "author-script",
			Offset: int64(nul),
			Reason: "unexpected NUL byte in author-script",
		}
	}

	var values [3]string
	offset := 0
	for i, key := range expectedAuthorKeys {
		if offset >= len(data) {
			return AuthorScript{}, &CorruptStateError{
				Path:   "author-script",
				Field:  key,
				Offset: int64(offset),
				Reason: fmt.Sprintf("missing %s assignment", key),
			}
		}
		nlRel := bytes.IndexByte(data[offset:], '\n')
		if nlRel < 0 {
			return AuthorScript{}, &CorruptStateError{
				Path:   "author-script",
				Field:  key,
				Offset: int64(len(data)),
				Reason: fmt.Sprintf("unterminated %s assignment (missing LF)", key),
			}
		}
		line := data[offset : offset+nlRel]
		prefix := key + "="
		if !bytes.HasPrefix(line, []byte(prefix)) {
			return AuthorScript{}, &CorruptStateError{
				Path:   "author-script",
				Field:  key,
				Offset: int64(offset),
				Reason: fmt.Sprintf("expected %s assignment at line %d", key, i+1),
			}
		}
		valOffset := offset + len(prefix)
		rawVal := string(line[len(prefix):])
		decoded, err := unquoteAuthorAssignment(rawVal, valOffset, key, amGrammar)
		if err != nil {
			return AuthorScript{}, err
		}
		values[i] = decoded
		offset += nlRel + 1
	}

	if offset != len(data) {
		return AuthorScript{}, &CorruptStateError{
			Path:   "author-script",
			Offset: int64(offset),
			Reason: "unexpected trailing content after GIT_AUTHOR_DATE",
		}
	}

	return AuthorScript{
		Name:  values[0],
		Email: values[1],
		Date:  values[2],
	}, nil
}

func unquoteAuthorAssignment(raw string, baseOffset int, field string, amGrammar bool) (string, error) {
	if amGrammar {
		decoded, err := quote.SQDequote(raw)
		if err != nil {
			errOffset := baseOffset
			var synErr *quote.SyntaxError
			if errors.As(err, &synErr) && synErr != nil {
				errOffset += synErr.Offset
			}
			return "", &CorruptStateError{
				Path:   "author-script",
				Field:  field,
				Offset: int64(errOffset),
				Reason: fmt.Sprintf("invalid single-quoted value for %s", field),
				Cause:  err,
			}
		}
		return decoded, nil
	}

	if len(raw) == 0 || raw[0] != '\'' {
		return "", &CorruptStateError{
			Path:   "author-script",
			Field:  field,
			Offset: int64(baseOffset),
			Reason: fmt.Sprintf("value for %s does not begin with single quote", field),
		}
	}
	var sb strings.Builder
	i := 1
	for i < len(raw) {
		c := raw[i]
		if c != '\'' {
			sb.WriteByte(c)
			i++
			continue
		}
		after := i + 1
		if after == len(raw) {
			return sb.String(), nil
		}
		if after+2 < len(raw) && raw[after] == '\\' && raw[after+1] == '\'' && raw[after+2] == '\'' {
			sb.WriteByte('\'')
			i = after + 3
			continue
		}
		return "", &CorruptStateError{
			Path:   "author-script",
			Field:  field,
			Offset: int64(baseOffset + after),
			Reason: fmt.Sprintf("unexpected syntax outside single quotes in %s", field),
		}
	}
	return "", &CorruptStateError{
		Path:   "author-script",
		Field:  field,
		Offset: int64(baseOffset + len(raw)),
		Reason: fmt.Sprintf("unterminated single-quoted value in %s", field),
	}
}
