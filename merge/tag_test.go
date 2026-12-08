package merge_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPrepareTagAndCreateTagLightweightAnnotatedAndHistory(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-tag-inputs",
		"REQ-merge-commit-tag-light",
		"REQ-merge-commit-tag-annotated",
		"REQ-merge-commit-tag-prepare",
		"REQ-merge-commit-tag-cleanup",
		"REQ-merge-commit-tag-empty",
		"REQ-merge-commit-tag-history",
		"REQ-merge-commit-tag-history-text",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs, _, logBack := newMemRefStore(object.SHA1)

	tr := mustTreeFromFiles(ctx, objs, map[string]fileSpec{"a.txt": regFile("hello\n")})
	// 2023-11-14 22:13:20 UTC = 1700000000
	commit := mustCommit(ctx, objs, tr, nil, "Release subject\n\nBody\n", 1700000000)
	entries, _ := tr.Entries(ctx)
	blobID := entries[0].TargetID()

	// 1. Lightweight tag (`Annotation == nil`) with NO tagger / NO IdentityResolver succeeds when no history entry is recorded!
	lwReq := merge.DefaultCreateTagRequest()
	lwReq.Target = commit.ID()
	lwReq.Name = "v1.0.0-lw"
	lwRes, err := merge.CreateTag(ctx, objs, nil, refs, lwReq)
	if err != nil || lwRes.Annotated || lwRes.RefTargetID() != commit.ID() {
		t.Fatalf("CreateTag(lightweight) = (%+v, %v)", lwRes, err)
	}
	if has, _ := logBack.HasHistory(ctx, lwRes.Ref); has {
		t.Fatalf("HistoryIfExists on new tag ref must not create reflog")
	}

	// 2. PrepareTag: rejects scissors/default cleanup modes (`ValidForTag`), rejects nil Message,
	// rejects empty message after strip by default, accepts explicit empty []byte{} when AllowEmptyMessage=true,
	// and builds + signs annotated tag without writing to object store!
	badPrep := merge.DefaultPrepareTagRequest()
	badPrep.Target = commit.ID()
	badPrep.Name = "v1.0.0"
	badPrep.Annotation.CleanupMode = merge.CleanupScissors
	badPrep.Annotation.Message = []byte("tag msg\n")
	if _, err := merge.PrepareTag(ctx, objs, badPrep); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("PrepareTag(CleanupScissors) = %v, want ErrInvalidCommitOptions", err)
	}

	nilMsgPrep := merge.DefaultPrepareTagRequest()
	nilMsgPrep.Target = commit.ID()
	nilMsgPrep.Name = "v1.0.0"
	nilMsgPrep.Annotation.Tagger = merge.ActorFromIdentity(testIdent("Tagger", "tagger@example.com", 1700000100))
	nilMsgPrep.Annotation.Message = nil
	if _, err := merge.PrepareTag(ctx, objs, nilMsgPrep); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("PrepareTag(nil Message) = %v, want ErrInvalidCommitOptions", err)
	}

	emptyPrep := merge.DefaultPrepareTagRequest()
	emptyPrep.Target = commit.ID()
	emptyPrep.Name = "v1.0.0"
	emptyPrep.Annotation.Tagger = merge.ActorFromIdentity(testIdent("Tagger", "tagger@example.com", 1700000100))
	emptyPrep.Annotation.Message = []byte("# only comment\n")
	if _, err := merge.PrepareTag(ctx, objs, emptyPrep); !errors.Is(err, merge.ErrEmptyMessageRefused) {
		t.Fatalf("PrepareTag(empty after strip) = %v, want ErrEmptyMessageRefused", err)
	}

	allowEmptyPrep := emptyPrep
	allowEmptyPrep.Annotation.Message = []byte{}
	allowEmptyPrep.Annotation.AllowEmptyMessage = true
	if prepAllowEmpty, err := merge.PrepareTag(ctx, objs, allowEmptyPrep); err != nil || len(prepAllowEmpty.FinalMessage) != 0 {
		t.Fatalf("PrepareTag(AllowEmptyMessage=[]byte{}) = (%+v, %v)", prepAllowEmpty, err)
	}

	signPrep := emptyPrep
	signPrep.Annotation.Message = []byte("Annotated release\n# comment stripped\n")
	signPrep.Annotation.Signer = signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("-----BEGIN SSH SIGNATURE-----\nsig\n-----END SSH SIGNATURE-----\n"), nil
	})
	prepTag, err := merge.PrepareTag(ctx, objs, signPrep)
	if err != nil || !prepTag.Signed || string(prepTag.FinalMessage) != "Annotated release\n" || objs.writes() != 0 {
		t.Fatalf("PrepareTag(signed) = (%+v, %v, writes=%d)", prepTag, err, objs.writes())
	}

	// 3. Annotated CreateTag (`Annotation != nil`) with HistoryAlways (`--create-reflog`) describes the ORIGINAL target commit
	// (`tag: tagging <abbrev> (Release subject, 2023-11-14)`), and updating an existing tag with
	// HistoryIfExists appends to the existing log describing tree/blob/other-tag targets!
	ann := merge.DefaultTagAnnotation()
	ann.Tagger = merge.ActorFromIdentity(testIdent("Tagger", "tagger@example.com", 1700000100))
	ann.Message = []byte("v1.0.0 release\n")
	annReq := merge.DefaultCreateTagRequest()
	annReq.Target = commit.ID()
	annReq.Name = "v1.0.0"
	annReq.Annotation = &ann
	annReq.HistoryMode = reflog.HistoryAlways
	annReq.TargetAbbrevLen = 7

	annRes, err := merge.CreateTag(ctx, objs, objs, refs, annReq)
	if err != nil || !annRes.Annotated || annRes.RefTargetID() == commit.ID() {
		t.Fatalf("CreateTag(annotated) = (%+v, %v)", annRes, err)
	}
	tagHist, _ := logBack.History(ctx, annRes.Ref)
	wantMsg := "tag: tagging " + commit.ID().String()[:7] + " (Release subject, 2023-11-14)"
	if len(tagHist) != 1 || tagHist[0].Message != wantMsg {
		t.Fatalf("annotated tag reflog = %+v, want %q", tagHist, wantMsg)
	}

	// Move existing tag v1.0.0 with HistoryIfExists onto tree, blob, and tag-of-tag targets!
	for _, tc := range []struct {
		target   object.ID
		wantDesc string
	}{
		{tr.ID(), "tree object"},
		{blobID, "blob object"},
		{annRes.Prepared.ID(), "other tag object"},
	} {
		curVal, _ := refs.Lookup(ctx, annRes.Ref)
		updReq := merge.DefaultCreateTagRequest()
		updReq.Name = "v1.0.0"
		updReq.Target = tc.target
		updReq.Expectation = merge.Expect(reference.ExpectID(curVal.TargetID()))
		updReq.HistoryActor = merge.ActorFromIdentity(testIdent("Tagger", "tagger@example.com", 1700000200))
		updReq.HistoryMode = reflog.HistoryIfExists
		if _, err := merge.CreateTag(ctx, objs, objs, refs, updReq); err != nil {
			t.Fatalf("CreateTag(move to %s): %v", tc.wantDesc, err)
		}
		h, _ := logBack.History(ctx, annRes.Ref)
		want := "tag: tagging " + tc.target.String()[:7] + " (" + tc.wantDesc + ")"
		if h[0].Message != want {
			t.Fatalf("tag history for %s = %q, want %q", tc.wantDesc, h[0].Message, want)
		}
	}

	// 4. Repository HistoryPolicy (`core.logAllRefUpdates=always`) logs even when CreateTagRequest.HistoryMode == HistoryDisabled!
	repoAlways, err := repository.New(objs, refs, repository.Options{
		HistoryPolicy: reflog.HistoryPolicyFunc(func(context.Context, reference.Name, bool) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	polTagReq := merge.CreateTagRequest{
		Target:          commit.ID(),
		Name:            "v2.0.0-always",
		Expectation:     merge.Expect(reference.ExpectNoRef()),
		HistoryActor:    merge.ActorFromIdentity(testIdent("Tagger", "tagger@example.com", 1700000300)),
		HistoryMode:     reflog.HistoryDisabled,
		TargetAbbrevLen: 7,
	}
	polTagRes, err := merge.CreateTag(ctx, repoAlways.Objects(), repoAlways.Objects(), repoAlways.References(), polTagReq)
	if err != nil {
		t.Fatalf("CreateTag(repo always policy): %v", err)
	}
	polHist, _ := logBack.History(ctx, polTagRes.Ref)
	if len(polHist) != 1 || polHist[0].Message != wantMsg {
		t.Fatalf("repo always tag reflog = %+v, want %q", polHist, wantMsg)
	}
}
