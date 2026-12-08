package patchmail_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
)

type stubExternalPostHook struct {
	prog     string
	ran      int
	contexts []merge.AMHookContext
}

func (h *stubExternalPostHook) ProgramName() string { return h.prog }
func (h *stubExternalPostHook) RunPostApplypatch(_ context.Context, hctx merge.AMHookContext, _ object.ID) ([]byte, error) {
	h.ran++
	h.contexts = append(h.contexts, hctx)
	return []byte("post ran"), nil
}

func generateSeriesFromCommits(t *testing.T, ctx context.Context, objs object.Reader, commits ...object.Commit) []byte {
	t.Helper()
	opts := patchmail.DefaultFormatPatchOptions()
	opts.MessageIDs = make([]string, len(commits))
	for i := range commits {
		opts.MessageIDs[i] = "msg-" + commits[i].ID().String()[:8] + "@example.test"
	}
	res, err := patchmail.FormatPatch(ctx, objs, patchmail.FormatPatchRequest{
		Commits: commits,
		Options: opts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.MboxStream
}

func TestAMComputationalAndPersistingWorktreeLessLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Target constructor validation & WithResume single-state enforcement:
	if _, err := patchmail.ForWorktree(&worktree.Worktree{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForWorktree(&worktree.Worktree{}) err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := patchmail.ForRepository(&repository.Repository{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForRepository(&repository.Repository{}) err = %v, want ErrCapabilityUnavailable", err)
	}
	var zeroTarget patchmail.Target
	if _, err := zeroTarget.WithResume(&patchmail.AMResume{}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("zeroTarget.WithResume err = %v, want ErrInvalidMailOptions", err)
	}

	// Build source repo with 2 commits:
	srcEnv := newPatchmailEnv(t, ctx, map[string]string{"app.txt": "line1\nline2\n"})
	if _, err := srcEnv.wtTarget.WithResume(&patchmail.AMResume{}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("wtTarget.WithResume err = %v, want ErrInvalidMailOptions", err)
	}
	auth := object.Identity{
		Name:  "Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_001_000, OffsetMinutes: 60},
	}
	t1 := mustPersistTree(t, ctx, srcEnv.objs, map[string]string{"app.txt": "line1\nstep1\n"})
	c1 := mustPersistCommit(t, ctx, srcEnv.objs, t1, []object.Commit{srcEnv.root}, auth, auth, "Apply step 1\n")
	t2 := mustPersistTree(t, ctx, srcEnv.objs, map[string]string{"app.txt": "line1\nstep1\nstep2\n"})
	c2 := mustPersistCommit(t, ctx, srcEnv.objs, t2, []object.Commit{c1}, auth, auth, "Apply step 2\n")
	mboxBytes := generateSeriesFromCommits(t, ctx, srcEnv.objs, c1, c2)

	// 1. Computational mode over read-only object.Reader (`ForComputational`):
	//    - Persists ZERO objects to store
	//    - Invokes ZERO external `post-applypatch` programs (`REQ-patch-mail-post-permission`)
	dstEnv := newPatchmailEnv(t, ctx, map[string]string{"app.txt": "line1\nline2\n"})
	extPost := &stubExternalPostHook{prog: "/hooks/post-applypatch"}
	compOpts := patchmail.DefaultAMOptions()
	compOpts.Mode = merge.ModeComputational
	compOpts.Committer = probeActor()
	compOpts.IncludeMessageID = true
	compOpts.Hooks.PostApplypatch = extPost

	mbReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "series.mbox",
		Kind: patchmail.SourceStream,
		Data: mboxBytes,
	})
	compRes, err := patchmail.Run(ctx, dstEnv.cpTarget, patchmail.AMRunRequest{
		Mailbox:    opt.Of(mbReq),
		CurrentTip: dstEnv.root,
		Options:    compOpts,
	})
	if err != nil || compRes.Stopped || len(compRes.CreatedCommits) != 2 {
		t.Fatalf("computational Run = (%+v, %v)", compRes, err)
	}
	if extPost.ran != 0 {
		t.Fatalf("computational mode must not run external PostApplypatch, ran=%d", extPost.ran)
	}
	if held, _ := dstEnv.objs.Has(ctx, compRes.TipCommitID); held {
		t.Fatal("ModeComputational unexpectedly persisted commit to object store")
	}

	// 2. Missing author email fails with *MalformedPatchMailError + *AMOperationError (not silent committer forgery):
	noAuthorMail := patchmail.PatchMail{
		Ordinal: 1,
		Subject: "No author",
		Body:    []byte("body\n"),
		Patch:   compRes.CreatedCommits[0].ID().RawBytes(), // non-empty bytes so not dropped
	}
	var malErr *patchmail.MalformedPatchMailError
	var opErr *patchmail.AMOperationError
	_, err = patchmail.Run(ctx, dstEnv.cpTarget, patchmail.AMRunRequest{
		Mails:      []patchmail.PatchMail{noAuthorMail},
		CurrentTip: dstEnv.root,
		Options:    compOpts,
	})
	if !errors.Is(err, patchmail.ErrMalformedPatchMail) || !errors.As(err, &malErr) || malErr.MessageOrdinal != 1 || !errors.As(err, &opErr) || opErr.MessageOrdinal != 1 {
		t.Fatalf("missing author err = %v (mal=%+v, op=%+v)", err, malErr, opErr)
	}

	// 3. Staged persisting mode (`ForRepository`) preflights external `PostApplypatch` permission BEFORE persisting!
	persOpts := patchmail.DefaultAMOptions()
	persOpts.Mode = merge.ModePersisting
	persOpts.Committer = probeActor()
	persOpts.Hooks.PostApplypatch = extPost
	if _, err := patchmail.Run(ctx, dstEnv.rpTarget, patchmail.AMRunRequest{
		Mailbox:    opt.Of(mbReq),
		CurrentTip: dstEnv.root,
		Options:    persOpts,
	}); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused without ProgramPermission, got %v", err)
	}

	// Grant permission + bind `refs/heads/main`, verify single final batch + PostApplypatch in commit order:
	persOpts.ProgramPermission = merge.ProgramPermissionCheckerFunc(func(_ context.Context, _, _ string) error { return nil })
	mainRef := reference.MustNewName("refs/heads/main")
	persOpts.BranchBinding = &merge.SequenceRefBinding{Ref: mainRef}
	persOpts.HistoryMode = reflog.HistoryAlways
	var hookOrder []string
	var events []patchmail.Event
	var nilEventSink patchmail.EventSinkFunc
	nilEventSink.OnPatchMailEvent(patchmail.Event{Kind: patchmail.EventStepApplied})
	persOpts.Events = patchmail.EventSinkFunc(func(ev patchmail.Event) {
		events = append(events, ev)
	})
	persOpts.Hooks.ApplypatchMsg = merge.ApplypatchMsgHookFunc(func(_ context.Context, _ merge.AMHookContext, msg []byte) ([]byte, []byte, error) {
		hookOrder = append(hookOrder, "msg")
		return append(msg, []byte("Hook-Tag: ok\n")...), nil, nil
	})
	persOpts.Hooks.PreApplypatch = merge.PreApplypatchHookFunc(func(_ context.Context, _ merge.AMHookContext) ([]byte, error) {
		hookOrder = append(hookOrder, "pre")
		return nil, nil
	})

	persRes, err := patchmail.Run(ctx, dstEnv.rpTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq),
		Options: persOpts,
	})
	if err != nil || persRes.Stopped || len(persRes.CompletedCommits) != 2 || extPost.ran != 2 || len(events) != 2 {
		t.Fatalf("persisting Run = (%+v, %v), extPost.ran=%d, events=%d", persRes, err, extPost.ran, len(events))
	}
	if strings.Join(hookOrder, ",") != "msg,pre,msg,pre" {
		t.Fatalf("unexpected hook order: %v", hookOrder)
	}
	newTip, err := reference.Resolve(ctx, dstEnv.refs, mainRef)
	if err != nil || newTip.ID != persRes.TipCommitID {
		t.Fatalf("branch ref not updated to TipCommitID: %+v vs %s", newTip, persRes.TipCommitID)
	}

	// 4. Worktree-less stop on empty mail 1 -> WithResume -> Continue(AllowEmpty: true) + SignOff:
	//    Verify `am: ...` history message (not `rebase (continue): ...`), PreApplypatch hook refusal ordinal, and PostApplypatch metadata after dropped/resumed steps!
	resEnv := newPatchmailEnv(t, ctx, map[string]string{"app.txt": "line1\nline2\n"})
	decodedSeries, err := patchmail.ReadMails(ctx, mbReq)
	if err != nil {
		t.Fatal(err)
	}
	emptyFirst := patchmail.PatchMail{
		Ordinal:     1,
		AuthorName:  "Alice",
		AuthorEmail: "alice@example.test",
		Author:      auth,
		Subject:     "Empty announcement",
		Body:        []byte("Trailing space   \n"),
		MessageID:   "<empty-1@example.test>",
	}
	secondPatch := decodedSeries[0]
	secondPatch.Ordinal = 2
	secondPatch.MessageID = "<patch-2@example.test>"

	extPost2 := &stubExternalPostHook{prog: "/hooks/post-applypatch"}
	seqStopOpts := patchmail.DefaultAMOptions()
	seqStopOpts.Mode = merge.ModePersisting
	seqStopOpts.SignOff = true
	seqStopOpts.Committer = probeActor()
	seqStopOpts.BranchBinding = &merge.SequenceRefBinding{Ref: mainRef}
	seqStopOpts.HistoryMode = reflog.HistoryAlways
	seqStopOpts.Hooks.PostApplypatch = extPost2
	seqStopOpts.ProgramPermission = merge.ProgramPermissionCheckerFunc(func(_ context.Context, _, _ string) error { return nil })

	stoppedOut, err := patchmail.Run(ctx, resEnv.rpTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{emptyFirst, secondPatch},
		Options: seqStopOpts,
	})
	if err != nil || !stoppedOut.Stopped || stoppedOut.Resume == nil || stoppedOut.StoppedOrdinal != 1 {
		t.Fatalf("worktree-less stop = (%+v, %v)", stoppedOut, err)
	}

	resumedTarget, err := resEnv.rpTarget.WithResume(stoppedOut.Resume)
	if err != nil {
		t.Fatal(err)
	}
	// ShowPending over WithResume target:
	if diffBytes, sErr := patchmail.ShowPending(ctx, resumedTarget, patchmail.ShowPendingOptions{Format: patchmail.ShowDiff}); sErr != nil || len(diffBytes) != 0 {
		t.Fatalf("ShowPending on resumed target = (%q, %v)", diffBytes, sErr)
	}

	// Refusal from PreApplypatch on Continue carries MessageOrdinal == 1 and wraps in AMOperationError:
	var hookRefErr *merge.HookRefusedError
	_, err = patchmail.Continue(ctx, resumedTarget, patchmail.AMContinueOptions{
		AllowEmpty: true,
		Hooks: merge.AMHooks{
			PreApplypatch: merge.PreApplypatchHookFunc(func(_ context.Context, _ merge.AMHookContext) ([]byte, error) {
				return []byte("blocked"), errors.New("denied")
			}),
		},
	})
	if !errors.Is(err, merge.ErrHookRefused) || !errors.As(err, &hookRefErr) || hookRefErr.MessageOrdinal != 1 || !errors.As(err, &opErr) || opErr.MessageOrdinal != 1 {
		t.Fatalf("PreApplypatch refusal = %v (hook=%+v, op=%+v)", err, hookRefErr, opErr)
	}

	// Skip mail 1 -> applies mail 2, PostApplypatch receives Ordinal=2, StepPosition=1, MessageID="<patch-2@example.test>", HistoryMessage="am: Apply step 1":
	skippedDone, err := patchmail.Skip(ctx, resumedTarget, patchmail.AMSkipOptions{})
	if err != nil || skippedDone.Stopped || len(skippedDone.CompletedCommits) != 1 || len(extPost2.contexts) != 1 {
		t.Fatalf("Skip on resumedTarget = (%+v, %v), postCtx=%+v", skippedDone, err, extPost2.contexts)
	}
	if extPost2.contexts[0].Ordinal != 2 || extPost2.contexts[0].StepPosition != 1 || extPost2.contexts[0].MessageID != "<patch-2@example.test>" {
		t.Fatalf("PostApplypatch context after skipped mail 1 = %+v", extPost2.contexts[0])
	}

	// Also verify Continue(AllowEmpty: true) on a fresh repository produces `am: Empty announcement` history message + SignOff:
	resEnv2 := newPatchmailEnv(t, ctx, map[string]string{"app.txt": "line1\nline2\n"})
	stopped2, err := patchmail.Run(ctx, resEnv2.rpTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{emptyFirst},
		Options: seqStopOpts,
	})
	if err != nil || !stopped2.Stopped {
		t.Fatalf("stopped2 = (%+v, %v)", stopped2, err)
	}
	resumedTarget2, _ := resEnv2.rpTarget.WithResume(stopped2.Resume)
	// Continue(AllowEmpty: false, ResolvedTree: nil) on stopped empty mail refuses with ErrEmptyContinuationRefused:
	if _, emptyRefErr := patchmail.Continue(ctx, resumedTarget2, patchmail.AMContinueOptions{AllowEmpty: false}); !errors.Is(emptyRefErr, merge.ErrEmptyContinuationRefused) {
		t.Fatalf("Continue(AllowEmpty: false) = %v, want merge.ErrEmptyContinuationRefused", emptyRefErr)
	}

	// Hook returning ErrProgramRefused passes ErrProgramRefused through without wrapping in HookRefusedError:
	_, progRefErr := patchmail.Continue(ctx, resumedTarget2, patchmail.AMContinueOptions{
		AllowEmpty: true,
		Hooks: merge.AMHooks{
			PreApplypatch: merge.PreApplypatchHookFunc(func(_ context.Context, _ merge.AMHookContext) ([]byte, error) {
				return nil, &merge.ProgramRefusedError{Role: string(merge.HookPreApplypatch), Program: "pre", Reason: "denied"}
			}),
		},
	})
	var unexpectedHookRef *merge.HookRefusedError
	if !errors.Is(progRefErr, merge.ErrProgramRefused) || errors.As(progRefErr, &unexpectedHookRef) {
		t.Fatalf("PreApplypatch ErrProgramRefused = %v (hookRef=%+v)", progRefErr, unexpectedHookRef)
	}

	// Continue with AuthorOverride, IgnoreDate, CommitterDateIsAuthorDate, ReflogAction, and HistoryMode applies to resumed step & reflog:
	overrideClock := fixedClock{now: time.Unix(1_710_000_000, 0).UTC()}
	var preHookAuth object.Identity
	var preRan int
	overrideCommWhen := object.RecordedTime{Seconds: 1_705_000_000, OffsetMinutes: 0}
	contDone, err := patchmail.Continue(ctx, resumedTarget2, patchmail.AMContinueOptions{
		AllowEmpty:                true,
		IgnoreDate:                true,
		CommitterDateIsAuthorDate: true,
		AuthorOverride:            &merge.Actor{Name: "Override Author", Email: "override@example.test"},
		Committer:                 &merge.Actor{Name: "Override Committer", Email: "comm-override@example.test", When: &overrideCommWhen},
		Clock:                     overrideClock,
		ReflogAction:              "am-custom",
		HistoryMode:               reflog.HistoryAlways,
		Message:                   []byte("Overridden title   \n\nBody text  \n"),
		Hooks: merge.AMHooks{
			PreApplypatch: merge.PreApplypatchHookFunc(func(_ context.Context, hctx merge.AMHookContext) ([]byte, error) {
				preRan++
				preHookAuth = hctx.Author
				return nil, nil
			}),
		},
	})
	if err != nil || contDone.Stopped || preRan != 1 || len(contDone.SequenceOutcomes) != 1 {
		t.Fatalf("Continue(AllowEmpty) = (%+v, %v), preRan=%d", contDone, err, preRan)
	}
	if preHookAuth.Email != "override@example.test" || preHookAuth.When.Seconds != 1_710_000_000 {
		t.Fatalf("PreApplypatch hctx.Author = %+v, want Override Author @ 1710000000", preHookAuth)
	}
	if contDone.SequenceOutcomes[0].HistoryMessage != "am-custom: Overridden title" {
		t.Fatalf("SequenceOutcome HistoryMessage = %q, want %q", contDone.SequenceOutcomes[0].HistoryMessage, "am-custom: Overridden title")
	}
	cmObj, _ := resEnv2.objs.Object(ctx, contDone.TipCommitID)
	resumedCm := object.BindReader(cmObj, resEnv2.objs).(object.Commit)
	resumedAuth, _ := resumedCm.Author(ctx)
	resumedComm, _ := resumedCm.Committer(ctx)
	if resumedAuth.Email != "override@example.test" || resumedAuth.When.Seconds != 1_710_000_000 || resumedComm.Email != "comm-override@example.test" || resumedComm.When.Seconds != 1_710_000_000 {
		t.Fatalf("resumed commit Author=%+v Committer=%+v, want overridden @ 1710000000", resumedAuth, resumedComm)
	}
	if lr, ok := reference.UnwrapAs[reflog.Reader](resEnv2.refs); ok {
		entries, _ := lr.History(ctx, mainRef)
		if len(entries) == 0 || entries[0].Committer.Email != "comm-override@example.test" || entries[0].Committer.When.Seconds != 1_710_000_000 {
			t.Fatalf("reflog entries = %+v, want newest committer comm-override@example.test @ 1710000000", entries)
		}
	}
	mc, _ := resumedCm.Message(ctx)
	rc, _ := mc.Open(ctx)
	var msgBuf bytes.Buffer
	_, _ = msgBuf.ReadFrom(rc)
	_ = rc.Close()
	if !strings.Contains(msgBuf.String(), "Signed-off-by: Override Committer <comm-override@example.test>\n") || strings.Contains(msgBuf.String(), "title   \n") {
		t.Fatalf("expected cleaned message + signoff on Continue, got:\n%s", msgBuf.String())
	}

	// OrigHeadBinding + CommitterDateIsAuthorDate with When==nil Committer & nil Clock in worktree-less ModePersisting:
	resEnv3 := newPatchmailEnv(t, ctx, map[string]string{"app.txt": "line1\nline2\n"})
	origHeadOpts := patchmail.DefaultAMOptions()
	origHeadOpts.Mode = merge.ModePersisting
	origHeadOpts.CommitterDateIsAuthorDate = true
	origHeadOpts.Committer = &merge.Actor{Name: "Whenless Committer", Email: "whenless@example.test"}
	origHeadOpts.HistoryMode = reflog.HistoryAlways
	origHeadOpts.BranchBinding = &merge.SequenceRefBinding{Ref: mainRef}
	origHeadOpts.OrigHeadBinding = &merge.SequenceRefBinding{Ref: reference.MustNewName("ORIG_HEAD")}
	origHeadRes, err := patchmail.Run(ctx, resEnv3.rpTarget, patchmail.AMRunRequest{
		Mails:   decodedSeries[:1],
		Options: origHeadOpts,
	})
	if err != nil || origHeadRes.Stopped {
		t.Fatalf("OrigHeadBinding Run = (%+v, %v)", origHeadRes, err)
	}
	origResolved, err := reference.Resolve(ctx, resEnv3.refs, reference.MustNewName("ORIG_HEAD"))
	if err != nil || origResolved.ID != resEnv3.root.ID() {
		t.Fatalf("ORIG_HEAD resolved = (%+v, %v), want %s", origResolved, err, resEnv3.root.ID())
	}
}

func TestAMWorktreeDirtyIndexThreeWayEmptyPolicyShowContinueSkipAbortQuit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	baseContent := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\n"
	srcEnv := newPatchmailEnv(t, ctx, map[string]string{"f.txt": baseContent})
	auth := object.Identity{
		Name:  "Mail Author",
		Email: "mail@example.test",
		When:  object.RecordedTime{Seconds: 1_700_002_000, OffsetMinutes: -300},
	}

	p1Tree := mustPersistTree(t, ctx, srcEnv.objs, map[string]string{
		"f.txt": "l1\nl2\nl3\nl4\nl5\nl6\nl7\npatch-end\n",
	})
	p1Commit := mustPersistCommit(t, ctx, srcEnv.objs, p1Tree, []object.Commit{srcEnv.root}, auth, auth, "Modify end line\n")
	mbox1 := generateSeriesFromCommits(t, ctx, srcEnv.objs, p1Commit)

	wtEnv := newPatchmailEnv(t, ctx, map[string]string{"f.txt": baseContent})
	divTree := mustPersistTree(t, ctx, wtEnv.objs, map[string]string{
		"f.txt": "head-top\nl2\nl3\nl4\nl5\nl6\nl7\nl8\n",
	})
	divCommit := mustPersistCommit(t, ctx, wtEnv.objs, divTree, []object.Commit{wtEnv.root}, auth, auth, "Diverge top\n")
	if _, err := wtEnv.wt.Reset(ctx, worktree.ResetOptions{
		Mode:         worktree.ResetHard,
		TargetCommit: divCommit.ID(),
	}); err != nil {
		t.Fatal(err)
	}

	// Missing author email on worktree Run fails before mutating `.git/rebase-apply/`:
	if _, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{{Ordinal: 1, Subject: "missing from", Patch: []byte("diff --git a/f.txt b/f.txt\n")}},
		Options: patchmail.AMOptions{Mode: merge.ModePersisting, Committer: probeActor()},
	}); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
		t.Fatalf("missing author on worktree Run err = %v, want ErrMalformedPatchMail", err)
	}
	if _, err := wtEnv.state.Lstat(ctx, "rebase-apply"); err == nil {
		t.Fatal("missing author on mail 1 unexpectedly created rebase-apply/")
	}

	// 1. Dirty index is refused with OperationPreconditionError AND writes `rebase-apply/dirtyindex`,
	//    which `Abort` safely cleans up without resetting the user's staged change (`REQ-patch-mail-clean-index`, `REQ-patch-mail-abort`)!
	dirtyBlob := mustPersistBlob(t, ctx, wtEnv.objs, "staged-dirty\n")
	snap, _ := wtEnv.idx.ReadIndex(ctx)
	dirtyIdx := snap.Index.Clone()
	_ = dirtyIdx.Set(index.Entry{Path: "dirty.txt", Mode: object.ModeRegular, ID: dirtyBlob.ID(), Stage: index.StageMerged})
	_, _ = wtEnv.idx.ReplaceIndex(ctx, snap, dirtyIdx)

	mbReq1 := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{Kind: patchmail.SourceStream, Data: mbox1})
	opts := patchmail.DefaultAMOptions()
	opts.Committer = probeActor()
	if _, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq1),
		Options: opts,
	}); !errors.Is(err, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("dirty index Run err = %v, want ErrOperationPreconditionFailed", err)
	}
	if _, err := wtEnv.state.ReadFile(ctx, "rebase-apply/dirtyindex"); err != nil {
		t.Fatalf("expected rebase-apply/dirtyindex written: %v", err)
	}
	if err := patchmail.Abort(ctx, wtEnv.wtTarget, patchmail.AMAbortOptions{}); err != nil {
		t.Fatalf("Abort after dirtyindex failed: %v", err)
	}
	snapAfter, _ := wtEnv.idx.ReadIndex(ctx)
	if len(snapAfter.Index.PathEntries("dirty.txt")) == 0 {
		t.Fatal("Abort on dirtyindex unexpectedly wiped user's staged dirty.txt")
	}

	if _, err := wtEnv.wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: divCommit.ID()}); err != nil {
		t.Fatal(err)
	}

	// 2. Clean 3-way fallback + `AlreadyApplied` + 3-way conflict writing `rebase-apply/patch-merge-index`:
	tallDivTree := mustPersistTree(t, ctx, wtEnv.objs, map[string]string{
		"f.txt": "extra1\nextra2\nextra3\nextra4\nl1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\n",
	})
	tallDivCommit := mustPersistCommit(t, ctx, wtEnv.objs, tallDivTree, []object.Commit{wtEnv.root}, auth, auth, "Insert 4 lines\n")
	if _, err := wtEnv.wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: tallDivCommit.ID()}); err != nil {
		t.Fatal(err)
	}

	opts3 := patchmail.DefaultAMOptions()
	opts3.PatchApply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	opts3.IgnoreDate = true
	opts3.CommitterDateIsAuthorDate = true
	opts3.Clock = fixedClock{now: time.Unix(1_700_099_999, 0).UTC()}
	opts3.Committer = probeActor()

	res3, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq1),
		Options: opts3,
	})
	if err != nil || res3.Stopped || len(res3.CompletedCommits) != 1 {
		t.Fatalf("3-way worktree Run = (%+v, %v)", res3, err)
	}
	appliedObj, _ := wtEnv.objs.Object(ctx, res3.TipCommitID)
	appliedCm := object.BindReader(appliedObj, wtEnv.objs).(object.Commit)
	gotAuth, _ := appliedCm.Author(ctx)
	gotComm, _ := appliedCm.Committer(ctx)
	if gotAuth.When.Seconds != 1_700_099_999 || gotComm.When.Seconds != 1_700_099_999 || gotComm.Email != "probe@example.test" {
		t.Fatalf("IgnoreDate + CommitterDateIsAuthorDate mismatch: auth=%+v, comm=%+v", gotAuth, gotComm)
	}

	resAlready, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq1),
		Options: opts3,
	})
	if err != nil || resAlready.Stopped || len(resAlready.CompletedCommits) != 0 || resAlready.TipCommitID != res3.TipCommitID {
		t.Fatalf("AlreadyApplied 3-way Run = (%+v, %v)", resAlready, err)
	}

	// Conflicting 3-way stop writes `rebase-apply/patch-merge-index`:
	confDivTree := mustPersistTree(t, ctx, wtEnv.objs, map[string]string{
		"f.txt": "l1\nl2\nl3\nl4\nl5\nl6\nl7\nhead-conflicting-end\n",
	})
	confDivCommit := mustPersistCommit(t, ctx, wtEnv.objs, confDivTree, []object.Commit{wtEnv.root}, auth, auth, "Conflict end\n")
	if _, err := wtEnv.wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: confDivCommit.ID()}); err != nil {
		t.Fatal(err)
	}
	confRes, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq1),
		Options: opts3,
	})
	if err != nil || !confRes.Stopped || confRes.StopReason != merge.StopConflict {
		t.Fatalf("expected 3-way conflict stop, got (%+v, %v)", confRes, err)
	}
	pmIdxBytes, err := wtEnv.state.ReadFile(ctx, "rebase-apply/patch-merge-index")
	if err != nil || len(pmIdxBytes) == 0 {
		t.Fatalf("expected non-empty rebase-apply/patch-merge-index on 3-way conflict stop, err=%v", err)
	}
	if err := patchmail.Abort(ctx, wtEnv.wtTarget, patchmail.AMAbortOptions{}); err != nil {
		t.Fatal(err)
	}

	// 3. Multi-mail worktree stop on mail 1 -> Continue & Skip decode mail 2 via ParseMailInfo
	//    preserving `keep=b`, RFC 2047 From, MIME base64 body, scissors, and Message-ID, plus StoppedOrdinal/PendingMail on subsequent stops!
	if _, err := wtEnv.wt.Reset(ctx, worktree.ResetOptions{Mode: worktree.ResetHard, TargetCommit: wtEnv.root.ID()}); err != nil {
		t.Fatal(err)
	}
	diffSection := string(mbox1[strings.Index(string(mbox1), "diff --git "):])
	b64Chunk := base64.StdEncoding.EncodeToString([]byte(
		"ignored intro\n--- >8 ---\nFrom: =?ISO-8859-1?Q?Ren=E9?= <rene@example.test>\n\nMIME body line\n---\n" + diffSection,
	))
	multiMbox := "From 1111111111111111111111111111111111111111 Mon Sep 17 00:00:00 2001\n" +
		"From: Alice <a@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:13:20 +0000\n" +
		"Subject: [sub1] [PATCH] Empty stop 1\n\n" +
		"No diff 1\n\n" +
		"From 2222222222222222222222222222222222222222 Mon Sep 17 00:00:00 2001\n" +
		"From: Alice <a@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:14:20 +0000\n" +
		"Subject: [sub2] [PATCH] Empty stop 2\n\n" +
		"No diff 2\n\n" +
		"From 3333333333333333333333333333333333333333 Mon Sep 17 00:00:00 2001\n" +
		"From: Outer <outer@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:15:20 +0000\n" +
		"Subject: [subsys] [PATCH] Third MIME patch\n" +
		"Message-ID: <third-msg@example.test>\n" +
		"MIME-Version: 1.0\n" +
		"Content-Type: text/plain; charset=UTF-8\n" +
		"Content-Transfer-Encoding: base64\n\n" +
		b64Chunk + "\n"

	multiReadReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Kind: patchmail.SourceStream,
		Data: []byte(multiMbox),
	})
	multiReadReq.MailInfo.SubjectCleanup = patchmail.SubjectCleanupKeepNonPatch
	multiReadReq.MailInfo.Scissors = true

	multiOpts := patchmail.DefaultAMOptions()
	multiOpts.Committer = probeActor()
	multiOpts.IncludeMessageID = true

	stopRes, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(multiReadReq),
		Options: multiOpts,
	})
	if err != nil || !stopRes.Stopped || stopRes.StoppedOrdinal != 1 {
		t.Fatalf("empty mail 1 stop = (%+v, %v)", stopRes, err)
	}

	rawPending, err := patchmail.ShowPending(ctx, wtEnv.wtTarget, patchmail.DefaultShowPendingOptions())
	if err != nil || !bytes.Contains(rawPending, []byte("Empty stop 1")) {
		t.Fatalf("ShowPending(raw) = (%q, %v)", rawPending, err)
	}
	diffPending, err := patchmail.ShowPending(ctx, wtEnv.wtTarget, patchmail.ShowPendingOptions{Format: patchmail.ShowDiff})
	if err != nil || len(diffPending) != 0 {
		t.Fatalf("ShowPending(diff) = (%q, %v)", diffPending, err)
	}

	// Continue mail 1 with AllowEmpty -> stops at mail 2 with StoppedOrdinal == 2 and non-nil PendingMail!
	contRes, err := patchmail.Continue(ctx, wtEnv.wtTarget, patchmail.AMContinueOptions{
		AllowEmpty: true,
		Committer:  probeActor(),
	})
	if err != nil || !contRes.Stopped || contRes.StoppedOrdinal != 2 || contRes.PendingMail == nil || contRes.PendingMail.Subject != "[sub2] Empty stop 2" {
		t.Fatalf("Continue mail 1 -> stop at mail 2 = (%+v, %v), pending=%+v", contRes, err, contRes.PendingMail)
	}

	// Skip mail 2 -> decodes & applies mail 3 through ParseMailInfo with persisted keep=b, scissors, base64, in-body RFC2047 From, and Message-ID!
	skipRes, err := patchmail.Skip(ctx, wtEnv.wtTarget, patchmail.AMSkipOptions{
		Committer: probeActor(),
	})
	if err != nil || skipRes.Stopped {
		t.Fatalf("Skip mail 2 -> apply mail 3 = (%+v, %v)", skipRes, err)
	}
	cm3Obj, _ := wtEnv.objs.Object(ctx, skipRes.TipCommitID)
	cm3 := object.BindReader(cm3Obj, wtEnv.objs).(object.Commit)
	cm3Auth, _ := cm3.Author(ctx)
	if cm3Auth.Name != "René" || cm3Auth.Email != "rene@example.test" {
		t.Fatalf("mail 3 decoded author = %+v, want René <rene@example.test>", cm3Auth)
	}
	cm3MsgContent, _ := cm3.Message(ctx)
	cm3RC, _ := cm3MsgContent.Open(ctx)
	var cm3Msg bytes.Buffer
	_, _ = cm3Msg.ReadFrom(cm3RC)
	_ = cm3RC.Close()
	if !strings.HasPrefix(cm3Msg.String(), "[subsys] Third MIME patch\n\nMIME body line\nMessage-ID: <third-msg@example.test>\n") {
		t.Fatalf("mail 3 commit message mismatch:\n%s", cm3Msg.String())
	}

	// ShowPending when no session is active -> ErrOperationPreconditionFailed:
	if _, err := patchmail.ShowPending(ctx, wtEnv.wtTarget, patchmail.DefaultShowPendingOptions()); !errors.Is(err, worktree.ErrOperationPreconditionFailed) {
		t.Fatalf("ShowPending without active am err = %v", err)
	}

	// Start another stopped mail and `Quit` (removes `rebase-apply` without changing HEAD):
	headBeforeQuit := skipRes.TipCommitID
	_, _ = patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mails: []patchmail.PatchMail{{
			Ordinal:     1,
			AuthorName:  "Alice",
			AuthorEmail: "a@example.test",
			Author:      auth,
			Subject:     "Quit target",
		}},
		Options: multiOpts,
	})
	if err := patchmail.Quit(ctx, wtEnv.wtTarget, patchmail.AMQuitOptions{Committer: probeActor()}); err != nil {
		t.Fatalf("Quit failed: %v", err)
	}
	headAfterQuit, _ := reference.Resolve(ctx, wtEnv.refs, reference.MustNewName("HEAD"))
	if headAfterQuit.ID != headBeforeQuit {
		t.Fatalf("Quit altered HEAD: %s -> %s", headBeforeQuit, headAfterQuit.ID)
	}

	// Mailbox with Scissors: false writes rebase-apply/scissors == "f\n", and Skip with AuthorOverride applies to authorless mail 2:
	noScisMbox := []byte(
		"From mbox1 Mon Sep 17 00:00:00 2001\n" +
			"From: One <one@example.test>\n" +
			"Subject: [PATCH 1/2] Stop 1\n\n" +
			"Empty\n" +
			"From mbox2 Mon Sep 17 00:00:00 2001\n" +
			"Subject: [PATCH 2/2] Authorless 2\n\n" +
			"diff --git a/no-scis.txt b/no-scis.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/no-scis.txt\n" +
			"@@ -0,0 +1 @@\n" +
			"+ok\n",
	)
	noScisMBReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "no-scis.mbox",
		Kind: patchmail.SourceStream,
		Data: noScisMbox,
	})
	noScisMBReq.MailInfo.Scissors = false
	noScisStop, err := patchmail.Run(ctx, wtEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(noScisMBReq),
		Options: multiOpts,
	})
	if err != nil || !noScisStop.Stopped {
		t.Fatalf("no-scissors stop = (%+v, %v)", noScisStop, err)
	}
	scisFile, err := wtEnv.state.ReadFile(ctx, "rebase-apply/scissors")
	if err != nil || string(scisFile) != "f\n" {
		t.Fatalf("rebase-apply/scissors = (%q, %v), want \"f\\n\"", scisFile, err)
	}
	skipAuthorlessRes, err := patchmail.Skip(ctx, wtEnv.wtTarget, patchmail.AMSkipOptions{
		AuthorOverride: &merge.Actor{Name: "Skip Override", Email: "skip-override@example.test"},
		Committer:      probeActor(),
	})
	if err != nil || skipAuthorlessRes.Stopped {
		t.Fatalf("Skip with AuthorOverride on authorless mail 2 = (%+v, %v)", skipAuthorlessRes, err)
	}
	skipCmObj, _ := wtEnv.objs.Object(ctx, skipAuthorlessRes.TipCommitID)
	skipAuth, _ := object.BindReader(skipCmObj, wtEnv.objs).(object.Commit).Author(ctx)
	if skipAuth.Email != "skip-override@example.test" {
		t.Fatalf("skipped-to-mail2 author = %+v, want skip-override@example.test", skipAuth)
	}
}

type amPureObjectReader struct {
	r object.Reader
}

func (p amPureObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.r.Object(ctx, id)
}

type amReaderPersister struct {
	r object.Reader
	p object.Persister
}

func (rp amReaderPersister) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return rp.r.Object(ctx, id)
}

func (rp amReaderPersister) Persist(ctx context.Context, objs ...object.Object) error {
	return rp.p.Persist(ctx, objs...)
}

type amPureRefReader struct {
	r reference.Reader
}

func (p amPureRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return p.r.Lookup(ctx, name)
}

func TestForStoresNarrowCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := patchmail.ForStores(nil, nil, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil, ...) err = %v, want ErrCapabilityUnavailable", err)
	}

	srcEnv := newPatchmailEnv(t, ctx, map[string]string{"a.txt": "v1\n"})
	if _, err := patchmail.ForStores(srcEnv.objs, srcEnv.refs, object.Format(99)); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("ForStores(invalid format) err = %v, want ErrInvalidMailOptions", err)
	}
	if _, err := patchmail.ForStores(srcEnv.objs, srcEnv.refs, object.SHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(format mismatch) err = %v, want ErrFormatMismatch", err)
	}

	auth := object.Identity{
		Name:  "Author",
		Email: "author@example.test",
		When:  object.RecordedTime{Seconds: 1_700_010_000, OffsetMinutes: 0},
	}
	tNext := mustPersistTree(t, ctx, srcEnv.objs, map[string]string{"a.txt": "v2\n"})
	cNext := mustPersistCommit(t, ctx, srcEnv.objs, tNext, []object.Commit{srcEnv.root}, auth, auth, "Update a.txt\n")
	mboxBytes := generateSeriesFromCommits(t, ctx, srcEnv.objs, cNext)
	mbReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "series.mbox",
		Kind: patchmail.SourceStream,
		Data: mboxBytes,
	})

	dstEnv := newPatchmailEnv(t, ctx, map[string]string{"a.txt": "v1\n"})
	mainRef := reference.MustNewName("refs/heads/main")

	// 1. ModeComputational over pure (object.Reader, reference.Reader) resolves BranchBinding tip without Persister or reference.Store!
	roTarget, err := patchmail.ForStores(amPureObjectReader{r: dstEnv.objs}, amPureRefReader{r: dstEnv.refs}, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(read-only): %v", err)
	}
	if !roTarget.Valid() || roTarget.Format() != object.SHA1 || roTarget.Objects() == nil || roTarget.References() == nil {
		t.Fatalf("unexpected roTarget accessors: Valid=%v Format=%v", roTarget.Valid(), roTarget.Format())
	}
	compOpts := patchmail.DefaultAMOptions()
	compOpts.Mode = merge.ModeComputational
	compOpts.Committer = probeActor()
	compOpts.BranchBinding = &merge.SequenceRefBinding{Ref: mainRef}

	compRes, err := patchmail.Run(ctx, roTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq),
		Options: compOpts,
	})
	if err != nil || compRes.Stopped || len(compRes.CreatedCommits) != 1 {
		t.Fatalf("ModeComputational over ForStores(read-only) = (%+v, %v)", compRes, err)
	}

	// 2. ModePersisting on read-only target fails with ErrCapabilityUnavailable.
	persOpts := patchmail.DefaultAMOptions()
	persOpts.Mode = merge.ModePersisting
	persOpts.Committer = probeActor()
	persOpts.BranchBinding = &merge.SequenceRefBinding{Ref: mainRef}
	if _, err := patchmail.Run(ctx, roTarget, patchmail.AMRunRequest{Mailbox: opt.Of(mbReq), Options: persOpts}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ModePersisting on pure object.Reader err = %v, want ErrCapabilityUnavailable", err)
	}

	roRefsTarget, err := patchmail.ForStores(amReaderPersister{r: dstEnv.objs, p: dstEnv.objs}, amPureRefReader{r: dstEnv.refs}, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := patchmail.Run(ctx, roRefsTarget, patchmail.AMRunRequest{Mailbox: opt.Of(mbReq), Options: persOpts}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ModePersisting on pure reference.Reader err = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. ModePersisting over narrow {object.Reader, object.Persister} + reference.Store stops on empty mail,
	//    and Abort without worktree succeeds over (pureObjectReader, reference.Store) WITHOUT object.Persister!
	emptyMail := patchmail.PatchMail{
		Ordinal:     1,
		AuthorName:  "Author",
		AuthorEmail: "author@example.test",
		Author:      auth,
		Subject:     "Empty patch",
		Body:        []byte("body\n"),
	}
	narrowMutTarget, err := patchmail.ForStores(amReaderPersister{r: dstEnv.objs, p: dstEnv.objs}, dstEnv.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	stopRes, err := patchmail.Run(ctx, narrowMutTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{emptyMail},
		Options: persOpts,
	})
	if err != nil || !stopRes.Stopped || stopRes.Resume == nil {
		t.Fatalf("expected stopped Resume, got (%+v, %v)", stopRes, err)
	}

	// Abort with read-only refs fails with ErrCapabilityUnavailable:
	roAbortTarget, err := roTarget.WithResume(stopRes.Resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchmail.Abort(ctx, roAbortTarget, patchmail.AMAbortOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Abort on pureRefReader err = %v, want ErrCapabilityUnavailable", err)
	}

	// Abort with (pureObjectReader, reference.Store) succeeds without object.Persister:
	refStoreOnlyTarget, err := patchmail.ForStores(amPureObjectReader{r: dstEnv.objs}, dstEnv.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	resumedForAbort, err := refStoreOnlyTarget.WithResume(stopRes.Resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchmail.Abort(ctx, resumedForAbort, patchmail.DefaultAMAbortOptions()); !errors.Is(err, nil) {
		t.Fatalf("Abort without object.Persister failed: %v", err)
	}

	// 4. RerereAutoUpdateMode, Merge *merge.TreeOptions overrides, DefaultAM*Options, and Target.HeadRef() / WithHeadRef()!
	if patchmail.RerereAutoUpdateDefault.String() != "default" ||
		patchmail.RerereAutoUpdateDisabled.String() != "disabled" ||
		patchmail.RerereAutoUpdateEnabled.String() != "enabled" ||
		patchmail.RerereAutoUpdateMode(99).Valid() ||
		patchmail.RerereAutoUpdateMode(99).String() == "" {
		t.Fatalf("unexpected RerereAutoUpdateMode metadata")
	}
	badRerereRun := patchmail.DefaultAMOptions()
	badRerereRun.RerereAutoUpdate = patchmail.RerereAutoUpdateMode(99)
	if _, err := patchmail.Run(ctx, roTarget, patchmail.AMRunRequest{Mailbox: opt.Of(mbReq), Options: badRerereRun}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("invalid RerereAutoUpdate on Run = %v, want ErrInvalidMailOptions", err)
	}
	badCont := patchmail.DefaultAMContinueOptions()
	badCont.RerereAutoUpdate = patchmail.RerereAutoUpdateMode(99)
	if _, err := patchmail.Continue(ctx, resumedForAbort, badCont); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("invalid RerereAutoUpdate on Continue = %v, want ErrInvalidMailOptions", err)
	}
	badSkip := patchmail.DefaultAMSkipOptions()
	badSkip.RerereAutoUpdate = patchmail.RerereAutoUpdateMode(99)
	if _, err := patchmail.Skip(ctx, resumedForAbort, badSkip); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("invalid RerereAutoUpdate on Skip = %v, want ErrInvalidMailOptions", err)
	}
	_ = patchmail.DefaultAMQuitOptions()

	customMerge := merge.DefaultAMTreeOptions()
	contMergeEnv := newPatchmailEnv(t, ctx, map[string]string{"a.txt": "v1\n"})
	stopForMerge, err := patchmail.Run(ctx, contMergeEnv.rpTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{emptyMail},
		Options: persOpts,
	})
	if err != nil || !stopForMerge.Stopped {
		t.Fatalf("stopForMerge = (%+v, %v)", stopForMerge, err)
	}
	resumedForMerge, err := contMergeEnv.rpTarget.WithResume(stopForMerge.Resume)
	if err != nil {
		t.Fatal(err)
	}
	contOpts := patchmail.DefaultAMContinueOptions()
	contOpts.AllowEmpty = true
	contOpts.Merge = opt.Of(customMerge)
	contOpts.RerereAutoUpdate = patchmail.RerereAutoUpdateEnabled
	if _, err := patchmail.Continue(ctx, resumedForMerge, contOpts); err != nil {
		t.Fatalf("Continue with Merge pointer & RerereAutoUpdateEnabled: %v", err)
	}

	altHead := reference.MustNewName("HEAD_ALT")
	if roTarget.HeadRef() != reference.MustNewName("HEAD") {
		t.Fatalf("default roTarget.HeadRef() = %s, want HEAD", roTarget.HeadRef())
	}
	if roTarget.WithHeadRef(altHead).HeadRef() != altHead {
		t.Fatalf("WithHeadRef(HEAD_ALT) = %s, want HEAD_ALT", roTarget.WithHeadRef(altHead).HeadRef())
	}
	if _, err := patchmail.ShowPending(ctx, roTarget.WithHeadRef(reference.RawName("bad\nref")), patchmail.DefaultShowPendingOptions()); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("invalid HeadRef on ShowPending = %v, want ErrInvalidMailOptions", err)
	}
	if _, err := patchmail.ShowPending(ctx, dstEnv.wtTarget.WithHeadRef(altHead), patchmail.DefaultShowPendingOptions()); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("overriding HeadRef on worktree Target = %v, want ErrInvalidMailOptions", err)
	}
	customHeadWT, err := worktree.OpenWithOptions(dstEnv.objs, dstEnv.refs, dstEnv.ws, dstEnv.idx, worktree.Options{
		HeadRef: altHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	customHeadTarget, err := patchmail.ForWorktree(customHeadWT)
	if err != nil || customHeadTarget.HeadRef() != altHead {
		t.Fatalf("ForWorktree(custom HeadRef) = (%q, %v), want %q", customHeadTarget.HeadRef(), err, altHead)
	}
	// Resetting WithHeadRef(zero) -> "HEAD" on a custom-HeadRef worktree must ALSO fail as ErrInvalidMailOptions!
	if _, err := patchmail.ShowPending(ctx, customHeadTarget.WithHeadRef(reference.Name{}), patchmail.DefaultShowPendingOptions()); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("WithHeadRef(zero) on custom-HeadRef worktree Target = %v, want ErrInvalidMailOptions", err)
	}

	// Custom ScissorsMatcher symmetry across AMOptions, AMContinueOptions, and AMSkipOptions
	// (including worktree stop -> Skip decoding queued mail 2 with the custom matcher and typed-nil rejection):
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var nilScMatcher pattern.Func
	badScRun := patchmail.DefaultAMOptions()
	badScRun.ScissorsMatcher = nilScMatcher
	if _, err := patchmail.Run(canceledCtx, dstEnv.wtTarget, patchmail.AMRunRequest{
		Mails:   []patchmail.PatchMail{emptyMail},
		Options: badScRun,
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("Run typed-nil ScissorsMatcher err = %v, want ErrInvalidMailOptions", err)
	}
	badScCont := patchmail.DefaultAMContinueOptions()
	badScCont.ScissorsMatcher = nilScMatcher
	if _, err := patchmail.Continue(canceledCtx, dstEnv.wtTarget, badScCont); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("Continue typed-nil ScissorsMatcher err = %v, want ErrInvalidMailOptions", err)
	}
	badScSkip := patchmail.DefaultAMSkipOptions()
	badScSkip.ScissorsMatcher = nilScMatcher
	if _, err := patchmail.Skip(canceledCtx, dstEnv.wtTarget, badScSkip); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("Skip typed-nil ScissorsMatcher err = %v, want ErrInvalidMailOptions", err)
	}

	scEnv := newPatchmailEnv(t, ctx, map[string]string{"f.txt": "base\n"})
	scMbox := "From 1111111111111111111111111111111111111111 Mon Sep 17 00:00:00 2001\n" +
		"From: Alice <a@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:13:20 +0000\n" +
		"Subject: [PATCH 1/2] Empty stop 1\n\n" +
		"No diff 1\n\n" +
		"From 2222222222222222222222222222222222222222 Mon Sep 17 00:00:00 2001\n" +
		"From: Outer <outer@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:14:20 +0000\n" +
		"Subject: [PATCH 2/2] Second with custom scissors\n\n" +
		"discarded intro\n" +
		"=== AM CUT ===\n" +
		"From: Cut Author <cut@example.test>\n\n" +
		"kept body\n" +
		"---\n" +
		"diff --git a/f.txt b/f.txt\n" +
		"--- a/f.txt\n" +
		"+++ b/f.txt\n" +
		"@@ -1 +1 @@\n" +
		"-base\n" +
		"+patched\n"
	customMatcher := pattern.Func(func(line string) bool { return line == "=== AM CUT ===" })
	scMBReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "sc.mbox",
		Kind: patchmail.SourceStream,
		Data: []byte(scMbox),
	})
	scMBReq.MailInfo.Scissors = true
	scMBReq.MailInfo.ScissorsMatcher = customMatcher
	scRunOpts := patchmail.DefaultAMOptions()
	scRunOpts.Committer = probeActor()
	scStop, err := patchmail.Run(ctx, scEnv.wtTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(scMBReq),
		Options: scRunOpts,
	})
	if err != nil || !scStop.Stopped || scStop.StoppedOrdinal != 1 {
		t.Fatalf("custom scissors Run stop = (%+v, %v)", scStop, err)
	}
	scSkipRes, err := patchmail.Skip(ctx, scEnv.wtTarget, patchmail.AMSkipOptions{
		Committer:       probeActor(),
		ScissorsMatcher: customMatcher,
	})
	if err != nil || scSkipRes.Stopped {
		t.Fatalf("custom scissors Skip = (%+v, %v)", scSkipRes, err)
	}
	scObj, err := scEnv.objs.Object(ctx, scSkipRes.TipCommitID)
	if err != nil {
		t.Fatal(err)
	}
	scCommit := object.BindReader(scObj, scEnv.objs).(object.Commit)
	scAuth, err := scCommit.Author(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scMsgContent, err := scCommit.Message(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scMsgRC, err := scMsgContent.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var scMsgBuf bytes.Buffer
	_, _ = scMsgBuf.ReadFrom(scMsgRC)
	_ = scMsgRC.Close()
	scMsg := scMsgBuf.String()
	if scAuth.Email != "cut@example.test" || strings.Contains(scMsg, "discarded intro") || !strings.Contains(scMsg, "kept body") {
		t.Fatalf("Skip did not preserve custom ScissorsMatcher: author=%+v msg=%q", scAuth, scMsg)
	}
}
