package attr

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/pattern/wildmatch"
)

const (
	// MaxAttrSourceSize is the 100 MiB upper bound on attribute files and blobs;
	// sources of length >= MaxAttrSourceSize contribute no rules and emit
	// [DiagOversizedSource].
	MaxAttrSourceSize = 100 * 1024 * 1024

	// MaxAttrLineLength is the 2048-byte upper bound on non-blank, non-comment
	// attribute lines; lines of interpreted length >= MaxAttrLineLength are skipped
	// with [DiagOversizedLine].
	MaxAttrLineLength = 2048

	attrBlankChars     = " \t\r\n"
	attrMacroPrefix    = "[attr]"
	attrReservedPrefix = "builtin_"
	utf8BOM            = "\xef\xbb\xbf"
)

// Assignment represents a single attribute state token (`name`, `-name`,
// `!name`, or `name=value`) on a parsed attribute rule or macro line.
type Assignment struct {
	Name  string
	State State
}

// ParsedRule represents one valid path rule or `[attr]` macro definition line
// parsed from an attribute source.
type ParsedRule struct {
	Line        int
	IsMacro     bool
	MacroName   string
	RawPattern  string
	Pattern     wildmatch.AttributePattern
	Assignments []Assignment
}

// ParseOptions configures [ParseSource].
type ParseOptions struct {
	SourceKind  SourceKind
	Source      string
	BasePrefix  string
	AllowMacros bool
	CaseFold    bool
}

// DefaultParseOptions returns baseline [ParseOptions] at the root base prefix
// with macro definitions and case folding disabled.
func DefaultParseOptions() ParseOptions {
	return ParseOptions{}
}

// ParseResult holds the rules and diagnostics produced by [ParseSource].
type ParseResult struct {
	Oversized   bool
	Rules       []ParsedRule
	Diagnostics []Diagnostic
}

// ParseSource parses raw attribute bytes according to opts, enforcing the 100
// MiB source limit, unified BOM/CRLF/per-line-NUL framing across file and blob
// sources, C-style pattern unquoting with whitespace-token fallback, 2048-byte
// line length limits, `[attr]` macro scope and name validation, `builtin_*`
// reservation, and negative-pattern rejection.
func ParseSource(data []byte, opts ParseOptions) ParseResult {
	if len(data) >= MaxAttrSourceSize {
		return ParseResult{
			Oversized: true,
			Diagnostics: []Diagnostic{{
				Kind:       DiagOversizedSource,
				SourceKind: opts.SourceKind,
				Source:     opts.Source,
				Detail:     "attribute source exceeds maximum size",
			}},
		}
	}

	var res ParseResult
	rem := data
	lineno := 0
	for len(rem) > 0 {
		lineno++
		var rawLine []byte
		if nlIdx := bytes.IndexByte(rem, '\n'); nlIdx >= 0 {
			rawLine = rem[:nlIdx]
			rem = rem[nlIdx+1:]
			if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
				rawLine = rawLine[:len(rawLine)-1]
			}
		} else {
			rawLine = rem
			rem = nil
		}
		if lineno == 1 && len(rawLine) >= len(utf8BOM) && string(rawLine[:len(utf8BOM)]) == utf8BOM {
			rawLine = rawLine[len(utf8BOM):]
		}
		if nulIdx := bytes.IndexByte(rawLine, 0); nulIdx >= 0 {
			rawLine = rawLine[:nulIdx]
		}
		rule, diag, hasRule, hasDiag := parseAttrLine(string(rawLine), lineno, opts)
		if hasDiag {
			res.Diagnostics = append(res.Diagnostics, diag)
		}
		if hasRule {
			res.Rules = append(res.Rules, rule)
		}
	}
	return res
}

func parseAttrLine(line string, lineno int, opts ParseOptions) (ParsedRule, Diagnostic, bool, bool) {
	trimmed := strings.TrimLeft(line, attrBlankChars)
	if trimmed == "" || trimmed[0] == '#' {
		return ParsedRule{}, Diagnostic{}, false, false
	}
	if len(line) >= MaxAttrLineLength {
		return ParsedRule{}, Diagnostic{
			Kind:       DiagOversizedLine,
			SourceKind: opts.SourceKind,
			Source:     opts.Source,
			Line:       lineno,
			Detail:     fmt.Sprintf("attribute line %d exceeds maximum length of %d bytes", lineno, MaxAttrLineLength-1),
		}, false, true
	}

	var token, afterToken string
	fromUnquote := false
	if trimmed[0] == '"' {
		if unq, rest, err := quote.UnquoteCStyle(trimmed); err == nil {
			token = unq
			afterToken = rest
			fromUnquote = true
		}
	}
	if !fromUnquote {
		end := strings.IndexAny(trimmed, attrBlankChars)
		if end < 0 {
			token = trimmed
			afterToken = ""
		} else {
			token = trimmed[:end]
			afterToken = trimmed[end:]
		}
	}

	var isMacro bool
	var macroName string
	if len(token) > len(attrMacroPrefix) && strings.HasPrefix(token, attrMacroPrefix) {
		if !opts.AllowMacros {
			return ParsedRule{}, Diagnostic{
				Kind:       DiagMacroDisallowed,
				SourceKind: opts.SourceKind,
				Source:     opts.Source,
				Line:       lineno,
				Detail:     fmt.Sprintf("macro definition %q is not allowed in %q", token, opts.Source),
			}, false, true
		}
		isMacro = true
		afterPrefix := token[len(attrMacroPrefix):]
		if fromUnquote {
			if nulIdx := strings.IndexByte(afterPrefix, 0); nulIdx >= 0 {
				afterPrefix = afterPrefix[:nulIdx]
			}
		}
		macroRest := strings.TrimLeft(afterPrefix, attrBlankChars)
		if end := strings.IndexAny(macroRest, attrBlankChars); end >= 0 {
			macroName = macroRest[:end]
		} else {
			macroName = macroRest
		}
		if !IsValidName(macroName) || strings.HasPrefix(macroName, attrReservedPrefix) {
			return ParsedRule{}, Diagnostic{
				Kind:       DiagInvalidName,
				SourceKind: opts.SourceKind,
				Source:     opts.Source,
				Line:       lineno,
				Detail:     fmt.Sprintf("%q is not a valid attribute macro name", macroName),
			}, false, true
		}
	}

	assignments, badAttr, ok := parseAssignments(afterToken)
	if !ok {
		return ParsedRule{}, Diagnostic{
			Kind:       DiagInvalidName,
			SourceKind: opts.SourceKind,
			Source:     opts.Source,
			Line:       lineno,
			Detail:     fmt.Sprintf("%q is not a valid attribute name", badAttr),
		}, false, true
	}

	if isMacro {
		return ParsedRule{
			Line:        lineno,
			IsMacro:     true,
			MacroName:   macroName,
			RawPattern:  attrMacroPrefix + macroName,
			Assignments: assignments,
		}, Diagnostic{}, true, false
	}

	patToken := token
	if fromUnquote {
		if nulIdx := strings.IndexByte(patToken, 0); nulIdx >= 0 {
			patToken = patToken[:nulIdx]
		}
	}
	ap, compiledOK := wildmatch.CompileAttributePattern(patToken, opts.BasePrefix, opts.CaseFold)
	if !compiledOK {
		if len(patToken) > 0 && patToken[0] == '!' {
			return ParsedRule{}, Diagnostic{
				Kind:       DiagNegativePattern,
				SourceKind: opts.SourceKind,
				Source:     opts.Source,
				Line:       lineno,
				Detail:     "negative patterns are ignored in git attributes",
			}, false, true
		}
		return ParsedRule{}, Diagnostic{}, false, false
	}

	return ParsedRule{
		Line:        lineno,
		RawPattern:  patToken,
		Pattern:     ap,
		Assignments: assignments,
	}, Diagnostic{}, true, false
}

func parseAssignments(s string) ([]Assignment, string, bool) {
	rem := strings.TrimLeft(s, attrBlankChars)
	if rem == "" {
		return nil, "", true
	}
	var out []Assignment
	for rem != "" {
		end := strings.IndexAny(rem, attrBlankChars)
		var tok string
		if end < 0 {
			tok = rem
			rem = ""
		} else {
			tok = rem[:end]
			rem = strings.TrimLeft(rem[end:], attrBlankChars)
		}

		eqIdx := strings.IndexByte(tok, '=')
		namePart := tok
		if eqIdx >= 0 {
			namePart = tok[:eqIdx]
		}

		var attrName string
		var state State
		switch {
		case strings.HasPrefix(tok, "-"):
			attrName = namePart[1:]
			state = UnsetState()
		case strings.HasPrefix(tok, "!"):
			attrName = namePart[1:]
			state = UnspecifiedState()
		case eqIdx >= 0:
			attrName = namePart
			state = ValueState(tok[eqIdx+1:])
		default:
			attrName = namePart
			state = SetState()
		}

		if !IsValidName(attrName) || strings.HasPrefix(attrName, attrReservedPrefix) {
			return nil, attrName, false
		}
		out = append(out, Assignment{
			Name:  attrName,
			State: state,
		})
	}
	return out, "", true
}
