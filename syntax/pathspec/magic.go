package pathspec

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/rules/attr"
)

// Parse parses rawItems under prefix and emptyScope into an immutable, reusable
// [Pathspec] using Git's default wildmatch glob compiler.
func Parse(
	ctx context.Context,
	prefix string,
	emptyScope Scope,
	rawItems ...string,
) (Pathspec, error) {
	return ParseWithCompiler(ctx, prefix, emptyScope, nil, rawItems...)
}

// ParseWithCompiler parses rawItems under prefix and emptyScope into an
// immutable, reusable [Pathspec] using compiler to compile wildcard patterns
// (when compiler is nil, [New] defaults to Git wildmatch).
func ParseWithCompiler(
	ctx context.Context,
	prefix string,
	emptyScope Scope,
	compiler pattern.GlobCompiler,
	rawItems ...string,
) (Pathspec, error) {
	if ctx == nil {
		panic("pathspec: nil context.Context in Parse is misuse")
	}
	if emptyScope > ScopePrefix {
		return Pathspec{}, &InvalidPathspecError{
			Item:   emptyScope.String(),
			Value:  emptyScope.String(),
			Detail: "unknown empty-positive scope",
		}
	}
	normPrefix, err := NormalizePrefix(prefix)
	if err != nil {
		return Pathspec{}, err
	}
	effCompiler, err := resolveGlobCompiler(compiler)
	if err != nil {
		return Pathspec{}, err
	}

	compiled := make([]CompiledItem, 0, len(rawItems))
	for _, elt := range rawItems {
		spec, pErr := ParseItem(elt)
		if pErr != nil {
			return Pathspec{}, pErr
		}
		ci, cErr := compileItemSpec(spec, elt, normPrefix, effCompiler)
		if cErr != nil {
			return Pathspec{}, cErr
		}
		compiled = append(compiled, ci)
	}
	if err := ctx.Err(); err != nil {
		return Pathspec{}, err
	}
	return assemblePathspec(normPrefix, emptyScope, compiler, compiled), nil
}

// ParseItem parses a single Git raw pathspec element (including optional
// long `:(...)` or short `:` magic and attribute requirements) into a
// programmatic [ItemSpec].
func ParseItem(elt string) (ItemSpec, error) {
	if elt == "" {
		return ItemSpec{}, &InvalidPathspecError{
			Item:   elt,
			Value:  elt,
			Detail: "empty pathspec item (use '.' to select all paths)",
		}
	}
	if strings.IndexByte(elt, 0) >= 0 {
		return ItemSpec{}, &InvalidPathspecError{
			Item:   elt,
			Value:  "\x00",
			Detail: "pathspec item contains NUL byte",
		}
	}

	var (
		spec ItemSpec
		err  error
	)
	switch {
	case elt[0] != ':':
		spec = ItemSpec{Path: elt}
	case len(elt) > 1 && elt[1] == '(':
		spec, err = parseLongMagic(elt)
	default:
		spec, err = parseShortMagic(elt)
	}
	if err != nil {
		return ItemSpec{}, err
	}

	if strings.HasPrefix(spec.Path, "/") {
		return ItemSpec{}, &InvalidPathspecError{
			Item:   elt,
			Value:  spec.Path,
			Detail: "absolute host path is not a valid pathspec",
		}
	}
	if spec.FromTop {
		if _, nErr := NormalizePrefix(spec.Path); nErr != nil {
			return ItemSpec{}, &InvalidPathspecError{
				Item:   elt,
				Value:  spec.Path,
				Detail: "pathspec escapes tree root",
			}
		}
	}
	spec.Original = elt
	return spec, nil
}

func parseLongMagic(elt string) (ItemSpec, error) {
	var spec ItemSpec
	var hasLiteral, hasGlob, hasAttrClause bool

	pos := 2
	for pos < len(elt) && elt[pos] != ')' {
		tokLen := scanMagicToken(elt[pos:])
		tok := elt[pos : pos+tokLen]
		pos += tokLen
		if pos < len(elt) && elt[pos] == ',' {
			pos++
		}

		if tokLen == 0 {
			continue
		}
		if strings.HasPrefix(tok, "attr:") {
			if hasAttrClause {
				return ItemSpec{}, &InvalidPathspecError{
					Item:   elt,
					Value:  tok,
					Detail: "duplicate attr: predicate clause",
				}
			}
			hasAttrClause = true
			attrBody := tok[len("attr:"):]
			preds, err := parseAttrClauseBody(elt, attrBody)
			if err != nil {
				return ItemSpec{}, err
			}
			spec.Attrs = preds
			continue
		}

		switch tok {
		case "top":
			spec.FromTop = true
		case "literal":
			hasLiteral = true
		case "glob":
			hasGlob = true
		case "icase":
			spec.CaseFold = true
		case "exclude":
			spec.Exclude = true
		case "attr":
			// Bare 'attr' without ':' is accepted as carrying no attribute predicates.
		default:
			return ItemSpec{}, &InvalidPathspecError{
				Item:   elt,
				Value:  tok,
				Detail: fmt.Sprintf("unknown long pathspec magic %q", tok),
			}
		}
	}

	if pos >= len(elt) || elt[pos] != ')' {
		return ItemSpec{}, &InvalidPathspecError{
			Item:   elt,
			Value:  elt,
			Detail: "unterminated long pathspec magic (expected ')')",
		}
	}
	if hasLiteral && hasGlob {
		return ItemSpec{}, &InvalidPathspecError{
			Item:   elt,
			Value:  "literal,glob",
			Detail: "'literal' and 'glob' pathspec magic are incompatible",
		}
	}
	if hasLiteral {
		spec.Mode = PatternLiteral
	} else if hasGlob {
		spec.Mode = PatternGlob
	}
	spec.Path = elt[pos+1:]
	return spec, nil
}

func parseShortMagic(elt string) (ItemSpec, error) {
	var spec ItemSpec
	pos := 1
	for pos < len(elt) && elt[pos] != ':' {
		ch := elt[pos]
		if !isShortMagicPunct(ch) {
			break
		}
		switch ch {
		case '/':
			spec.FromTop = true
		case '!', '^':
			spec.Exclude = true
		default:
			return ItemSpec{}, &InvalidPathspecError{
				Item:   elt,
				Value:  string(ch),
				Detail: fmt.Sprintf("unsupported short pathspec magic %q", ch),
			}
		}
		pos++
	}
	if pos < len(elt) && elt[pos] == ':' {
		pos++
	}
	spec.Path = elt[pos:]
	return spec, nil
}

// isShortMagicPunct reports whether ch is a printable non-alphanumeric ASCII
// punctuation byte reserved for short pathspec magic (excluding glob, regex,
// and path-component metacharacters).
func isShortMagicPunct(ch byte) bool {
	if ch < 0x21 || ch > 0x7e {
		return false
	}
	if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
		return false
	}
	switch ch {
	case '$', '(', ')', '*', '+', '.', '?', '[', '\\', ']', '{', '|', '}':
		return false
	default:
		return true
	}
}

// scanMagicToken returns the byte length of the next magic token in s up to
// the first unescaped ',' or ')'.
func scanMagicToken(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == ',' || s[i] == ')' {
			return i
		}
	}
	return len(s)
}

func parseAttrClauseBody(elt, body string) ([]AttrPredicate, error) {
	if body == "" {
		return nil, &InvalidPathspecError{
			Item:   elt,
			Value:  "attr:",
			Detail: "empty attr: predicate clause",
		}
	}
	var preds []AttrPredicate
	i := 0
	for i < len(body) {
		for i < len(body) && body[i] == ' ' {
			i++
		}
		if i >= len(body) {
			break
		}
		start := i
		for i < len(body) && body[i] != ' ' {
			i++
		}
		tok := body[start:i]
		pred, err := parseSingleAttrToken(elt, tok)
		if err != nil {
			return nil, err
		}
		preds = append(preds, pred)
	}
	return preds, nil
}

func parseSingleAttrToken(elt, tok string) (AttrPredicate, error) {
	var pred AttrPredicate
	rest := tok
	switch rest[0] {
	case '!':
		pred.Mode = attr.Unspecified
		pred.Name = rest[1:]
	case '-':
		pred.Mode = attr.Unset
		pred.Name = rest[1:]
	default:
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			pred.Mode = attr.Set
			pred.Name = rest
		} else {
			pred.Mode = attr.Value
			pred.Name = rest[:eq]
			val, err := unescapeAttrValue(elt, tok, rest[eq+1:])
			if err != nil {
				return AttrPredicate{}, err
			}
			pred.Value = val
		}
	}
	if !attr.IsValidName(pred.Name) {
		return AttrPredicate{}, &InvalidPathspecError{
			Item:   elt,
			Value:  tok,
			Detail: fmt.Sprintf("invalid attribute name %q", pred.Name),
		}
	}
	return pred, nil
}

func unescapeAttrValue(elt, tok, raw string) (string, error) {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '\\' {
			if i+1 >= len(raw) {
				return "", &InvalidPathspecError{
					Item:   elt,
					Value:  tok,
					Detail: "trailing backslash in attribute value",
				}
			}
			i++
			ch = raw[i]
		}
		if err := ValidateAttrValue(raw[i : i+1]); err != nil {
			return "", &InvalidPathspecError{
				Item:   elt,
				Value:  tok,
				Detail: fmt.Sprintf("disallowed character %q in attribute value", ch),
			}
		}
		b.WriteByte(ch)
	}
	return b.String(), nil
}
