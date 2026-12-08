package stdlib

import (
	"context"
	"math"
	"regexp/syntax"
	"strings"
	"unicode/utf8"

	"github.com/greatliontech/git-go/regex"
)

const endOfTextRune rune = -1

// Custom InstEmptyWidth condition bits above standard syntax.EmptyOp (0x01..0x20).
const (
	condSingleLineBOL uint32 = 1 << 8  // '^' in single-line mode: pos == 0 && !req.NotBOL
	condSingleLineEOL uint32 = 1 << 9  // '$' in single-line mode: pos == len(s) && !req.NotEOL
	condWordStart     uint32 = 1 << 10 // '\<' GNU word start: !IsWordChar(r1) && IsWordChar(r2)
	condWordEnd       uint32 = 1 << 11 // '\>' GNU word end: IsWordChar(r1) && !IsWordChar(r2)
)

type posixSpan struct {
	slot  int
	start int
	end   int
}

type progThread struct {
	inst    *syntax.Inst
	caps    []int
	log     []posixSpan
	openIdx []int
	steps   *int64
}

type progEntry struct {
	pc uint32
	t  *progThread
}

type progQueue struct {
	sparse []uint32
	dense  []progEntry
}

type progMachine struct {
	prog          *syntax.Prog
	parentSlot    []int
	q0, q1        progQueue
	pool          []*progThread
	matchcap      []int
	matchlog      []posixSpan
	matched       bool
	posixSubmatch bool
	epsGen        uint32
	seenEps       []uint32
	bestEpsCaps   [][]int
	bestEpsLog    [][]posixSpan
	stepCaps      []int
	stepLog       []posixSpan
	stepOpen      []int
	scratchCap    []int
	scratchLog    []posixSpan
	scratchOpen   []int
	stepCounters  []int64
	maxSteps      int64
	stepChecks    int
}

func (m *matcher) acquireProgMachine(numCap int, maxSteps int64, posixSubmatch bool, spanLen int) *progMachine {
	nInst := len(m.prog.Inst)
	capLen := max(numCap, m.prog.NumCap, 2)
	var pm *progMachine
	if v := m.machinePool.Get(); v != nil {
		cand := v.(*progMachine)
		if len(cand.q0.sparse) == nInst && cap(cand.matchcap) >= capLen {
			pm = cand
		}
	}
	if pm == nil {
		pm = &progMachine{
			prog:       m.prog,
			parentSlot: m.parentSlot,
			q0:         progQueue{sparse: make([]uint32, nInst), dense: make([]progEntry, 0, nInst)},
			q1:         progQueue{sparse: make([]uint32, nInst), dense: make([]progEntry, 0, nInst)},
			matchcap:   make([]int, numCap, capLen),
			seenEps:    make([]uint32, nInst),
			stepCaps:   make([]int, numCap, capLen),
			scratchCap: make([]int, numCap, capLen),
		}
	} else {
		pm.prog = m.prog
		pm.parentSlot = m.parentSlot
		pm.q0.dense = pm.q0.dense[:0]
		pm.q1.dense = pm.q1.dense[:0]
		pm.matchcap = pm.matchcap[:numCap]
		pm.stepCaps = pm.stepCaps[:numCap]
		pm.scratchCap = pm.scratchCap[:numCap]
	}
	pm.matched = false
	pm.posixSubmatch = posixSubmatch
	pm.maxSteps = maxSteps
	pm.stepChecks = 0
	pm.matchlog = pm.matchlog[:0]
	pm.stepLog = pm.stepLog[:0]
	pm.scratchLog = pm.scratchLog[:0]
	for i := range pm.matchcap {
		pm.matchcap[i] = -1
	}
	if posixSubmatch {
		if len(pm.bestEpsCaps) < nInst {
			pm.bestEpsCaps = make([][]int, nInst)
			pm.bestEpsLog = make([][]posixSpan, nInst)
		}
		openLen := numCap / 2
		if cap(pm.stepOpen) < openLen {
			pm.stepOpen = make([]int, openLen, capLen/2)
			pm.scratchOpen = make([]int, openLen, capLen/2)
		} else {
			pm.stepOpen = pm.stepOpen[:openLen]
			pm.scratchOpen = pm.scratchOpen[:openLen]
		}
	}
	wantCounters := spanLen + 1
	if cap(pm.stepCounters) < wantCounters {
		pm.stepCounters = make([]int64, wantCounters)
	} else {
		pm.stepCounters = pm.stepCounters[:wantCounters]
	}
	neededGen := uint64(spanLen) + 4
	if pm.epsGen == 0 || neededGen >= uint64(math.MaxUint32) || uint64(pm.epsGen)+neededGen >= uint64(math.MaxUint32) {
		clear(pm.seenEps)
		pm.epsGen = 1
	} else {
		pm.epsGen++
	}
	return pm
}

func (m *matcher) releaseProgMachine(pm *progMachine, runq, nextq *progQueue) {
	pm.clear(runq)
	pm.clear(nextq)
	if cap(pm.stepCounters) > 64*1024 {
		pm.stepCounters = nil
	}
	m.machinePool.Put(pm)
}

func (m *progMachine) alloc(inst *syntax.Inst) *progThread {
	var t *progThread
	wantCap := len(m.matchcap)
	if n := len(m.pool); n > 0 {
		t = m.pool[n-1]
		m.pool = m.pool[:n-1]
		if cap(t.caps) < wantCap {
			t.caps = make([]int, wantCap)
		} else {
			t.caps = t.caps[:wantCap]
		}
	} else {
		t = &progThread{caps: make([]int, wantCap)}
	}
	if m.posixSubmatch {
		wantOpen := wantCap / 2
		if cap(t.openIdx) < wantOpen {
			t.openIdx = make([]int, wantOpen)
		} else {
			t.openIdx = t.openIdx[:wantOpen]
		}
	}
	t.inst = inst
	return t
}

func (m *progMachine) free(t *progThread) {
	t.steps = nil
	m.pool = append(m.pool, t)
}

func (m *progMachine) clear(q *progQueue) {
	for i := range q.dense {
		if t := q.dense[i].t; t != nil {
			m.free(t)
			q.dense[i].t = nil
		}
	}
	q.dense = q.dense[:0]
}

// rewriteGoSingleLineAnchors rewrites single-line '^' and '$' anchors in a
// Go-dialect regex expression (accounting for inline '(?m)', '(?-m)', and
// '(?^)' flag scopes) into uniquely named empty capture markers while leaving
// '\A' and '\z' untouched so NotBOL/NotEOL suppress '^'/'$' without suppressing
// '\A'/'\z'.
func rewriteGoSingleLineAnchors(expr string) (string, string) {
	prefix := "__gitgo_anchor_"
	for strings.Contains(expr, prefix) {
		prefix += "_"
	}
	bolMarker := "(?P<" + prefix + "sbol>)"
	eolMarker := "(?P<" + prefix + "seol>)"

	var out strings.Builder
	out.Grow(len(expr) + 32)

	multiline := false
	var flagStack []bool

	for i := 0; i < len(expr); {
		switch expr[i] {
		case '\\':
			if i+1 < len(expr) && expr[i+1] == 'Q' {
				end := strings.Index(expr[i+2:], `\E`)
				if end >= 0 {
					out.WriteString(expr[i : i+2+end+2])
					i += 2 + end + 2
				} else {
					out.WriteString(expr[i:])
					return out.String(), prefix
				}
				continue
			}
			if i+1 < len(expr) {
				out.WriteString(expr[i : i+2])
				i += 2
			} else {
				out.WriteByte(expr[i])
				i++
			}

		case '[':
			start := i
			i++
			if i < len(expr) && expr[i] == '^' {
				i++
			}
			if i < len(expr) && expr[i] == ']' {
				i++
			}
			for i < len(expr) {
				if expr[i] == '\\' {
					if i+1 < len(expr) {
						i += 2
					} else {
						i++
					}
					continue
				}
				if expr[i] == '[' && i+1 < len(expr) && expr[i+1] == ':' {
					j := i + 2
					if j < len(expr) && expr[j] == '^' {
						j++
					}
					for j < len(expr) && expr[j] != ':' && expr[j] != ']' {
						j++
					}
					if j+1 < len(expr) && expr[j] == ':' && expr[j+1] == ']' {
						i = j + 2
						continue
					}
				}
				if expr[i] == ']' {
					i++
					break
				}
				i++
			}
			out.WriteString(expr[start:i])

		case '(':
			if i+1 < len(expr) && expr[i+1] == '?' {
				// Named capture (?P<name>...) or (?<name>...)?
				if (i+3 < len(expr) && expr[i+2] == 'P' && expr[i+3] == '<') ||
					(i+2 < len(expr) && expr[i+2] == '<') {
					closeIdx := strings.IndexByte(expr[i:], '>')
					if closeIdx >= 0 {
						flagStack = append(flagStack, multiline)
						out.WriteString(expr[i : i+closeIdx+1])
						i += closeIdx + 1
						continue
					}
				}
				// Flag group (?flags) or (?flags:...)
				j := i + 2
				newM := multiline
				neg := false
				validFlags := true
				for j < len(expr) && expr[j] != ')' && expr[j] != ':' {
					switch expr[j] {
					case '-':
						neg = true
					case '^':
						newM = false
						neg = false
					case 'm':
						newM = !neg
					case 'i', 's', 'U':
						// other valid RE2 flags
					default:
						validFlags = false
					}
					j++
				}
				if validFlags && j < len(expr) {
					if expr[j] == ')' {
						multiline = newM
						out.WriteString(expr[i : j+1])
						i = j + 1
						continue
					}
					if expr[j] == ':' {
						flagStack = append(flagStack, multiline)
						multiline = newM
						out.WriteString(expr[i : j+1])
						i = j + 1
						continue
					}
				}
			}
			flagStack = append(flagStack, multiline)
			out.WriteByte('(')
			i++

		case ')':
			if len(flagStack) > 0 {
				multiline = flagStack[len(flagStack)-1]
				flagStack = flagStack[:len(flagStack)-1]
			}
			out.WriteByte(')')
			i++

		case '^':
			if !multiline {
				out.WriteString(bolMarker)
			} else {
				out.WriteByte('^')
			}
			i++

		case '$':
			if !multiline {
				out.WriteString(eolMarker)
			} else {
				out.WriteByte('$')
			}
			i++

		default:
			out.WriteByte(expr[i])
			i++
		}
	}
	return out.String(), prefix
}

func compileProgWithCustomAnchors(
	progExpr string,
	isPOSIX bool,
	numSubexp int,
	anchorPrefix string,
) (*syntax.Prog, []int, []int, error) {
	parsed, err := syntax.Parse(progExpr, syntax.Perl)
	if err != nil {
		return nil, nil, nil, err
	}

	const markerCapBase = 1 << 20
	nextMarkerCap := markerCapBase
	customCond := make(map[int]uint32)

	nextSlot := 1
	nextRealGroup := 1
	realGroupSlot := make([]int, numSubexp+1)
	parentSlot := []int{0}

	wrapPOSIXQuants := isPOSIX && numSubexp > 0

	var rewriteAST func(re *syntax.Regexp, curParent int) *syntax.Regexp
	rewriteAST = func(re *syntax.Regexp, curParent int) *syntax.Regexp {
		if re == nil {
			return nil
		}
		if re.Op == syntax.OpCapture && strings.HasPrefix(re.Name, anchorPrefix) {
			suffix := strings.TrimPrefix(re.Name, anchorPrefix)
			var cond uint32
			switch suffix {
			case "sbol":
				cond = condSingleLineBOL
			case "seol":
				cond = condSingleLineEOL
			case "ws":
				cond = condWordStart
			case "we":
				cond = condWordEnd
			}
			if cond != 0 {
				mCap := nextMarkerCap
				nextMarkerCap++
				customCond[mCap] = cond
				re.Cap = mCap
				re.Name = ""
				return re
			}
		}

		if re.Op == syntax.OpCapture {
			slot := nextSlot
			nextSlot++
			parentSlot = append(parentSlot, curParent)
			if nextRealGroup <= numSubexp {
				realGroupSlot[nextRealGroup] = slot
				nextRealGroup++
			}
			re.Cap = slot
			for i, sub := range re.Sub {
				re.Sub[i] = rewriteAST(sub, slot)
			}
			return re
		}

		if wrapPOSIXQuants {
			switch re.Op {
			case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
				slot := nextSlot
				nextSlot++
				parentSlot = append(parentSlot, curParent)
				for i, sub := range re.Sub {
					re.Sub[i] = rewriteAST(sub, slot)
				}
				return &syntax.Regexp{
					Op:  syntax.OpCapture,
					Cap: slot,
					Sub: []*syntax.Regexp{re},
				}
			}
		}

		for i, sub := range re.Sub {
			re.Sub[i] = rewriteAST(sub, curParent)
		}
		return re
	}

	parsed = rewriteAST(parsed, 0)
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return nil, nil, nil, err
	}

	if len(customCond) > 0 {
		for i := range prog.Inst {
			inst := &prog.Inst[i]
			if inst.Op != syntax.InstCapture {
				continue
			}
			capID := int(inst.Arg / 2)
			condBit, ok := customCond[capID]
			if !ok {
				continue
			}
			if inst.Arg%2 == 0 {
				inst.Op = syntax.InstEmptyWidth
				inst.Arg = condBit
			} else {
				inst.Op = syntax.InstNop
				inst.Arg = 0
			}
		}
	}
	prog.NumCap = nextSlot * 2
	return prog, realGroupSlot, parentSlot, nil
}

func (m *matcher) prevRune(s string, pos int) rune {
	if pos <= 0 {
		return endOfTextRune
	}
	if m.byteMode {
		return rune(s[pos-1])
	}
	r, _ := utf8.DecodeLastRuneInString(s[:pos])
	return r
}

func (m *matcher) currRune(s string, pos int) rune {
	if pos >= len(s) {
		return endOfTextRune
	}
	if m.byteMode {
		return rune(s[pos])
	}
	r, _ := utf8.DecodeRuneInString(s[pos:])
	return r
}

func (m *matcher) stepRuneInInterval(s string, pos, end int) (rune, int) {
	if pos >= end {
		return endOfTextRune, 0
	}
	if m.byteMode {
		return rune(s[pos]), 1
	}
	r, w := utf8.DecodeRuneInString(s[pos:end])
	return r, w
}

func (m *matcher) emptyOpAt(s string, pos, start, end int, req regex.Request) uint32 {
	r1 := m.prevRune(s, pos)
	r2 := m.currRune(s, pos)
	ops := uint32(syntax.EmptyOpContext(r1, r2))

	if pos == start && req.NotBOL {
		ops &^= uint32(syntax.EmptyBeginLine)
	}
	if pos == end && req.NotEOL {
		ops &^= uint32(syntax.EmptyEndLine)
	}
	if pos == 0 && !req.NotBOL {
		ops |= condSingleLineBOL
	}
	if pos == len(s) && !req.NotEOL {
		ops |= condSingleLineEOL
	}
	if !syntax.IsWordChar(r1) && syntax.IsWordChar(r2) {
		ops |= condWordStart
	}
	if syntax.IsWordChar(r1) && !syntax.IsWordChar(r2) {
		ops |= condWordEnd
	}
	return ops
}

func isZeroWidthRepeatInScope(log []posixSpan, k int, parentSlot []int) bool {
	e := log[k]
	if e.end < 0 || e.start != e.end {
		return false
	}
	pSlot := 0
	if e.slot >= 0 && e.slot < len(parentSlot) {
		pSlot = parentSlot[e.slot]
	}
	for j := k - 1; j >= 0; j-- {
		if pSlot > 0 && log[j].slot == pSlot {
			return false
		}
		if log[j].slot == e.slot {
			return true
		}
	}
	return false
}

// betterPOSIX reports whether (candCaps, candLog) strictly outranks
// (currCaps, currLog) under POSIX match selection: earliest whole-match
// start first, then chronological pre-order subpattern priority across all
// iterations (earlier start, longer span, initial empty participation over
// non-participation, and suppression of superfluous zero-width repeats within
// the same enclosing repetition scope).
func (m *progMachine) betterPOSIX(candCaps []int, candLog []posixSpan, currCaps []int, currLog []posixSpan) bool {
	if candCaps[0] != currCaps[0] {
		return candCaps[0] < currCaps[0]
	}
	minLen := len(candLog)
	if len(currLog) < minLen {
		minLen = len(currLog)
	}
	for k := 0; k < minLen; k++ {
		c := candLog[k]
		o := currLog[k]
		if c.slot == o.slot {
			if c.start != o.start {
				return c.start < o.start
			}
			if c.end < 0 && o.end < 0 {
				continue
			}
			if c.end < 0 && o.end >= 0 {
				return true
			}
			if c.end >= 0 && o.end < 0 {
				return false
			}
			if c.end != o.end {
				return c.end > o.end
			}
			continue
		}
		cRep := isZeroWidthRepeatInScope(candLog, k, m.parentSlot)
		oRep := isZeroWidthRepeatInScope(currLog, k, m.parentSlot)
		if cRep != oRep {
			return !cRep
		}
		return c.slot < o.slot
	}
	if len(candLog) == len(currLog) {
		return false
	}
	if len(candLog) > len(currLog) {
		return !isZeroWidthRepeatInScope(candLog, minLen, m.parentSlot)
	}
	return isZeroWidthRepeatInScope(currLog, minLen, m.parentSlot)
}

func (m *matcher) searchProg(ctx context.Context, req regex.Request, start, end int, posixSubmatch bool) (regex.Match, error) {
	numCap := 2
	switch {
	case posixSubmatch:
		if m.prog.NumCap > numCap {
			numCap = m.prog.NumCap
		}
	case req.MaxGroups < 0:
		if m.prog.NumCap > numCap {
			numCap = m.prog.NumCap
		}
	case req.MaxGroups > 1:
		want := req.MaxGroups * 2
		if want > m.prog.NumCap {
			want = m.prog.NumCap
		}
		if want > numCap {
			numCap = want
		}
	}

	maxSteps := m.maxMatchSteps
	if maxSteps <= 0 {
		maxSteps = regex.DefaultLimits().MaxMatchSteps
	}

	pm := m.acquireProgMachine(numCap, maxSteps, posixSubmatch, end-start)
	runq, nextq := &pm.q0, &pm.q1

	s := req.Subject
	pos := start
	r, width := m.stepRuneInInterval(s, pos, end)
	r1, width1 := endOfTextRune, 0
	if r != endOfTextRune {
		r1, width1 = m.stepRuneInInterval(s, pos+width, end)
	}

	cond := m.emptyOpAt(s, pos, start, end, req)
	scratchCap := pm.scratchCap
	scratchLog := pm.scratchLog[:0]
	scratchOpen := pm.scratchOpen

	stepSlot := 0
	for {
		if len(runq.dense) == 0 && pm.matched {
			break
		}
		if !pm.matched {
			for i := range scratchCap {
				scratchCap[i] = -1
			}
			scratchCap[0] = pos
			if posixSubmatch {
				scratchLog = scratchLog[:0]
				for i := range scratchOpen {
					scratchOpen[i] = -1
				}
			}
			pm.stepCounters[stepSlot] = 0
			startSteps := &pm.stepCounters[stepSlot]
			stepSlot++
			var err error
			if _, err = pm.add(ctx, m.dialect, m.origin, runq, uint32(m.prog.Start), pos, scratchCap, scratchLog, scratchOpen, startSteps, cond, nil); err != nil {
				pm.scratchLog = scratchLog[:0]
				m.releaseProgMachine(pm, runq, nextq)
				return regex.Match{}, err
			}
		}

		nextPos := pos + width
		nextCond := m.emptyOpAt(s, nextPos, start, end, req)
		pm.epsGen++
		if pm.epsGen == 0 {
			clear(pm.seenEps)
			pm.epsGen = 1
		}
		if err := pm.step(ctx, m.dialect, m.origin, runq, nextq, pos, nextPos, r, nextCond); err != nil {
			pm.scratchLog = scratchLog[:0]
			m.releaseProgMachine(pm, runq, nextq)
			return regex.Match{}, err
		}
		if width == 0 {
			break
		}
		pos = nextPos
		cond = nextCond
		r, width = r1, width1
		if r != endOfTextRune {
			r1, width1 = m.stepRuneInInterval(s, pos+width, end)
		} else {
			r1, width1 = endOfTextRune, 0
		}
		runq, nextq = nextq, runq
	}
	pm.scratchLog = scratchLog[:0]

	if err := ctx.Err(); err != nil {
		m.releaseProgMachine(pm, runq, nextq)
		return regex.Match{}, err
	}
	if !pm.matched {
		m.releaseProgMachine(pm, runq, nextq)
		return regex.Match{}, nil
	}

	whole := regex.Span{
		Start:   pm.matchcap[0],
		End:     pm.matchcap[1],
		Matched: true,
	}
	if req.MaxGroups == 0 {
		m.releaseProgMachine(pm, runq, nextq)
		return regex.Match{Matched: true, Range: whole}, nil
	}
	if req.MaxGroups == 1 {
		m.releaseProgMachine(pm, runq, nextq)
		return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
	}

	totalGroups := m.numSubexp + 1
	if req.MaxGroups > 0 && totalGroups > req.MaxGroups {
		totalGroups = req.MaxGroups
	}
	groups := make([]regex.Span, totalGroups)
	groups[0] = whole
	for i := 1; i < totalGroups; i++ {
		slot := i
		if i < len(m.realGroupSlot) && m.realGroupSlot[i] > 0 {
			slot = m.realGroupSlot[i]
		}
		if 2*slot+1 < len(pm.matchcap) && pm.matchcap[2*slot] >= 0 {
			groups[i] = regex.Span{
				Start:   pm.matchcap[2*slot],
				End:     pm.matchcap[2*slot+1],
				Matched: true,
			}
		}
	}
	m.releaseProgMachine(pm, runq, nextq)
	return regex.Match{
		Matched: true,
		Range:   whole,
		Groups:  groups,
	}, nil
}

func (m *progMachine) checkBudget(ctx context.Context, dialect regex.Dialect, origin string, steps int64) error {
	m.stepChecks++
	if m.stepChecks&0xfff == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if steps > m.maxSteps {
		return &regex.PatternTooCostlyError{
			Engine:      engineName,
			Dialect:     dialect,
			Phase:       "match",
			Limit:       "match_steps",
			Bound:       m.maxSteps,
			Observed:    steps,
			HasObserved: true,
			Origin:      origin,
		}
	}
	return nil
}

func (m *progMachine) add(
	ctx context.Context,
	dialect regex.Dialect,
	origin string,
	q *progQueue,
	pc uint32,
	pos int,
	caps []int,
	log []posixSpan,
	openIdx []int,
	steps *int64,
	cond uint32,
	t *progThread,
) (*progThread, error) {
Again:
	if pc == 0 {
		return t, nil
	}

	inst := &m.prog.Inst[pc]
	isQueuedInst := false
	switch inst.Op {
	case syntax.InstMatch, syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
		isQueuedInst = true
	}

	if isQueuedInst {
		if j := q.sparse[pc]; j < uint32(len(q.dense)) && q.dense[j].pc == pc {
			if m.posixSubmatch && m.betterPOSIX(caps, log, q.dense[j].t.caps, q.dense[j].t.log) {
				*steps++
				if err := m.checkBudget(ctx, dialect, origin, *steps); err != nil {
					return t, err
				}
				copy(q.dense[j].t.caps, caps)
				q.dense[j].t.log = append(q.dense[j].t.log[:0], log...)
				copy(q.dense[j].t.openIdx, openIdx)
				q.dense[j].t.steps = steps
			}
			return t, nil
		}
	} else {
		if m.seenEps[pc] == m.epsGen {
			if !m.posixSubmatch || !m.betterPOSIX(caps, log, m.bestEpsCaps[pc], m.bestEpsLog[pc]) {
				return t, nil
			}
		}
		m.seenEps[pc] = m.epsGen
		if m.posixSubmatch {
			if cap(m.bestEpsCaps[pc]) < len(caps) {
				m.bestEpsCaps[pc] = make([]int, len(caps))
			} else {
				m.bestEpsCaps[pc] = m.bestEpsCaps[pc][:len(caps)]
			}
			copy(m.bestEpsCaps[pc], caps)
			m.bestEpsLog[pc] = append(m.bestEpsLog[pc][:0], log...)
		}
	}

	*steps++
	if err := m.checkBudget(ctx, dialect, origin, *steps); err != nil {
		return t, err
	}

	switch inst.Op {
	case syntax.InstFail:
		return t, nil
	case syntax.InstAlt, syntax.InstAltMatch:
		var err error
		t, err = m.add(ctx, dialect, origin, q, inst.Out, pos, caps, log, openIdx, steps, cond, t)
		if err != nil {
			return t, err
		}
		pc = inst.Arg
		goto Again
	case syntax.InstEmptyWidth:
		if inst.Arg&^cond == 0 {
			pc = inst.Out
			goto Again
		}
		return t, nil
	case syntax.InstNop:
		pc = inst.Out
		goto Again
	case syntax.InstCapture:
		idx := int(inst.Arg)
		if idx < len(caps) {
			slot := idx / 2
			opos := caps[idx]
			caps[idx] = pos
			if idx%2 == 0 && idx+1 < len(caps) {
				oend := caps[idx+1]
				caps[idx+1] = -1
				if m.posixSubmatch && slot > 0 && slot < len(openIdx) {
					oOpen := openIdx[slot]
					lIdx := len(log)
					log = append(log, posixSpan{slot: slot, start: pos, end: -1})
					openIdx[slot] = lIdx
					_, err := m.add(ctx, dialect, origin, q, inst.Out, pos, caps, log, openIdx, steps, cond, nil)
					openIdx[slot] = oOpen
					caps[idx] = opos
					caps[idx+1] = oend
					return t, err
				}
				_, err := m.add(ctx, dialect, origin, q, inst.Out, pos, caps, log, openIdx, steps, cond, nil)
				caps[idx] = opos
				caps[idx+1] = oend
				return t, err
			}
			if m.posixSubmatch && slot > 0 && slot < len(openIdx) && openIdx[slot] >= 0 && openIdx[slot] < len(log) {
				lIdx := openIdx[slot]
				oEnd := log[lIdx].end
				log[lIdx].end = pos
				openIdx[slot] = -1
				_, err := m.add(ctx, dialect, origin, q, inst.Out, pos, caps, log, openIdx, steps, cond, nil)
				log[lIdx].end = oEnd
				openIdx[slot] = lIdx
				caps[idx] = opos
				return t, err
			}
			_, err := m.add(ctx, dialect, origin, q, inst.Out, pos, caps, log, openIdx, steps, cond, nil)
			caps[idx] = opos
			return t, err
		}
		pc = inst.Out
		goto Again
	case syntax.InstMatch, syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
		if t == nil {
			t = m.alloc(inst)
		} else {
			t.inst = inst
		}
		t.steps = steps
		if len(caps) > 0 && &t.caps[0] != &caps[0] {
			copy(t.caps, caps)
		}
		if m.posixSubmatch {
			t.log = append(t.log[:0], log...)
			copy(t.openIdx, openIdx)
		}
		j := len(q.dense)
		q.dense = append(q.dense, progEntry{pc: pc, t: t})
		q.sparse[pc] = uint32(j)
		return nil, nil
	default:
		return t, nil
	}
}

func (m *progMachine) step(
	ctx context.Context,
	dialect regex.Dialect,
	origin string,
	runq, nextq *progQueue,
	pos, nextPos int,
	c rune,
	nextCond uint32,
) error {
	for j := 0; j < len(runq.dense); j++ {
		t := runq.dense[j].t
		if t == nil {
			continue
		}
		runq.dense[j].t = nil
		if m.matched && m.matchcap[0] < t.caps[0] {
			m.free(t)
			continue
		}
		inst := t.inst
		advance := false
		switch inst.Op {
		case syntax.InstMatch:
			t.caps[1] = pos
			if !m.matched || t.caps[0] < m.matchcap[0] ||
				(t.caps[0] == m.matchcap[0] && (pos > m.matchcap[1] || (pos == m.matchcap[1] && m.posixSubmatch && m.betterPOSIX(t.caps, t.log, m.matchcap, m.matchlog)))) {
				copy(m.matchcap, t.caps)
				if m.posixSubmatch {
					m.matchlog = append(m.matchlog[:0], t.log...)
				}
			}
			m.matched = true
		case syntax.InstRune:
			advance = c != endOfTextRune && inst.MatchRune(c)
		case syntax.InstRune1:
			advance = c != endOfTextRune && c == inst.Rune[0]
		case syntax.InstRuneAny:
			advance = c != endOfTextRune
		case syntax.InstRuneAnyNotNL:
			advance = c != endOfTextRune && c != '\n'
		}
		if advance {
			*t.steps++
			if err := m.checkBudget(ctx, dialect, origin, *t.steps); err != nil {
				m.free(t)
				return err
			}
			copy(m.stepCaps, t.caps)
			if m.posixSubmatch {
				m.stepLog = append(m.stepLog[:0], t.log...)
				copy(m.stepOpen, t.openIdx)
			}
			var err error
			t, err = m.add(ctx, dialect, origin, nextq, inst.Out, nextPos, m.stepCaps, m.stepLog, m.stepOpen, t.steps, nextCond, t)
			if err != nil {
				if t != nil {
					m.free(t)
				}
				return err
			}
		}
		if t != nil {
			m.free(t)
		}
	}
	runq.dense = runq.dense[:0]
	return nil
}
