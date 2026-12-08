package merge

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// SequenceKind identifies the operation kind of a multi-step sequence.
type SequenceKind string

const (
	// SequenceRebase denotes an interactive or non-interactive rebase sequence.
	SequenceRebase SequenceKind = "rebase"
	// SequenceCherryPick denotes a multi-commit cherry-pick sequence.
	SequenceCherryPick SequenceKind = "cherry-pick"
	// SequenceRevert denotes a multi-commit revert sequence.
	SequenceRevert SequenceKind = "revert"
	// SequenceAM denotes a mailed-patch (`am`) sequence using the shared cursor
	// and stop/continue/skip/abandon lifecycle without a todo text format.
	SequenceAM SequenceKind = "am"
)

// Valid reports whether k is a defined [SequenceKind].
func (k SequenceKind) Valid() bool {
	switch k {
	case SequenceRebase, SequenceCherryPick, SequenceRevert, SequenceAM:
		return true
	default:
		return false
	}
}

// String returns the canonical wire name of k.
func (k SequenceKind) String() string { return string(k) }

// InstructionKind identifies one instruction in a [TodoSheet].
type InstructionKind string

const (
	// InstPick applies a commit and keeps its commit message.
	InstPick InstructionKind = "pick"
	// InstReword applies a commit and edits its commit message.
	InstReword InstructionKind = "reword"
	// InstEdit applies a commit and pauses the sequence for amendment.
	InstEdit InstructionKind = "edit"
	// InstSquash folds a commit into the preceding commit and combines their messages.
	InstSquash InstructionKind = "squash"
	// InstFixup folds a commit into the preceding commit using [FixupFlag] message rules.
	InstFixup InstructionKind = "fixup"
	// InstExec runs a shell command at the current sequence tip.
	InstExec InstructionKind = "exec"
	// InstBreak pauses the sequence cleanly before the next instruction.
	InstBreak InstructionKind = "break"
	// InstDrop omits a commit from the rebased sequence.
	InstDrop InstructionKind = "drop"
	// InstLabel records the current HEAD commit under a sequence-local label name.
	InstLabel InstructionKind = "label"
	// InstReset moves the current sequence tip to a labeled or resolved commit.
	InstReset InstructionKind = "reset"
	// InstMerge creates a merge commit over the current tip and one or more targets.
	InstMerge InstructionKind = "merge"
	// InstUpdateRef queues a branch reference to be updated when the sequence completes.
	InstUpdateRef InstructionKind = "update-ref"
	// InstRevert applies the inverse changes of a commit as a new commit.
	InstRevert InstructionKind = "revert"
	// InstMail applies one parsed mailbox patch as a commit.
	InstMail InstructionKind = "mail"
)

// ValidFor reports whether k is an admissible instruction for seqKind.
func (k InstructionKind) ValidFor(seqKind SequenceKind) bool {
	switch seqKind {
	case SequenceRebase:
		switch k {
		case InstPick, InstReword, InstEdit, InstSquash, InstFixup,
			InstExec, InstBreak, InstDrop, InstLabel, InstReset,
			InstMerge, InstUpdateRef:
			return true
		}
	case SequenceCherryPick:
		return k == InstPick
	case SequenceRevert:
		return k == InstRevert
	case SequenceAM:
		return k == InstMail
	}
	return false
}

// ShortAlias returns the single-character rebase alias of k (`p/r/e/s/f/x/b/d/l/t/m/u`),
// or 0 if k has no short alias.
func (k InstructionKind) ShortAlias() byte {
	switch k {
	case InstPick:
		return 'p'
	case InstReword:
		return 'r'
	case InstEdit:
		return 'e'
	case InstSquash:
		return 's'
	case InstFixup:
		return 'f'
	case InstExec:
		return 'x'
	case InstBreak:
		return 'b'
	case InstDrop:
		return 'd'
	case InstLabel:
		return 'l'
	case InstReset:
		return 't'
	case InstMerge:
		return 'm'
	case InstUpdateRef:
		return 'u'
	default:
		return 0
	}
}

// String returns the canonical full command name of k.
func (k InstructionKind) String() string { return string(k) }

// FixupFlag classifies the wire message mode of a [InstFixup] instruction.
type FixupFlag uint8

const (
	// FixupPlain (`fixup`) discards the fixup commit's message.
	FixupPlain FixupFlag = 0
	// FixupReplaceMessage (`fixup -C`) replaces preceding non-squash messages
	// with the fixup commit's message without requesting editor/hook review.
	FixupReplaceMessage FixupFlag = 1
	// FixupEditMessage (`fixup -c`) replaces preceding non-squash messages with
	// the fixup commit's message (or Message override).
	FixupEditMessage FixupFlag = 2
)

// Valid reports whether f is a defined [FixupFlag].
func (f FixupFlag) Valid() bool {
	return f <= FixupEditMessage
}

// Flag classifies the original-commit message flag of an [InstMerge]
// instruction (`merge`, `merge -C <id>`, or `merge -c <id>`).
type Flag uint8

const (
	// FlagNone creates a merge commit without sourcing a message from an original merge commit.
	FlagNone Flag = 0
	// FlagReuseCommit (`merge -C <id>`) reuses the original merge commit's message verbatim.
	FlagReuseCommit Flag = 1
	// FlagEditCommit (`merge -c <id>`) seeds the merge commit's message from the original merge commit for editing.
	FlagEditCommit Flag = 2
)

// Valid reports whether f is a defined [Flag].
func (f Flag) Valid() bool {
	return f <= FlagEditCommit
}

// Target identifies one target of an [InstMerge] instruction: either a
// previously defined sequence `Label` or an explicitly resolved external
// `Commit`.
type Target struct {
	Label  string
	Commit object.Commit
}

// Instruction represents one programmatic or parsed sequence step.
type Instruction struct {
	Kind            InstructionKind
	Commit          object.Commit
	Subject         string
	OriginallyEmpty bool
	// Message supplies replacement commit message bytes for reword, squash,
	// fixup, or merge instructions (nil uses the instruction's default message).
	Message []byte
	// FixupFlag selects plain, -C, or -c on InstFixup.
	FixupFlag FixupFlag
	// Command holds verbatim shell command bytes on InstExec.
	Command []byte
	// Label names the label on InstLabel or target label on InstReset.
	Label string
	// NewRoot marks `reset [new root]` on InstReset.
	NewRoot bool
	// MergeFlag selects plain, -C, or -c on InstMerge (with SourceCommit == Commit).
	MergeFlag    Flag
	MergeTargets []Target
	// Ref names the reference target on InstUpdateRef.
	Ref reference.Name
	// MailStepIndex identifies the caller's mail step ordinal on SequenceAM.
	MailStepIndex int
	// RawLine retains the original parsed line (including line ending) when
	// decoded by ParseTodo so unedited sheets round-trip losslessly.
	RawLine []byte
}

// CloneInstruction returns a deep copy of ins.
func CloneInstruction(ins Instruction) Instruction {
	cp := ins
	if ins.Message != nil {
		cp.Message = bytes.Clone(ins.Message)
	}
	if ins.Command != nil {
		cp.Command = bytes.Clone(ins.Command)
	}
	if ins.MergeTargets != nil {
		cp.MergeTargets = slices.Clone(ins.MergeTargets)
	}
	if ins.RawLine != nil {
		cp.RawLine = bytes.Clone(ins.RawLine)
	}
	return cp
}

// TodoLine represents one physical line of a parsed [TodoSheet], retaining
// comments, blank lines, `noop`, and executable instructions in exact order for
// lossless round-tripping.
type TodoLine struct {
	Raw            []byte
	IsNoop         bool
	HasInstruction bool
	InstructionIdx int
}

// TodoSheet holds parsed instructions alongside original physical lines.
type TodoSheet struct {
	Kind         SequenceKind
	Instructions []Instruction
	Lines        []TodoLine
}

// CommitResolver resolves commit operand tokens in todo text (full/short hex
// IDs or revision expressions) into [object.Commit] values.
type CommitResolver interface {
	ResolveTodoCommit(ctx context.Context, spec string) (object.Commit, error)
}

// CommitResolverFunc adapts an ordinary function to [CommitResolver].
type CommitResolverFunc func(ctx context.Context, spec string) (object.Commit, error)

// ResolveTodoCommit invokes f(ctx, spec) or fails with [ErrInvalidSequence] when f is nil.
func (f CommitResolverFunc) ResolveTodoCommit(ctx context.Context, spec string) (object.Commit, error) {
	if ctx == nil {
		panic("merge: nil context.Context in CommitResolverFunc.ResolveTodoCommit is misuse")
	}
	if f == nil {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    spec,
			Reason:   "nil CommitResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, spec)
}

// ParseTodoOptions configures [ParseTodo].
type ParseTodoOptions struct {
	Kind          SequenceKind
	CommentPrefix string
	Resolver      CommitResolver
	Onto          object.Commit
}

// DefaultParseTodoOptions returns standard [ParseTodoOptions] for `rebase` with
// `"#"` comment prefix.
func DefaultParseTodoOptions() ParseTodoOptions {
	return ParseTodoOptions{
		Kind:          SequenceRebase,
		CommentPrefix: "#",
	}
}

// FormatTodoOptions configures [FormatTodo].
type FormatTodoOptions struct {
	Kind               SequenceKind
	AbbreviateCommands bool
	AbbrevLen          int
	AbbrevByID         map[object.ID]string
	CommentPrefix      string
	PreserveRaw        bool
}

// DefaultFormatTodoOptions returns canonical [FormatTodoOptions] for `rebase`
// with full command names and `"#"` comment prefix.
func DefaultFormatTodoOptions() FormatTodoOptions {
	return FormatTodoOptions{
		Kind:          SequenceRebase,
		CommentPrefix: "#",
	}
}

func parseTodoCommandToken(tok string, seqKind SequenceKind) (InstructionKind, bool) {
	switch seqKind {
	case SequenceCherryPick:
		if tok == "pick" || tok == "p" {
			return InstPick, true
		}
		return "", false
	case SequenceRevert:
		if tok == "revert" {
			return InstRevert, true
		}
		return "", false
	case SequenceRebase:
		switch tok {
		case "pick", "p":
			return InstPick, true
		case "reword", "r":
			return InstReword, true
		case "edit", "e":
			return InstEdit, true
		case "squash", "s":
			return InstSquash, true
		case "fixup", "f":
			return InstFixup, true
		case "exec", "x":
			return InstExec, true
		case "break", "b":
			return InstBreak, true
		case "drop", "d":
			return InstDrop, true
		case "label", "l":
			return InstLabel, true
		case "reset", "t":
			return InstReset, true
		case "merge", "m":
			return InstMerge, true
		case "update-ref", "u":
			return InstUpdateRef, true
		}
	}
	return "", false
}

func splitTodoToken(s string) (tok, rest string) {
	s = strings.TrimLeft(s, " \t")
	i := 0
	for i < len(s) && s[i] != ' ' && s[i] != '\t' {
		i++
	}
	tok = s[:i]
	rest = strings.TrimLeft(s[i:], " \t")
	return tok, rest
}

func stripSingleTodoLineEnding(raw []byte) string {
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
	}
	return string(raw)
}

func splitFlagCOrCommit(rest string) (hasFlag bool, flag byte, commitTok, tail string, ok bool) {
	s := strings.TrimLeft(rest, " \t")
	if strings.HasPrefix(s, "-C") {
		after := strings.TrimLeft(s[2:], " \t")
		cTok, r := splitTodoToken(after)
		return true, 'C', cTok, r, true
	}
	if strings.HasPrefix(s, "-c") {
		after := strings.TrimLeft(s[2:], " \t")
		cTok, r := splitTodoToken(after)
		return true, 'c', cTok, r, true
	}
	if strings.HasPrefix(s, "-") {
		tok, _ := splitTodoToken(s)
		return true, 0, tok, "", false
	}
	cTok, r := splitTodoToken(s)
	return false, 0, cTok, r, true
}

// ParseTodo parses a rebase, cherry-pick, or revert todo sheet into a
// [TodoSheet], preserving raw lines for lossless round-tripping and validating
// syntax across all lines before returning [InvalidSequenceError].
func ParseTodo(ctx context.Context, data []byte, opts ParseTodoOptions) (TodoSheet, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ParseTodo is misuse")
	}
	kind := opts.Kind
	if kind == "" {
		kind = SequenceRebase
	}
	if !kind.Valid() || kind == SequenceAM {
		return TodoSheet{}, &InvalidSequenceError{
			Position: -1,
			Input:    string(kind),
			Reason:   "todo text parsing is defined only for rebase, cherry-pick, and revert sequences",
		}
	}
	commentPrefix := opts.CommentPrefix
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	if err := ValidateCommentPrefix(commentPrefix); err != nil {
		return TodoSheet{}, &InvalidSequenceError{
			Position: -1,
			Input:    "CommentPrefix",
			Reason:   err.Error(),
			Cause:    err,
		}
	}
	if fn, ok := opts.Resolver.(CommitResolverFunc); ok && fn == nil {
		return TodoSheet{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Resolver",
			Reason:   "nil CommitResolverFunc",
		}
	}

	// Pass 1: Syntax scan BEFORE cancellation or CommitResolver lookups.
	type rawParsedItem struct {
		lineNo    int
		raw       []byte
		content   string
		isComment bool
		isNoop    bool
		cmd       InstructionKind
		rest      string
	}
	var parsedLines []rawParsedItem
	var issues []SequenceValidationIssue

	rem := data
	lineIdx := 0
	for len(rem) > 0 {
		nl := bytes.IndexByte(rem, '\n')
		var rawLine []byte
		if nl < 0 {
			rawLine = bytes.Clone(rem)
			rem = nil
		} else {
			rawLine = bytes.Clone(rem[:nl+1])
			rem = rem[nl+1:]
		}
		trimmed := stripSingleTodoLineEnding(rawLine)
		wsTrimmed := strings.TrimLeft(trimmed, " \t")
		if wsTrimmed == "" || strings.HasPrefix(wsTrimmed, commentPrefix) {
			parsedLines = append(parsedLines, rawParsedItem{
				lineNo:    lineIdx,
				raw:       rawLine,
				isComment: true,
			})
			lineIdx++
			continue
		}
		tok, rest := splitTodoToken(trimmed)
		if tok == "noop" && strings.TrimSpace(rest) == "" && kind == SequenceRebase {
			parsedLines = append(parsedLines, rawParsedItem{
				lineNo: lineIdx,
				raw:    rawLine,
				isNoop: true,
			})
			lineIdx++
			continue
		}
		cmd, ok := parseTodoCommandToken(tok, kind)
		if !ok {
			issues = append(issues, SequenceValidationIssue{
				Position: lineIdx,
				Input:    tok,
				Reason:   fmt.Sprintf("unknown command %q for %s sequence", tok, kind),
			})
			lineIdx++
			continue
		}
		parsedLines = append(parsedLines, rawParsedItem{
			lineNo:  lineIdx,
			raw:     rawLine,
			content: trimmed,
			cmd:     cmd,
			rest:    rest,
		})
		lineIdx++
	}

	// Pre-validate command operand syntax before cancellation/reads.
	for _, pl := range parsedLines {
		if pl.isComment || pl.isNoop {
			continue
		}
		switch pl.cmd {
		case InstBreak:
			if strings.TrimSpace(pl.rest) != "" {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "break takes no arguments",
				})
			}
		case InstExec:
			if strings.TrimSpace(pl.rest) == "" {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "exec requires command bytes",
				})
			}
		case InstLabel:
			lbl := strings.TrimSpace(pl.rest)
			if !isValidRewrittenLabelName(lbl) {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   fmt.Sprintf("invalid label name %q", lbl),
				})
			}
		case InstReset:
			rest := strings.TrimSpace(pl.rest)
			if rest == "" {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "reset requires a label, commit, or [new root]",
				})
			}
		case InstUpdateRef:
			refStr := strings.TrimSpace(pl.rest)
			if !isValidUpdateRefName(refStr) {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   fmt.Sprintf("invalid update-ref reference name %q", refStr),
				})
			}
		case InstPick, InstReword, InstEdit, InstSquash, InstDrop, InstRevert:
			commitTok, _ := splitTodoToken(pl.rest)
			if commitTok == "" {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   fmt.Sprintf("%s requires a commit operand", pl.cmd),
				})
			}
		case InstFixup:
			_, _, cTok, _, flagOK := splitFlagCOrCommit(pl.rest)
			if !flagOK {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   fmt.Sprintf("unknown fixup flag %q", cTok),
				})
				continue
			}
			if cTok == "" {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "fixup requires a commit operand",
				})
			}
		case InstMerge:
			hasFlag, flagCh, cTok, r2, flagOK := splitFlagCOrCommit(pl.rest)
			if !flagOK {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   fmt.Sprintf("unknown merge flag %q", cTok),
				})
				continue
			}
			firstTargetTok := cTok
			if hasFlag {
				if cTok == "" {
					issues = append(issues, SequenceValidationIssue{
						Position: pl.lineNo,
						Input:    pl.content,
						Reason:   fmt.Sprintf("merge -%c requires a commit operand", flagCh),
					})
					continue
				}
				firstTargetTok, _ = splitTodoToken(r2)
			}
			if firstTargetTok == "" || firstTargetTok == commentPrefix || strings.HasPrefix(firstTargetTok, commentPrefix) {
				issues = append(issues, SequenceValidationIssue{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "merge requires at least one target label or commit",
				})
			}
		}
	}

	if len(issues) > 0 {
		return TodoSheet{}, &InvalidSequenceError{
			Position: issues[0].Position,
			Input:    issues[0].Input,
			Reason:   issues[0].Reason,
			Issues:   issues,
		}
	}
	if err := ctx.Err(); err != nil {
		return TodoSheet{}, err
	}

	definedLabels := make(map[string]bool)
	if opts.Onto != nil {
		definedLabels["onto"] = true
	}

	resolveCommit := func(lineNo int, spec string) (object.Commit, error) {
		if opts.Resolver == nil {
			return nil, &InvalidSequenceError{
				Position: lineNo,
				Input:    spec,
				Reason:   "CommitResolver is required to resolve todo commit operands",
			}
		}
		c, err := opts.Resolver.ResolveTodoCommit(ctx, spec)
		if err != nil {
			return nil, err
		}
		if c == nil {
			return nil, &InvalidSequenceError{
				Position: lineNo,
				Input:    spec,
				Reason:   fmt.Sprintf("commit operand %q resolved to nil", spec),
			}
		}
		return c, nil
	}

	sheet := TodoSheet{
		Kind:  kind,
		Lines: make([]TodoLine, 0, len(parsedLines)),
	}

	for _, pl := range parsedLines {
		if pl.isComment {
			sheet.Lines = append(sheet.Lines, TodoLine{Raw: pl.raw})
			continue
		}
		if pl.isNoop {
			sheet.Lines = append(sheet.Lines, TodoLine{Raw: pl.raw, IsNoop: true})
			continue
		}

		ins := Instruction{
			Kind:    pl.cmd,
			RawLine: pl.raw,
		}

		switch pl.cmd {
		case InstBreak:
			// No operands.
		case InstExec:
			ins.Command = []byte(pl.rest)
		case InstLabel:
			lbl := strings.TrimSpace(pl.rest)
			ins.Label = lbl
			definedLabels[lbl] = true
		case InstUpdateRef:
			ins.Ref = reference.MustNewName(strings.TrimSpace(pl.rest))
		case InstReset:
			rest := strings.TrimLeft(pl.rest, " \t")
			if rest == "[new root]" || strings.HasPrefix(rest, "[new root] ") || strings.HasPrefix(rest, "[new root]\t") {
				ins.NewRoot = true
				after := strings.TrimSpace(strings.TrimPrefix(rest, "[new root]"))
				ins.Subject = strings.TrimSpace(strings.TrimPrefix(after, commentPrefix))
			} else {
				targetTok, afterTok := splitTodoToken(rest)
				ins.Subject = parseTrailingSubject(afterTok, commentPrefix)
				if definedLabels[targetTok] {
					ins.Label = targetTok
				} else {
					c, err := resolveCommit(pl.lineNo, targetTok)
					if err != nil {
						return TodoSheet{}, err
					}
					ins.Commit = c
				}
			}
		case InstPick, InstReword, InstEdit, InstSquash, InstDrop, InstRevert:
			cTok, tail := splitTodoToken(pl.rest)
			c, err := resolveCommit(pl.lineNo, cTok)
			if err != nil {
				return TodoSheet{}, err
			}
			ins.Commit = c
			subj, origEmpty := parsePickTrailingSubject(tail, kind, commentPrefix)
			ins.Subject = subj
			ins.OriginallyEmpty = origEmpty
		case InstFixup:
			hasFlag, flagCh, cTok, tail, _ := splitFlagCOrCommit(pl.rest)
			if hasFlag {
				if flagCh == 'C' {
					ins.FixupFlag = FixupReplaceMessage
				} else {
					ins.FixupFlag = FixupEditMessage
				}
			}
			c, err := resolveCommit(pl.lineNo, cTok)
			if err != nil {
				return TodoSheet{}, err
			}
			ins.Commit = c
			subj, origEmpty := parsePickTrailingSubject(tail, kind, commentPrefix)
			ins.Subject = subj
			ins.OriginallyEmpty = origEmpty
		case InstMerge:
			curRest := pl.rest
			hasFlag, flagCh, cTok, r2, _ := splitFlagCOrCommit(curRest)
			if hasFlag {
				if flagCh == 'C' {
					ins.MergeFlag = FlagReuseCommit
				} else {
					ins.MergeFlag = FlagEditCommit
				}
				c, err := resolveCommit(pl.lineNo, cTok)
				if err != nil {
					return TodoSheet{}, err
				}
				ins.Commit = c
				curRest = r2
			}
			for {
				trimmedCur := strings.TrimLeft(curRest, " \t")
				if trimmedCur == "" {
					break
				}
				if strings.HasPrefix(trimmedCur, commentPrefix) {
					afterPrefix := strings.TrimPrefix(trimmedCur, commentPrefix)
					ins.Subject = strings.TrimPrefix(afterPrefix, " ")
					break
				}
				targetTok, nextRest := splitTodoToken(trimmedCur)
				if definedLabels[targetTok] {
					ins.MergeTargets = append(ins.MergeTargets, Target{Label: targetTok})
				} else {
					c, err := resolveCommit(pl.lineNo, targetTok)
					if err != nil {
						return TodoSheet{}, err
					}
					ins.MergeTargets = append(ins.MergeTargets, Target{Commit: c})
				}
				curRest = nextRest
			}
			if len(ins.MergeTargets) == 0 {
				return TodoSheet{}, &InvalidSequenceError{
					Position: pl.lineNo,
					Input:    pl.content,
					Reason:   "merge requires at least one target label or commit",
				}
			}
		}

		idx := len(sheet.Instructions)
		sheet.Instructions = append(sheet.Instructions, ins)
		sheet.Lines = append(sheet.Lines, TodoLine{
			Raw:            pl.raw,
			HasInstruction: true,
			InstructionIdx: idx,
		})
	}
	return sheet, nil
}

func parseTrailingSubject(tail, commentPrefix string) string {
	t := strings.TrimLeft(tail, " \t")
	if t == "" {
		return ""
	}
	if strings.HasPrefix(t, commentPrefix) {
		t = strings.TrimPrefix(t, commentPrefix)
		return strings.TrimPrefix(t, " ")
	}
	return t
}

func parsePickTrailingSubject(tail string, kind SequenceKind, commentPrefix string) (subject string, origEmpty bool) {
	t := strings.TrimLeft(tail, " \t")
	if t == "" {
		return "", false
	}
	if kind == SequenceRebase {
		emptySuffix := " " + commentPrefix + " empty"
		if strings.HasSuffix(t, emptySuffix) {
			origEmpty = true
			t = strings.TrimSuffix(t, emptySuffix)
		} else if t == commentPrefix+" empty" {
			return "", true
		}
		if strings.HasPrefix(t, commentPrefix) {
			t = strings.TrimPrefix(t, commentPrefix)
			t = strings.TrimPrefix(t, " ")
		}
	}
	return t, origEmpty
}

// FormatTodo renders sheet into canonical LF-terminated todo text, or returns
// exact preserved lines when opts.PreserveRaw is true and all original lines
// remain unedited.
func FormatTodo(sheet TodoSheet, opts FormatTodoOptions) []byte {
	kind := opts.Kind
	if kind == "" {
		kind = sheet.Kind
	}
	if kind == "" {
		kind = SequenceRebase
	}
	cp := opts.CommentPrefix
	if cp == "" {
		cp = "#"
	}

	if opts.PreserveRaw && len(sheet.Lines) > 0 {
		var buf bytes.Buffer
		for _, ln := range sheet.Lines {
			if ln.HasInstruction && ln.InstructionIdx >= 0 && ln.InstructionIdx < len(sheet.Instructions) {
				ins := sheet.Instructions[ln.InstructionIdx]
				if len(ins.RawLine) > 0 {
					buf.Write(ins.RawLine)
					continue
				}
				buf.Write(formatSingleInstructionLine(ins, kind, cp, opts))
				continue
			}
			buf.Write(ln.Raw)
		}
		return buf.Bytes()
	}

	var buf bytes.Buffer
	for _, ins := range sheet.Instructions {
		buf.Write(formatSingleInstructionLine(ins, kind, cp, opts))
		if kind == SequenceRebase && ins.Kind == InstUpdateRef {
			buf.WriteByte('\n')
		}
	}
	return buf.Bytes()
}

func formatTodoObjectID(id object.ID, opts FormatTodoOptions) string {
	if s, ok := opts.AbbrevByID[id]; ok && s != "" {
		return s
	}
	hex := strings.ToLower(id.String())
	if opts.AbbrevLen >= 4 && opts.AbbrevLen < len(hex) {
		return hex[:opts.AbbrevLen]
	}
	return hex
}

func formatSingleInstructionLine(ins Instruction, kind SequenceKind, commentPrefix string, opts FormatTodoOptions) []byte {
	var buf bytes.Buffer
	cmdStr := ins.Kind.String()
	if kind == SequenceRebase && opts.AbbreviateCommands {
		if ch := ins.Kind.ShortAlias(); ch != 0 {
			cmdStr = string(ch)
		}
	}
	buf.WriteString(cmdStr)

	switch ins.Kind {
	case InstBreak:
		buf.WriteByte('\n')
	case InstExec:
		buf.WriteByte(' ')
		buf.Write(ins.Command)
		buf.WriteByte('\n')
	case InstLabel:
		buf.WriteByte(' ')
		buf.WriteString(ins.Label)
		buf.WriteByte('\n')
	case InstUpdateRef:
		buf.WriteByte(' ')
		buf.WriteString(ins.Ref.String())
		buf.WriteByte('\n')
	case InstReset:
		buf.WriteByte(' ')
		if ins.NewRoot {
			buf.WriteString("[new root]")
		} else if ins.Label != "" {
			buf.WriteString(ins.Label)
			if ins.Subject != "" && ins.Label != "onto" {
				buf.WriteByte(' ')
				buf.WriteString(commentPrefix)
				buf.WriteByte(' ')
				buf.WriteString(ins.Subject)
			}
		} else if ins.Commit != nil {
			buf.WriteString(formatTodoObjectID(ins.Commit.ID(), opts))
			if ins.Subject != "" {
				buf.WriteByte(' ')
				buf.WriteString(commentPrefix)
				buf.WriteByte(' ')
				buf.WriteString(ins.Subject)
			}
		}
		buf.WriteByte('\n')
	case InstFixup:
		switch ins.FixupFlag {
		case FixupReplaceMessage:
			buf.WriteString(" -C")
		case FixupEditMessage:
			buf.WriteString(" -c")
		}
		if ins.Commit != nil {
			buf.WriteByte(' ')
			buf.WriteString(formatTodoObjectID(ins.Commit.ID(), opts))
		}
		writeTodoPickSuffix(&buf, ins, kind, commentPrefix)
		buf.WriteByte('\n')
	case InstMerge:
		switch ins.MergeFlag {
		case FlagReuseCommit:
			buf.WriteString(" -C")
		case FlagEditCommit:
			buf.WriteString(" -c")
		}
		if ins.Commit != nil && ins.MergeFlag != FlagNone {
			buf.WriteByte(' ')
			buf.WriteString(formatTodoObjectID(ins.Commit.ID(), opts))
		}
		for _, mt := range ins.MergeTargets {
			buf.WriteByte(' ')
			if mt.Label != "" {
				buf.WriteString(mt.Label)
			} else if mt.Commit != nil {
				buf.WriteString(formatTodoObjectID(mt.Commit.ID(), opts))
			}
		}
		if ins.Subject != "" {
			buf.WriteByte(' ')
			buf.WriteString(commentPrefix)
			buf.WriteByte(' ')
			buf.WriteString(ins.Subject)
		}
		buf.WriteByte('\n')
	default:
		if ins.Commit != nil {
			buf.WriteByte(' ')
			buf.WriteString(formatTodoObjectID(ins.Commit.ID(), opts))
		}
		writeTodoPickSuffix(&buf, ins, kind, commentPrefix)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func writeTodoPickSuffix(buf *bytes.Buffer, ins Instruction, kind SequenceKind, commentPrefix string) {
	if kind == SequenceRebase {
		if ins.Subject != "" {
			buf.WriteByte(' ')
			buf.WriteString(commentPrefix)
			buf.WriteByte(' ')
			buf.WriteString(ins.Subject)
		} else {
			buf.WriteByte(' ')
			buf.WriteString(commentPrefix)
		}
		if ins.OriginallyEmpty {
			buf.WriteByte(' ')
			buf.WriteString(commentPrefix)
			buf.WriteString(" empty")
		}
		return
	}
	if ins.Subject != "" {
		buf.WriteByte(' ')
		buf.WriteString(ins.Subject)
	}
}

// isValidRewrittenLabelName checks whether s is a valid single-component
// reference name under `refs/rewritten/<label>`.
func isValidRewrittenLabelName(s string) bool {
	if s == "" || s == "." || s == ".." || s == "@" || s == "#" {
		return false
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.HasSuffix(s, ".lock") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '~' || c == '^' || c == ':' || c == '?' || c == '*' || c == '[' || c == '\\' {
			return false
		}
		if i+1 < len(s) && c == '.' && s[i+1] == '.' {
			return false
		}
		if i+1 < len(s) && c == '@' && s[i+1] == '{' {
			return false
		}
	}
	_, err := reference.NewName("refs/rewritten/" + s)
	return err == nil
}

func isValidUpdateRefName(s string) bool {
	if !strings.Contains(s, "/") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") {
		return false
	}
	for _, comp := range strings.Split(s, "/") {
		if comp == "" || !isValidRewrittenLabelName(comp) {
			return false
		}
	}
	_, err := reference.NewName(s)
	return err == nil
}

// MissingCommitsPolicy selects how edited-plan validation reacts when commits
// present in OriginalCommits are omitted from Instructions without an explicit
// `drop`.
type MissingCommitsPolicy uint8

const (
	// MissingIgnore ignores omitted commits (the plain zero value and default).
	MissingIgnore MissingCommitsPolicy = 0
	// MissingWarn returns omitted commit IDs as structured warning data.
	MissingWarn MissingCommitsPolicy = 1
	// MissingError refuses the edited plan with [ErrInvalidSequence].
	MissingError MissingCommitsPolicy = 2
)

// Valid reports whether p is a defined [MissingCommitsPolicy].
func (p MissingCommitsPolicy) Valid() bool {
	return p <= MissingError
}

// String returns the canonical name of p.
func (p MissingCommitsPolicy) String() string {
	switch p {
	case MissingIgnore:
		return "ignore"
	case MissingWarn:
		return "warn"
	case MissingError:
		return "error"
	default:
		return fmt.Sprintf("MissingCommitsPolicy(%d)", uint8(p))
	}
}

// ParseMissingCommitsPolicy parses `"ignore"`, `"warn"`, or `"error"` (or `""` -> `MissingIgnore`).
func ParseMissingCommitsPolicy(s string) (MissingCommitsPolicy, bool) {
	switch strings.ToLower(s) {
	case "", "ignore":
		return MissingIgnore, true
	case "warn":
		return MissingWarn, true
	case "error":
		return MissingError, true
	default:
		return 0, false
	}
}

// ValidatePlanOptions configures [ValidateSequencePlan].
type ValidatePlanOptions struct {
	Kind          SequenceKind
	Onto          object.Commit
	Mainline      int
	OriginalIDs   []object.ID
	MissingPolicy MissingCommitsPolicy
	AllowExec     bool
	AllowAM       bool
}

// DefaultValidatePlanOptions returns baseline [ValidatePlanOptions] for rebase
// plan validation (`Kind: SequenceRebase`, `MissingPolicy: MissingIgnore`).
func DefaultValidatePlanOptions() ValidatePlanOptions {
	return ValidatePlanOptions{
		Kind:          SequenceRebase,
		MissingPolicy: MissingIgnore,
	}
}

// ValidateSequencePlan validates instructions for structural, label, mainline,
// callback, and missing-commit consistency before sequence execution or object
// persistence, returning any warned missing commit IDs.
func ValidateSequencePlan(
	ctx context.Context,
	instructions []Instruction,
	opts ValidatePlanOptions,
) (warnedMissing []object.ID, err error) {
	if ctx == nil {
		panic("merge: nil context.Context in ValidateSequencePlan is misuse")
	}
	if !opts.Kind.Valid() {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    string(opts.Kind),
			Reason:   "invalid sequence kind",
		}
	}
	if !opts.MissingPolicy.Valid() {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "MissingPolicy",
			Reason:   "invalid missing-commits policy",
		}
	}
	if opts.Mainline < 0 {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Mainline",
			Reason:   fmt.Sprintf("mainline must be nonnegative, got %d", opts.Mainline),
		}
	}

	var issues []SequenceValidationIssue
	labels := make(map[string]bool)
	if opts.Onto != nil {
		labels["onto"] = true
	}
	represented := make(map[object.ID]bool)
	hasPrecedingCommit := false

	for i, ins := range instructions {
		if !ins.Kind.ValidFor(opts.Kind) {
			issues = append(issues, SequenceValidationIssue{
				Position: i,
				Input:    ins.Kind.String(),
				Reason:   fmt.Sprintf("instruction %q is not valid for %s sequence", ins.Kind, opts.Kind),
			})
			continue
		}
		if ins.Commit != nil && ins.Commit.ID().IsSet() {
			represented[ins.Commit.ID()] = true
		}

		switch ins.Kind {
		case InstMail:
			if !opts.AllowAM {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "mail",
					Reason:   "am sequence requires a non-nil AMStepRunner callback",
				})
			}
			hasPrecedingCommit = true
		case InstPick, InstEdit, InstRevert:
			if ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Kind.String(),
					Reason:   fmt.Sprintf("%s requires a non-nil Commit", ins.Kind),
				})
			}
			hasPrecedingCommit = true
		case InstDrop:
			if ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "drop",
					Reason:   "drop requires a non-nil Commit",
				})
			}
		case InstReword:
			if ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "reword",
					Reason:   "reword requires a non-nil Commit",
				})
			}
			if ins.Message == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "reword",
					Reason:   "reword requires caller-supplied replacement Message bytes",
				})
			}
			hasPrecedingCommit = true
		case InstSquash, InstFixup:
			if ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Kind.String(),
					Reason:   fmt.Sprintf("%s requires a non-nil Commit", ins.Kind),
				})
			}
			if ins.Kind == InstFixup && !ins.FixupFlag.Valid() {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "FixupFlag",
					Reason:   "invalid FixupFlag",
				})
			}
			if !hasPrecedingCommit {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Kind.String(),
					Reason:   fmt.Sprintf("cannot %q without a previous commit", ins.Kind),
				})
			}
		case InstExec:
			if len(bytes.TrimSpace(ins.Command)) == 0 {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "exec",
					Reason:   "exec requires non-empty command bytes",
				})
			}
			if !opts.AllowExec {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "exec",
					Reason:   "exec instruction requires a non-nil ExecRunner callback",
				})
			}
		case InstBreak:
			// Valid anywhere in rebase.
		case InstLabel:
			if !isValidRewrittenLabelName(ins.Label) {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Label,
					Reason:   fmt.Sprintf("invalid label name %q", ins.Label),
				})
			} else {
				labels[ins.Label] = true
			}
		case InstReset:
			if ins.NewRoot {
				// Leave hasPrecedingCommit unchanged: a leading `reset [new root]; fixup` has
				// no preceding commit-producing instruction and fails static validation,
				// whereas `pick A; reset [new root]; fixup B` passes static validation and
				// fails at `fixup B` during execution while retaining `pick A`.
			} else if ins.Label != "" {
				if !labels[ins.Label] {
					issues = append(issues, SequenceValidationIssue{
						Position: i,
						Input:    ins.Label,
						Reason:   fmt.Sprintf("reset references undefined label %q", ins.Label),
					})
				} else {
					hasPrecedingCommit = true
				}
			} else if ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "reset",
					Reason:   "reset requires NewRoot, a defined Label, or a non-nil Commit",
				})
			} else {
				hasPrecedingCommit = true
			}
		case InstMerge:
			if !ins.MergeFlag.Valid() {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "MergeFlag",
					Reason:   "invalid MergeFlag",
				})
			}
			if ins.MergeFlag != FlagNone && ins.Commit == nil {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "merge",
					Reason:   "merge -C/-c requires a non-nil source Commit",
				})
			}
			if len(ins.MergeTargets) == 0 {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    "merge",
					Reason:   "merge requires at least one target",
				})
			}
			for _, mt := range ins.MergeTargets {
				if mt.Label != "" {
					if !labels[mt.Label] {
						issues = append(issues, SequenceValidationIssue{
							Position: i,
							Input:    mt.Label,
							Reason:   fmt.Sprintf("merge references undefined label %q", mt.Label),
						})
					}
				} else if mt.Commit == nil {
					issues = append(issues, SequenceValidationIssue{
						Position: i,
						Input:    "merge",
						Reason:   "merge target must specify a defined Label or non-nil Commit",
					})
				}
			}
			hasPrecedingCommit = true
		case InstUpdateRef:
			if ins.Ref.IsZero() || !isValidUpdateRefName(ins.Ref.String()) {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Ref.String(),
					Reason:   fmt.Sprintf("update-ref requires a valid qualified reference name, got %q", ins.Ref),
				})
			}
		}
	}

	var missing []object.ID
	if opts.MissingPolicy != MissingIgnore && len(opts.OriginalIDs) > 0 {
		seenMissing := make(map[object.ID]bool)
		for _, origID := range opts.OriginalIDs {
			if !represented[origID] && !seenMissing[origID] {
				seenMissing[origID] = true
				missing = append(missing, origID)
			}
		}
		if len(missing) > 0 && opts.MissingPolicy == MissingError {
			issues = append(issues, SequenceValidationIssue{
				Position: -1,
				Input:    "MissingCommits",
				Reason:   fmt.Sprintf("%d commit(s) dropped without explicit drop instruction", len(missing)),
			})
		}
	}

	if len(issues) > 0 {
		return nil, &InvalidSequenceError{
			Position: issues[0].Position,
			Input:    issues[0].Input,
			Reason:   issues[0].Reason,
			Issues:   issues,
			Missing:  missing,
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Kind == SequenceCherryPick || opts.Kind == SequenceRevert || opts.Kind == SequenceRebase {
		for i, ins := range instructions {
			if ins.Commit == nil {
				continue
			}
			if opts.Kind == SequenceRebase && (ins.Kind == InstMerge || ins.Kind == InstDrop || ins.Kind == InstReset) {
				continue
			}
			parents, pErr := ins.Commit.Parents(ctx)
			if pErr != nil {
				return nil, object.AttachSourceErrorID(ins.Commit.ID(), pErr)
			}
			if opts.Kind == SequenceRebase && (ins.Kind == InstSquash || ins.Kind == InstFixup) && len(parents) > 1 {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Commit.ID().String(),
					Reason:   "cannot squash or fixup a merge commit into another commit",
				})
				continue
			}
			if len(parents) > 1 && opts.Mainline <= 0 {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Commit.ID().String(),
					Reason:   fmt.Sprintf("%s does not accept merge commit without positive Mainline", ins.Kind),
				})
			} else if opts.Mainline > 0 && opts.Mainline > len(parents) {
				issues = append(issues, SequenceValidationIssue{
					Position: i,
					Input:    ins.Commit.ID().String(),
					Reason:   fmt.Sprintf("mainline %d exceeds commit parent count %d", opts.Mainline, len(parents)),
				})
			}
		}
		if len(issues) > 0 {
			return nil, &InvalidSequenceError{
				Position: issues[0].Position,
				Input:    issues[0].Input,
				Reason:   issues[0].Reason,
				Issues:   issues,
			}
		}
	}
	if opts.MissingPolicy == MissingWarn {
		return missing, nil
	}
	return nil, nil
}
