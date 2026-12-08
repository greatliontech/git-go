package statefiles

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
)

// ParseStrategyOpts decodes a rebase-merge/strategy_opts file: space-separated
// double-quoted arguments with \" and \\ escapes, terminated by LF.
func ParseStrategyOpts(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, &CorruptStateError{
			Path:   "strategy_opts",
			Offset: 0,
			Reason: "empty strategy_opts",
		}
	}
	if nul := bytes.IndexByte(data, 0); nul >= 0 {
		return nil, &CorruptStateError{
			Path:   "strategy_opts",
			Offset: int64(nul),
			Reason: "unexpected NUL byte in strategy_opts",
		}
	}
	if data[len(data)-1] != '\n' {
		return nil, &CorruptStateError{
			Path:   "strategy_opts",
			Offset: int64(len(data)),
			Reason: "strategy_opts missing trailing LF",
		}
	}
	body := data[:len(data)-1]
	if len(body) == 0 {
		return nil, &CorruptStateError{
			Path:   "strategy_opts",
			Offset: 0,
			Reason: "strategy_opts contains no arguments",
		}
	}

	var args []string
	pos := 0
	for pos < len(body) {
		if body[pos] != '"' {
			return nil, &CorruptStateError{
				Path:   "strategy_opts",
				Offset: int64(pos),
				Reason: "strategy_opts argument must begin with '\"'",
			}
		}
		pos++
		var sb strings.Builder
		closed := false
		for pos < len(body) {
			c := body[pos]
			if c == '"' {
				pos++
				closed = true
				break
			}
			if c == '\\' {
				escPos := pos
				pos++
				if pos >= len(body) {
					return nil, &CorruptStateError{
						Path:   "strategy_opts",
						Offset: int64(escPos),
						Reason: "unterminated backslash escape in strategy_opts",
					}
				}
				esc := body[pos]
				if esc != '"' && esc != '\\' {
					return nil, &CorruptStateError{
						Path:   "strategy_opts",
						Offset: int64(escPos),
						Reason: fmt.Sprintf("unsupported escape \\%c in strategy_opts", esc),
					}
				}
				sb.WriteByte(esc)
				pos++
				continue
			}
			sb.WriteByte(c)
			pos++
		}
		if !closed {
			return nil, &CorruptStateError{
				Path:   "strategy_opts",
				Offset: int64(pos),
				Reason: "unclosed double quote in strategy_opts",
			}
		}
		args = append(args, sb.String())
		if pos < len(body) {
			if body[pos] != ' ' {
				return nil, &CorruptStateError{
					Path:   "strategy_opts",
					Offset: int64(pos),
					Reason: "expected single space between strategy_opts arguments",
				}
			}
			pos++
			if pos >= len(body) {
				return nil, &CorruptStateError{
					Path:   "strategy_opts",
					Offset: int64(pos),
					Reason: "trailing space in strategy_opts",
				}
			}
		}
	}
	return args, nil
}

// ParseSingleQuotedArgv decodes a single-quoted argument-vector state file:
// each argument is preceded by a single ASCII space and enclosed in single
// quotes with `\'` and `\!` escaping outside single quotes, terminated by LF.
//
// When requireTrailingLF is false (as in rebase-apply/apply-opt), zero bytes
// denote an empty argument vector and a bare "\n" is rejected as corrupt. When
// requireTrailingLF is true (as in BISECT_NAMES), an empty argument vector is
// encoded as "\n" and zero bytes are rejected as corrupt.
func ParseSingleQuotedArgv(data []byte, requireTrailingLF bool) ([]string, error) {
	if nul := bytes.IndexByte(data, 0); nul >= 0 {
		return nil, &CorruptStateError{
			Offset: int64(nul),
			Reason: "unexpected NUL byte in single-quoted argument vector",
		}
	}
	if !requireTrailingLF && len(data) == 0 {
		return nil, nil
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, &CorruptStateError{
			Offset: int64(len(data)),
			Reason: "single-quoted argument vector missing trailing LF",
		}
	}
	body := data[:len(data)-1]
	if len(body) == 0 {
		if requireTrailingLF {
			return nil, nil
		}
		return nil, &CorruptStateError{
			Offset: 0,
			Reason: "empty single-quoted argument vector must be zero bytes",
		}
	}

	var out []string
	pos := 0
	for pos < len(body) {
		if body[pos] != ' ' {
			return nil, &CorruptStateError{
				Offset: int64(pos),
				Reason: "expected leading space before single-quoted argument",
			}
		}
		pos++
		if pos >= len(body) || body[pos] != '\'' {
			return nil, &CorruptStateError{
				Offset: int64(pos),
				Reason: "expected single-quoted argument after space",
			}
		}
		arg, rest, err := quote.SQDequoteStep(string(body[pos:]))
		if err != nil {
			errOffset := pos
			var synErr *quote.SyntaxError
			if errors.As(err, &synErr) && synErr != nil {
				errOffset += synErr.Offset
			}
			return nil, &CorruptStateError{
				Offset: int64(errOffset),
				Reason: "invalid single-quoted argument",
				Cause:  err,
			}
		}
		out = append(out, arg)
		pos = len(body) - len(rest)
	}
	return out, nil
}

// ParseSequencerOpts decodes a sequencer/opts file written in git-config syntax
// under the flat [options] section.
//
// Unknown sections or unknown keys under [options] fail with
// [*UnknownOperationError] so callers preserve unrecognized operation state,
// whereas INI syntax errors, valueless known keys, or invalid typed option
// values fail with [*CorruptStateError].
func ParseSequencerOpts(data []byte) (SequencerOptions, error) {
	p := &seqOptsParser{data: data}
	return p.parse()
}

type seqOptsParser struct {
	data       []byte
	pos        int
	eof        bool
	hasSection bool
	secName    string
	secSub     string
	hasSub     bool
}

const seqOptsBOM = "\xef\xbb\xbf"

func (p *seqOptsParser) nextChar() (byte, int) {
	if p.pos >= len(p.data) {
		p.eof = true
		return '\n', len(p.data)
	}
	start := p.pos
	c := p.data[p.pos]
	p.pos++
	if c == '\r' && p.pos < len(p.data) && p.data[p.pos] == '\n' {
		p.pos++
		c = '\n'
	}
	return c, start
}

func (p *seqOptsParser) corrupt(field string, offset int, reason string) error {
	return &CorruptStateError{
		Path:   "sequencer/opts",
		Field:  field,
		Offset: int64(offset),
		Reason: reason,
	}
}

func (p *seqOptsParser) unknown(feature, reason string) error {
	return &UnknownOperationError{
		Paths:   []string{"sequencer/opts"},
		Feature: feature,
		Reason:  reason,
	}
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isConfigKeyChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-'
}

func isConfigWS(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

func (p *seqOptsParser) parse() (SequencerOptions, error) {
	var opts SequencerOptions
	comment := false
	bomIdx := 0
	checkingBOM := true

	for {
		c, start := p.nextChar()
		if checkingBOM {
			if !p.eof && bomIdx < len(seqOptsBOM) && p.data[start] == seqOptsBOM[bomIdx] {
				bomIdx++
				if bomIdx == len(seqOptsBOM) {
					checkingBOM = false
				}
				continue
			}
			if bomIdx > 0 && bomIdx < len(seqOptsBOM) {
				return SequencerOptions{}, p.corrupt("", 0, "partial UTF-8 byte-order mark in sequencer/opts")
			}
			checkingBOM = false
		}

		if c == '\n' {
			if p.eof {
				return opts, nil
			}
			comment = false
			continue
		}
		if comment || isConfigWS(c) {
			continue
		}
		if c == '#' || c == ';' {
			comment = true
			continue
		}
		if c == '[' {
			if err := p.parseSectionHeader(start); err != nil {
				return SequencerOptions{}, err
			}
			if p.secName != "options" || p.hasSub {
				label := p.secName
				if p.hasSub {
					label = p.secName + "." + p.secSub
				}
				return SequencerOptions{}, p.unknown(label, fmt.Sprintf("unsupported section %q in sequencer/opts", label))
			}
			p.hasSection = true
			continue
		}
		if !isASCIIAlpha(c) {
			return SequencerOptions{}, p.corrupt("", start, "unexpected character outside section or variable name in sequencer/opts")
		}
		if !p.hasSection {
			return SequencerOptions{}, p.corrupt("", start, "variable assignment outside [options] section in sequencer/opts")
		}
		if err := p.parseOptionEntry(c, start, &opts); err != nil {
			return SequencerOptions{}, err
		}
	}
}

func (p *seqOptsParser) parseSectionHeader(headerStart int) error {
	var base []byte
	for {
		c, pos := p.nextChar()
		if p.eof || c == '\n' {
			return p.corrupt("", headerStart, "unterminated section header in sequencer/opts")
		}
		if c == 0 {
			return p.corrupt("", pos, "NUL byte in section header")
		}
		if c == ']' {
			if len(base) == 0 {
				return p.corrupt("", headerStart, "empty section header in sequencer/opts")
			}
			baseStr := string(base)
			if dot := strings.IndexByte(baseStr, '.'); dot >= 0 {
				if dot == 0 {
					return p.corrupt("", headerStart, "empty section name in header")
				}
				p.secName = baseStr[:dot]
				p.secSub = baseStr[dot+1:]
				p.hasSub = true
				return nil
			}
			p.secName = baseStr
			p.secSub = ""
			p.hasSub = false
			return nil
		}
		if isConfigWS(c) {
			if len(base) == 0 {
				return p.corrupt("", headerStart, "empty section name before subsection")
			}
			if bytes.IndexByte(base, '.') >= 0 {
				return p.corrupt("", headerStart, "dot in section name before quoted subsection")
			}
			sub, err := p.parseQuotedSubsection(c, headerStart)
			if err != nil {
				return err
			}
			p.secName = string(base)
			p.secSub = sub
			p.hasSub = true
			return nil
		}
		if !isConfigKeyChar(c) && c != '.' {
			return p.corrupt("", pos, "invalid character in section header")
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		base = append(base, c)
	}
}

func (p *seqOptsParser) parseQuotedSubsection(c byte, headerStart int) (string, error) {
	for isConfigWS(c) {
		c, _ = p.nextChar()
		if p.eof || c == '\n' {
			return "", p.corrupt("", headerStart, "newline in section header before subsection quote")
		}
	}
	if c != '"' {
		return "", p.corrupt("", headerStart, "expected '\"' to start subsection")
	}
	var sub []byte
	for {
		c, pos := p.nextChar()
		if p.eof || c == '\n' {
			return "", p.corrupt("", headerStart, "unterminated quoted subsection")
		}
		if c == 0 {
			return "", p.corrupt("", pos, "NUL byte in quoted subsection")
		}
		if c == '"' {
			break
		}
		if c == '\\' {
			c, pos = p.nextChar()
			if p.eof || c == '\n' {
				return "", p.corrupt("", pos, "newline or EOF after backslash in quoted subsection")
			}
			if c == 0 {
				return "", p.corrupt("", pos, "NUL byte after backslash in quoted subsection")
			}
		}
		sub = append(sub, c)
	}
	closeCh, pos := p.nextChar()
	if closeCh != ']' {
		return "", p.corrupt("", pos, "expected ']' immediately after quoted subsection")
	}
	return string(sub), nil
}

func isKnownSequencerOptKey(key string) bool {
	switch key {
	case "no-commit",
		"edit",
		"allow-empty",
		"allow-empty-message",
		"drop-redundant-commits",
		"keep-redundant-commits",
		"signoff",
		"record-origin",
		"allow-ff",
		"mainline",
		"strategy",
		"gpg-sign",
		"strategy-option",
		"allow-rerere-auto",
		"default-msg-cleanup":
		return true
	default:
		return false
	}
}

func (p *seqOptsParser) parseOptionEntry(firstChar byte, keyStart int, opts *SequencerOptions) error {
	if firstChar >= 'A' && firstChar <= 'Z' {
		firstChar += 'a' - 'A'
	}
	nameBytes := []byte{firstChar}
	var c byte
	var pos int
	for {
		c, pos = p.nextChar()
		if p.eof || !isConfigKeyChar(c) {
			break
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		nameBytes = append(nameBytes, c)
	}
	key := string(nameBytes)
	fullKey := "options." + key

	for c == ' ' || c == '\t' {
		c, pos = p.nextChar()
	}

	valueless := true
	var val string
	if c != '\n' {
		if c != '=' {
			return p.corrupt(fullKey, pos, "expected '=' or newline after option name")
		}
		valueless = false
		parsedVal, err := p.parseValue(fullKey)
		if err != nil {
			return err
		}
		val = parsedVal
	}

	if !isKnownSequencerOptKey(key) {
		return p.unknown(fullKey, fmt.Sprintf("unsupported option %q in sequencer/opts", fullKey))
	}
	if valueless {
		return p.corrupt(fullKey, keyStart, fmt.Sprintf("valueless option %q in sequencer/opts", fullKey))
	}

	return applySequencerOpt(opts, key, fullKey, val, keyStart)
}

func (p *seqOptsParser) parseValue(fullKey string) (string, error) {
	inQuote := false
	comment := false
	trimLen := -1
	var val []byte

	for {
		c, pos := p.nextChar()
		if c == '\n' {
			if inQuote {
				return "", p.corrupt(fullKey, pos, "unterminated quote in option value")
			}
			if trimLen >= 0 {
				val = val[:trimLen]
			}
			return string(val), nil
		}
		if comment {
			continue
		}
		if isConfigWS(c) && !inQuote {
			if len(val) > 0 {
				if trimLen < 0 {
					trimLen = len(val)
				}
				val = append(val, c)
			}
			continue
		}
		if !inQuote && (c == '#' || c == ';') {
			comment = true
			continue
		}
		trimLen = -1
		if c == '\\' {
			escStart := pos
			c, pos = p.nextChar()
			if p.eof {
				return "", p.corrupt(fullKey, escStart, "trailing backslash at EOF in option value")
			}
			switch c {
			case '\n':
				continue
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'n':
				c = '\n'
			case '\\', '"':
			default:
				return "", p.corrupt(fullKey, escStart, fmt.Sprintf("invalid escape sequence \\%c in option value", c))
			}
			val = append(val, c)
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == 0 {
			return "", p.corrupt(fullKey, pos, "NUL byte in option value")
		}
		val = append(val, c)
	}
}

func parseNativeBool(fullKey, val string, offset int) (bool, error) {
	switch val {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, &CorruptStateError{
			Path:   "sequencer/opts",
			Field:  fullKey,
			Offset: int64(offset),
			Reason: fmt.Sprintf("expected native boolean true/false for %s, got %q", fullKey, val),
		}
	}
}

func applySequencerOpt(opts *SequencerOptions, key, fullKey, val string, offset int) error {
	switch key {
	case "no-commit":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.NoCommit = b
	case "edit":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.Edit = b
		opts.HasEdit = true
	case "allow-empty":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.AllowEmpty = b
	case "allow-empty-message":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.AllowEmptyMessage = b
	case "drop-redundant-commits":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.DropRedundantCommits = b
	case "keep-redundant-commits":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.KeepRedundantCommits = b
	case "signoff":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.Signoff = b
	case "record-origin":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.RecordOrigin = b
	case "allow-ff":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.AllowFF = b
	case "allow-rerere-auto":
		b, err := parseNativeBool(fullKey, val, offset)
		if err != nil {
			return err
		}
		opts.AllowRerereAuto = b
		opts.HasAllowRerereAuto = true
	case "mainline":
		n, err := parsePositiveInt32(val)
		if err != nil {
			return &CorruptStateError{
				Path:   "sequencer/opts",
				Field:  fullKey,
				Offset: int64(offset),
				Reason: fmt.Sprintf("invalid positive decimal mainline %q", val),
				Cause:  err,
			}
		}
		opts.Mainline = n
	case "strategy":
		if val == "" {
			return &CorruptStateError{
				Path:   "sequencer/opts",
				Field:  fullKey,
				Offset: int64(offset),
				Reason: "empty strategy name in sequencer/opts",
			}
		}
		opts.Strategy = val
	case "gpg-sign":
		opts.GPGSign = val
		opts.HasGPGSign = true
	case "strategy-option":
		opts.StrategyOptions = append(opts.StrategyOptions, val)
	case "default-msg-cleanup":
		switch val {
		case "verbatim", "whitespace", "strip", "scissors":
			opts.DefaultMsgCleanup = val
		default:
			return &CorruptStateError{
				Path:   "sequencer/opts",
				Field:  fullKey,
				Offset: int64(offset),
				Reason: fmt.Sprintf("invalid cleanup mode %q in sequencer/opts", val),
			}
		}
	}
	return nil
}

func parsePositiveInt32(s string) (int, error) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, strconv.ErrSyntax
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, strconv.ErrSyntax
		}
	}
	v, err := strconv.ParseInt(s, 10, 32)
	if err != nil || v <= 0 || v > math.MaxInt32 {
		if err == nil {
			err = strconv.ErrRange
		}
		return 0, err
	}
	return int(v), nil
}

// FormatStrategyOpts encodes args as space-separated double-quoted arguments
// with `\"` and `\\` escapes terminated by LF, or returns empty bytes when args
// is empty.
func FormatStrategyOpts(args []string) ([]byte, error) {
	if len(args) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	for i, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return nil, &InvalidOptionsError{
				Field:  "StrategyOpts",
				Reason: "strategy option must not contain NUL byte",
			}
		}
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteByte('"')
		for j := 0; j < len(arg); j++ {
			c := arg[j]
			if c == '"' || c == '\\' {
				sb.WriteByte('\\')
			}
			sb.WriteByte(c)
		}
		sb.WriteByte('"')
	}
	sb.WriteByte('\n')
	return []byte(sb.String()), nil
}

// FormatSingleQuotedArgv encodes args with a leading ASCII space before each
// single-quoted argument (`quote.SQQuote`) and a trailing LF (`BISECT_NAMES`
// when alwaysTrailingLF is true emits `"\n"` for empty args; `apply-opt` when
// alwaysTrailingLF is false emits empty bytes for empty args).
func FormatSingleQuotedArgv(args []string, alwaysTrailingLF bool) ([]byte, error) {
	for _, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return nil, &InvalidOptionsError{
				Field:  "Argv",
				Reason: "argument must not contain NUL byte",
			}
		}
	}
	if len(args) == 0 {
		if alwaysTrailingLF {
			return []byte("\n"), nil
		}
		return nil, nil
	}
	var sb strings.Builder
	for _, arg := range args {
		sb.WriteByte(' ')
		sb.WriteString(quote.SQQuote(arg))
	}
	sb.WriteByte('\n')
	return []byte(sb.String()), nil
}

func formatGitConfigString(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\b':
			sb.WriteString(`\b`)
		default:
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// FormatSequencerOpts encodes opts into git-config syntax under `[options]`
// following Git's exact omission and quoting rules.
func FormatSequencerOpts(opts SequencerOptions) ([]byte, error) {
	if opts.Mainline < 0 {
		return nil, &InvalidOptionsError{
			Field:  "Mainline",
			Reason: "mainline must be nonnegative",
		}
	}
	if strings.IndexByte(opts.Strategy, 0) >= 0 || strings.IndexByte(opts.GPGSign, 0) >= 0 {
		return nil, &InvalidOptionsError{
			Field:  "SequencerOptions",
			Reason: "option value must not contain NUL byte",
		}
	}
	for _, so := range opts.StrategyOptions {
		if strings.IndexByte(so, 0) >= 0 {
			return nil, &InvalidOptionsError{
				Field:  "StrategyOptions",
				Reason: "strategy-option must not contain NUL byte",
			}
		}
	}
	if opts.DefaultMsgCleanup != "" {
		switch opts.DefaultMsgCleanup {
		case "verbatim", "whitespace", "strip", "scissors":
		default:
			return nil, &InvalidOptionsError{
				Field:  "DefaultMsgCleanup",
				Reason: fmt.Sprintf("invalid cleanup mode %q", opts.DefaultMsgCleanup),
			}
		}
	}

	var sb strings.Builder
	sb.WriteString("[options]\n")
	if opts.NoCommit {
		sb.WriteString("\tno-commit = true\n")
	}
	if opts.HasEdit {
		fmt.Fprintf(&sb, "\tedit = %v\n", opts.Edit)
	}
	if opts.AllowEmpty {
		sb.WriteString("\tallow-empty = true\n")
	}
	if opts.AllowEmptyMessage {
		sb.WriteString("\tallow-empty-message = true\n")
	}
	if opts.DropRedundantCommits {
		sb.WriteString("\tdrop-redundant-commits = true\n")
	}
	if opts.KeepRedundantCommits {
		sb.WriteString("\tkeep-redundant-commits = true\n")
	}
	if opts.Signoff {
		sb.WriteString("\tsignoff = true\n")
	}
	if opts.RecordOrigin {
		sb.WriteString("\trecord-origin = true\n")
	}
	if opts.AllowFF {
		sb.WriteString("\tallow-ff = true\n")
	}
	if opts.HasAllowRerereAuto {
		fmt.Fprintf(&sb, "\tallow-rerere-auto = %v\n", opts.AllowRerereAuto)
	}
	if opts.Mainline > 0 {
		fmt.Fprintf(&sb, "\tmainline = %d\n", opts.Mainline)
	}
	if opts.Strategy != "" {
		fmt.Fprintf(&sb, "\tstrategy = %s\n", formatGitConfigString(opts.Strategy))
	}
	if opts.HasGPGSign {
		fmt.Fprintf(&sb, "\tgpg-sign = %s\n", formatGitConfigString(opts.GPGSign))
	}
	for _, so := range opts.StrategyOptions {
		fmt.Fprintf(&sb, "\tstrategy-option = %s\n", formatGitConfigString(so))
	}
	if opts.DefaultMsgCleanup != "" {
		fmt.Fprintf(&sb, "\tdefault-msg-cleanup = %s\n", opts.DefaultMsgCleanup)
	}
	return []byte(sb.String()), nil
}
