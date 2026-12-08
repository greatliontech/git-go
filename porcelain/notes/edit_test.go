package notes_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/promisor"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

type stubPromisorStore struct {
	object.Store
	promisorID object.ID
	promisedID object.ID
}

func (s *stubPromisorStore) PromisorObjects(_ context.Context) ([]object.ID, error) {
	return []object.ID{s.promisorID}, nil
}

func (s *stubPromisorStore) PromisedIDs(_ context.Context) ([]object.ID, error) {
	return []object.ID{s.promisedID}, nil
}

func (s *stubPromisorStore) UnwrapStore() object.Store { return s.Store }

type failingRefStore struct {
	reference.Store
	failErr error
}

func (f *failingRefStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, f.failErr
}

func TestAddAppendAndNoChangeDirtyRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 2)

	// 1. Add empty message without AllowEmpty on absent note -> OutcomeUnchanged, zero commits:
	emptyAdd := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("   \n\n  ")))
	emptyAdd.Identity = probeIdentityOptions()
	res0, err := pnotes.Add(ctx, env.stTarget, emptyAdd)
	if err != nil || res0.Outcome != pnotes.OutcomeUnchanged || res0.CommitID.IsSet() {
		t.Fatalf("empty add on absent = (%+v, %v)", res0, err)
	}

	// 2. Add non-empty note -> commit message & history message exact:
	add1 := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("  first line  \n\n\n  second line  ")))
	add1.Identity = probeIdentityOptions()
	res1, err := pnotes.Add(ctx, env.stTarget, add1)
	if err != nil || res1.Outcome != pnotes.OutcomeComplete {
		t.Fatalf("Add 1 = (%+v, %v)", res1, err)
	}
	if res1.HistoryMessage != "notes: Notes added by 'git notes add'" {
		t.Fatalf("HistoryMessage = %q", res1.HistoryMessage)
	}
	sh1, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || string(sh1.Content) != "  first line\n\n  second line\n" {
		t.Fatalf("stripspace result = %q, err=%v", sh1.Content, err)
	}

	// 3. Add without Force on existing note -> PreconditionError:
	if _, err := pnotes.Add(ctx, env.stTarget, add1); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("Add without Force err = %v, want ErrPreconditionFailed", err)
	}

	// 4. Add WITH Force and IDENTICAL bytes still creates a new commit (`REQ-notes-nochange`):
	add1.Force = true
	resSame, err := pnotes.Add(ctx, env.stTarget, add1)
	if err != nil || resSame.Outcome != pnotes.OutcomeComplete || resSame.CommitID == res1.CommitID {
		t.Fatalf("Add Force identical bytes must still commit (`REQ-notes-nochange`): %+v, err=%v", resSame, err)
	}

	// 5. ReuseBlobID preserves uncleaned bytes unless cleanup is enabled, and rejects non-blobs:
	rawBlob := mustPersistBlob(t, ctx, env.objs, "raw   trailing   ")
	if pnotes.ReuseBlobID(rawBlob.ID()).Kind() != pnotes.MessagePartReuseBlob {
		t.Fatal("expected MessagePartReuseBlob")
	}
	if pnotes.LiteralBytes([]byte("x")).Kind() != pnotes.MessagePartLiteral {
		t.Fatal("expected MessagePartLiteral")
	}
	// Non-blob reuse rejected:
	badReuse := pnotes.DefaultAddRequest(pnotes.ReuseBlobID(env.commits[0].ID()))
	badReuse.Force = true
	badReuse.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.stTarget, badReuse); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("non-blob ReuseBlobID err = %v, want ErrUnexpectedObjectType", err)
	}

	// Append with custom separator (auto-gains trailing LF) & ReuseBlobID:
	appReq := pnotes.DefaultAppendRequest(pnotes.ReuseBlobID(rawBlob.ID()))
	appReq.Separator = "---"
	appReq.Identity = probeIdentityOptions()
	appRes, err := pnotes.Append(ctx, env.stTarget, appReq)
	if err != nil || appRes.Outcome != pnotes.OutcomeComplete || appRes.HistoryMessage != "notes: Notes added by 'git notes append'" {
		t.Fatalf("Append = (%+v, %v)", appRes, err)
	}
	sh2, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || string(sh2.Content) != "  first line\n\n  second line\n---\nraw   trailing   " {
		t.Fatalf("Append content = %q, err=%v", sh2.Content, err)
	}

	// AllowEmpty stores a zero-byte blob; empty Add without AllowEmpty removes the note:
	allowEmptyReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes(nil))
	allowEmptyReq.Force = true
	allowEmptyReq.AllowEmpty = true
	allowEmptyReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.stTarget, allowEmptyReq); err != nil {
		t.Fatal(err)
	}
	shEmpty, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || !shEmpty.Found || len(shEmpty.Content) != 0 {
		t.Fatalf("AllowEmpty Show = (%+v, %v)", shEmpty, err)
	}

	rmViaAdd := pnotes.DefaultAddRequest(pnotes.LiteralBytes(nil))
	rmViaAdd.Force = true
	rmViaAdd.Identity = probeIdentityOptions()
	rmAddRes, err := pnotes.Add(ctx, env.stTarget, rmViaAdd)
	if err != nil || rmAddRes.HistoryMessage != "notes: Notes removed by 'git notes add'" || len(rmAddRes.RemovedIDs) != 1 {
		t.Fatalf("remove via empty Add = (%+v, %v)", rmAddRes, err)
	}
}

func TestCopyCopyBatchRemovePruneRewriteAndPartialPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 4)
	c0, c1, c2, c3 := env.commits[0].ID(), env.commits[1].ID(), env.commits[2].ID(), env.commits[3].ID()

	// Seed note on c0 and c1:
	for i, id := range []object.ID{c0, c1} {
		req := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte(fmt.Sprintf("n%d", i))))
		req.Object = pnotes.ObjectSpec{ID: id}
		req.Identity = probeIdentityOptions()
		if _, err := pnotes.Add(ctx, env.rpTarget, req); err != nil {
			t.Fatal(err)
		}
	}

	// Single Copy: missing source -> PreconditionError; occupied dest without Force -> PreconditionError:
	if _, err := pnotes.Copy(ctx, env.rpTarget, pnotes.CopyRequest{
		From:     pnotes.ObjectSpec{ID: c2},
		To:       pnotes.ObjectSpec{ID: c3},
		Identity: probeIdentityOptions(),
	}); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("Copy missing source err = %v", err)
	}
	if _, err := pnotes.Copy(ctx, env.rpTarget, pnotes.CopyRequest{
		From:     pnotes.ObjectSpec{ID: c0},
		To:       pnotes.ObjectSpec{ID: c1},
		Identity: probeIdentityOptions(),
	}); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("Copy occupied dest err = %v", err)
	}

	// Copy onto default HEAD (c3):
	cpRes, err := pnotes.Copy(ctx, env.rpTarget, pnotes.CopyRequest{
		From:     pnotes.ObjectSpec{ID: c0},
		Identity: probeIdentityOptions(),
	})
	if err != nil || cpRes.HistoryMessage != "notes: Notes added by 'git notes copy'" {
		t.Fatalf("Copy to HEAD = (%+v, %v)", cpRes, err)
	}

	// CopyBatch: unresolvable operand fails before any commit:
	beforeBatch, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	if _, err := pnotes.CopyBatch(ctx, env.rpTarget, pnotes.CopyBatchRequest{
		Pairs: []pnotes.CopyPairSpec{
			{From: pnotes.ObjectSpec{ID: c0}, To: pnotes.ObjectSpec{ID: c2}},
			{From: pnotes.ObjectSpec{Revision: "refs/heads/does-not-exist"}, To: pnotes.ObjectSpec{ID: c3}},
		},
		Identity: probeIdentityOptions(),
	}); err == nil {
		t.Fatal("expected unresolvable operand error in CopyBatch")
	}
	afterFailedBatch, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	if beforeBatch.ID != afterFailedBatch.ID {
		t.Fatal("unresolvable CopyBatch mutated notes ref")
	}

	// CopyBatch: occupied dest refusal reported alongside applied edit in one commit (`REQ-notes-copy-input`):
	batchRes, err := pnotes.CopyBatch(ctx, env.rpTarget, pnotes.CopyBatchRequest{
		Pairs: []pnotes.CopyPairSpec{
			{From: pnotes.ObjectSpec{ID: c0}, To: pnotes.ObjectSpec{ID: c1}}, // refused (c1 occupied)
			{From: pnotes.ObjectSpec{ID: c0}, To: pnotes.ObjectSpec{ID: c2}}, // applied
		},
		Identity: probeIdentityOptions(),
	})
	if err != nil || batchRes.Outcome != pnotes.OutcomeComplete || len(batchRes.RefusedIDs) != 1 || len(batchRes.ChangedIDs) != 1 {
		t.Fatalf("CopyBatch mixed outcome = (%+v, %v)", batchRes, err)
	}

	// Remove without IgnoreMissing when one target lacks a note refuses before publication (`REQ-notes-remove`):
	absentID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	tipBeforeRm, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	rmFailRes, err := pnotes.Remove(ctx, env.rpTarget, pnotes.RemoveRequest{
		Objects:  []pnotes.ObjectSpec{{ID: c2}, {ID: absentID}},
		Identity: probeIdentityOptions(),
	})
	if !errors.Is(err, pnotes.ErrPreconditionFailed) || len(rmFailRes.RemoveOutcomes) != 2 {
		t.Fatalf("Remove missing without IgnoreMissing = (%+v, %v)", rmFailRes, err)
	}
	tipAfterRmFail, _ := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	if tipBeforeRm.ID != tipAfterRmFail.ID {
		t.Fatal("failed Remove mutated notes ref")
	}

	// Remove WITH IgnoreMissing publishes successful removals + structured RemoveOutcomes:
	rmOK, err := pnotes.Remove(ctx, env.rpTarget, pnotes.RemoveRequest{
		Objects:       []pnotes.ObjectSpec{{ID: c2}, {ID: absentID}},
		IgnoreMissing: true,
		Identity:      probeIdentityOptions(),
	})
	if err != nil || rmOK.Outcome != pnotes.OutcomeComplete || len(rmOK.RemovedIDs) != 1 || len(rmOK.MissingIDs) != 1 {
		t.Fatalf("Remove IgnoreMissing = (%+v, %v)", rmOK, err)
	}

	// Prune: keeps unreachable held blobs AND promised absent IDs without authorized fetch (`REQ-notes-prune`):
	unreachableHeld := mustPersistBlob(t, ctx, env.objs, "unreachable but held\n")
	promisedAbsent, _ := object.ParseID(object.SHA1, "1234567890abcdef1234567890abcdef12345678")
	trulyAbsent, _ := object.ParseID(object.SHA1, "fedcba0987654321fedcba0987654321fedcba09")
	for _, id := range []object.ID{unreachableHeld.ID(), promisedAbsent, trulyAbsent} {
		req := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("prune-check")))
		req.Object = pnotes.ObjectSpec{ID: id}
		req.Identity = probeIdentityOptions()
		if _, err := pnotes.Add(ctx, env.stTarget, req); err != nil {
			t.Fatal(err)
		}
	}
	wrappedObjs := promisor.WrapClassifier(&stubPromisorStore{
		Store:      env.objs,
		promisorID: c0,
		promisedID: promisedAbsent,
	})
	promTarget, err := pnotes.ForStores(wrappedObjs, env.refs, object.FormatUnset)
	if err != nil {
		t.Fatal(err)
	}
	dryRes, err := pnotes.Prune(ctx, promTarget, pnotes.PruneRequest{DryRun: true})
	if err != nil || dryRes.Outcome != pnotes.OutcomeDryRun || len(dryRes.PrunedIDs) != 1 || dryRes.PrunedIDs[0] != trulyAbsent {
		t.Fatalf("Prune DryRun = (%+v, %v)", dryRes, err)
	}
	pruneRes, err := pnotes.Prune(ctx, promTarget, pnotes.PruneRequest{Identity: probeIdentityOptions()})
	if err != nil || pruneRes.Outcome != pnotes.OutcomeComplete || len(pruneRes.PrunedIDs) != 1 || pruneRes.PrunedIDs[0] != trulyAbsent {
		t.Fatalf("Prune = (%+v, %v)", pruneRes, err)
	}
	// Verify unreachableHeld and promisedAbsent still have their notes:
	for _, kept := range []object.ID{unreachableHeld.ID(), promisedAbsent} {
		sh, sErr := pnotes.Show(ctx, promTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{ID: kept}})
		if sErr != nil || !sh.Found {
			t.Fatalf("expected note on %s to be retained by Prune: (%+v, %v)", kept, sh, sErr)
		}
	}

	// Rewrite across multiple refs & disabled/empty handling (`REQ-notes-rewrite*`):
	disabledRes, err := pnotes.Rewrite(ctx, env.stTarget, pnotes.RewriteRequest{
		Enabled: false,
		Cause:   pnotes.RewriteCauseAmend,
		Refs:    []reference.Name{reference.MustNewName(pnotes.DefaultNotesRef)},
		Pairs:   []objnotes.CopyPair{{From: c0, To: c2}},
	})
	if err != nil || disabledRes.Outcome != pnotes.OutcomeUnchanged {
		t.Fatalf("disabled Rewrite = (%+v, %v)", disabledRes, err)
	}
	rwReq := pnotes.DefaultRewriteRequest()
	rwReq.Cause = pnotes.RewriteCauseAmend
	rwReq.Refs = []reference.Name{
		reference.MustNewName(pnotes.DefaultNotesRef),
		reference.MustNewName("refs/notes/empty-other"),
	}
	rwReq.Pairs = []objnotes.CopyPair{{From: c0, To: c2}}
	rwReq.Identity = probeIdentityOptions()
	rwRes, err := pnotes.Rewrite(ctx, env.stTarget, rwReq)
	if err != nil || rwRes.Outcome != pnotes.OutcomeComplete || len(rwRes.RefOutcomes) != 2 {
		t.Fatalf("Rewrite = (%+v, %v)", rwRes, err)
	}
	if !rwRes.RefOutcomes[0].Dirty || rwRes.RefOutcomes[0].HistoryMessage != "notes: Notes added by 'git commit --amend'" {
		t.Fatalf("unexpected RefOutcomes[0]: %+v", rwRes.RefOutcomes[0])
	}
	if rwRes.RefOutcomes[1].Dirty {
		t.Fatalf("expected empty-other ref to remain unchanged: %+v", rwRes.RefOutcomes[1])
	}

	// PartialPublicationError when object Persist succeeds and reference Update fails (`REQ-notes-guarantee`):
	failTarget, err := pnotes.ForStores(env.objs, &failingRefStore{Store: env.refs, failErr: errors.New("simulated ref failure")}, object.FormatUnset)
	if err != nil {
		t.Fatal(err)
	}
	failAdd := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("persisted before ref fail")))
	failAdd.Force = true
	failAdd.Identity = probeIdentityOptions()
	_, pErr := pnotes.Add(ctx, failTarget, failAdd)
	var partErr *pnotes.PartialPublicationError
	if !errors.As(pErr, &partErr) || !errors.Is(pErr, pnotes.ErrPartialPublication) || !partErr.PublishedCommitID.IsSet() {
		t.Fatalf("expected PartialPublicationError, got %v", pErr)
	}
	if held, _ := env.objs.Has(ctx, partErr.PublishedCommitID); !held {
		t.Fatal("expected PublishedCommitID to be held in object store")
	}
}

func TestEditRapidSequenceModel(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		env := newNotesEnv(t, ctx, object.SHA1, 4)
		model := make(map[object.ID]string)

		steps := rapid.IntRange(1, 12).Draw(rt, "steps")
		for range steps {
			idx := rapid.IntRange(0, 3).Draw(rt, "idx")
			id := env.commits[idx].ID()
			op := rapid.IntRange(0, 2).Draw(rt, "op")
			switch op {
			case 0: // Force Add
				word := rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "word")
				req := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte(word)))
				req.Object = pnotes.ObjectSpec{ID: id}
				req.Force = true
				req.Identity = probeIdentityOptions()
				if _, err := pnotes.Add(ctx, env.stTarget, req); err != nil {
					rt.Fatal(err)
				}
				model[id] = word + "\n"
			case 1: // Append
				word := rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "word")
				req := pnotes.DefaultAppendRequest(pnotes.LiteralBytes([]byte(word)))
				req.Object = pnotes.ObjectSpec{ID: id}
				req.Identity = probeIdentityOptions()
				if _, err := pnotes.Append(ctx, env.stTarget, req); err != nil {
					rt.Fatal(err)
				}
				if prev, ok := model[id]; ok {
					model[id] = prev + "\n" + word + "\n"
				} else {
					model[id] = word + "\n"
				}
			case 2: // Remove IgnoreMissing
				if _, err := pnotes.Remove(ctx, env.stTarget, pnotes.RemoveRequest{
					Objects:       []pnotes.ObjectSpec{{ID: id}},
					IgnoreMissing: true,
					Identity:      probeIdentityOptions(),
				}); err != nil {
					rt.Fatal(err)
				}
				delete(model, id)
			}
		}

		for _, cm := range env.commits {
			sh, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
				Object: pnotes.ObjectSpec{ID: cm.ID()},
			})
			if err != nil {
				rt.Fatal(err)
			}
			want, wantOK := model[cm.ID()]
			if sh.Found != wantOK || (wantOK && string(sh.Content) != want) {
				rt.Fatalf("mismatch on %s: got (%v, %q), want (%v, %q)", cm.ID(), sh.Found, sh.Content, wantOK, want)
			}
		}
	})
}
