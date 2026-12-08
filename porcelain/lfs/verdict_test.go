package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/reference"
	lfsmem "github.com/greatliontech/git-go/stores/lfs/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

type unboundOneMethodObjReader struct {
	base object.Reader
}

func (u unboundOneMethodObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	o, err := u.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	raw, err := object.ReadAll(ctx, o)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(o.ID(), o.Kind(), object.NewBytesContent(raw), nil)
}

type failingObjReader struct {
	err error
}

func (f failingObjReader) Object(_ context.Context, _ object.ID) (object.Object, error) {
	return nil, f.err
}

func TestResolvablePointerAndLockPushVerdicts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-verdict-retention",
		"REQ-lfs-retention-release",
		"REQ-lfs-retention-fenced",
		"REQ-lfs-expiry",
		"REQ-lfs-miss-private",
		"REQ-lfs-transfer-verdict",
		"REQ-lfs-transfer-baseline",
		"REQ-lfs-transfer-verdict-incomplete",
		"REQ-lfs-transfer-verdict-lifetime",
		"REQ-lfs-lock-verdict",
		"REQ-lfs-lock-verdict-trees",
		"REQ-lfs-lock-verdict-race",
		"REQ-lfs-transfer-verdict-compose",
	)

	ctx := context.Background()
	rawObjs, err := objmem.New(object.SHA1, objmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	payloads := lfsmem.New(lfsmem.Options{})
	repo1 := lfs.NewRepositoryID("repo-1")
	repo2 := lfs.NewRepositoryID("repo-2")
	alice := lfs.NewPrincipalID("uid:alice")
	bob := lfs.NewPrincipalID("uid:bob")
	t0 := time.Unix(1700000000, 0).UTC()

	payloadBytes := []byte("large media asset bytes\n")
	pairA, err := lfs.HashBytes(payloadBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payloads.UploadAvailablePayload(ctx, repo1, alice, bytes.NewReader(payloadBytes), pairA, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatal(err)
	}
	ptrBytesA, err := lfs.EncodePointer(pairA.OID, pairA.Size, nil)
	if err != nil {
		t.Fatal(err)
	}
	ptrBlobA, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrBytesA))
	plainBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ordinary readme\n"))

	// 1. `ResolvablePointerVerdict` + `LockPushVerdict` composed via `transport.ComposePushVerdicts`!
	ePlain, _ := object.NewEntry("plain.txt", object.ModeRegular, plainBlob)
	oldTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ePlain})
	sig := object.Identity{Name: "Alice", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	oldCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: oldTree, Author: sig, Committer: sig, Message: object.NewStringContent("old\n"),
	})
	eAsset, _ := object.NewEntry("asset.bin", object.ModeRegular, ptrBlobA)
	newTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ePlain, eAsset})
	newCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: newTree, Parents: []object.Commit{oldCommit}, Author: sig, Committer: sig, Message: object.NewStringContent("new\n"),
	})
	annTag, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: newCommit, Name: "v1.0", Tagger: opt.Of(sig), Message: object.NewStringContent("tag\n"),
	})
	if err := rawObjs.Persist(ctx, plainBlob, ptrBlobA, oldTree, oldCommit, newTree, newCommit, annTag); err != nil {
		t.Fatal(err)
	}

	refs, err := refmem.New(object.SHA1, refmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mainRef := reference.MustNewName("refs/heads/main")
	tagRef := reference.MustNewName("refs/tags/v1.0")
	blobRef := reference.MustNewName("refs/tags/raw-blob")
	if _, err := refs.Update(ctx, reference.Batch{Updates: []reference.Update{{
		Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(oldCommit.ID()),
	}}}); err != nil {
		t.Fatal(err)
	}

	lockStore := lfsmem.NewLockStore()
	bobLock, err := lockStore.CreateLock(ctx, lfs.LockCreateRequest{
		Repo: repo1, Path: "asset.bin", OwnerID: bob, OwnerName: "Bob", LockedAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}

	ptrVerdict, err := plfs.NewResolvablePointerVerdict(plfs.ResolvablePointerVerdictOptions{
		Store: payloads,
		Repo:  repo1,
	})
	if err != nil {
		t.Fatal(err)
	}
	lockVerdict, err := plfs.NewLockPushVerdict(plfs.LockPushVerdictOptions{
		Locks:  lockStore,
		Repo:   repo1,
		Pusher: alice,
	})
	if err != nil {
		t.Fatal(err)
	}
	composed := transport.ComposePushVerdicts(ptrVerdict, lockVerdict)

	// Exercise LockPushVerdict over an unbound 1-method object.Reader (`unboundOneMethodObjReader`) and verify Commands on VerdictRejectedError!
	vRes, err := composed.EvaluatePush(ctx, transport.PushVerdictRequest{
		Format:  object.SHA1,
		Objects: unboundOneMethodObjReader{base: rawObjs},
		Commands: []transport.ResolvedPushCommand{
			{Index: 0, Original: transport.PushCommand{Old: oldCommit.ID(), New: newCommit.ID(), Ref: mainRef}, ResolvedName: mainRef, HasResolved: true},
			{Index: 1, Original: transport.PushCommand{Old: reference.NullID(object.SHA1), New: annTag.ID(), Ref: tagRef}, ResolvedName: tagRef, HasResolved: true},
			{Index: 2, Original: transport.PushCommand{Old: reference.NullID(object.SHA1), New: plainBlob.ID(), Ref: blobRef}, ResolvedName: blobRef, HasResolved: true},
		},
		Groups: []transport.CoalescedCommandGroup{
			{GroupIndex: 0, ResolvedName: mainRef, Old: oldCommit.ID(), New: newCommit.ID(), MemberIndices: []int{0}},
			{GroupIndex: 1, ResolvedName: tagRef, Old: reference.NullID(object.SHA1), New: annTag.ID(), MemberIndices: []int{1}},
			{GroupIndex: 2, ResolvedName: blobRef, Old: reference.NullID(object.SHA1), New: plainBlob.ID(), MemberIndices: []int{2}},
		},
	})
	if err != nil {
		t.Fatalf("EvaluatePush: %v", err)
	}
	if len(vRes.GroupRejections) != 3 {
		t.Fatalf("expected 3 group rejections, got %+v", vRes.GroupRejections)
	}
	var vrErr *transport.VerdictRejectedError
	if !errors.As(vRes.GroupRejections[0].Cause, &vrErr) || len(vrErr.Commands) != 1 || vrErr.Commands[0].Ref != mainRef || !errors.Is(vrErr, lfs.ErrLockHeld) {
		t.Fatalf("group 0 VerdictRejectedError = %+v, want Commands[0].Ref=%s + ErrLockHeld", vRes.GroupRejections[0].Cause, mainRef)
	}
	_ = lockVerdict.ReleaseGuard()
	_ = ptrVerdict.ReleaseLeases(ctx)

	if _, err := lockStore.Unlock(ctx, lfs.LockUnlockRequest{Repo: repo1, LockID: bobLock.ID, PrincipalID: bob, Force: true}); err != nil {
		t.Fatal(err)
	}

	// 2. Test `ServeReceivePack` REJECTION when pushed pointer payload is missing or cross-repo unavailable (`REQ-lfs-transfer-verdict`, `REQ-lfs-miss-private`, `REQ-lfs-transfer-baseline`)!
	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = object.SHA1
	rpOpts.Objects = rawObjs
	rpOpts.Persister = rawObjs
	rpOpts.References = refs
	rpOpts.Updater = refs
	rpOpts.Verdict = composed

	runPush := func(newCommitObj object.Commit, clientStore object.Reader) transport.PushResult {
		memDialOpts := transport.DefaultInMemoryDialerOptions()
		memDialOpts.Format = object.SHA1
		memDialOpts.ReceivePack = rpOpts
		peer, pErr := transport.InMemoryDialer(ctx, memDialOpts)
		if pErr != nil {
			t.Fatal(pErr)
		}
		defer func() { _ = peer.Close() }()
		pOpts := transport.DefaultPushOptions()
		pOpts.Format = object.SHA1
		pOpts.Objects = clientStore
		pOpts.Commands = []transport.ClientPushCommand{{
			Ref:        mainRef,
			ExpectKind: transport.PushExpectID,
			ExpectedID: oldCommit.ID(),
			NewID:      newCommitObj.ID(),
		}}
		res, pErr := peer.Push(ctx, pOpts)
		if pErr != nil && !errors.Is(pErr, transport.ErrPushRejected) {
			t.Fatalf("unexpected Push transport error: %v", pErr)
		}
		return res
	}

	// 2a. Physically missing payload C -> push command rejected!
	pairMissing, _ := lfs.HashBytes([]byte("completely missing payload C\n"))
	ptrMissing, _ := lfs.EncodePointer(pairMissing.OID, pairMissing.Size, nil)
	blobMissing, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrMissing))
	eMiss, _ := object.NewEntry("missing.bin", object.ModeRegular, blobMissing)
	treeMiss, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ePlain, eMiss})
	commitMiss, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: treeMiss, Parents: []object.Commit{oldCommit}, Author: sig, Committer: sig, Message: object.NewStringContent("miss\n"),
	})
	clientMiss, _ := objmem.New(object.SHA1, objmem.Options{})
	_ = clientMiss.Persist(ctx, plainBlob, oldTree, oldCommit, blobMissing, treeMiss, commitMiss)
	resMiss := runPush(commitMiss, clientMiss)
	if len(resMiss.Commands) != 1 || resMiss.Commands[0].State == transport.CommandStateAppliedOrdinary {
		t.Fatalf("expected push with missing LFS payload to be rejected, got %+v", resMiss)
	}
	missMsg := resMiss.Commands[0].Reason

	// 2b. Upload payload C ONLY to repo2 -> push to repo1 is still rejected with IDENTICAL client message (`REQ-lfs-miss-private`), while Details() records HostPrivateUnavailable!
	if _, err := payloads.UploadAvailablePayload(ctx, repo2, bob, bytes.NewReader([]byte("completely missing payload C\n")), pairMissing, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatal(err)
	}
	resUnav := runPush(commitMiss, clientMiss)
	if len(resUnav.Commands) != 1 || resUnav.Commands[0].State == transport.CommandStateAppliedOrdinary {
		t.Fatalf("expected push with cross-repo unavailable LFS payload to be rejected, got %+v", resUnav)
	}
	if resUnav.Commands[0].Reason != missMsg {
		t.Fatalf("client-visible verdict rejection leaked cross-repo presence: missing=%q vs unavail=%q", missMsg, resUnav.Commands[0].Reason)
	}
	details := ptrVerdict.Details()
	if len(details) != 1 || len(details[0].PrivateErrs) != 1 {
		t.Fatalf("expected host-private detail on rejected group, got %+v", details)
	}

	// 2c. Incomplete object walk during verdict fails EvaluatePush (`REQ-lfs-transfer-verdict-incomplete`)!
	walkErr := errors.New("unavailable shallow cut")
	_, incErr := lockVerdict.EvaluatePush(ctx, transport.PushVerdictRequest{
		Format:  object.SHA1,
		Objects: failingObjReader{err: walkErr},
		Groups: []transport.CoalescedCommandGroup{
			{GroupIndex: 0, ResolvedName: mainRef, Old: oldCommit.ID(), New: commitMiss.ID(), MemberIndices: []int{0}},
		},
	})
	if !errors.Is(incErr, walkErr) {
		t.Fatalf("expected EvaluatePush to fail on incomplete object walk, got %v", incErr)
	}

	// 3. Accepted push acquires retention lease protecting payload B until ReleaseLeases (`REQ-lfs-verdict-retention`, `REQ-lfs-retention-release`, `REQ-lfs-transfer-verdict-lifetime`)!
	pairB, _ := lfs.HashBytes([]byte("brand new payload B\n"))
	if _, err := payloads.UploadAvailablePayload(ctx, repo1, alice, bytes.NewReader([]byte("brand new payload B\n")), pairB, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatal(err)
	}
	ptrBytesB, _ := lfs.EncodePointer(pairB.OID, pairB.Size, nil)
	clientObjs, _ := objmem.New(object.SHA1, objmem.Options{})
	_ = clientObjs.Persist(ctx, plainBlob, oldTree, oldCommit)
	ptrBlobB, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrBytesB))
	eAssetB, _ := object.NewEntry("asset-b.bin", object.ModeRegular, ptrBlobB)
	treeB, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ePlain, eAssetB})
	commitB, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: treeB, Parents: []object.Commit{oldCommit}, Author: sig, Committer: sig, Message: object.NewStringContent("push B\n"),
	})
	_ = clientObjs.Persist(ctx, ptrBlobB, treeB, commitB)

	pushRes := runPush(commitB, clientObjs)
	if len(pushRes.Commands) != 1 || pushRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("Peer.Push with LFS verdicts = %+v", pushRes)
	}
	if len(ptrVerdict.HeldLeaseIDs()) == 0 {
		t.Fatalf("expected active retention lease on ptrVerdict after accepted push")
	}
	delWhileLeased, err := payloads.DeletePayload(ctx, pairB, lfs.DeletePayloadOptions{
		GraceCutoff: t0.Add(48 * time.Hour),
	})
	if err != nil || delWhileLeased.Outcome != lfs.DeleteRetainedProtected {
		t.Fatalf("DeletePayload while verdict lease active = (%+v, %v), want DeleteRetainedProtected", delWhileLeased, err)
	}
	if err := lockVerdict.ReleaseGuard(); err != nil {
		t.Fatalf("ReleaseGuard: %v", err)
	}
	if err := ptrVerdict.ReleaseLeases(ctx); err != nil {
		t.Fatalf("ReleaseLeases: %v", err)
	}
	if _, err := payloads.ExpirePendingRoots(ctx, t0.Add(48*time.Hour)); err != nil {
		t.Fatalf("ExpirePendingRoots after lease release: %v", err)
	}
	delAfterRelease, err := payloads.DeletePayload(ctx, pairB, lfs.DeletePayloadOptions{
		GraceCutoff: t0.Add(48 * time.Hour),
	})
	if err != nil || delAfterRelease.Outcome != lfs.DeleteRemoved {
		t.Fatalf("DeletePayload after lease release = (%+v, %v), want DeleteRemoved", delAfterRelease, err)
	}

	// 4. Creation baseline (`REQ-lfs-transfer-baseline`): creating a new branch at `commitB` succeeds when `mainRef` is in CreationBaselines (excluding historical `ptrBlobB`) and fails when CreationBaselines is empty!
	feat1 := reference.MustNewName("refs/heads/feature-with-baseline")
	feat2 := reference.MustNewName("refs/heads/feature-no-baseline")
	runCreateBranch := func(branchRef reference.Name, baseline transport.CreationBaselineResolver) transport.PushResult {
		crOpts := rpOpts
		crOpts.CreationBaseline = baseline
		memDialOpts := transport.DefaultInMemoryDialerOptions()
		memDialOpts.Format = object.SHA1
		memDialOpts.ReceivePack = crOpts
		peer, pErr := transport.InMemoryDialer(ctx, memDialOpts)
		if pErr != nil {
			t.Fatal(pErr)
		}
		defer func() { _ = peer.Close() }()
		pOpts := transport.DefaultPushOptions()
		pOpts.Format = object.SHA1
		pOpts.Objects = clientObjs
		pOpts.Commands = []transport.ClientPushCommand{{
			Ref:        branchRef,
			ExpectKind: transport.PushExpectAbsent,
			NewID:      commitB.ID(),
		}}
		res, pErr := peer.Push(ctx, pOpts)
		if pErr != nil && !errors.Is(pErr, transport.ErrPushRejected) {
			t.Fatalf("unexpected Push(create) transport error: %v", pErr)
		}
		_ = lockVerdict.ReleaseGuard()
		_ = ptrVerdict.ReleaseLeases(ctx)
		return res
	}
	withBaselineRes := runCreateBranch(feat1, transport.CreationBaselineFunc(func(reference.Name) []reference.Name {
		return []reference.Name{mainRef}
	}))
	if len(withBaselineRes.Commands) != 1 || withBaselineRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("branch creation with historical CreationBaseline should succeed, got %+v", withBaselineRes)
	}
	noBaselineRes := runCreateBranch(feat2, nil)
	if len(noBaselineRes.Commands) != 1 || noBaselineRes.Commands[0].State == transport.CommandStateAppliedOrdinary {
		t.Fatalf("branch creation with empty CreationBaseline must inspect full reachable history and reject missing LFS payload, got %+v", noBaselineRes)
	}
}
