package merge_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
)

type externalHookStub struct {
	prog string
	fail error
}

func (h externalHookStub) ProgramName() string { return h.prog }

func (h externalHookStub) RunPreCommit(_ context.Context, _ merge.HookContext) ([]byte, error) {
	return []byte("pre-out"), h.fail
}

func (h externalHookStub) RunPostCommit(_ context.Context, _ merge.HookContext, _ object.ID) ([]byte, error) {
	return []byte("post-out"), h.fail
}

func TestPrepareCommitHooksAmendUTF8AndDualSign(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-inputs",
		"REQ-merge-commit-resolved",
		"REQ-merge-commit-identity",
		"REQ-merge-commit-time",
		"REQ-merge-commit-prepare-result",
		"REQ-merge-commit-prepare-inputs",
		"REQ-merge-commit-resolved-conflicts",
		"REQ-merge-commit-prepare-stage",
		"REQ-merge-commit-build",
		"REQ-merge-commit-encoding",
		"REQ-merge-commit-like-utf8",
		"REQ-merge-commit-encoding-notice",
		"REQ-merge-commit-sign",
		"REQ-merge-commit-empty",
		"REQ-merge-commit-empty-default",
		"REQ-merge-commit-hook-inputs",
		"REQ-merge-commit-hook-order",
		"REQ-merge-commit-message-source",
		"REQ-merge-commit-hook-refusal",
		"REQ-merge-commit-no-verify",
		"REQ-merge-commit-programs",
		"REQ-merge-commit-own-hooks",
		"REQ-merge-commit-hook-containment",
		"REQ-merge-commit-prepare-guarantee",
		"REQ-merge-commit-prepare-precedence",
		"REQ-merge-commit-outcomes",
		"REQ-merge-commit-live",
		"REQ-merge-commit-finite",
		"REQ-merge-commit-cancel",
		"REQ-merge-commit-release",
	)

	ctx := context.Background()
	s := newMemObjStore(object.SHA1)
	emptyTree := mustTreeFromFiles(ctx, s, nil)
	nonEmptyTree := mustTreeFromFiles(ctx, s, map[string]fileSpec{"a.txt": regFile("hello\n")})

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Precedence: invalid option beats cancelled context; cancelled context beats reads/callbacks!
	badReq := merge.DefaultPrepareCommitRequest()
	badReq.Tree = nil
	if _, err := merge.PrepareCommit(cancelledCtx, s, badReq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("nil Tree on cancelled ctx = %v, want ErrInvalidCommitOptions", err)
	}
	validReq := merge.DefaultPrepareCommitRequest()
	validReq.Tree = nonEmptyTree
	validReq.Author = merge.ActorFromIdentity(testIdent("Alice", "alice@example.com", 1000))
	validReq.Committer = merge.ActorFromIdentity(testIdent("Alice", "alice@example.com", 1000))
	validReq.Message = []byte("initial commit\n")
	if _, err := merge.PrepareCommit(cancelledCtx, s, validReq); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid PrepareCommit on cancelled ctx = %v, want context.Canceled", err)
	}

	// 2. Missing identity -> ErrNoIdentity; empty root commit -> ErrEmptyCommitRefused by default;
	// VT (\v) message is non-empty and accepted!
	noIdentReq := merge.DefaultPrepareCommitRequest()
	noIdentReq.Tree = nonEmptyTree
	noIdentReq.Message = []byte("msg\n")
	if _, err := merge.PrepareCommit(ctx, s, noIdentReq); !errors.Is(err, merge.ErrNoIdentity) {
		t.Fatalf("missing identity = %v, want ErrNoIdentity", err)
	}

	emptyRootReq := validReq
	emptyRootReq.Tree = emptyTree
	if _, err := merge.PrepareCommit(ctx, s, emptyRootReq); !errors.Is(err, merge.ErrEmptyCommitRefused) {
		t.Fatalf("empty root commit = %v, want ErrEmptyCommitRefused", err)
	}
	emptyRootReq.AllowEmpty = true
	if prepEmpty, err := merge.PrepareCommit(ctx, s, emptyRootReq); err != nil || prepEmpty.ID().IsAbsent() {
		t.Fatalf("AllowEmpty root commit = (%+v, %v)", prepEmpty, err)
	}

	vtReq := validReq
	vtReq.Message = []byte("\v\n")
	if prepVT, err := merge.PrepareCommit(ctx, s, vtReq); err != nil || string(prepVT.FinalMessage) != "\v\n" {
		t.Fatalf("VT message PrepareCommit = (%+v, %v), want accepted \\v\\n", prepVT, err)
	}

	// 3. Hook ordering (`pre-commit` -> preliminary whitespace cleanup + signoff -> `prepare-commit-msg` -> `commit-msg` -> final cleanup),
	// non-duplication of trailing-space/CRLF signoff via preliminary cleanup, pure Go hooks run WITHOUT ProgramPermissionChecker,
	// and NoVerify skips pre-commit & commit-msg while STILL running prepare-commit-msg!
	var order []string
	hookReq := validReq
	hookReq.Message = []byte("  \nTitle\r\n\r\nSigned-off-by: Alice <alice@example.com>   \r\n")
	hookReq.Signoff = true
	hookReq.Hooks = merge.CommitHooks{
		PreCommit: merge.PreCommitHookFunc(func(_ context.Context, _ merge.HookContext) ([]byte, error) {
			order = append(order, "pre-commit")
			return []byte("pre-ok"), nil
		}),
		PrepareCommitMsg: merge.PrepareCommitMsgHookFunc(func(_ context.Context, _ merge.HookContext, msg []byte) ([]byte, []byte, error) {
			order = append(order, "prepare-commit-msg")
			if string(msg) != "Title\n\nSigned-off-by: Alice <alice@example.com>\n" {
				t.Errorf("prepare-commit-msg saw uncleaned/duplicated signoff message: %q", msg)
			}
			return append(msg, []byte("# hook comment\n")...), []byte("prep-ok"), nil
		}),
		CommitMsg: merge.CommitMsgHookFunc(func(_ context.Context, _ merge.HookContext, msg []byte) ([]byte, []byte, error) {
			order = append(order, "commit-msg")
			return msg, []byte("msg-ok"), nil
		}),
	}
	hookReq.CleanupMode = merge.CleanupStrip
	prepHooked, err := merge.PrepareCommit(ctx, s, hookReq)
	if err != nil {
		t.Fatalf("PrepareCommit(hooks): %v", err)
	}
	if strings.Join(order, ",") != "pre-commit,prepare-commit-msg,commit-msg" {
		t.Fatalf("hook order = %v", order)
	}
	if string(prepHooked.FinalMessage) != "Title\n\nSigned-off-by: Alice <alice@example.com>\n" {
		t.Fatalf("final message = %q", prepHooked.FinalMessage)
	}
	if s.writes() != 0 {
		t.Fatalf("PrepareCommit mutated object store (%d writes)", s.writes())
	}

	order = nil
	noVerifyReq := hookReq
	noVerifyReq.NoVerify = true
	prepNV, err := merge.PrepareCommit(ctx, s, noVerifyReq)
	if err != nil || strings.Join(order, ",") != "prepare-commit-msg" {
		t.Fatalf("NoVerify hook order = %v (err=%v, reports=%+v)", order, err, prepNV.HookReports)
	}

	// 4. ExternalProgramHook refused when ProgramPermissionChecker is nil!
	extReq := validReq
	extReq.Hooks.PreCommit = externalHookStub{prog: ".git/hooks/pre-commit"}
	if _, err := merge.PrepareCommit(ctx, s, extReq); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("external hook without permission checker = %v, want ErrProgramRefused", err)
	}

	// 5. UTF-8 repair notice + Dual-format signing via PrepareAndPersistCommit over translate.TranslatingStore!
	trStore, err := translate.OpenTranslatingStore(ctx, s, translate.OpenOptions{Location: "mem:compat"})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}
	if err := trStore.TranslateObjects(ctx, nonEmptyTree); err != nil {
		t.Fatalf("TranslateObjects(nonEmptyTree): %v", err)
	}
	utfReq := validReq
	utfReq.Message = []byte{'s', 'u', 'b', 'j', ' ', 0xe9, '\n'}
	utfReq.RepairUTF8 = true
	utfReq.Signer = signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		return []byte("-----BEGIN PGP SIGNATURE-----\nlen=" + string(rune('0'+len(payload)%10)) + "\n-----END PGP SIGNATURE-----\n"), nil
	})
	utfReq.SignatureFormats = []signature.Format{signature.OpenPGP}

	staged, err := merge.PrepareAndPersistCommit(ctx, trStore, trStore, utfReq)
	if err != nil {
		t.Fatalf("PrepareAndPersistCommit(UTF8 + dual-sign): %v", err)
	}
	if staged.Prepared.EncodingRepair == nil || !staged.Prepared.Signed || !staged.Prepared.DualSignedCompat.IsSet() || len(staged.TranslationPairs) == 0 {
		t.Fatalf("expected EncodingRepair + DualSignedCompat + TranslationPairs, got %+v", staged)
	}

	// Dual-format signing and TranslationPairs remain active when TranslatingStore is wrapped in WrapValidator or Repository(Validator!=nil)!
	allowAll := object.ValidatorFunc(func(context.Context, object.Object) error { return nil })
	wrappedTrStore := object.WrapValidator(trStore, allowAll)
	utfReq2 := utfReq
	utfReq2.Message = []byte("dual-sign through validator wrapper\n")
	stagedWrapped, err := merge.PrepareAndPersistCommit(ctx, wrappedTrStore, wrappedTrStore, utfReq2)
	if err != nil {
		t.Fatalf("PrepareAndPersistCommit(WrapValidator(trStore)): %v", err)
	}
	if !stagedWrapped.Prepared.Signed || !stagedWrapped.Prepared.DualSignedCompat.IsSet() || len(stagedWrapped.TranslationPairs) == 0 {
		t.Fatalf("expected DualSignedCompat + TranslationPairs through WrapValidator, got %+v", stagedWrapped)
	}
}

func TestCreateCommitAmendCheckedOutProtectionAndHistoryPolicy(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-result",
		"REQ-merge-commit-post-hook",
		"REQ-merge-commit-post-permission",
		"REQ-merge-commit-publish",
		"REQ-merge-commit-first",
		"REQ-merge-commit-expectation",
		"REQ-merge-commit-protect",
		"REQ-merge-commit-amend",
		"REQ-merge-commit-amend-fields",
		"REQ-merge-commit-reset-author",
		"REQ-merge-commit-rewrite-hook",
		"REQ-merge-commit-orig-head",
		"REQ-merge-commit-no-maintenance",
		"REQ-merge-commit-history-policy",
		"REQ-merge-commit-guarantee",
		"REQ-merge-commit-error-data",
		"REQ-merge-commit-precedence",
		"REQ-merge-commit-live",
		"REQ-merge-commit-finite",
		"REQ-merge-commit-cancel",
		"REQ-merge-commit-release",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs, refBrick, logBack := newMemRefStore(object.SHA1)

	t1 := mustTreeFromFiles(ctx, objs, map[string]fileSpec{"a.txt": regFile("v1\n")})
	t2 := mustTreeFromFiles(ctx, objs, map[string]fileSpec{"a.txt": regFile("v2\n")})

	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")
	origHeadRef := reference.MustNewName("ORIG_HEAD")
	sentinelOrigHeadID := sampleID(object.SHA1, 0xaa)
	refBrick.setSymbolic("HEAD", "refs/heads/main")
	refBrick.setDirect("ORIG_HEAD", sentinelOrigHeadID)

	// 1. Pre-persistence post-commit external program permission refusal leaves object store untouched!
	denyReq := merge.DefaultCreateCommitRequest()
	denyReq.Ref = headRef
	denyReq.Expectation = merge.Expect(reference.ExpectNoRef())
	denyReq.HistoryMode = reflog.HistoryAlways
	denyReq.Prepare.Tree = t1
	denyReq.Prepare.Author = merge.ActorFromIdentity(testIdent("Alice", "alice@example.com", 1000))
	denyReq.Prepare.Committer = merge.ActorFromIdentity(testIdent("Alice", "alice@example.com", 1000))
	denyReq.Prepare.ExtraHeaders = []object.Header{{Name: "x-custom", Value: "kept"}}
	denyReq.Prepare.Signer = signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("-----BEGIN SSH SIGNATURE-----\noldsig\n-----END SSH SIGNATURE-----\n"), nil
	})
	denyReq.Prepare.Message = []byte("first\n")
	denyReq.Prepare.Hooks.PostCommit = externalHookStub{prog: ".git/hooks/post-commit"}

	_, err := merge.CreateCommit(ctx, objs, objs, refs, denyReq)
	var opErr *merge.CommitOperationError
	if !errors.Is(err, merge.ErrProgramRefused) || !errors.As(err, &opErr) || opErr.Persistence != merge.PersistenceNotReached || objs.writes() != 0 {
		t.Fatalf("post-hook permission denial = (%v, writes=%d), want PersistenceNotReached & 0 writes", err, objs.writes())
	}

	// 2. Pure reference.Updater (without reflog.Attach) succeeds cleanly under DefaultCreateCommitRequest()!
	_, pureRefBrick, _ := newMemRefStore(object.SHA1)
	pureReq := merge.DefaultCreateCommitRequest()
	pureReq.Ref = reference.MustNewName("refs/heads/pure")
	pureReq.Expectation = merge.Expect(reference.ExpectNoRef())
	pureReq.Prepare.Tree = t1
	pureReq.Prepare.Author = denyReq.Prepare.Author
	pureReq.Prepare.Committer = denyReq.Prepare.Committer
	pureReq.Prepare.Message = []byte("pure ref updater\n")
	if _, err := merge.CreateCommit(ctx, objs, objs, pureRefBrick, pureReq); err != nil {
		t.Fatalf("CreateCommit against pure reference.Updater failed: %v", err)
	}

	// 3. Initial commit via HEAD -> creates refs/heads/main and records "commit (initial): first",
	// leaving ORIG_HEAD completely untouched!
	postErrSentinel := errors.New("non-fatal post-commit error")
	initReq := denyReq
	initReq.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, _ merge.HookContext, _ object.ID) ([]byte, error) {
		return []byte("warn"), postErrSentinel
	})
	res1, err := merge.CreateCommit(ctx, objs, objs, refs, initReq)
	if err != nil {
		t.Fatalf("CreateCommit(initial): %v", err)
	}
	if len(res1.PostHookReports) != 1 || !errors.Is(res1.PostHookReports[0].Err, postErrSentinel) {
		t.Fatalf("post-commit runtime failure must be reported beside success, got %+v", res1.PostHookReports)
	}
	hist1, _ := logBack.History(ctx, mainRef)
	if len(hist1) != 1 || hist1[0].Message != "commit (initial): first" {
		t.Fatalf("initial reflog = %+v", hist1)
	}
	if origVal, oErr := refs.Lookup(ctx, origHeadRef); oErr != nil || origVal.TargetID() != sentinelOrigHeadID {
		t.Fatalf("ORIG_HEAD mutated by CreateCommit: (%+v, %v)", origVal, oErr)
	}

	// 4. Amend commit:
	// - rejects mismatched Expectation upfront even without auxiliary flags!
	// - reuses original message when Message == nil, strips old gpgsig while preserving "x-custom" extra header,
	//   reuses original author when !ResetAuthor, passes resolved ProvenanceCommit + SourceCommitID to PostCommit,
	//   runs post-rewrite("amend"), and records "commit (amend): first"!
	staleAmendReq := merge.DefaultCreateCommitRequest()
	staleAmendReq.Ref = headRef
	staleAmendReq.Expectation = merge.Expect(reference.ExpectID(sampleID(object.SHA1, 0x77)))
	staleAmendReq.Prepare.Tree = t2
	staleAmendReq.Prepare.AmendCommit = res1.Prepared.Commit
	staleAmendReq.Prepare.Committer = merge.ActorFromIdentity(testIdent("Bob", "bob@example.com", 2000))
	if _, err := merge.CreateCommit(ctx, objs, objs, refs, staleAmendReq); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("amend with mismatched Expectation = %v, want ErrInvalidCommitOptions", err)
	}

	var rewritePairs []merge.RewritePair
	var rewriteCause string
	var postHookCtx merge.HookContext
	amendReq := merge.DefaultCreateCommitRequest()
	amendReq.Ref = headRef
	amendReq.HistoryMode = reflog.HistoryAlways
	amendReq.Prepare.Tree = t2
	amendReq.Prepare.AmendCommit = res1.Prepared.Commit
	amendReq.Prepare.Committer = merge.ActorFromIdentity(testIdent("Bob", "bob@example.com", 2000))
	amendReq.Prepare.Message = nil // reuse res1's message!
	amendReq.Prepare.Hooks.PostCommit = merge.PostCommitHookFunc(func(_ context.Context, hc merge.HookContext, _ object.ID) ([]byte, error) {
		postHookCtx = hc
		return nil, nil
	})
	amendReq.Prepare.Hooks.PostRewrite = merge.PostRewriteHookFunc(func(_ context.Context, cause string, pairs []merge.RewritePair) ([]byte, error) {
		rewriteCause = cause
		rewritePairs = pairs
		return nil, nil
	})
	resAmend, err := merge.CreateCommit(ctx, objs, objs, refs, amendReq)
	if err != nil {
		t.Fatalf("CreateCommit(amend): %v", err)
	}
	if resAmend.Prepared.Author.Name != "Alice" || resAmend.Prepared.Committer.Name != "Bob" || string(resAmend.Prepared.FinalMessage) != "first\n" {
		t.Fatalf("amend author/committer/message = (%+v, %+v, %q)", resAmend.Prepared.Author, resAmend.Prepared.Committer, resAmend.Prepared.FinalMessage)
	}
	if resAmend.Prepared.Signed {
		t.Fatalf("amend without new Signer must strip old signature")
	}
	amendHdrs, _ := resAmend.Prepared.Commit.ExtraHeaders(ctx)
	if len(amendHdrs) != 1 || amendHdrs[0].Name != "x-custom" || amendHdrs[0].Value != "kept" {
		t.Fatalf("amend ExtraHeaders = %+v, want [x-custom=kept] with gpgsig stripped", amendHdrs)
	}
	if postHookCtx.Provenance != merge.ProvenanceCommit || postHookCtx.SourceCommitID != res1.ID() {
		t.Fatalf("PostCommit HookContext = %+v, want ProvenanceCommit & SourceCommitID=%s", postHookCtx, res1.ID())
	}
	if rewriteCause != "amend" || len(rewritePairs) != 1 || rewritePairs[0].OldID != res1.ID() || rewritePairs[0].NewID != resAmend.ID() {
		t.Fatalf("post-rewrite = (%q, %+v)", rewriteCause, rewritePairs)
	}
	histAmend, _ := logBack.History(ctx, mainRef)
	if len(histAmend) != 2 || histAmend[0].Message != "commit (amend): first" {
		t.Fatalf("amend reflog = %+v", histAmend)
	}

	// ResetAuthor: true replaces inherited author with newly resolved author!
	resetAuthReq := merge.DefaultCreateCommitRequest()
	resetAuthReq.Ref = headRef
	resetAuthReq.Prepare.Tree = t1
	resetAuthReq.Prepare.AmendCommit = resAmend.Prepared.Commit
	resetAuthReq.Prepare.ResetAuthor = true
	resetAuthReq.Prepare.IdentityResolver = merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		return merge.Actor{Name: "NewAuthor", Email: "new@example.com"}, nil
	})
	resetAuthReq.Prepare.Clock = object.ClockFunc(func() time.Time { return time.Unix(2500, 0).UTC() })
	resetAuthReq.Prepare.Message = []byte("reset author\n")
	resResetAuth, err := merge.CreateCommit(ctx, objs, objs, refs, resetAuthReq)
	if err != nil || resResetAuth.Prepared.Author.Name != "NewAuthor" {
		t.Fatalf("ResetAuthor amend = (%+v, %v)", resResetAuth.Prepared.Author, err)
	}

	// 5. Checked-out branch protection (REQ-merge-commit-protect) & Repository HistoryPolicy integration:
	// - Direct CreateCommit to checked-out refs/heads/main (when ImplicitHead points to main) is refused with ErrCheckedOutBranch!
	// - CreateCommit to unheld refs/heads/topic with DefaultCreateCommitRequest() logs under HistoryPolicy!
	reg := &singleWorktreeRegistry{}
	repo, err := repository.New(objs, refs, repository.Options{
		Registry:     reg,
		ImplicitHead: headRef,
		HistoryPolicy: reflog.HistoryPolicyFunc(func(_ context.Context, name reference.Name, _ bool) (bool, error) {
			return strings.HasPrefix(name.String(), "refs/heads/"), nil
		}),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	reg.main = mustMainWorktree(repo.Objects(), repo.References(), headRef)
	protReq := merge.DefaultCreateCommitRequest()
	protReq.Ref = mainRef
	protReq.Expectation = merge.Expect(reference.ExpectID(resResetAuth.ID()))
	protReq.Prepare.Tree = t2
	protReq.Prepare.Parents = []object.Commit{resResetAuth.Prepared.Commit}
	protReq.Prepare.Author = merge.ActorFromIdentity(testIdent("Carol", "carol@example.com", 3000))
	protReq.Prepare.Committer = merge.ActorFromIdentity(testIdent("Carol", "carol@example.com", 3000))
	protReq.Prepare.Message = []byte("blocked on checked-out branch\n")
	if _, err := merge.CreateCommit(ctx, repo.Objects(), repo.Objects(), repo.References(), protReq); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CreateCommit on checked-out branch = %v, want ErrCheckedOutBranch", err)
	}

	topicRef := reference.MustNewName("refs/heads/topic")
	polReq := merge.DefaultCreateCommitRequest() // HistoryMode == HistoryDisabled (defers to repo HistoryPolicy!)
	polReq.Ref = topicRef
	polReq.Expectation = merge.Expect(reference.ExpectNoRef())
	polReq.Prepare.Tree = t2
	polReq.Prepare.Parents = []object.Commit{resResetAuth.Prepared.Commit}
	polReq.Prepare.IdentityResolver = merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		return merge.Actor{Name: "Carol", Email: "carol@example.com"}, nil
	})
	polReq.Prepare.Clock = object.ClockFunc(func() time.Time {
		return time.Unix(3000, 0).UTC()
	})
	polReq.Prepare.Message = []byte("policy logged\n")

	resPol, err := merge.CreateCommit(ctx, repo.Objects(), repo.Objects(), repo.References(), polReq)
	if err != nil {
		t.Fatalf("CreateCommit(repo HistoryPolicy): %v", err)
	}
	histPol, _ := logBack.History(ctx, topicRef)
	if len(histPol) != 1 || histPol[0].Message != "commit: policy logged" || histPol[0].Committer.Name != "Carol" {
		t.Fatalf("repo HistoryPolicy reflog = %+v", histPol)
	}

	// Re-publishing the exact same commit ID leaves state unchanged -> 0 new reflog entries!
	sameWhen := object.RecordedTime{Seconds: 3000, OffsetMinutes: 0}
	noopReq := polReq
	noopReq.HistoryMode = reflog.HistoryAlways
	noopReq.Expectation = merge.Expect(reference.ExpectID(resPol.ID()))
	noopReq.Prepare.Author = &merge.Actor{Name: "Carol", Email: "carol@example.com", When: &sameWhen}
	noopReq.Prepare.Committer = &merge.Actor{Name: "Carol", Email: "carol@example.com", When: &sameWhen}
	resNoop, err := merge.CreateCommit(ctx, repo.Objects(), repo.Objects(), repo.References(), noopReq)
	if err != nil || resNoop.ID() != resPol.ID() {
		t.Fatalf("CreateCommit(unchanged) = (%s, %v), want %s", resNoop.ID(), err, resPol.ID())
	}
	histAfterNoop, _ := logBack.History(ctx, topicRef)
	if len(histAfterNoop) != 1 {
		t.Fatalf("unchanged commit update must not append reflog entry: got %d entries", len(histAfterNoop))
	}

	// Operational Lookup failure under HistoryIfExists aborts BEFORE object persistence!
	objs.mu.Lock()
	objs.writeCount = 0
	objs.mu.Unlock()
	refBrick.shared.mu.Lock()
	refBrick.shared.lookupErr = errors.New("simulated lookup I/O failure")
	refBrick.shared.mu.Unlock()
	defer func() {
		refBrick.shared.mu.Lock()
		refBrick.shared.lookupErr = nil
		refBrick.shared.mu.Unlock()
	}()
	hieFailReq := polReq
	hieFailReq.HistoryMode = reflog.HistoryIfExists
	hieFailReq.Prepare.Message = []byte("blocked before persist\n")
	_, hieErr := merge.CreateCommit(ctx, objs, objs, refs, hieFailReq)
	var hieOpErr *merge.CommitOperationError
	if !errors.As(hieErr, &hieOpErr) || hieOpErr.Persistence != merge.PersistenceNotReached || objs.writes() != 0 {
		t.Fatalf("HistoryIfExists lookup failure = (%+v, writes=%d, err=%v), want PersistenceNotReached & 0 writes",
			hieOpErr, objs.writes(), hieErr)
	}
}

func TestAMHookAdaptersAndExternalPermission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hctx := merge.AMHookContext{
		Ordinal:        1,
		StepPosition:   0,
		Subject:        "patch",
		MessageID:      "<1@example.com>",
		HistoryMessage: "am: patch",
	}

	var nilApplyMsg merge.ApplypatchMsgHookFunc
	if _, _, err := nilApplyMsg.RunApplypatchMsg(ctx, hctx, []byte("m")); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("nil ApplypatchMsgHookFunc = %v, want ErrInvalidCommitOptions", err)
	}
	var nilPre merge.PreApplypatchHookFunc
	if _, err := nilPre.RunPreApplypatch(ctx, hctx); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("nil PreApplypatchHookFunc = %v, want ErrInvalidCommitOptions", err)
	}
	var nilPost merge.PostApplypatchHookFunc
	if _, err := nilPost.RunPostApplypatch(ctx, hctx, object.ID{}); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("nil PostApplypatchHookFunc = %v, want ErrInvalidCommitOptions", err)
	}

	if err := merge.ValidateAMHooks(merge.AMHooks{ApplypatchMsg: nilApplyMsg}); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("ValidateAMHooks(nil ApplypatchMsg) = %v", err)
	}
	if err := merge.ValidateAMHooks(merge.AMHooks{PreApplypatch: nilPre}); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("ValidateAMHooks(nil PreApplypatch) = %v", err)
	}
	if err := merge.ValidateAMHooks(merge.AMHooks{PostApplypatch: nilPost}); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("ValidateAMHooks(nil PostApplypatch) = %v", err)
	}
	if err := merge.ValidateAMHooks(merge.AMHooks{}); err != nil {
		t.Fatalf("ValidateAMHooks(empty) = %v", err)
	}

	applyFn := merge.ApplypatchMsgHookFunc(func(_ context.Context, got merge.AMHookContext, msg []byte) ([]byte, []byte, error) {
		return append(msg, []byte("-ok")...), []byte(got.Subject), nil
	})
	rep, out, err := applyFn.RunApplypatchMsg(ctx, hctx, []byte("m"))
	if err != nil || string(rep) != "m-ok" || string(out) != "patch" {
		t.Fatalf("ApplypatchMsgHookFunc = (%q, %q, %v)", rep, out, err)
	}
	preFn := merge.PreApplypatchHookFunc(func(_ context.Context, got merge.AMHookContext) ([]byte, error) {
		return []byte(got.MessageID), nil
	})
	if out, err := preFn.RunPreApplypatch(ctx, hctx); err != nil || string(out) != "<1@example.com>" {
		t.Fatalf("PreApplypatchHookFunc = (%q, %v)", out, err)
	}
	postFn := merge.PostApplypatchHookFunc(func(_ context.Context, got merge.AMHookContext, _ object.ID) ([]byte, error) {
		return []byte(got.HistoryMessage), nil
	})
	if out, err := postFn.RunPostApplypatch(ctx, hctx, object.ID{}); err != nil || string(out) != "am: patch" {
		t.Fatalf("PostApplypatchHookFunc = (%q, %v)", out, err)
	}

	if err := merge.CheckExternalProgramPermission(ctx, nil, nil, merge.HookPostApplypatch); err != nil {
		t.Fatalf("CheckExternalProgramPermission(nil ext) = %v", err)
	}
	ext := externalHookStub{prog: "/hooks/post-applypatch"}
	if err := merge.CheckExternalProgramPermission(ctx, nil, ext, merge.HookPostApplypatch); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("CheckExternalProgramPermission(nil checker) = %v, want ErrProgramRefused", err)
	}
	allow := merge.ProgramPermissionCheckerFunc(func(_ context.Context, prog, role string) error {
		if prog != "/hooks/post-applypatch" || role != "post-applypatch" {
			return errors.New("unexpected args")
		}
		return nil
	})
	if err := merge.CheckExternalProgramPermission(ctx, allow, ext, merge.HookPostApplypatch); err != nil {
		t.Fatalf("CheckExternalProgramPermission(allow) = %v", err)
	}
}
