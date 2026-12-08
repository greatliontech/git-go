package revparse

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

// Parse parses input as a Git revision expression for format using
// [DefaultParseOptions].
func Parse(format object.Format, input string) (Expression, error) {
	return ParseWithOptions(format, input, DefaultParseOptions())
}

// ParseBytes parses a byte slice as a Git revision expression for format using
// [DefaultParseOptions], copying input so later mutations to the caller's slice
// cannot affect the returned [Expression].
func ParseBytes(format object.Format, input []byte) (Expression, error) {
	return ParseWithOptions(format, string(input), DefaultParseOptions())
}

// ParseWithOptions parses input under opts, deciding form-category allowlists
// ahead of syntax or date-callback rejections.
func ParseWithOptions(format object.Format, input string, opts ParseOptions) (Expression, error) {
	if !format.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Expression: input,
			Reason:     "invalid object hash format",
		}
	}
	if !opts.AllowedForms.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Expression: input,
			Reason:     "invalid allowed form category mask",
		}
	}
	if input == "" {
		return Expression{}, &revision.InvalidExpressionError{
			Reason: "empty revision expression",
		}
	}
	if strings.IndexByte(input, 0) >= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Expression: input,
			Reason:     "revision expression contains NUL",
		}
	}
	if strings.HasPrefix(input, "-") {
		return Expression{}, &revision.InvalidExpressionError{
			Expression: input,
			Operand:    input,
			Reason:     "leading-dash option token is not a revision expression",
		}
	}

	p := &parserState{
		format:   format,
		fullExpr: input,
	}
	expr := p.parseTopLevel(input)

	// Pass 2: Enforce caller form allowlist across all encountered forms BEFORE
	// reporting syntax or date-parser errors.
	for _, fi := range p.collectedForms {
		if fi.Categories&opts.AllowedForms == 0 {
			return Expression{}, &revision.FormRefusedError{
				Expression: input,
				Operand:    fi.Operand,
				Form:       fi.Form,
				Categories: fi.Categories,
			}
		}
	}

	// Pass 3: Report any syntax error, then resolve pending textual date
	// selectors if a DateParser was supplied.
	if p.deferredErr != nil {
		return Expression{}, p.deferredErr
	}

	if hasDateParser(opts.DateParser) && len(p.pendingDates) > 0 {
		for _, item := range p.pendingDates {
			ts, err := opts.DateParser.ParseDate(item.node.histDateRaw)
			if err != nil {
				return Expression{}, &revision.InvalidExpressionError{
					Expression: input,
					Operand:    item.node.histDateRaw,
					Form:       "@{<date>}",
					Reason:     err.Error(),
				}
			}
			item.node.histMode = historyInstant
			item.node.histInstant = ts
			item.node.histDateRaw = ""
			stripDateParserDep(item.node)
		}
		if expr.single != nil {
			rebuildSingleInspections(expr.single)
		} else if expr.rng != nil {
			rebuildRangeInspections(expr.rng)
		}
	}

	expr.format = format
	expr.spelling = input
	expr.hasSpelling = true
	return expr, nil
}

type pendingDateItem struct {
	node *singleNode
}

type parserState struct {
	format         object.Format
	fullExpr       string
	collectedForms []FormInspection
	deferredErr    *revision.InvalidExpressionError
	pendingDates   []pendingDateItem
}

func (p *parserState) recordForm(fi FormInspection) {
	p.collectedForms = append(p.collectedForms, fi)
}

func (p *parserState) fail(operand, form, reason string) {
	if p.deferredErr == nil {
		p.deferredErr = &revision.InvalidExpressionError{
			Expression: p.fullExpr,
			Operand:    operand,
			Form:       form,
			Reason:     reason,
		}
	}
}

func stripDateParserDep(n *singleNode) {
	for i := range n.inspected {
		for j := range n.inspected[i].CategoryDependencies {
			n.inspected[i].CategoryDependencies[j].Dependencies &^= DepDateParser
		}
	}
}

func rebuildSingleInspections(n *singleNode) {
	if n == nil {
		return
	}
	if n.base != nil {
		rebuildSingleInspections(n.base)
		last := n.inspected[len(n.inspected)-1]
		forms := make([]FormInspection, 0, len(n.base.inspected)+1)
		forms = append(forms, n.base.inspected...)
		forms = append(forms, last)
		n.inspected = forms
		n.categories = unionCategories(forms)
	}
}

func rebuildRangeInspections(r *rangeNode) {
	if r == nil {
		return
	}
	rebuildSingleInspections(r.first)
	rebuildSingleInspections(r.second)
	last := r.inspected[len(r.inspected)-1]
	var forms []FormInspection
	if r.first != nil {
		forms = append(forms, r.first.inspected...)
	}
	if r.second != nil {
		forms = append(forms, r.second.inspected...)
	}
	forms = append(forms, last)
	r.inspected = forms
	r.categories = unionCategories(forms)
}

type topLevelScan struct {
	hasUnbracketedColon bool
	dotPos              int
	dotLen              int // 2 for "..", 3 for "..."
	parentSetPos        int
	parentSetOp         string // "^@", "^!", "^-"
}

func hasOperatorAfterCaretMinus(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '~' || s[i] == '^' {
			return true
		}
		if s[i] == '@' && i+1 < len(s) && s[i+1] == '{' {
			return true
		}
	}
	return false
}

func scanTopLevel(s string) topLevelScan {
	res := topLevelScan{
		dotPos:       -1,
		parentSetPos: -1,
	}
	spanStart, spanEnd, hasSpan := opaqueBracedSearchSpan(s, true)
	braceDepth := 0
	for i := 0; i < len(s); i++ {
		if hasSpan && i == spanStart {
			braceDepth = 0
			i = spanEnd - 1
			continue
		}
		c := s[i]
		if (c == '@' || c == '^') && i+1 < len(s) && s[i+1] == '{' {
			braceDepth++
			i++
			continue
		}
		if braceDepth > 0 && c == '}' {
			braceDepth--
			continue
		}
		if braceDepth > 0 {
			continue
		}
		if c == ':' {
			res.hasUnbracketedColon = true
			return res
		}
		if c == '.' && i+1 < len(s) && s[i+1] == '.' && res.dotPos < 0 {
			res.dotPos = i
			if i+2 < len(s) && s[i+2] == '.' {
				res.dotLen = 3
			} else {
				res.dotLen = 2
			}
			return res
		}
	}

	// Check terminal ^@, ^!, or ^-<rest> outside braces when no unbracketed ':' appeared.
	braceDepth = 0
	for i := 0; i < len(s); i++ {
		if hasSpan && i == spanStart {
			braceDepth = 0
			i = spanEnd - 1
			continue
		}
		c := s[i]
		if (c == '@' || c == '^') && i+1 < len(s) && s[i+1] == '{' {
			braceDepth++
			i++
			continue
		}
		if braceDepth > 0 && c == '}' {
			braceDepth--
			continue
		}
		if braceDepth > 0 || c != '^' || i+1 >= len(s) {
			continue
		}
		next := s[i+1]
		switch next {
		case '@':
			if i+2 == len(s) {
				res.parentSetPos = i
				res.parentSetOp = "^@"
				return res
			}
		case '!':
			if i+2 == len(s) {
				res.parentSetPos = i
				res.parentSetOp = "^!"
				return res
			}
		case '-':
			if !hasOperatorAfterCaretMinus(s[i+2:]) {
				res.parentSetPos = i
				res.parentSetOp = "^-"
				return res
			}
		}
	}
	return res
}

func (p *parserState) parseRangeEndpoint(raw, outerForm string) *singleNode {
	if strings.HasPrefix(raw, "^") && !strings.HasPrefix(raw, "^{") {
		p.fail(raw, outerForm, "range endpoint cannot start with '^'")
	}
	sub := p.parseTopLevel(raw)
	if sub.IsRange() {
		p.fail(raw, outerForm, "nested range or parent-set in range endpoint")
		return nil
	}
	return sub.single
}

func (p *parserState) parseSingleSubExpr(raw, outerForm string) *singleNode {
	if raw == "" {
		p.fail("", outerForm, "empty single-object revision operand")
		return nil
	}
	sub := p.parseTopLevel(raw)
	if sub.IsRange() {
		p.fail(raw, outerForm, "range or parent-set cannot appear in single-object operand")
		return nil
	}
	return sub.single
}

func (p *parserState) parseTopLevel(s string) Expression {
	scan := scanTopLevel(s)

	if scan.dotPos >= 0 {
		leftRaw := s[:scan.dotPos]
		rightRaw := s[scan.dotPos+scan.dotLen:]
		isSym := scan.dotLen == 3
		formStr := ".."
		kind := RangeTwoDot
		if isSym {
			formStr = "..."
			kind = RangeSymmetric
		}

		if !isSym && leftRaw == "" && rightRaw == "" {
			headA := p.makeImplicitHEAD()
			headB := p.makeImplicitHEAD()
			rangeFI := FormInspection{
				Operand:    s,
				Form:       "..",
				Categories: revision.FormRange,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormRange, Dependencies: DepObjects},
				},
			}
			p.recordForm(rangeFI)
			p.fail(s, "..", "bare '..' range requires at least one endpoint")
			var forms []FormInspection
			forms = append(forms, headA.inspected...)
			forms = append(forms, headB.inspected...)
			forms = append(forms, rangeFI)
			return Expression{
				rng: &rangeNode{
					kind:       RangeTwoDot,
					first:      headA,
					second:     headB,
					inspected:  forms,
					categories: unionCategories(forms),
				},
			}
		}

		var leftNode, rightNode *singleNode
		if leftRaw == "" {
			leftNode = p.makeImplicitHEAD()
		} else {
			leftNode = p.parseRangeEndpoint(leftRaw, formStr)
		}
		if rightRaw == "" {
			rightNode = p.makeImplicitHEAD()
		} else {
			rightNode = p.parseRangeEndpoint(rightRaw, formStr)
		}

		rangeFI := FormInspection{
			Operand:    s,
			Form:       formStr,
			Categories: revision.FormRange,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormRange, Dependencies: DepObjects},
			},
		}
		p.recordForm(rangeFI)

		var forms []FormInspection
		if leftNode != nil {
			forms = append(forms, leftNode.inspected...)
		}
		if rightNode != nil {
			forms = append(forms, rightNode.inspected...)
		}
		forms = append(forms, rangeFI)
		leftSp := leftRaw
		if leftSp == "" {
			leftSp = "HEAD"
		}
		rightSp := rightRaw
		if rightSp == "" {
			rightSp = "HEAD"
		}
		return Expression{
			rng: &rangeNode{
				kind:              kind,
				first:             leftNode,
				firstSpelling:     leftSp,
				hasFirstSpelling:  true,
				second:            rightNode,
				secondSpelling:    rightSp,
				hasSecondSpelling: true,
				inspected:         forms,
				categories:        unionCategories(forms),
			},
		}
	}

	if strings.HasPrefix(s, "^") && !strings.HasPrefix(s, "^{") && scan.parentSetPos != 0 {
		negFI := FormInspection{
			Operand:    s,
			Form:       "^<rev>",
			Categories: revision.FormRange,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormRange, Dependencies: DepObjects},
			},
		}
		p.recordForm(negFI)

		rest := s[1:]
		var targetNode *singleNode
		if rest == "" {
			p.fail(s, "^<rev>", "missing revision after leading '^'")
		} else {
			sub := p.parseTopLevel(rest)
			if sub.IsRange() {
				p.fail(s, "^<rev>", "cannot combine leading '^' with range or parent-set")
			} else {
				targetNode = sub.single
			}
		}

		var forms []FormInspection
		if targetNode != nil {
			forms = append(forms, targetNode.inspected...)
		}
		forms = append(forms, negFI)
		return Expression{
			rng: &rangeNode{
				kind:             RangeNegative,
				first:            targetNode,
				firstSpelling:    rest,
				hasFirstSpelling: rest != "",
				inspected:        forms,
				categories:       unionCategories(forms),
			},
		}
	}

	if scan.parentSetPos >= 0 {
		baseRaw := s[:scan.parentSetPos]
		opStr := scan.parentSetOp
		rest := s[scan.parentSetPos+2:]

		var baseNode *singleNode
		if baseRaw == "" {
			p.fail(s, opStr, "parent-set operator requires a base revision")
		} else {
			baseNode = p.parseSingleSubExpr(baseRaw, opStr)
		}

		excludeN := 1
		kind := RangeAllParents
		switch opStr {
		case "^@":
			kind = RangeAllParents
		case "^!":
			kind = RangeCommitOnly
		case "^-":
			kind = RangeExcludeParent
			if rest != "" {
				val, ok := parseDecimalMaxInt32(rest)
				if !ok || val < 1 {
					p.fail(s, "^-", "invalid parent index after '^-'")
				} else {
					excludeN = val
				}
			}
		}

		setFI := FormInspection{
			Operand:    s,
			Form:       opStr,
			Categories: revision.FormParentSet,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormParentSet, Dependencies: DepObjects},
			},
		}
		p.recordForm(setFI)

		var forms []FormInspection
		if baseNode != nil {
			forms = append(forms, baseNode.inspected...)
		}
		forms = append(forms, setFI)
		return Expression{
			rng: &rangeNode{
				kind:             kind,
				first:            baseNode,
				firstSpelling:    baseRaw,
				hasFirstSpelling: baseRaw != "",
				excludeN:         excludeN,
				inspected:        forms,
				categories:       unionCategories(forms),
			},
		}
	}

	return Expression{
		single: p.parseSingle(s),
	}
}

func (p *parserState) makeImplicitHEAD() *singleNode {
	n := implicitHEADSingle()
	p.recordForm(n.inspected[0])
	return n
}

func findUnbracketedColon(s string) int {
	bracketDepth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c == '@' || c == '^') && i+1 < len(s) && s[i+1] == '{' {
			bracketDepth++
			i++
			continue
		}
		if bracketDepth > 0 && c == '}' {
			bracketDepth--
			continue
		}
		if bracketDepth == 0 && c == ':' {
			return i
		}
	}
	return -1
}

func hasUnclosedBrace(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c == '@' || c == '^') && i+1 < len(s) && s[i+1] == '{' {
			depth++
			i++
			continue
		}
		if depth > 0 && c == '}' {
			depth--
		}
	}
	return depth > 0
}

func hasTopLevelColonRangeOrParentSet(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c == '@' || c == '^') && i+1 < len(s) && s[i+1] == '{' {
			depth++
			i++
			continue
		}
		if depth > 0 && c == '}' {
			depth--
			continue
		}
		if depth > 0 {
			continue
		}
		if c == ':' {
			return true
		}
		if c == '.' && i+1 < len(s) && s[i+1] == '.' {
			return true
		}
		if c == '^' && i+1 < len(s) {
			switch s[i+1] {
			case '@', '!', '-':
				return true
			}
		}
	}
	return false
}

func hasTrailingTopLevelAtSelector(s string, caretPos int) bool {
	caretOpen := true
	inAt := false
	for i := caretPos + 2; i < len(s)-1; i++ {
		c := s[i]
		if caretOpen {
			if c == '@' && i+1 < len(s)-1 && s[i+1] == '{' {
				inAt = true
				i++
				continue
			}
			if c == '}' {
				if inAt {
					inAt = false
				} else {
					caretOpen = false
				}
			}
			continue
		}
		if c == '@' && i+1 < len(s)-1 && s[i+1] == '{' {
			inAt = true
			i++
			continue
		}
		if c == '}' && inAt {
			inAt = false
		}
	}
	return !caretOpen && inAt
}

func opaqueBracedSearchSpan(s string, allowTerminalParentSet bool) (start, end int, ok bool) {
	off := 0
	if allowTerminalParentSet && len(s) > 1 && s[0] == '^' && s[1] != '{' && s != "^@" && s != "^!" && !strings.HasPrefix(s, "^-") {
		off = 1
	}
	sub := s[off:]
	remEnd := len(sub)

	if allowTerminalParentSet {
		if remEnd >= 2 && (sub[remEnd-2:remEnd] == "^@" || sub[remEnd-2:remEnd] == "^!") && !hasUnclosedBrace(sub[:remEnd-2]) {
			remEnd -= 2
		} else {
			dStart := remEnd
			for dStart > 0 && sub[dStart-1] >= '0' && sub[dStart-1] <= '9' {
				dStart--
			}
			if dStart >= 2 && sub[dStart-2] == '^' && sub[dStart-1] == '-' && !hasUnclosedBrace(sub[:dStart-2]) {
				remEnd = dStart - 2
			}
		}
	}

	var (
		seenSearch  bool
		searchStart int
		searchEnd   int
	)
	for remEnd > 0 {
		dStart := remEnd
		for dStart > 0 && sub[dStart-1] >= '0' && sub[dStart-1] <= '9' {
			dStart--
		}
		if dStart > 1 && (sub[dStart-1] == '~' || sub[dStart-1] == '^') && !hasUnclosedBrace(sub[:dStart-1]) {
			remEnd = dStart - 1
			continue
		}
		if remEnd >= 3 && sub[remEnd-1] == '}' {
			relCaret := strings.LastIndex(sub[:remEnd-1], "^{")
			if relCaret >= 1 {
				inner := sub[relCaret+2 : remEnd-1]
				switch inner {
				case "", "object", "commit", "tree", "blob", "tag":
					remEnd = relCaret
					continue
				}
				if strings.HasPrefix(inner, "/") && !hasTrailingTopLevelAtSelector(sub[:remEnd], relCaret) {
					if !seenSearch {
						searchEnd = off + remEnd
						seenSearch = true
					}
					searchStart = off + relCaret
					remEnd = relCaret
					continue
				}
			}
		}
		break
	}
	if seenSearch && remEnd > 0 && !hasUnclosedBrace(sub[:remEnd]) && !hasTopLevelColonRangeOrParentSet(sub[:remEnd]) {
		return searchStart, searchEnd, true
	}
	if allowTerminalParentSet {
		if colonPos := findUnbracketedColon(s); colonPos > 0 {
			return opaqueBracedSearchSpan(s[:colonPos], false)
		}
	}
	return 0, 0, false
}

func parseSearchModifier(raw string) (pattern string, invert bool, ok bool) {
	if raw == "" || raw[0] != '!' {
		return raw, false, true
	}
	if strings.HasPrefix(raw, "!-") {
		return raw[2:], true, true
	}
	if strings.HasPrefix(raw, "!!") {
		return "!" + raw[2:], false, true
	}
	return "", false, false
}

func parseDecimalMaxInt32(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	var acc uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		acc = acc*10 + uint64(c-'0')
		if acc > math.MaxInt32 {
			return 0, false
		}
	}
	return int(acc), true
}

func parseDecimalUint64(s string) (uint64, bool, bool) {
	if s == "" {
		return 0, false, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, true, true
	}
	return v, true, false
}

func (p *parserState) parseSingle(s string) *singleNode {
	if s == "" {
		p.fail("", "", "empty single-object revision operand")
		return nil
	}
	if strings.HasPrefix(s, "-") {
		p.fail(s, "", "leading-dash option token is not a revision operand")
		return nil
	}

	// 1. Leading ':' -> global message search (len > 2 && ":/...") or index path.
	if s[0] == ':' {
		if len(s) > 2 && s[1] == '/' {
			pat, invert, ok := parseSearchModifier(s[2:])
			fi := FormInspection{
				Operand:    s,
				Form:       ":/",
				Categories: revision.FormMessageSearch,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormMessageSearch, Dependencies: DepObjects | DepReferences},
				},
			}
			p.recordForm(fi)
			if !ok {
				p.fail(s, ":/", "unsupported search modifier after ':/!'")
			}
			return &singleNode{
				kind:       singleGlobalSearch,
				operand:    s,
				pattern:    pat,
				invert:     invert,
				inspected:  []FormInspection{fi},
				categories: revision.FormMessageSearch,
			}
		}

		stage := 0
		pathPart := s[1:]
		if len(s) >= 3 && s[1] >= '0' && s[1] <= '3' && s[2] == ':' {
			stage = int(s[1] - '0')
			pathPart = s[3:]
		}
		fi := FormInspection{
			Operand:    s,
			Form:       ":<path>",
			Categories: revision.FormIndexPath,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormIndexPath, Dependencies: DepIndex},
			},
		}
		p.recordForm(fi)
		return &singleNode{
			kind:       singleIndexPath,
			operand:    s,
			stage:      stage,
			path:       pathPart,
			inspected:  []FormInspection{fi},
			categories: revision.FormIndexPath,
		}
	}

	// 2. Opaque braced message search (with optional trailing single-object
	// suffixes) whose base before '^{/' has no unbracketed ':' takes precedence
	// over any ':' inside the search text.
	if _, _, ok := opaqueBracedSearchSpan(s, false); ok {
		return p.parseSuffixOrAtom(s)
	}

	// 3. Unbracketed '<rev>:<path>' tree-path split (consumes all remaining bytes as path).
	if colonPos := findUnbracketedColon(s); colonPos >= 0 {
		revPart := s[:colonPos]
		pathPart := s[colonPos+1:]
		baseNode := p.parseSingleSubExpr(revPart, ":")
		fi := FormInspection{
			Operand:    pathPart,
			Form:       ":",
			Categories: revision.FormTreePath,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormTreePath, Dependencies: DepObjects},
			},
		}
		p.recordForm(fi)
		var forms []FormInspection
		if baseNode != nil {
			forms = append(forms, baseNode.inspected...)
		}
		forms = append(forms, fi)
		return &singleNode{
			kind:       singleTreePath,
			operand:    s,
			format:     p.format,
			base:       baseNode,
			path:       pathPart,
			inspected:  forms,
			categories: unionCategories(forms),
		}
	}

	return p.parseSuffixOrAtom(s)
}

func (p *parserState) parseSuffixOrAtom(s string) *singleNode {
	// 1. Trailing '~<digits>' or '^<digits>' outside unclosed braces.
	digitStart := len(s)
	for digitStart > 0 && s[digitStart-1] >= '0' && s[digitStart-1] <= '9' {
		digitStart--
	}
	if digitStart > 0 {
		opChar := s[digitStart-1]
		if (opChar == '~' || opChar == '^') && !hasUnclosedBrace(s[:digitStart-1]) {
			baseRaw := s[:digitStart-1]
			digits := s[digitStart:]
			var baseNode *singleNode
			if baseRaw == "" {
				p.fail(s, string(opChar), "missing base revision before step operator")
			} else {
				baseNode = p.parseSuffixOrAtom(baseRaw)
			}

			stepN := 1
			if digits != "" {
				val, ok := parseDecimalMaxInt32(digits)
				if !ok {
					p.fail(s, string(opChar), "step count out of range")
				} else {
					stepN = val
				}
			}

			cat := revision.FormAncestorStep
			sKind := singleAncestorStep
			if opChar == '^' {
				cat = revision.FormParentStep
				sKind = singleParentStep
			}
			fi := FormInspection{
				Operand:    s,
				Form:       string(opChar),
				Categories: cat,
				CategoryDependencies: []CategoryDependency{
					{Category: cat, Dependencies: DepObjects},
				},
			}
			p.recordForm(fi)

			var forms []FormInspection
			if baseNode != nil {
				forms = append(forms, baseNode.inspected...)
			}
			forms = append(forms, fi)
			return &singleNode{
				kind:       sKind,
				operand:    s,
				format:     p.format,
				base:       baseNode,
				stepN:      stepN,
				inspected:  forms,
				categories: unionCategories(forms),
			}
		}
	}

	// 2. Trailing '}' whose last '^{' delimiter opens a peel or braced search.
	if len(s) >= 3 && s[len(s)-1] == '}' {
		openBrace := -1
		for j := len(s) - 2; j >= 1; j-- {
			if s[j] == '{' && s[j-1] == '^' {
				openBrace = j
				break
			}
		}
		if openBrace >= 1 {
			caretPos := openBrace - 1
			baseRaw := s[:caretPos]
			inner := s[openBrace+1 : len(s)-1]
			if (strings.HasPrefix(inner, "/") && !hasTrailingTopLevelAtSelector(s, caretPos)) || strings.IndexByte(inner, '}') < 0 {
				var baseNode *singleNode
				if baseRaw == "" {
					p.fail(s, "^{}", "missing base revision before '^{...}'")
				} else {
					baseNode = p.parseSuffixOrAtom(baseRaw)
				}

				if strings.HasPrefix(inner, "/") {
					rawSearch := inner[1:]
					// When the byte immediately following '^{/' is '}', the empty
					// pattern before that first '}' matches the peeled commit directly
					// even when further bytes precede the outer closing '}'.
					if strings.HasPrefix(rawSearch, "}") {
						rawSearch = ""
					}
					pat, invert, ok := parseSearchModifier(rawSearch)
					fi := FormInspection{
						Operand:    s,
						Form:       "^{/}",
						Categories: revision.FormMessageSearch,
						CategoryDependencies: []CategoryDependency{
							{Category: revision.FormMessageSearch, Dependencies: DepObjects},
						},
					}
					p.recordForm(fi)
					if !ok {
						p.fail(s, "^{/}", "unsupported search modifier after '^{/!'")
					}
					var forms []FormInspection
					if baseNode != nil {
						forms = append(forms, baseNode.inspected...)
					}
					forms = append(forms, fi)
					return &singleNode{
						kind:       singleMessageSearchStep,
						operand:    s,
						format:     p.format,
						base:       baseNode,
						pattern:    pat,
						invert:     invert,
						inspected:  forms,
						categories: unionCategories(forms),
					}
				}

				var peelKind PeelKind
				switch inner {
				case "":
					peelKind = PeelEmpty
				case "object":
					peelKind = PeelObject
				case "commit":
					peelKind = PeelCommit
				case "tree":
					peelKind = PeelTree
				case "blob":
					peelKind = PeelBlob
				case "tag":
					peelKind = PeelTag
				default:
					peelKind = PeelEmpty
					p.fail(s, "^{"+inner+"}", "unsupported peel type")
				}

				formLabel := peelKind.String()
				fi := FormInspection{
					Operand:    s,
					Form:       formLabel,
					Categories: revision.FormPeeling,
					CategoryDependencies: []CategoryDependency{
						{Category: revision.FormPeeling, Dependencies: DepObjects},
					},
				}
				p.recordForm(fi)

				var forms []FormInspection
				if baseNode != nil {
					forms = append(forms, baseNode.inspected...)
				}
				forms = append(forms, fi)
				return &singleNode{
					kind:       singlePeelStep,
					operand:    s,
					format:     p.format,
					base:       baseNode,
					peel:       peelKind,
					inspected:  forms,
					categories: unionCategories(forms),
				}
			}
		}
	}

	// 3. Non-terminal range or parent-set operator before an already-peeled suffix.
	if subScan := scanTopLevel(s); subScan.parentSetPos >= 0 || subScan.dotPos >= 0 || (strings.HasPrefix(s, "^") && !strings.HasPrefix(s, "^{")) {
		_ = p.parseTopLevel(s)
		p.fail(s, "", "range or parent-set operator cannot precede revision suffix")
		return nil
	}

	return p.parseAtomOrSelectors(s)
}

func parseTrackingKeyword(raw string) (TrackingKind, bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 0x80 {
			return TrackingNone, false
		}
	}
	switch strings.ToLower(raw) {
	case "u", "upstream":
		return TrackingUpstream, true
	case "push":
		return TrackingPush, true
	default:
		return TrackingNone, false
	}
}

func findFirstTopLevelAtBrace(s string) int {
	caretBraceDepth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '^' && i+1 < len(s) && s[i+1] == '{' {
			caretBraceDepth++
			i++
			continue
		}
		if caretBraceDepth > 0 && c == '}' {
			caretBraceDepth--
			continue
		}
		if caretBraceDepth == 0 && c == '@' && i+1 < len(s) && s[i+1] == '{' {
			return i
		}
	}
	return -1
}

func (p *parserState) recordUnclosedAtSelector(fullOperand, unclosed string) {
	if tk, ok := parseTrackingKeyword(unclosed); ok {
		p.recordForm(FormInspection{
			Operand:    fullOperand,
			Form:       tk.formLabel(),
			Categories: revision.FormTracking,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
			},
		})
		return
	}
	formLabel := "@{}"
	if strings.HasPrefix(unclosed, "-") {
		formLabel = "@{-n}"
	}
	p.recordForm(FormInspection{
		Operand:    fullOperand,
		Form:       formLabel,
		Categories: revision.FormReferenceHistory,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
		},
	})
}

func (p *parserState) inspectMalformedSelectorTail(tail string) {
	pos := 0
	for pos < len(tail) {
		if strings.HasPrefix(tail[pos:], "@{") {
			closeIdx := strings.IndexByte(tail[pos+2:], '}')
			if closeIdx < 0 {
				p.recordUnclosedAtSelector(tail[pos:], tail[pos+2:])
				return
			}
			inner := tail[pos+2 : pos+2+closeIdx]
			if tk, ok := parseTrackingKeyword(inner); ok {
				p.recordForm(FormInspection{
					Operand:    tail[pos : pos+2+closeIdx+1],
					Form:       tk.formLabel(),
					Categories: revision.FormTracking,
					CategoryDependencies: []CategoryDependency{
						{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
					},
				})
			} else {
				p.recordForm(FormInspection{
					Operand:    tail[pos : pos+2+closeIdx+1],
					Form:       "@{n}",
					Categories: revision.FormReferenceHistory,
					CategoryDependencies: []CategoryDependency{
						{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
					},
				})
			}
			pos += 2 + closeIdx + 1
			continue
		}
		if strings.HasPrefix(tail[pos:], "^{/") {
			p.recordForm(FormInspection{
				Operand:    tail[pos:],
				Form:       "^{/}",
				Categories: revision.FormMessageSearch,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormMessageSearch, Dependencies: DepObjects},
				},
			})
			if closeIdx := strings.IndexByte(tail[pos+3:], '}'); closeIdx >= 0 {
				pos += 3 + closeIdx + 1
				continue
			}
			return
		}
		if strings.HasPrefix(tail[pos:], "^{") {
			p.recordForm(FormInspection{
				Operand:    tail[pos:],
				Form:       "^{}",
				Categories: revision.FormPeeling,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormPeeling, Dependencies: DepObjects},
				},
			})
			if closeIdx := strings.IndexByte(tail[pos+2:], '}'); closeIdx >= 0 {
				pos += 2 + closeIdx + 1
				continue
			}
			return
		}
		if strings.HasPrefix(tail[pos:], "^@") || strings.HasPrefix(tail[pos:], "^!") {
			p.recordForm(FormInspection{
				Operand:    tail[pos : pos+2],
				Form:       tail[pos : pos+2],
				Categories: revision.FormParentSet,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormParentSet, Dependencies: DepObjects},
				},
			})
			pos += 2
			continue
		}
		if strings.HasPrefix(tail[pos:], "^-") {
			end := pos + 2
			for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
				end++
			}
			p.recordForm(FormInspection{
				Operand:    tail[pos:end],
				Form:       "^-",
				Categories: revision.FormParentSet,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormParentSet, Dependencies: DepObjects},
				},
			})
			pos = end
			continue
		}
		if tail[pos] == '^' {
			p.recordForm(FormInspection{
				Operand:    tail[pos:],
				Form:       "^",
				Categories: revision.FormParentStep,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormParentStep, Dependencies: DepObjects},
				},
			})
			pos++
			for pos < len(tail) && tail[pos] != '~' && tail[pos] != '^' && !(tail[pos] == '@' && pos+1 < len(tail) && tail[pos+1] == '{') {
				pos++
			}
			continue
		}
		if tail[pos] == '~' {
			p.recordForm(FormInspection{
				Operand:    tail[pos:],
				Form:       "~",
				Categories: revision.FormAncestorStep,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormAncestorStep, Dependencies: DepObjects},
				},
			})
			pos++
			for pos < len(tail) && tail[pos] != '~' && tail[pos] != '^' && !(tail[pos] == '@' && pos+1 < len(tail) && tail[pos+1] == '{') {
				pos++
			}
			continue
		}
		pos++
	}
}

func (p *parserState) parseAtomOrSelectors(s string) *singleNode {
	if s == "@" {
		n := NewAt().single
		p.recordForm(n.inspected[0])
		return n
	}

	if firstAt := findFirstTopLevelAtBrace(s); firstAt >= 0 {
		baseStr := s[:firstAt]
		baseAlreadyInspected := false
		if strings.ContainsAny(baseStr, ":~^") {
			baseAlreadyInspected = true
			p.fail(s, "@{}", "invalid characters before '@{' selector")
			if baseStr != "" {
				_ = p.parseTopLevel(baseStr)
			}
		}

		rest := s[firstAt:]
		var contents []string
		for len(rest) > 0 {
			if !strings.HasPrefix(rest, "@{") {
				p.fail(s, "@{}", "unexpected trailing characters after '@{...}' selector")
				_ = p.buildSelectorChain(s, baseStr, contents, baseAlreadyInspected)
				p.inspectMalformedSelectorTail(rest)
				return nil
			}
			closeIdx := strings.IndexByte(rest[2:], '}')
			if closeIdx < 0 {
				unclosed := rest[2:]
				if len(contents) > 0 {
					_ = p.buildSelectorChain(s, baseStr, contents, baseAlreadyInspected)
				} else if !baseAlreadyInspected {
					_, isTrack := parseTrackingKeyword(unclosed)
					switch {
					case baseStr == "" && strings.HasPrefix(unclosed, "-"):
						// @{-n has no implicit HEAD base.
					case baseStr == "":
						for _, fi := range BaseHEAD().appendInspections(nil, isTrack) {
							p.recordForm(fi)
						}
					case baseStr == "@":
						for _, fi := range BaseAt().appendInspections(nil, isTrack) {
							p.recordForm(fi)
						}
					default:
						sb, err := BaseSpelling(baseStr)
						if err != nil {
							if !strings.HasPrefix(baseStr, "-") {
								p.recordForm(FormInspection{
									Operand:    baseStr,
									Form:       baseStr,
									Categories: revision.FormReferenceName,
									CategoryDependencies: []CategoryDependency{
										{Category: revision.FormReferenceName, Dependencies: DepReferences},
									},
								})
							}
						} else {
							for _, fi := range sb.appendInspections(nil, isTrack) {
								p.recordForm(fi)
							}
						}
					}
				}
				p.recordUnclosedAtSelector(s, unclosed)
				p.fail(s, "@{}", "unclosed '@{' selector")
				return nil
			}
			inner := rest[2 : 2+closeIdx]
			if strings.IndexByte(inner, '{') >= 0 {
				p.fail(s, "@{}", "nested '{' inside '@{...}' selector")
			}
			contents = append(contents, inner)
			rest = rest[2+closeIdx+1:]
		}

		return p.buildSelectorChain(s, baseStr, contents, baseAlreadyInspected)
	}

	if caretBrace := strings.Index(s, "^{"); caretBrace >= 0 {
		prefix := s[:caretBrace]
		tail := s[caretBrace:]
		if prefix != "" {
			_ = p.parseTopLevel(prefix)
		}
		if strings.HasPrefix(tail, "^{/") {
			p.recordForm(FormInspection{
				Operand:    s,
				Form:       "^{/}",
				Categories: revision.FormMessageSearch,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormMessageSearch, Dependencies: DepObjects},
				},
			})
			p.fail(s, "^{/}", "unclosed or misplaced braced search")
			return nil
		}
		p.recordForm(FormInspection{
			Operand:    s,
			Form:       "^{}",
			Categories: revision.FormPeeling,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormPeeling, Dependencies: DepObjects},
			},
		})
		p.fail(s, "^{}", "unclosed or misplaced peel operator")
		return nil
	}

	if opIdx := strings.IndexAny(s, "~^"); opIdx >= 0 {
		if opIdx > 0 {
			_ = p.parseTopLevel(s[:opIdx])
		}
		p.inspectMalformedSelectorTail(s[opIdx:])
		p.fail(s, string(s[opIdx]), "invalid revision operator syntax")
		return nil
	}

	atom, ok := classifyAmbiguousAtom(p.format, s)
	if !ok {
		p.recordForm(FormInspection{
			Operand:    s,
			Form:       s,
			Categories: revision.FormReferenceName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormReferenceName, Dependencies: DepReferences},
			},
		})
		p.fail(s, "", "invalid revision atom")
		return nil
	}
	fi := FormInspection{
		Operand:              s,
		Form:                 s,
		Categories:           atom.cats,
		CategoryDependencies: atom.catDeps,
	}
	p.recordForm(fi)
	return &singleNode{
		kind:        singleAmbiguous,
		operand:     s,
		format:      p.format,
		spelling:    s,
		fullID:      atom.fullID,
		hasFullID:   atom.hasFullID,
		describeHex: atom.describeHex,
		hasDescribe: atom.hasDescribe,
		ambigCats:   atom.cats,
		ambigDeps:   atom.catDeps,
		inspected:   []FormInspection{fi},
		categories:  atom.cats,
	}
}

func (p *parserState) buildSelectorChain(fullOperand, baseStr string, contents []string, baseAlreadyInspected bool) *singleNode {
	var forms []FormInspection
	recordAndAppend := func(fi FormInspection) {
		p.recordForm(fi)
		forms = append(forms, fi)
	}

	var selBase SelectorBase
	startIdx := 0
	hasTrackingAfter := false
	for _, c := range contents {
		if _, ok := parseTrackingKeyword(c); ok {
			hasTrackingAfter = true
			break
		}
	}

	// Check if first selector is @{-<n>} when baseStr == "".
	if !baseAlreadyInspected && baseStr == "" && len(contents) > 0 && strings.HasPrefix(contents[0], "-") {
		nStr := contents[0][1:]
		nVal, ok := parseDecimalMaxInt32(nStr)
		opLabel := "@{" + contents[0] + "}"
		recordAndAppend(FormInspection{
			Operand:    opLabel,
			Form:       "@{-n}",
			Categories: revision.FormReferenceHistory,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
			},
		})
		if !ok || nVal < 1 {
			p.fail(fullOperand, "@{-n}", "prior-checkout selector requires a positive integer")
			nVal = 1
		}
		if len(contents) == 1 {
			return &singleNode{
				kind:       singlePriorCheckout,
				operand:    fullOperand,
				format:     p.format,
				priorN:     nVal,
				inspected:  forms,
				categories: unionCategories(forms),
			}
		}
		selBase = SelectorBase{kind: basePriorCheckout, priorN: nVal}
		startIdx = 1
	} else if !baseAlreadyInspected {
		switch baseStr {
		case "":
			selBase = BaseHEAD()
			for _, fi := range selBase.appendInspections(nil, hasTrackingAfter) {
				recordAndAppend(fi)
			}
		case "@":
			selBase = BaseAt()
			for _, fi := range selBase.appendInspections(nil, hasTrackingAfter) {
				recordAndAppend(fi)
			}
		default:
			sb, err := BaseSpelling(baseStr)
			if err != nil {
				if !strings.HasPrefix(baseStr, "-") {
					recordAndAppend(FormInspection{
						Operand:    baseStr,
						Form:       baseStr,
						Categories: revision.FormReferenceName,
						CategoryDependencies: []CategoryDependency{
							{Category: revision.FormReferenceName, Dependencies: DepReferences},
						},
					})
				}
				p.fail(fullOperand, baseStr, "invalid reference base before '@{'")
			} else {
				selBase = sb
				for _, fi := range selBase.appendInspections(nil, hasTrackingAfter) {
					recordAndAppend(fi)
				}
			}
		}
	}

	var (
		tracking    = TrackingNone
		seenTrack   = false
		seenHistory = false
		histMode    = historyNone
		histOrdinal = 0
		histInstant = int64(0)
		histDateRaw = ""
	)

	for i := startIdx; i < len(contents); i++ {
		c := contents[i]
		if c == "" {
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       "@{}",
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
				},
			})
			p.fail(fullOperand, "@{}", "empty '@{}' selector")
			continue
		}
		if strings.HasPrefix(c, "-") {
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       "@{-n}",
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
				},
			})
			p.fail(fullOperand, "@{-n}", "'@{-n}' prior-checkout selector is only permitted at the start")
			continue
		}
		if tk, isTrack := parseTrackingKeyword(c); isTrack {
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       tk.formLabel(),
				Categories: revision.FormTracking,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
				},
			})
			if seenTrack || seenHistory {
				p.fail(fullOperand, tk.formLabel(), "invalid tracking selector order or repetition")
			}
			seenTrack = true
			tracking = tk
			continue
		}

		// History ordinal, numeric epoch instant (>= 100_000_000), or textual date.
		val, isDigits, overflow := parseDecimalUint64(c)
		switch {
		case isDigits && overflow || (isDigits && val > math.MaxInt64):
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       "@{n}",
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
				},
			})
			p.fail(fullOperand, "@{n}", "numeric history selector overflows int64")
		case isDigits && val >= 100_000_000:
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       fmt.Sprintf("@{%d}", val),
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
				},
			})
			if seenHistory {
				p.fail(fullOperand, "@{<instant>}", "duplicate history selector")
			}
			seenHistory = true
			histMode = historyInstant
			histInstant = int64(val)
		case isDigits:
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       "@{n}",
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
				},
			})
			if seenHistory {
				p.fail(fullOperand, "@{n}", "duplicate history selector")
			}
			seenHistory = true
			histMode = historyOrdinal
			histOrdinal = int(val)
		default:
			recordAndAppend(FormInspection{
				Operand:    fullOperand,
				Form:       "@{<date>}",
				Categories: revision.FormReferenceHistory,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences | DepDateParser},
				},
			})
			if seenHistory {
				p.fail(fullOperand, "@{<date>}", "duplicate history selector")
			}
			seenHistory = true
			histMode = historyDateText
			histDateRaw = c
		}
	}

	out := &singleNode{
		kind:        singleSelector,
		operand:     fullOperand,
		format:      p.format,
		selBase:     selBase,
		tracking:    tracking,
		histMode:    histMode,
		histOrdinal: histOrdinal,
		histInstant: histInstant,
		histDateRaw: histDateRaw,
		inspected:   slices.Clone(forms),
		categories:  unionCategories(forms),
	}
	if histMode == historyDateText {
		p.pendingDates = append(p.pendingDates, pendingDateItem{node: out})
	}
	return out
}
