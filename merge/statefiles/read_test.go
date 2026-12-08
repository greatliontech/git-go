package statefiles_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReadNativeOptionsCancellationAndReadOnly(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-read-only",
	)

	ctx := context.Background()
	tree := newMemStateTree()

	// Nil context panics as caller misuse.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on nil context")
			}
		}()
		_, _ = statefiles.ReadNative(nil, tree, nil, statefiles.ReadOptions{Format: object.SHA1}) //nolint:staticcheck // intentional nil-context misuse check
	}()

	// Nil tree and invalid/unset/mismatched formats fail with ErrInvalidOptions.
	if _, err := statefiles.ReadNative(ctx, nil, nil, statefiles.ReadOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ReadNative(nil tree) = %v, want ErrInvalidOptions", err)
	}
	if _, err := statefiles.ReadNative(ctx, tree, nil, statefiles.ReadOptions{}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ReadNative(unset format, nil refs) = %v, want ErrInvalidOptions", err)
	}
	if _, err := statefiles.ReadNative(ctx, tree, nil, statefiles.ReadOptions{Format: object.Format(99)}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ReadNative(invalid format) = %v, want ErrInvalidOptions", err)
	}

	refs256 := newMemRefStore(object.SHA256)
	if _, err := statefiles.ReadNative(ctx, tree, refs256, statefiles.ReadOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrInvalidOptions) {
		t.Fatalf("ReadNative(SHA1 opts vs SHA256 refs) = %v, want ErrInvalidOptions", err)
	}

	// Format inferred from refs when opts.Format is FormatUnset (including DefaultReadOptions()).
	stInfer, err := statefiles.ReadNative(ctx, tree, refs256, statefiles.DefaultReadOptions())
	if err != nil || stInfer.InProgress() {
		t.Fatalf("ReadNative(DefaultReadOptions on SHA256 refs) = (%+v, %v)", stInfer, err)
	}

	// Already-cancelled context must fail before touching tree or refs.
	cancelTree := newMemStateTree()
	cancelRefs := newMemRefStore(object.SHA1)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := statefiles.ReadNative(cctx, cancelTree, cancelRefs, statefiles.DefaultReadOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadNative(cancelled) = %v, want context.Canceled", err)
	}
	if cancelTree.calls != 0 || cancelRefs.calls != 0 {
		t.Fatalf("expected 0 storage calls on cancelled context, got tree=%d refs=%d", cancelTree.calls, cancelRefs.calls)
	}

	// Stale/auxiliary residues alone never signal an active operation and unrecognized files survive untouched.
	resTree := newMemStateTree()
	resRefs := newMemRefStore(object.SHA1)
	autoMerge := testID(object.SHA1, 0x01)
	origHead := testID(object.SHA1, 0x02)
	rebaseHead := testID(object.SHA1, 0x03)
	checkoutStash := testID(object.SHA1, 0x04)

	resRefs.putDirect("AUTO_MERGE", autoMerge)
	resRefs.putDirect("ORIG_HEAD", origHead)
	resRefs.putDirect("REBASE_HEAD", rebaseHead)
	resRefs.putDirect("CHECKOUT_AUTOSTASH_HEAD", checkoutStash)
	resTree.putFile("MERGE_RR", "deadbeef\tfile.txt\x00")
	resTree.putFile("MERGE_MSG", "leftover message\n")
	resTree.putFile("SQUASH_MSG", "Squashed commit of the following:\n")
	resTree.putFile("UNRECOGNIZED_CUSTOM_FILE", "keep me\n")
	resTree.putDir("NOTES_MERGE_WORKTREE") // empty residual directory

	st, err := statefiles.ReadNative(ctx, resTree, resRefs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(stale residues): %v", err)
	}
	if st.InProgress() || st.BlocksCheckout() || st.DisplayKind != "" || len(st.Kinds()) != 0 || st.HasIncompleteNotesMerge() {
		t.Fatalf("stale residues falsely triggered operation: %+v (kinds=%v)", st, st.Kinds())
	}
	if st.AutoMerge != autoMerge || st.OrigHead != origHead || st.RebaseHead != rebaseHead {
		t.Fatalf("auxiliary root IDs not retained: %+v", st)
	}
	kept, err := resTree.ReadFile(ctx, "UNRECOGNIZED_CUSTOM_FILE")
	if err != nil || string(kept) != "keep me\n" {
		t.Fatalf("unrecognized file not preserved: (%q, %v)", kept, err)
	}

	// Storage failure retains original dependency cause.
	ioFail := errors.New("simulated EIO")
	failTree := newMemStateTree()
	failTree.failOn("MERGE_HEAD", ioFail)
	_, sErr := statefiles.ReadNative(ctx, failTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if !errors.Is(sErr, statefiles.ErrStorageFailure) || !errors.Is(sErr, ioFail) {
		t.Fatalf("ReadNative(EIO) = %v, want ErrStorageFailure wrapping cause", sErr)
	}

	// Sentinel-only and structured ErrOutsideRoot on StateTree surface as *OutsideRootError without ErrStorageFailure.
	outsideSentinelTree := newMemStateTree()
	outsideSentinelTree.putFile("CHERRY_PICK_HEAD", "ref: ../escape\n")
	outsideSentinelTree.failOn("../escape", statefiles.ErrOutsideRoot)
	_, oErr := statefiles.ReadNative(ctx, outsideSentinelTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	var ore *statefiles.OutsideRootError
	if !errors.Is(oErr, statefiles.ErrOutsideRoot) || !errors.As(oErr, &ore) || ore.Path != "../escape" || errors.Is(oErr, statefiles.ErrStorageFailure) {
		t.Fatalf("ReadNative(sentinel ErrOutsideRoot) = %v, want *OutsideRootError at ../escape without ErrStorageFailure", oErr)
	}

	// Non-storage reference errors pass through untouched, while reference.ErrStorageFailure wraps in *StorageFailureError.
	for _, refErr := range []error{reference.ErrLockHeld, reference.ErrCapabilityUnavailable, reference.ErrOutcomeUnknown} {
		_, rErr := statefiles.ReadNative(ctx, newMemStateTree(), errRefReader{format: object.SHA1, err: refErr}, statefiles.DefaultReadOptions())
		if !errors.Is(rErr, refErr) || errors.Is(rErr, statefiles.ErrStorageFailure) {
			t.Fatalf("ReadNative(Refs=%v) = %v, want %v without ErrStorageFailure", refErr, rErr, refErr)
		}
	}
	_, rStorageErr := statefiles.ReadNative(ctx, newMemStateTree(), errRefReader{format: object.SHA1, err: reference.ErrStorageFailure}, statefiles.DefaultReadOptions())
	if !errors.Is(rStorageErr, statefiles.ErrStorageFailure) || !errors.Is(rStorageErr, reference.ErrStorageFailure) {
		t.Fatalf("ReadNative(Refs=ErrStorageFailure) = %v, want statefiles.ErrStorageFailure + reference.ErrStorageFailure", rStorageErr)
	}
}

type errRefReader struct {
	format object.Format
	err    error
}

func (r errRefReader) Format() object.Format { return r.format }
func (r errRefReader) Lookup(_ context.Context, _ reference.Name) (reference.Value, error) {
	return reference.Value{}, r.err
}

func TestReadNativeMergeAndFullIDFraming(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-id",
		"REQ-merge-state-merge-head",
		"REQ-merge-state-merge-mode",
		"REQ-merge-state-merge-autostash",
		"REQ-merge-state-auto-merge",
		"REQ-merge-state-native-phase",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		tree := newMemStateTree()
		refs := newMemRefStore(format)

		h1 := testID(format, 0x11)
		h2 := testID(format, 0x22)
		autoM := testID(format, 0x33)
		stash := testID(format, 0x44)
		orig := testID(format, 0x55)

		tree.putFile("MERGE_HEAD", idLine(h1)+idLine(h2))
		tree.putFile("MERGE_MODE", "no-ff")
		msg := "Merge branches 'a' and 'b'\n\n# Conflicts:\n#\tpath.txt\n"
		tree.putFile("MERGE_MSG", msg)
		refs.putDirect("AUTO_MERGE", autoM)
		refs.putDirect("MERGE_AUTOSTASH", stash)
		refs.putDirect("ORIG_HEAD", orig)

		st, err := statefiles.ReadNative(ctx, tree, refs, statefiles.ReadOptions{Format: format})
		if err != nil {
			t.Fatalf("ReadNative(%s): %v", format, err)
		}
		if st.DisplayKind != statefiles.KindMerge || !slices.Equal(st.Kinds(), []statefiles.Kind{statefiles.KindMerge}) {
			t.Fatalf("unexpected merge display/kinds (%s): %q / %v", format, st.DisplayKind, st.Kinds())
		}
		if st.Merge == nil || !slices.Equal(st.Merge.Heads, []object.ID{h1, h2}) {
			t.Fatalf("Heads = %v, want [%s %s]", st.Merge.Heads, h1, h2)
		}
		if !st.Merge.HasMode || !st.Merge.NoFF || !st.Merge.HasMessage || string(st.Merge.Message) != msg {
			t.Fatalf("Merge mode/msg mismatch: %+v", st.Merge)
		}
		if st.Merge.AutoMerge != autoM || st.Merge.AutoStash != stash || st.Merge.OrigHead != orig {
			t.Fatalf("Merge refs mismatch: %+v", st.Merge)
		}

		// Empty MERGE_MODE means fast-forward was not forbidden (NoFF == false, HasMode == true).
		tree.putFile("MERGE_MODE", "")
		stEmptyMode, err := statefiles.ReadNative(ctx, tree, refs, statefiles.ReadOptions{Format: format})
		if err != nil || !stEmptyMode.Merge.HasMode || stEmptyMode.Merge.NoFF {
			t.Fatalf("empty MERGE_MODE = (%+v, %v)", stEmptyMode.Merge, err)
		}

		// MERGE_MODE with trailing LF is corrupt per REQ-merge-state-merge-mode.
		tree.putFile("MERGE_MODE", "no-ff\n")
		if _, err := statefiles.ReadNative(ctx, tree, refs, statefiles.ReadOptions{Format: format}); !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("MERGE_MODE with LF = %v, want ErrCorrupt", err)
		}
		tree.putFile("MERGE_MODE", "")

		// Strict REQ-merge-state-id checks on MERGE_HEAD.
		nullID, _ := format.NullID()
		badIDCases := []string{
			"",
			strings.ToUpper(h1.String()) + "\n",
			" " + h1.String() + "\n",
			h1.String() + " \n",
			h1.String() + "\r\n",
			h1.String(),
			h1.String()[:12] + "\n",
			nullID.String() + "\n",
		}
		for _, bad := range badIDCases {
			tree.putFile("MERGE_HEAD", bad)
			if _, err := statefiles.ReadNative(ctx, tree, refs, statefiles.ReadOptions{Format: format}); !errors.Is(err, statefiles.ErrCorrupt) {
				t.Fatalf("format %s bad MERGE_HEAD %q = %v, want ErrCorrupt", format, bad, err)
			}
		}
	}
}

func TestReadNativePrecedenceAndCoexistence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-native-detection",
		"REQ-merge-state-rebase-detection",
		"REQ-merge-state-detection-complete",
		"REQ-merge-state-coherent-read",
		"REQ-merge-state-native-completion",
	)

	ctx := context.Background()
	format := object.SHA1
	id1 := testID(format, 0x10)
	id2 := testID(format, 0x20)
	id3 := testID(format, 0x30)
	id4 := testID(format, 0x40)
	id5 := testID(format, 0x50)
	id6 := testID(format, 0x60)

	// Case 1: MERGE_HEAD + rebase-merge + nested CHERRY_PICK_HEAD + REVERT_HEAD + BISECT_LOG + NOTES_MERGE_REF.
	tree := newMemStateTree()
	refs := newMemRefStore(format)
	tree.putFile("MERGE_HEAD", idLine(id1))
	tree.putFile("rebase-merge/interactive", "")
	tree.putFile("rebase-merge/head-name", "refs/heads/main\n")
	tree.putFile("rebase-merge/onto", idLine(id2))
	tree.putFile("rebase-merge/orig-head", idLine(id3))
	refs.putDirect("CHERRY_PICK_HEAD", id4)
	refs.putDirect("REVERT_HEAD", id5)
	tree.putFile("BISECT_LOG", "# bisect\n")
	tree.putFile("BISECT_START", "bisect-branch\n")
	refs.putSymbolic("NOTES_MERGE_REF", "refs/notes/commits")
	refs.putDirect("NOTES_MERGE_PARTIAL", id6)

	st, err := statefiles.ReadNative(ctx, tree, refs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(all coexisting): %v", err)
	}
	if st.DisplayKind != statefiles.KindMerge {
		t.Fatalf("DisplayKind = %q, want merge", st.DisplayKind)
	}
	wantAll := []statefiles.Kind{
		statefiles.KindMerge,
		statefiles.KindRebase,
		statefiles.KindCherryPick,
		statefiles.KindRevert,
		statefiles.KindBisect,
		statefiles.KindNotesMerge,
	}
	if !slices.Equal(st.Kinds(), wantAll) {
		t.Fatalf("Kinds = %v, want %v", st.Kinds(), wantAll)
	}
	if st.CherryPickHead != id4 || st.RevertHead != id5 || !st.Rebase.Interactive {
		t.Fatalf("nested heads or interactive flag lost: %+v", st)
	}

	// Case 2: rebase-apply precedes rebase-merge when both directories exist.
	tree2 := newMemStateTree()
	tree2.putFile("rebase-apply/applying", "")
	tree2.putFile("rebase-apply/next", "1\n")
	tree2.putFile("rebase-apply/last", "3\n")
	tree2.putFile("rebase-merge/head-name", "refs/heads/ignored\n")
	tree2.putFile("rebase-merge/onto", idLine(id2))
	tree2.putFile("rebase-merge/orig-head", idLine(id3))

	st2, err := statefiles.ReadNative(ctx, tree2, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("ReadNative(rebase-apply over rebase-merge): %v", err)
	}
	if st2.DisplayKind != statefiles.KindAM || st2.AM == nil || st2.Rebase != nil {
		t.Fatalf("expected rebase-apply (am) to precede rebase-merge, got %+v", st2)
	}

	// Case 3: rebase-merge precedes CHERRY_PICK_HEAD for DisplayKind while retaining CherryPickHead.
	tree3 := newMemStateTree()
	refs3 := newMemRefStore(format)
	tree3.putFile("rebase-merge/head-name", "detached HEAD\n")
	tree3.putFile("rebase-merge/onto", idLine(id2))
	tree3.putFile("rebase-merge/orig-head", idLine(id3))
	refs3.putDirect("CHERRY_PICK_HEAD", id4)

	st3, err := statefiles.ReadNative(ctx, tree3, refs3, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(rebase-merge + CHERRY_PICK_HEAD): %v", err)
	}
	if st3.DisplayKind != statefiles.KindRebase || st3.Rebase.Interactive {
		t.Fatalf("expected non-interactive rebase DisplayKind, got %q (interactive=%v)", st3.DisplayKind, st3.Rebase.Interactive)
	}
	if st3.CherryPickHead != id4 {
		t.Fatalf("expected nested CherryPickHead %s retained, got %s", id4, st3.CherryPickHead)
	}

	// Case 4: Unborn symbolic CHERRY_PICK_HEAD is not resolvable and does not trigger cherry-pick.
	refs4 := newMemRefStore(format)
	refs4.putSymbolic("CHERRY_PICK_HEAD", "refs/heads/unborn")
	st4, err := statefiles.ReadNative(ctx, newMemStateTree(), refs4, statefiles.DefaultReadOptions())
	if err != nil || st4.InProgress() {
		t.Fatalf("unborn symbolic CHERRY_PICK_HEAD = (%+v, %v), want inactive", st4, err)
	}

	// Case 5: Validator-filtered reference.Store is unwrapped via RawView so root refs are still read.
	rawStore := newMemRefStore(format)
	rawStore.putDirect("CHERRY_PICK_HEAD", id4)
	filtered := rawStore.WithValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if !strings.HasPrefix(req.OriginalName.String(), "refs/") {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "filtered"}
		}
		return nil
	}))
	st5, err := statefiles.ReadNative(ctx, newMemStateTree(), filtered, statefiles.ReadOptions{})
	if err != nil || st5.DisplayKind != statefiles.KindCherryPick || st5.CherryPickHead != id4 {
		t.Fatalf("ReadNative(validator-wrapped store) = (%+v, %v)", st5, err)
	}
}

func TestReadNativeRebaseMergeAndApplyBackends(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-rebase-message",
		"REQ-merge-state-rebase-stop-ids",
		"REQ-merge-state-current-fixups",
		"REQ-merge-state-rewritten",
		"REQ-merge-state-rebase-autostash",
		"REQ-merge-state-strategy",
		"REQ-merge-state-rebase-options",
		"REQ-merge-state-update-refs",
		"REQ-merge-state-am-counts",
		"REQ-merge-state-am-mail",
		"REQ-merge-state-am-options",
		"REQ-merge-state-am-apply-opt",
		"REQ-merge-state-am-markers",
		"REQ-merge-state-am-identity",
		"REQ-merge-state-am-rebase",
		"REQ-merge-state-native-progress",
	)

	ctx := context.Background()
	format := object.SHA1
	nullID, _ := format.NullID()
	onto := testID(format, 0x01)
	orig := testID(format, 0x02)
	amend := testID(format, 0x03)
	stopped := testID(format, 0x04)
	fx1 := testID(format, 0x05)
	fx2 := testID(format, 0x06)
	fx3 := testID(format, 0x07)
	old1 := testID(format, 0x08)
	new1 := testID(format, 0x09)
	pend1 := testID(format, 0x0a)
	stash := testID(format, 0x0b)
	sqOnto := testID(format, 0x0c)
	urBefore := testID(format, 0x0d)
	rbHead := testID(format, 0x0e)

	tree := newMemStateTree()
	refs := newMemRefStore(format)
	refs.putDirect("REBASE_HEAD", rbHead)

	tree.putFile("rebase-merge/interactive", "")
	tree.putFile("rebase-merge/head-name", "refs/heads/topic\n")
	tree.putFile("rebase-merge/onto", idLine(onto))
	tree.putFile("rebase-merge/orig-head", idLine(orig))
	tree.putFile("rebase-merge/done", "pick deadbeef one\nbreak\n")
	tree.putFile("rebase-merge/git-rebase-todo", "pick feedface two\n")
	tree.putFile("rebase-merge/git-rebase-todo.backup", "pick deadbeef one\nbreak\npick feedface two\n")
	// msgnum > end is valid per REQ-merge-state-rebase-counts!
	tree.putFile("rebase-merge/msgnum", "5\n")
	tree.putFile("rebase-merge/end", "4\n")
	tree.putFile("rebase-merge/message", "commit msg without trailing LF")
	tree.putFile("rebase-merge/message-squash", "squash msg\n")
	tree.putFile("rebase-merge/message-fixup", "fixup msg\n")
	tree.putFile("rebase-merge/author-script",
		"GIT_AUTHOR_NAME='R! O'\\''Neil'\nGIT_AUTHOR_EMAIL='r@example.com'\nGIT_AUTHOR_DATE='@1700000000 +0200'\n")
	tree.putFile("rebase-merge/amend", idLine(amend))
	tree.putFile("rebase-merge/stopped-sha", idLine(stopped))
	tree.putFile("rebase-merge/patch", "diff --git a/f b/f\n")
	tree.putFile("rebase-merge/current-fixups",
		"squash "+fx1.String()+"\nfixup "+fx2.String()+"\nfixup -c "+fx3.String())
	tree.putFile("rebase-merge/rewritten-list", old1.String()+" "+new1.String()+"\n")
	tree.putFile("rebase-merge/rewritten-pending", idLine(pend1))
	tree.putFile("rebase-merge/autostash", idLine(stash))
	tree.putFile("rebase-merge/squash-onto", idLine(sqOnto))
	tree.putFile("rebase-merge/update-refs",
		"refs/heads/stack-a\n"+nullID.String()+"\n"+nullID.String()+"\n"+
			"refs/heads/stack-b\n"+urBefore.String()+"\n"+nullID.String()+"\n")
	tree.putFile("rebase-merge/refs-to-delete", "refs/rewritten/label-1\n")
	tree.putFile("rebase-merge/quiet", "")
	tree.putFile("rebase-merge/verbose", "")
	tree.putFile("rebase-merge/cdate_is_adate", "")
	tree.putFile("rebase-merge/ignore_date", "")
	tree.putFile("rebase-merge/drop_redundant_commits", "")
	tree.putFile("rebase-merge/keep_redundant_commits", "")
	tree.putFile("rebase-merge/dropped", "")
	tree.putFile("rebase-merge/no-reschedule-failed-exec", "")
	tree.putFile("rebase-merge/allow_rerere_autoupdate", "--rerere-autoupdate\n")
	tree.putFile("rebase-merge/gpg_sign_opt", "-SKEY123\n")
	tree.putFile("rebase-merge/signoff", "--signoff\n")
	tree.putFile("rebase-merge/trailer", "Acked-by: Bob\nReviewed-by: Carol\n")
	tree.putFile("rebase-merge/strategy", "ort\n")
	tree.putFile("rebase-merge/strategy_opts", "\"theirs\" \"rename-threshold=25%\"\n")

	st, err := statefiles.ReadNative(ctx, tree, refs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(rebase-merge): %v", err)
	}
	rb := st.Rebase
	if rb == nil || rb.Backend != statefiles.RebaseBackendMerge || !rb.Interactive {
		t.Fatalf("unexpected RebaseState: %+v", rb)
	}
	if !rb.HasCounts || rb.MsgNum != 5 || rb.End != 4 {
		t.Fatalf("counts = (%v, %d, %d), want (true, 5, 4)", rb.HasCounts, rb.MsgNum, rb.End)
	}
	if string(rb.Message) != "commit msg without trailing LF" {
		t.Fatalf("Message final-LF fact mutated: %q", rb.Message)
	}
	if rb.Author == nil || rb.Author.Name != "R! O'Neil" || rb.Amend != amend || rb.StoppedSHA != stopped {
		t.Fatalf("author/stop IDs mismatch: %+v", rb)
	}
	if len(rb.CurrentFixups) != 3 ||
		rb.CurrentFixups[0] != (statefiles.FixupRecord{Kind: statefiles.FixupSquash, ID: fx1}) ||
		rb.CurrentFixups[1] != (statefiles.FixupRecord{Kind: statefiles.FixupFixup, ID: fx2}) ||
		rb.CurrentFixups[2] != (statefiles.FixupRecord{Kind: statefiles.FixupFixupAmendMessage, ID: fx3}) {
		t.Fatalf("CurrentFixups = %+v", rb.CurrentFixups)
	}
	if !rb.Options.Quiet || !rb.Options.Verbose || !rb.Options.CDateIsADate || !rb.Options.IgnoreDate ||
		!rb.Options.DropRedundantCommits || !rb.Options.KeepRedundantCommits || !rb.Options.Dropped ||
		!rb.Options.HasRescheduleChoice || rb.Options.RescheduleFailedExec ||
		!rb.Options.HasRerereChoice || !rb.Options.AllowRerereAutoUpdate ||
		!rb.Options.HasGPGSign || rb.Options.GPGSignOpt != "KEY123" || !rb.Options.Signoff ||
		!slices.Equal(rb.Options.Trailers, []string{"Acked-by: Bob", "Reviewed-by: Carol"}) ||
		rb.Options.Strategy != "ort" || !slices.Equal(rb.Options.StrategyOpts, []string{"theirs", "rename-threshold=25%"}) {
		t.Fatalf("RebaseOptions mismatch: %+v", rb.Options)
	}
	wantProt := []reference.Name{
		reference.MustNewName("refs/heads/stack-a"),
		reference.MustNewName("refs/heads/stack-b"),
		reference.MustNewName("refs/heads/topic"),
	}
	if !slices.Equal(st.ProtectedRefs(), wantProt) {
		t.Fatalf("ProtectedRefs = %v, want %v", st.ProtectedRefs(), wantProt)
	}

	// current-fixups with trailing LF must fail as corrupt per REQ-merge-state-current-fixups.
	tree.putFile("rebase-merge/current-fixups", "squash "+fx1.String()+"\n")
	if _, err := statefiles.ReadNative(ctx, tree, refs, statefiles.DefaultReadOptions()); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("current-fixups with trailing LF = %v, want ErrCorrupt", err)
	}

	// Standalone AM and apply-backend Rebase in rebase-apply/.
	amTree := newMemStateTree()
	abortSafety := testID(format, 0x51)
	origCommit := testID(format, 0x52)
	amTree.putFile("rebase-apply/applying", "")
	amTree.putFile("rebase-apply/next", "2\n")
	amTree.putFile("rebase-apply/last", "10\n")
	amTree.putFile("rebase-apply/dirtyindex", "t\n")
	amTree.putFile("rebase-apply/threeway", "t\n")
	amTree.putFile("rebase-apply/quiet", "f\n")
	amTree.putFile("rebase-apply/sign", "t\n")
	amTree.putFile("rebase-apply/utf8", "t\n")
	amTree.putFile("rebase-apply/messageid", "f\n")
	amTree.putFile("rebase-apply/rerere-autoupdate", "t\n")
	amTree.putFile("rebase-apply/keep", "b\n")
	amTree.putFile("rebase-apply/scissors", "t\n")
	amTree.putFile("rebase-apply/quoted-cr", "strip\n")
	amTree.putFile("rebase-apply/apply-opt", " '--3way' '--directory=sub'\n")
	amTree.putFile("rebase-apply/author-script",
		"GIT_AUTHOR_NAME='M'\\!' Author'\nGIT_AUTHOR_EMAIL='m@example.com'\nGIT_AUTHOR_DATE='Wed, 15 Nov 2023 10:00:00 +0000'\n")
	amTree.putFile("rebase-apply/abort-safety", idLine(abortSafety))
	amTree.putFile("rebase-apply/original-commit", idLine(origCommit))
	amTree.putFile("rebase-apply/rewritten", old1.String()+" "+new1.String()+"\n")
	amTree.putFile("rebase-apply/0001", "From mbox1\r\n\r\nbody1\r\n")
	amTree.putFile("rebase-apply/0002", "From mbox2\n\nbody2\n")
	amTree.putFile("rebase-apply/patch", "patch-bytes")
	amTree.putFile("rebase-apply/msg", "msg-bytes")
	amTree.putFile("rebase-apply/info", "Author: M! Author\n")
	amTree.putFile("rebase-apply/final-commit", "final-msg")

	amSt, err := statefiles.ReadNative(ctx, amTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("ReadNative(am): %v", err)
	}
	if amSt.DisplayKind != statefiles.KindAM || amSt.AM == nil || !amSt.AM.Applying {
		t.Fatalf("unexpected AM state: %+v", amSt)
	}
	if amSt.AM.Next != 2 || amSt.AM.Last != 10 || !amSt.AM.DirtyIndex || !amSt.AM.ThreeWay ||
		amSt.AM.Quiet || !amSt.AM.Sign || !amSt.AM.UTF8 || amSt.AM.MessageID ||
		!amSt.AM.HasRerereAutoUpdate || !amSt.AM.RerereAutoUpdate ||
		amSt.AM.Keep != "b" || amSt.AM.Scissors != "t" || amSt.AM.QuotedCR != "strip" ||
		!slices.Equal(amSt.AM.ApplyOpt, []string{"--3way", "--directory=sub"}) ||
		amSt.AM.Author == nil || amSt.AM.Author.Name != "M! Author" ||
		string(amSt.AM.Mails[1]) != "From mbox1\r\n\r\nbody1\r\n" ||
		string(amSt.AM.Mails[2]) != "From mbox2\n\nbody2\n" {
		t.Fatalf("AM fields mismatch: %+v", amSt.AM)
	}

	// Convert rebase-apply into apply-backend rebase (with an empty quiet marker file).
	applyRbTree := newMemStateTree()
	applyRbTree.putFile("rebase-apply/rebasing", "")
	applyRbTree.putFile("rebase-apply/head-name", "refs/heads/apply-branch\n")
	applyRbTree.putFile("rebase-apply/onto", idLine(onto))
	applyRbTree.putFile("rebase-apply/orig-head", idLine(orig))
	applyRbTree.putFile("rebase-apply/autostash", idLine(stash))
	applyRbTree.putFile("rebase-apply/quiet", "")
	applyRbTree.putFile("rebase-apply/next", "1\n")
	applyRbTree.putFile("rebase-apply/last", "2\n")
	applyRbTree.putFile("rebase-apply/0001", "mail-1")

	applySt, err := statefiles.ReadNative(ctx, applyRbTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("ReadNative(rebase-apply rebase): %v", err)
	}
	if applySt.DisplayKind != statefiles.KindRebase || applySt.Rebase == nil ||
		applySt.Rebase.Backend != statefiles.RebaseBackendApply || applySt.Rebase.Interactive ||
		!applySt.Rebase.Options.Quiet || applySt.Rebase.AM == nil || !applySt.Rebase.AM.Rebasing {
		t.Fatalf("unexpected apply-backend rebase: %+v", applySt.Rebase)
	}
}

func TestReadNativeSequencerBisectAndNotesMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-sequencer-basic",
		"REQ-merge-state-bisect-start",
		"REQ-merge-state-bisect-names",
		"REQ-merge-state-bisect-terms",
		"REQ-merge-state-bisect-marks",
		"REQ-merge-state-notes-detection",
		"REQ-merge-state-notes-ref",
	)

	ctx := context.Background()
	format := object.SHA1
	nullID, _ := format.NullID()
	seqHead := testID(format, 0x21)
	safety := testID(format, 0x22)
	cpCommit := testID(format, 0x23)

	// Multi-commit cherry-pick sequence with abbreviated IDs and auxiliary files.
	seqTree := newMemStateTree()
	seqTree.putFile("sequencer/head", idLine(nullID)) // unborn starting HEAD allowed!
	seqTree.putFile("sequencer/abort-safety", "")
	seqTree.putFile("sequencer/todo", "# comment\n  p "+cpCommit.String()[:7]+" subject\n")
	seqTree.putFile("sequencer/opts", "[options]\n\tno-commit = true\n")
	seqTree.putFile("sequencer/quiet", "")
	seqTree.putFile("sequencer/author-script", "AUXILIARY BYTES\n")
	seqTree.putFile("MERGE_MSG", "seq msg\n")

	stSeq, err := statefiles.ReadNative(ctx, seqTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("ReadNative(sequencer pick): %v", err)
	}
	if stSeq.DisplayKind != statefiles.KindCherryPick || stSeq.Sequencer == nil || !stSeq.Sequencer.HasDir ||
		stSeq.Sequencer.Action != statefiles.SequencerPick || !stSeq.Sequencer.HasAbortSafety ||
		stSeq.Sequencer.AbortSafety.IsSet() || !stSeq.Sequencer.HasOpts || !stSeq.Sequencer.Opts.NoCommit ||
		!stSeq.Sequencer.HasAuxQuiet || string(stSeq.Sequencer.AuxAuthorScript) != "AUXILIARY BYTES\n" {
		t.Fatalf("unexpected SequencerState: %+v", stSeq.Sequencer)
	}

	// Revert sequence without current-step REVERT_HEAD still reports KindRevert,
	// accepting valid "0000" short prefixes and uppercase hex while rejecting mixed
	// pick/revert commands and full-width all-zero null OIDs.
	revSeqTree := newMemStateTree()
	revSeqTree.putFile("sequencer/head", idLine(seqHead))
	revSeqTree.putFile("sequencer/abort-safety", idLine(safety))
	revSeqTree.putFile("sequencer/todo", "revert 0000 first\nrevert DEADBEEF second\n")
	stRevSeq, err := statefiles.ReadNative(ctx, revSeqTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || stRevSeq.DisplayKind != statefiles.KindRevert || stRevSeq.Sequencer.Action != statefiles.SequencerRevert {
		t.Fatalf("ReadNative(sequencer revert 0000/uppercase) = (%+v, %v)", stRevSeq, err)
	}

	revSeqTree.putFile("sequencer/todo", "pick "+cpCommit.String()+" a\nrevert "+cpCommit.String()+" b\n")
	if _, err := statefiles.ReadNative(ctx, revSeqTree, nil, statefiles.ReadOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("mixed pick+revert sequencer/todo = %v, want ErrCorrupt", err)
	}
	revSeqTree.putFile("sequencer/todo", "revert "+nullID.String()+" full-null\n")
	if _, err := statefiles.ReadNative(ctx, revSeqTree, nil, statefiles.ReadOptions{Format: object.SHA1}); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("full-width null OID in sequencer/todo = %v, want ErrCorrupt", err)
	}

	// Standalone CHERRY_PICK_HEAD without sequencer/ directory sets HasDir == false.
	singleTree := newMemStateTree()
	singleTree.putFile("CHERRY_PICK_HEAD", idLine(cpCommit))
	singleTree.putFile("MERGE_MSG", "single pick conflict\n")
	stSingle, err := statefiles.ReadNative(ctx, singleTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || stSingle.Sequencer == nil || stSingle.Sequencer.HasDir || string(stSingle.Sequencer.MergeMsg) != "single pick conflict\n" {
		t.Fatalf("ReadNative(standalone pick) = (%+v, %v)", stSingle.Sequencer, err)
	}

	// Bisect state: detached OID vs literal 40-hex branch name disambiguation!
	detachedOID := testID(format, 0x31)
	expOID := testID(format, 0x32)
	bhOID := testID(format, 0x33)

	bisTree := newMemStateTree()
	bisRefs := newMemRefStore(format)
	bisTree.putFile("BISECT_LOG", "git bisect start\n")
	bisTree.putFile("BISECT_START", idLine(detachedOID))
	bisTree.putFile("BISECT_NAMES", " 'dir/a' 'dir/b'\n")
	bisTree.putFile("BISECT_TERMS", "new-bad\nnew-good\n")
	bisTree.putFile("BISECT_ANCESTORS_OK", "")
	bisTree.putFile("BISECT_FIRST_PARENT", "\n")
	bisTree.putFile("BISECT_RESET_WHEN_FOUND", "found\n")
	bisTree.putBytes("BISECT_RUN", []byte("running ./test.sh\n"))
	bisRefs.putDirect("BISECT_EXPECTED_REV", expOID)
	bisRefs.putDirect("BISECT_HEAD", bhOID)

	stBisDetached, err := statefiles.ReadNative(ctx, bisTree, bisRefs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(bisect detached): %v", err)
	}
	if stBisDetached.Bisect == nil || stBisDetached.Bisect.StartCommit != detachedOID || !stBisDetached.Bisect.StartBranch.IsZero() {
		t.Fatalf("expected detached StartCommit, got %+v", stBisDetached.Bisect)
	}
	if !stBisDetached.Bisect.HasNames || !slices.Equal(stBisDetached.Bisect.Names, []string{"dir/a", "dir/b"}) ||
		!stBisDetached.Bisect.HasTerms || stBisDetached.Bisect.BadTerm != "new-bad" || stBisDetached.Bisect.GoodTerm != "new-good" ||
		!stBisDetached.Bisect.AncestorsOK || !stBisDetached.Bisect.FirstParent ||
		stBisDetached.Bisect.ResetWhenFound != "found" || stBisDetached.Bisect.ExpectedRev != expOID ||
		stBisDetached.Bisect.BisectHead != bhOID {
		t.Fatalf("Bisect fields mismatch: %+v", stBisDetached.Bisect)
	}

	// Now create refs/heads/<detachedOID> so the 40-hex string is disambiguated as a branch!
	bisRefs.putDirect("refs/heads/"+detachedOID.String(), expOID)
	stBisHexBranch, err := statefiles.ReadNative(ctx, bisTree, bisRefs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(bisect hex-named branch): %v", err)
	}
	if stBisHexBranch.Bisect.StartBranch.String() != "refs/heads/"+detachedOID.String() || stBisHexBranch.Bisect.StartCommit.IsSet() {
		t.Fatalf("expected 40-hex branch to protect refs/heads/<hex>, got %+v", stBisHexBranch.Bisect)
	}

	// Invalid BISECT_RESET_WHEN_FOUND must fail as corrupt.
	bisTree.putFile("BISECT_RESET_WHEN_FOUND", "bogus\n")
	if _, err := statefiles.ReadNative(ctx, bisTree, bisRefs, statefiles.DefaultReadOptions()); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("invalid BISECT_RESET_WHEN_FOUND = %v, want ErrCorrupt", err)
	}

	// Notes merge: symbolic NOTES_MERGE_REF to unborn destination notes ref + conflict files + non-ID file ignored.
	partialOID := testID(format, 0x41)
	ann1 := testID(format, 0x42)
	ann2 := testID(format, 0x43)

	notesTree := newMemStateTree()
	notesRefs := newMemRefStore(format)
	notesRefs.putSymbolic("NOTES_MERGE_REF", "refs/notes/unborn-dest")
	notesRefs.putDirect("NOTES_MERGE_PARTIAL", partialOID)
	notesTree.putFile("NOTES_MERGE_WORKTREE/"+ann2.String(), "conflict 2\n")
	notesTree.putFile("NOTES_MERGE_WORKTREE/"+ann1.String(), "conflict 1\n")
	notesTree.putFile("NOTES_MERGE_WORKTREE/.editor-swap", "ignored\n")

	stNotes, err := statefiles.ReadNative(ctx, notesTree, notesRefs, statefiles.DefaultReadOptions())
	if err != nil {
		t.Fatalf("ReadNative(notes merge): %v", err)
	}
	if stNotes.DisplayKind != statefiles.KindNotesMerge || stNotes.NotesMerge == nil || stNotes.NotesMerge.Incomplete ||
		stNotes.NotesMerge.Destination.String() != "refs/notes/unborn-dest" || stNotes.NotesMerge.Partial != partialOID ||
		!slices.Equal(stNotes.NotesMerge.WorktreeConflictIDs, object.NormalizeIDSet([]object.ID{ann1, ann2})) {
		t.Fatalf("NotesMerge mismatch: %+v", stNotes.NotesMerge)
	}
	if stNotes.BlocksCheckout() {
		t.Fatalf("notes merge must not block checkout")
	}

	// Direct OID in NOTES_MERGE_REF is corrupt per REQ-merge-state-notes-ref.
	notesRefs.putDirect("NOTES_MERGE_REF", partialOID)
	if _, err := statefiles.ReadNative(ctx, notesTree, notesRefs, statefiles.DefaultReadOptions()); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("direct NOTES_MERGE_REF = %v, want ErrCorrupt", err)
	}

	// Incomplete notes merge (NOTES_MERGE_PARTIAL without NOTES_MERGE_REF, and non-empty NOTES_MERGE_WORKTREE without NOTES_MERGE_REF)
	// MUST NOT fail as corrupt!
	incRefs := newMemRefStore(format)
	incRefs.putDirect("NOTES_MERGE_PARTIAL", partialOID)
	stInc1, err := statefiles.ReadNative(ctx, newMemStateTree(), incRefs, statefiles.DefaultReadOptions())
	if err != nil || !stInc1.HasIncompleteNotesMerge() || stInc1.InProgress() || stInc1.BlocksCheckout() {
		t.Fatalf("incomplete NOTES_MERGE_PARTIAL = (%+v, %v)", stInc1, err)
	}
	if !slices.Equal(stInc1.ReachabilityRoots(), []object.ID{partialOID}) {
		t.Fatalf("incomplete NOTES_MERGE_PARTIAL roots = %v, want [%s]", stInc1.ReachabilityRoots(), partialOID)
	}

	incWTOnly := newMemStateTree()
	incWTOnly.putFile("NOTES_MERGE_WORKTREE/"+ann1.String(), "conflict\n")
	stInc2, err := statefiles.ReadNative(ctx, incWTOnly, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || !stInc2.HasIncompleteNotesMerge() || stInc2.InProgress() {
		t.Fatalf("incomplete NOTES_MERGE_WORKTREE = (%+v, %v)", stInc2, err)
	}
}

func TestReadNativeIncompleteAndUnknownClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-incomplete",
		"REQ-merge-state-unknown",
	)

	ctx := context.Background()
	format := object.SHA1
	id1 := testID(format, 0x11)
	id2 := testID(format, 0x22)

	// 1. Unknown operation cases (ErrUnknownOperation).
	t.Run("no-reapply-cherry-picks", func(t *testing.T) {
		for _, dir := range []string{"rebase-merge", "rebase-apply"} {
			tr := newMemStateTree()
			tr.putFile(dir+"/head-name", "refs/heads/main\n")
			tr.putFile(dir+"/onto", idLine(id1))
			tr.putFile(dir+"/orig-head", idLine(id2))
			tr.putFile(dir+"/no-reapply-cherry-picks", "")

			_, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: object.SHA1})
			if !errors.Is(err, statefiles.ErrUnknownOperation) {
				t.Fatalf("%s: got %v, want ErrUnknownOperation", dir, err)
			}
			var uo *statefiles.UnknownOperationError
			if !errors.As(err, &uo) || uo.Operation != statefiles.KindRebase ||
				uo.Feature != "no-reapply-cherry-picks" || !slices.Equal(uo.Paths, []string{dir + "/no-reapply-cherry-picks"}) {
				t.Fatalf("%s: UnknownOperationError = %+v", dir, uo)
			}
		}
	})

	t.Run("unknown-sequencer-todo-command", func(t *testing.T) {
		tr := newMemStateTree()
		tr.putFile("sequencer/head", idLine(id1))
		tr.putFile("sequencer/todo", "exec echo hello\n")

		_, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: object.SHA1})
		if !errors.Is(err, statefiles.ErrUnknownOperation) {
			t.Fatalf("got %v, want ErrUnknownOperation", err)
		}
		var uo *statefiles.UnknownOperationError
		if !errors.As(err, &uo) || uo.Feature != "exec" || !slices.Equal(uo.Paths, []string{"sequencer/todo"}) {
			t.Fatalf("UnknownOperationError = %+v", uo)
		}
	})

	t.Run("unknown-sequencer-opts-key", func(t *testing.T) {
		tr := newMemStateTree()
		tr.putFile("sequencer/head", idLine(id1))
		tr.putFile("sequencer/todo", "revert "+id2.String()+" msg\n")
		tr.putFile("sequencer/opts", "[options]\n\tfuture-key = true\n")

		_, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: object.SHA1})
		if !errors.Is(err, statefiles.ErrUnknownOperation) {
			t.Fatalf("got %v, want ErrUnknownOperation", err)
		}
		var uo *statefiles.UnknownOperationError
		if !errors.As(err, &uo) || uo.Operation != statefiles.KindRevert ||
			uo.Feature != "options.future-key" || !slices.Equal(uo.Paths, []string{"sequencer/opts"}) {
			t.Fatalf("UnknownOperationError = %+v", uo)
		}
	})

	// 2. Incomplete operation cases (ErrCorrupt with Operation + missing Path).
	incompleteCases := []struct {
		name     string
		setup    func(*memStateTree)
		wantOp   statefiles.Kind
		wantPath string
	}{
		{
			name: "rebase-merge missing head-name",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/head-name",
		},
		{
			name: "rebase-merge missing onto",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/orig-head", idLine(id2))
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/onto",
		},
		{
			name: "rebase-merge missing orig-head",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/orig-head",
		},
		{
			name: "rebase-merge msgnum without end",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
				tr.putFile("rebase-merge/msgnum", "1\n")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/end",
		},
		{
			name: "am missing next",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-apply/applying", "")
				tr.putFile("rebase-apply/last", "2\n")
			},
			wantOp:   statefiles.KindAM,
			wantPath: "rebase-apply/next",
		},
		{
			name: "am missing last",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-apply/applying", "")
				tr.putFile("rebase-apply/next", "1\n")
			},
			wantOp:   statefiles.KindAM,
			wantPath: "rebase-apply/last",
		},
		{
			name: "sequencer missing todo",
			setup: func(tr *memStateTree) {
				tr.putFile("sequencer/head", idLine(id1))
			},
			wantOp:   statefiles.KindCherryPick,
			wantPath: "sequencer/todo",
		},
		{
			name: "sequencer revert missing head",
			setup: func(tr *memStateTree) {
				tr.putFile("sequencer/todo", "revert "+id1.String()+" s\n")
			},
			wantOp:   statefiles.KindRevert,
			wantPath: "sequencer/head",
		},
		{
			name: "bisect missing BISECT_START",
			setup: func(tr *memStateTree) {
				tr.putFile("BISECT_LOG", "# log\n")
			},
			wantOp:   statefiles.KindBisect,
			wantPath: "BISECT_START",
		},
		{
			name: "notes merge missing NOTES_MERGE_PARTIAL",
			setup: func(tr *memStateTree) {
				tr.putFile("NOTES_MERGE_REF", "ref: refs/notes/commits\n")
			},
			wantOp:   statefiles.KindNotesMerge,
			wantPath: "NOTES_MERGE_PARTIAL",
		},
		{
			name: "symlink masquerading as MERGE_HEAD",
			setup: func(tr *memStateTree) {
				tr.putKind("MERGE_HEAD", statefiles.EntrySymlink)
			},
			wantOp:   statefiles.KindMerge,
			wantPath: "MERGE_HEAD",
		},
		{
			name: "regular file masquerading as rebase-merge dir",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge", "not a dir\n")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge",
		},
	}

	for _, tc := range incompleteCases {
		tr := newMemStateTree()
		tc.setup(tr)
		_, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: object.SHA1})
		if !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("%s: got %v, want ErrCorrupt", tc.name, err)
		}
		var ce *statefiles.CorruptStateError
		if !errors.As(err, &ce) || ce.Operation != tc.wantOp || ce.Path != tc.wantPath {
			t.Fatalf("%s: CorruptStateError = %+v, want op=%q path=%q", tc.name, ce, tc.wantOp, tc.wantPath)
		}
	}

	// 3. Nested codec and wire-validation corrupt cases preserving Operation and Path.
	corruptFieldCases := []struct {
		name     string
		setup    func(*memStateTree)
		wantOp   statefiles.Kind
		wantPath string
	}{
		{
			name: "rebase-merge corrupt author-script",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
				tr.putFile("rebase-merge/author-script", "GIT_AUTHOR_NAME=$(id)\n")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/author-script",
		},
		{
			name: "rebase-merge corrupt strategy_opts",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
				tr.putFile("rebase-merge/strategy_opts", "unquoted\n")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/strategy_opts",
		},
		{
			name: "rebase-merge unsorted update-refs",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
				tr.putFile("rebase-merge/update-refs",
					"refs/heads/z\n"+id1.String()+"\n"+id2.String()+"\n"+
						"refs/heads/a\n"+id1.String()+"\n"+id2.String()+"\n")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/update-refs",
		},
		{
			name: "rebase-merge conflicting reschedule markers",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-merge/head-name", "refs/heads/main\n")
				tr.putFile("rebase-merge/onto", idLine(id1))
				tr.putFile("rebase-merge/orig-head", idLine(id2))
				tr.putFile("rebase-merge/reschedule-failed-exec", "")
				tr.putFile("rebase-merge/no-reschedule-failed-exec", "")
			},
			wantOp:   statefiles.KindRebase,
			wantPath: "rebase-merge/no-reschedule-failed-exec",
		},
		{
			name: "am corrupt apply-opt",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-apply/applying", "")
				tr.putFile("rebase-apply/next", "1\n")
				tr.putFile("rebase-apply/last", "1\n")
				tr.putFile("rebase-apply/apply-opt", "bad\n")
			},
			wantOp:   statefiles.KindAM,
			wantPath: "rebase-apply/apply-opt",
		},
		{
			name: "am corrupt author-script",
			setup: func(tr *memStateTree) {
				tr.putFile("rebase-apply/applying", "")
				tr.putFile("rebase-apply/next", "1\n")
				tr.putFile("rebase-apply/last", "1\n")
				tr.putFile("rebase-apply/author-script", "bad\n")
			},
			wantOp:   statefiles.KindAM,
			wantPath: "rebase-apply/author-script",
		},
		{
			name: "bisect corrupt BISECT_NAMES",
			setup: func(tr *memStateTree) {
				tr.putFile("BISECT_LOG", "# log\n")
				tr.putFile("BISECT_START", "main\n")
				tr.putFile("BISECT_NAMES", "bad\n")
			},
			wantOp:   statefiles.KindBisect,
			wantPath: "BISECT_NAMES",
		},
		{
			name: "sequencer corrupt opts syntax",
			setup: func(tr *memStateTree) {
				tr.putFile("sequencer/head", idLine(id1))
				tr.putFile("sequencer/todo", "pick "+id2.String()+" subj\n")
				tr.putFile("sequencer/opts", "[options\n")
			},
			wantOp:   statefiles.KindCherryPick,
			wantPath: "sequencer/opts",
		},
		{
			name: "sequencer todo with comments only",
			setup: func(tr *memStateTree) {
				tr.putFile("sequencer/head", idLine(id1))
				tr.putFile("sequencer/todo", "# comment only\n\n")
			},
			wantOp:   statefiles.KindCherryPick,
			wantPath: "sequencer/todo",
		},
		{
			name: "sequencer todo with non-hex commit arg",
			setup: func(tr *memStateTree) {
				tr.putFile("sequencer/head", idLine(id1))
				tr.putFile("sequencer/todo", "pick xyz!\n")
			},
			wantOp:   statefiles.KindCherryPick,
			wantPath: "sequencer/todo",
		},
	}

	for _, tc := range corruptFieldCases {
		tr := newMemStateTree()
		tc.setup(tr)
		_, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: object.SHA1})
		if !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("%s: got %v, want ErrCorrupt", tc.name, err)
		}
		var ce *statefiles.CorruptStateError
		if !errors.As(err, &ce) || ce.Operation != tc.wantOp || ce.Path != tc.wantPath {
			t.Fatalf("%s: CorruptStateError = %+v, want op=%q path=%q", tc.name, ce, tc.wantOp, tc.wantPath)
		}
	}

	// 4. Tree-only symbolic CHERRY_PICK_HEAD resolution and cycle tolerance when refs == nil.
	symTree := newMemStateTree()
	symTree.putFile("CHERRY_PICK_HEAD", "ref: refs/heads/topic\n")
	symTree.putFile("refs/heads/topic", idLine(id1))
	stSym, err := statefiles.ReadNative(ctx, symTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || stSym.DisplayKind != statefiles.KindCherryPick || stSym.CherryPickHead != id1 {
		t.Fatalf("tree-only symbolic CHERRY_PICK_HEAD = (%+v, %v)", stSym, err)
	}

	cycTree := newMemStateTree()
	cycTree.putFile("CHERRY_PICK_HEAD", "ref: CHERRY_PICK_HEAD\n")
	stCyc, err := statefiles.ReadNative(ctx, cycTree, nil, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || stCyc.InProgress() {
		t.Fatalf("tree-only cyclic CHERRY_PICK_HEAD = (%+v, %v), want inactive", stCyc, err)
	}
}

func TestReadNativePrecedenceAndFullIDRapid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		useRefs := rapid.Bool().Draw(rt, "useRefs")
		hasMerge := rapid.Bool().Draw(rt, "hasMerge")
		applyMode := rapid.IntRange(0, 2).Draw(rt, "applyMode") // 0=none, 1=am, 2=apply-rebase
		hasRebaseMerge := rapid.Bool().Draw(rt, "hasRebaseMerge")
		hasCP := rapid.Bool().Draw(rt, "hasCP")
		hasRev := rapid.Bool().Draw(rt, "hasRev")
		seqMode := rapid.IntRange(0, 2).Draw(rt, "seqMode") // 0=none, 1=pick, 2=revert
		hasBisect := rapid.Bool().Draw(rt, "hasBisect")
		notesMode := rapid.IntRange(0, 2).Draw(rt, "notesMode") // 0=none, 1=incomplete, 2=ready
		hasStaleRebaseHead := rapid.Bool().Draw(rt, "hasStaleRebaseHead")
		hasStaleAutoMerge := rapid.Bool().Draw(rt, "hasStaleAutoMerge")

		tr := newMemStateTree()
		var refs *memRefStore
		if useRefs {
			refs = newMemRefStore(format)
		}
		putRef := func(name string, id object.ID) {
			if refs != nil {
				refs.putDirect(name, id)
			} else {
				tr.putFile(name, idLine(id))
			}
		}

		if hasStaleRebaseHead {
			putRef("REBASE_HEAD", testID(format, 0x01))
		}
		if hasStaleAutoMerge {
			putRef("AUTO_MERGE", testID(format, 0x02))
		}
		if hasMerge {
			tr.putFile("MERGE_HEAD", idLine(testID(format, 0x10)))
		}
		switch applyMode {
		case 1:
			tr.putFile("rebase-apply/applying", "")
			tr.putFile("rebase-apply/next", "1\n")
			tr.putFile("rebase-apply/last", "1\n")
		case 2:
			tr.putFile("rebase-apply/head-name", "refs/heads/rb-apply\n")
			tr.putFile("rebase-apply/onto", idLine(testID(format, 0x20)))
			tr.putFile("rebase-apply/orig-head", idLine(testID(format, 0x21)))
		}
		if hasRebaseMerge {
			tr.putFile("rebase-merge/head-name", "refs/heads/rb-merge\n")
			tr.putFile("rebase-merge/onto", idLine(testID(format, 0x30)))
			tr.putFile("rebase-merge/orig-head", idLine(testID(format, 0x31)))
		}
		if hasCP {
			putRef("CHERRY_PICK_HEAD", testID(format, 0x40))
		}
		if hasRev {
			putRef("REVERT_HEAD", testID(format, 0x50))
		}
		switch seqMode {
		case 1:
			tr.putFile("sequencer/head", idLine(testID(format, 0x60)))
			tr.putFile("sequencer/todo", "pick "+testID(format, 0x61).String()[:8]+" subj\n")
		case 2:
			tr.putFile("sequencer/head", idLine(testID(format, 0x60)))
			tr.putFile("sequencer/todo", "revert "+testID(format, 0x61).String()+" subj\n")
		}
		if hasBisect {
			tr.putFile("BISECT_LOG", "# log\n")
			tr.putFile("BISECT_START", "main\n")
		}
		switch notesMode {
		case 1:
			putRef("NOTES_MERGE_PARTIAL", testID(format, 0x70))
		case 2:
			putRef("NOTES_MERGE_PARTIAL", testID(format, 0x70))
			if refs != nil {
				refs.putSymbolic("NOTES_MERGE_REF", "refs/notes/commits")
			} else {
				tr.putFile("NOTES_MERGE_REF", "ref: refs/notes/commits\n")
			}
		}

		var refReader reference.Reader
		if refs != nil {
			refReader = refs
		}
		st, err := statefiles.ReadNative(ctx, tr, refReader, statefiles.ReadOptions{Format: format})
		if err != nil {
			rt.Fatalf("ReadNative failed unexpectedly: %v", err)
		}

		// Differential model of active operation display precedence.
		amActive := applyMode == 1
		rebaseActive := applyMode == 2 || (applyMode == 0 && hasRebaseMerge)
		cpActive := hasCP || seqMode == 1
		revActive := hasRev || seqMode == 2
		notesReady := notesMode == 2

		var wantDisplay statefiles.Kind
		switch {
		case hasMerge:
			wantDisplay = statefiles.KindMerge
		case amActive:
			wantDisplay = statefiles.KindAM
		case rebaseActive:
			wantDisplay = statefiles.KindRebase
		case cpActive:
			wantDisplay = statefiles.KindCherryPick
		case revActive:
			wantDisplay = statefiles.KindRevert
		case hasBisect:
			wantDisplay = statefiles.KindBisect
		case notesReady:
			wantDisplay = statefiles.KindNotesMerge
		}

		if st.DisplayKind != wantDisplay {
			rt.Fatalf("DisplayKind = %q, want %q", st.DisplayKind, wantDisplay)
		}
		if (wantDisplay != "") != st.InProgress() {
			rt.Fatalf("InProgress = %v, want %v", st.InProgress(), wantDisplay != "")
		}
		if len(st.Kinds()) > 0 && st.Kinds()[0] != st.DisplayKind {
			rt.Fatalf("Kinds[0] = %q != DisplayKind %q", st.Kinds()[0], st.DisplayKind)
		}
		if applyMode == 2 && hasRebaseMerge && st.Rebase.Backend != statefiles.RebaseBackendApply {
			rt.Fatalf("expected rebase-apply backend to beat rebase-merge")
		}
		if st.HasIncompleteNotesMerge() != (notesMode == 1) {
			rt.Fatalf("HasIncompleteNotesMerge = %v, want %v", st.HasIncompleteNotesMerge(), notesMode == 1)
		}
	})

	// Property: any non-canonical mutation of a valid full-id line in MERGE_HEAD fails with ErrCorrupt.
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		valid := []byte(idLine(testID(format, 0x5a)))
		mutKind := rapid.IntRange(0, 3).Draw(rt, "mutKind")

		var mutated []byte
		switch mutKind {
		case 0: // uppercase one a-f nibble
			mutated = bytes.Clone(valid)
			mutated[0] = 'A'
		case 1: // strip trailing LF
			mutated = bytes.Clone(valid[:len(valid)-1])
		case 2: // insert CR before LF
			mutated = append(bytes.Clone(valid[:len(valid)-1]), '\r', '\n')
		case 3: // prepend space
			mutated = append([]byte{' '}, valid...)
		}

		tr := newMemStateTree()
		tr.putBytes("MERGE_HEAD", mutated)
		if _, err := statefiles.ReadNative(ctx, tr, nil, statefiles.ReadOptions{Format: format}); !errors.Is(err, statefiles.ErrCorrupt) {
			rt.Fatalf("mutated full-id line %q was not rejected as ErrCorrupt: %v", mutated, err)
		}
	})
}
