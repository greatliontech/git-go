package merge_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTodoParseFormatRoundTripAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-sequence-programmatic-model",
		"REQ-merge-sequence-instructions",
		"REQ-merge-sequence-todo-read",
		"REQ-merge-sequence-todo-noop",
		"REQ-merge-sequence-todo-write",
		"REQ-merge-sequence-todo-comments",
		"REQ-merge-sequence-todo-exec",
		"REQ-merge-sequence-validation",
		"REQ-merge-sequence-missing-check",
		"REQ-merge-sequence-label-check",
	)

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)

	t0 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("0\n")})
	c0 := mustCommit(ctx, store, t0, nil, "Root\n", 100)
	t1 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("1\n")})
	c1 := mustCommit(ctx, store, t1, []object.Commit{c0}, "First subject\n", 200)
	t2 := mustTreeFromFiles(ctx, store, map[string]fileSpec{"f.txt": regFile("2\n")})
	c2 := mustCommit(ctx, store, t2, []object.Commit{c1}, "Second subject\n", 300)
	cEmpty := mustCommit(ctx, store, t2, []object.Commit{c2}, "Empty commit\n", 400)
	cMerge := mustCommit(ctx, store, t2, []object.Commit{c1, c2}, "Merge branch 'side'\n", 500)

	resolver := merge.CommitResolverFunc(func(ctx context.Context, spec string) (object.Commit, error) {
		id, err := store.ResolvePrefix(ctx, spec)
		if err != nil {
			return nil, err
		}
		obj, err := store.Object(ctx, id)
		if err != nil {
			return nil, err
		}
		return obj.(object.Commit), nil
	})

	// 1. Parse all 12 rebase instructions with short aliases, comments, CRLF, `# empty`, `[new root]`, `merge -C/-c`, and `exec`!
	rawTodo := strings.Join([]string{
		"# Leading comment",
		"",
		"l onto",
		"t [new root]",
		"p " + c1.ID().String()[:8] + " # First subject",
		"r " + c2.ID().String()[:8] + " # Second subject",
		"e " + cEmpty.ID().String()[:8] + " # Empty commit # empty",
		"s " + c2.ID().String()[:8] + " # Squash me",
		"f -C " + c2.ID().String()[:8] + " # Fixup replace",
		"f -c " + c2.ID().String()[:8] + " # Fixup edit",
		"x echo 'hello # not a comment' && true",
		"b",
		"d " + c1.ID().String()[:8] + " # Drop me",
		"l side",
		"t onto",
		"m -C " + cMerge.ID().String()[:8] + " side # Merge branch 'side'",
		"u refs/heads/topic",
		"",
	}, "\r\n")

	pOpts := merge.DefaultParseTodoOptions()
	pOpts.Resolver = resolver
	pOpts.Onto = c0
	sheet, err := merge.ParseTodo(ctx, []byte(rawTodo), pOpts)
	if err != nil {
		t.Fatalf("ParseTodo: %v", err)
	}
	if len(sheet.Instructions) != 15 {
		t.Fatalf("len(Instructions) = %d, want 15", len(sheet.Instructions))
	}
	if !sheet.Instructions[4].OriginallyEmpty || sheet.Instructions[4].Subject != "Empty commit" {
		t.Fatalf("expected `# empty` marker decoded on instruction 4: %+v", sheet.Instructions[4])
	}
	if string(sheet.Instructions[8].Command) != "echo 'hello # not a comment' && true" {
		t.Fatalf("exec command bytes = %q", sheet.Instructions[8].Command)
	}
	if sheet.Instructions[6].FixupFlag != merge.FixupReplaceMessage || sheet.Instructions[7].FixupFlag != merge.FixupEditMessage {
		t.Fatalf("fixup flags = (%v, %v)", sheet.Instructions[6].FixupFlag, sheet.Instructions[7].FixupFlag)
	}
	if sheet.Instructions[13].MergeFlag != merge.FlagReuseCommit || len(sheet.Instructions[13].MergeTargets) != 1 || sheet.Instructions[13].MergeTargets[0].Label != "side" {
		t.Fatalf("merge instruction = %+v", sheet.Instructions[13])
	}

	// Lossless round-trip with PreserveRaw: true retains CRLF, aliases, comments, and blank lines byte-for-byte!
	fRaw := merge.DefaultFormatTodoOptions()
	fRaw.PreserveRaw = true
	if gotRaw := merge.FormatTodo(sheet, fRaw); !bytes.Equal(gotRaw, []byte(rawTodo)) {
		t.Fatalf("PreserveRaw round-trip mismatch:\ngot:  %q\nwant: %q", gotRaw, rawTodo)
	}

	// Canonical formatting emits LF lines, full commands, `# empty`, and blank line after `update-ref`!
	fCanon := merge.DefaultFormatTodoOptions()
	fCanon.AbbrevLen = 8
	canonBytes := merge.FormatTodo(sheet, fCanon)
	if strings.Contains(string(canonBytes), "\r\n") || !strings.Contains(string(canonBytes), "# empty\n") || !strings.HasSuffix(string(canonBytes), "update-ref refs/heads/topic\n\n") {
		t.Fatalf("canonical FormatTodo mismatch:\n%s", canonBytes)
	}

	// 2. `noop` parses as empty instruction list without inventing a 13th instruction!
	noopSheet, err := merge.ParseTodo(ctx, []byte("noop\n# comment\n"), pOpts)
	if err != nil || len(noopSheet.Instructions) != 0 {
		t.Fatalf("ParseTodo(noop) = (%+v, %v)", noopSheet, err)
	}

	// 3. Cherry-pick & revert todo lists omit `#` separator (`pick <id> <subject>` / `revert <id> <subject>`)!
	revTodo := "revert " + c1.ID().String()[:7] + " First subject\n"
	revSheet, err := merge.ParseTodo(ctx, []byte(revTodo), merge.ParseTodoOptions{
		Kind:     merge.SequenceRevert,
		Resolver: resolver,
	})
	if err != nil || len(revSheet.Instructions) != 1 || revSheet.Instructions[0].Kind != merge.InstRevert {
		t.Fatalf("ParseTodo(revert) = (%+v, %v)", revSheet, err)
	}
	gotRevFmt := string(merge.FormatTodo(revSheet, merge.FormatTodoOptions{Kind: merge.SequenceRevert, AbbrevLen: 7}))
	if gotRevFmt != revTodo {
		t.Fatalf("FormatTodo(revert) = %q, want %q", gotRevFmt, revTodo)
	}

	// 4. ValidateSequencePlan: multi-issue reporting (`squash` first, missing `reword` message, missing `ExecRunner`, bad label, merge commit in `pick`)!
	badPlan := []merge.Instruction{
		{Kind: merge.InstSquash, Commit: c1},
		{Kind: merge.InstReword, Commit: c2}, // nil Message!
		{Kind: merge.InstExec, Command: []byte("true")},
		{Kind: merge.InstLabel, Label: "bad..label"},
		{Kind: merge.InstUpdateRef, Ref: reference.MustNewName("ONELEVEL")},
	}
	if defVal := merge.DefaultValidatePlanOptions(); defVal.Kind != merge.SequenceRebase || defVal.AllowExec || defVal.AllowAM {
		t.Fatalf("DefaultValidatePlanOptions() = %+v", defVal)
	}
	_, vErr := merge.ValidateSequencePlan(ctx, badPlan, merge.ValidatePlanOptions{
		Kind:      merge.SequenceRebase,
		AllowExec: false,
	})
	var invErr *merge.InvalidSequenceError
	if !errors.As(vErr, &invErr) || len(invErr.Issues) != 5 {
		t.Fatalf("ValidateSequencePlan multi-issue error = %v (issues=%+v), want 5 issues", vErr, invErr)
	}

	// Merge commit in rebase `pick` without Mainline is rejected, whereas `drop` and `merge -C` are accepted!
	_, mErr := merge.ValidateSequencePlan(ctx, []merge.Instruction{{Kind: merge.InstPick, Commit: cMerge}}, merge.ValidatePlanOptions{
		Kind: merge.SequenceRebase,
	})
	if !errors.Is(mErr, merge.ErrInvalidSequence) {
		t.Fatalf("rebase pick of merge commit = %v, want ErrInvalidSequence", mErr)
	}

	// 5. MissingCommitsPolicy: MissingIgnore vs MissingWarn vs MissingError, with explicit `drop` counting as represented!
	edited := []merge.Instruction{
		{Kind: merge.InstPick, Commit: c1},
	}
	origIDs := []object.ID{c1.ID(), c2.ID()}
	warned, err := merge.ValidateSequencePlan(ctx, edited, merge.ValidatePlanOptions{
		Kind:          merge.SequenceRebase,
		OriginalIDs:   origIDs,
		MissingPolicy: merge.MissingWarn,
	})
	if err != nil || len(warned) != 1 || warned[0] != c2.ID() {
		t.Fatalf("MissingWarn = (%v, %v), want [%s]", warned, err, c2.ID())
	}
	if _, err := merge.ValidateSequencePlan(ctx, edited, merge.ValidatePlanOptions{
		Kind:          merge.SequenceRebase,
		OriginalIDs:   origIDs,
		MissingPolicy: merge.MissingError,
	}); !errors.Is(err, merge.ErrInvalidSequence) {
		t.Fatalf("MissingError = %v, want ErrInvalidSequence", err)
	}
	withExplicitDrop := append(edited, merge.Instruction{Kind: merge.InstDrop, Commit: c2})
	if _, err := merge.ValidateSequencePlan(ctx, withExplicitDrop, merge.ValidatePlanOptions{
		Kind:          merge.SequenceRebase,
		OriginalIDs:   origIDs,
		MissingPolicy: merge.MissingError,
	}); err != nil {
		t.Fatalf("explicit drop must satisfy MissingError: %v", err)
	}

	// 6. Indented `#` comments, attached `-C<rev>` / `-c<rev>` on fixup & merge, and `exec` multi-space / trailing-CR preservation!
	edgeTodo := strings.Join([]string{
		"   # indented comment line",
		"\t# tab-indented comment",
		"l onto",
		"p " + c1.ID().String()[:8] + " # First",
		"f -C" + c2.ID().String()[:8] + " # Attached -C",
		"f -c" + c2.ID().String()[:8] + " # Attached -c",
		"l side",
		"m -C" + cMerge.ID().String()[:8] + " side # Attached merge -C",
		"m -c" + cMerge.ID().String()[:8] + " side # Attached merge -c",
		"exec   echo hi\r",
	}, "\r\n") + "\r\n"
	edgeSheet, err := merge.ParseTodo(ctx, []byte(edgeTodo), pOpts)
	if err != nil {
		t.Fatalf("ParseTodo(edgeTodo): %v", err)
	}
	if len(edgeSheet.Instructions) != 8 {
		t.Fatalf("len(edgeSheet.Instructions) = %d, want 8", len(edgeSheet.Instructions))
	}
	if edgeSheet.Instructions[2].FixupFlag != merge.FixupReplaceMessage || edgeSheet.Instructions[2].Commit.ID() != c2.ID() {
		t.Fatalf("attached fixup -C = %+v", edgeSheet.Instructions[2])
	}
	if edgeSheet.Instructions[3].FixupFlag != merge.FixupEditMessage || edgeSheet.Instructions[3].Commit.ID() != c2.ID() {
		t.Fatalf("attached fixup -c = %+v", edgeSheet.Instructions[3])
	}
	if edgeSheet.Instructions[5].MergeFlag != merge.FlagReuseCommit || edgeSheet.Instructions[6].MergeFlag != merge.FlagEditCommit {
		t.Fatalf("attached merge -C/-c = (%+v, %+v)", edgeSheet.Instructions[5], edgeSheet.Instructions[6])
	}
	if string(edgeSheet.Instructions[7].Command) != "echo hi\r" {
		t.Fatalf("exec command = %q, want %q (trimmed horizontal padding + preserved intentional CR)", edgeSheet.Instructions[7].Command, "echo hi\r")
	}
	canonEdge := string(merge.FormatTodo(edgeSheet, merge.FormatTodoOptions{Kind: merge.SequenceRebase, AbbrevLen: 8}))
	if !strings.Contains(canonEdge, "exec echo hi\r\n") {
		t.Fatalf("canonical FormatTodo should format `exec echo hi\\r\\n`, got:\n%s", canonEdge)
	}
}

func TestRapidTodoCanonicalAndAbbreviatedRoundTrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjStore(object.SHA1)
		tr := mustTreeFromFiles(ctx, store, map[string]fileSpec{"a": regFile("x\n")})
		c1 := mustCommit(ctx, store, tr, nil, "Alpha\n", 10)
		c2 := mustCommit(ctx, store, tr, []object.Commit{c1}, "Beta\n", 20)
		commits := []object.Commit{c1, c2}

		resolver := merge.CommitResolverFunc(func(ctx context.Context, spec string) (object.Commit, error) {
			id, err := store.ResolvePrefix(ctx, spec)
			if err != nil {
				return nil, err
			}
			o, err := store.Object(ctx, id)
			if err != nil {
				return nil, err
			}
			return o.(object.Commit), nil
		})

		n := rapid.IntRange(1, 8).Draw(rt, "n")
		ins := make([]merge.Instruction, 0, n+1)
		ins = append(ins, merge.Instruction{
			Kind:    merge.InstPick,
			Commit:  c1,
			Subject: "Alpha",
		})
		definedLabels := []string{"onto"}
		for range n {
			choice := rapid.IntRange(0, 8).Draw(rt, "cmd")
			c := commits[rapid.IntRange(0, 1).Draw(rt, "cidx")]
			switch choice {
			case 0:
				ins = append(ins, merge.Instruction{Kind: merge.InstPick, Commit: c, Subject: "Subj", OriginallyEmpty: rapid.Bool().Draw(rt, "emp")})
			case 1:
				ins = append(ins, merge.Instruction{Kind: merge.InstEdit, Commit: c, Subject: "EditSubj"})
			case 2:
				ins = append(ins, merge.Instruction{Kind: merge.InstSquash, Commit: c, Subject: "SqSubj"})
			case 3:
				flag := merge.FixupFlag(rapid.IntRange(0, 2).Draw(rt, "fflag"))
				ins = append(ins, merge.Instruction{Kind: merge.InstFixup, Commit: c, FixupFlag: flag, Subject: "FxSubj"})
			case 4:
				ins = append(ins, merge.Instruction{Kind: merge.InstExec, Command: []byte("echo ok")})
			case 5:
				ins = append(ins, merge.Instruction{Kind: merge.InstBreak})
			case 6:
				lbl := rapid.StringMatching(`lbl[a-z0-9]{1,5}`).Draw(rt, "lbl")
				definedLabels = append(definedLabels, lbl)
				ins = append(ins, merge.Instruction{Kind: merge.InstLabel, Label: lbl})
			case 7:
				targetLbl := definedLabels[rapid.IntRange(0, len(definedLabels)-1).Draw(rt, "tlbl")]
				ins = append(ins, merge.Instruction{Kind: merge.InstReset, Label: targetLbl})
				ins = append(ins, merge.Instruction{Kind: merge.InstPick, Commit: c1, Subject: "AfterReset"})
			case 8:
				refSuffix := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "ref")
				ins = append(ins, merge.Instruction{Kind: merge.InstUpdateRef, Ref: reference.MustNewName("refs/heads/" + refSuffix)})
			}
		}

		abbrevCmds := rapid.Bool().Draw(rt, "abbrevCmds")
		raw := merge.FormatTodo(merge.TodoSheet{Kind: merge.SequenceRebase, Instructions: ins}, merge.FormatTodoOptions{
			Kind:               merge.SequenceRebase,
			AbbreviateCommands: abbrevCmds,
			AbbrevLen:          10,
			CommentPrefix:      "#",
		})
		parsed, err := merge.ParseTodo(ctx, raw, merge.ParseTodoOptions{
			Kind:          merge.SequenceRebase,
			CommentPrefix: "#",
			Resolver:      resolver,
			Onto:          c1,
		})
		if err != nil {
			rt.Fatalf("ParseTodo failed on formatted todo:\n%s\nerr: %v", raw, err)
		}
		if len(parsed.Instructions) != len(ins) {
			rt.Fatalf("instruction count %d != %d\n%s", len(parsed.Instructions), len(ins), raw)
		}
		for i := range ins {
			g, w := parsed.Instructions[i], ins[i]
			if g.Kind != w.Kind || g.FixupFlag != w.FixupFlag || g.Label != w.Label || g.Ref != w.Ref || g.OriginallyEmpty != w.OriginallyEmpty {
				rt.Fatalf("instruction[%d] mismatch: got=%+v want=%+v", i, g, w)
			}
			if w.Commit != nil && (g.Commit == nil || g.Commit.ID() != w.Commit.ID()) {
				rt.Fatalf("instruction[%d] commit mismatch", i)
			}
		}
	})
}
