package lfsmem_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMemStorePutGetAvailabilityDeduplicationRetentionAndIncompleteResume(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-store-seam",
		"REQ-lfs-store-forms",
		"REQ-lfs-put",
		"REQ-lfs-store-bounds",
		"REQ-lfs-get",
		"REQ-lfs-has",
		"REQ-lfs-put-atomic",
		"REQ-lfs-association",
		"REQ-lfs-uploader",
		"REQ-lfs-identity-life",
		"REQ-lfs-single-repository",
		"REQ-lfs-store-owner",
		"REQ-lfs-delete",
		"REQ-lfs-upload-root",
		"REQ-lfs-expiry",
		"REQ-lfs-transfer-server-duplicate",
		"REQ-lfs-transfer-basic-resume",
		"REQ-lfs-transfer-basic-resume-guarantee",
	)

	ctx := context.Background()
	s := lfsmem.New(lfsmem.DefaultOptions())

	repoA := lfs.NewRepositoryID("repo-A")
	repoARecreated := lfs.NewRepositoryID("repo-A-new-uuid")
	alice := lfs.NewPrincipalID("uid:alice")
	bob := lfs.NewPrincipalID("uid:bob")
	t0 := time.Unix(1700000000, 0).UTC()

	content := []byte("shared binary media payload\n")
	pair, err := lfs.HashBytes(content)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Upload for repoA by alice establishes availability, uploader, and pending-upload root (`REQ-lfs-association`, `REQ-lfs-uploader`, `REQ-lfs-upload-root`).
	up1, err := s.UploadAvailablePayload(ctx, repoA, alice, bytes.NewReader(content), pair, lfs.DefaultIOBounds(), t0)
	if err != nil || up1.AlreadyExisted || !up1.AvailabilityRecorded || up1.PendingRootID == "" {
		t.Fatalf("UploadAvailablePayload(alice) = (%+v, %v)", up1, err)
	}

	// 2. Duplicate upload with CORRUPT body must STILL hash every byte and fail as ErrPayloadCorrupt even though `pair` is already stored (`REQ-lfs-put`, `REQ-lfs-transfer-server-duplicate`)!
	corruptBody := bytes.Clone(content)
	corruptBody[len(corruptBody)-1] = 'X'
	if _, err := s.UploadAvailablePayload(ctx, repoARecreated, bob, bytes.NewReader(corruptBody), pair, lfs.DefaultIOBounds(), t0); !errors.Is(err, lfs.ErrPayloadCorrupt) {
		t.Fatalf("duplicate upload with corrupt body = %v, want ErrPayloadCorrupt", err)
	}
	// Recreated repository identity must NOT receive availability from shared-store presence (`REQ-lfs-identity-life`, `REQ-lfs-association`)!
	if avail, err := s.HasAvailability(ctx, repoARecreated, pair); err != nil || avail {
		t.Fatalf("recreated repo identity must not inherit availability: (%v, %v)", avail, err)
	}

	// Second verified upload to repoA by bob retains BOTH uploader identities (`REQ-lfs-uploader`).
	up2, err := s.UploadAvailablePayload(ctx, repoA, bob, bytes.NewReader(content), pair, lfs.DefaultIOBounds(), t0.Add(time.Minute))
	if err != nil || !up2.AlreadyExisted {
		t.Fatalf("UploadAvailablePayload(bob) = (%+v, %v)", up2, err)
	}
	rec, ok, err := s.Availability(ctx, repoA, pair)
	if err != nil || !ok || !slices.Equal(rec.Uploaders, []lfs.PrincipalID{alice, bob}) {
		t.Fatalf("expected uploaders [alice, bob], got (%+v, %v, %v)", rec, ok, err)
	}

	// OpenPayload yields exact verified bytes (`REQ-lfs-get`).
	rc, err := s.OpenPayload(ctx, pair, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(gotBytes, content) {
		t.Fatalf("OpenPayload = (%q, %v)", gotBytes, err)
	}

	// OpenPayloadRange yields exact subrange without cloning or whole-file read (`REQ-lfs-transfer-server-download`).
	rangeRC, err := s.OpenPayloadRange(ctx, pair, 7, 6, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatalf("OpenPayloadRange: %v", err)
	}
	gotRange, err := io.ReadAll(rangeRC)
	_ = rangeRC.Close()
	if err != nil || !bytes.Equal(gotRange, content[7:13]) {
		t.Fatalf("OpenPayloadRange = (%q, %v), want %q", gotRange, err, content[7:13])
	}
	if _, err := s.OpenPayloadRange(ctx, pair, pair.Size-2, 5, lfs.DefaultIOBounds()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("OpenPayloadRange(out of bounds) = %v, want ErrInvalidOptions", err)
	}

	// 3. Exclusive incomplete download lease (`REQ-lfs-transfer-basic-resume`, `REQ-lfs-transfer-basic-resume-guarantee`).
	resumeContent := []byte("0123456789abcdef")
	resumePair, _ := lfs.HashBytes(resumeContent)
	lease1, claimed, err := s.ClaimIncomplete(ctx, resumePair.OID)
	if err != nil || !claimed {
		t.Fatalf("ClaimIncomplete(1) = (%v, %v)", claimed, err)
	}
	// Concurrent claim while held returns claimed=false!
	if _, claimed2, err := s.ClaimIncomplete(ctx, resumePair.OID); err != nil || claimed2 {
		t.Fatalf("concurrent ClaimIncomplete must return claimed=false, got (%v, %v)", claimed2, err)
	}
	_, _ = lease1.Write(resumeContent[:8])
	if err := lease1.CloseRetain(); err != nil {
		t.Fatal(err)
	}
	// Incomplete bytes are NOT visible as completed payload (`REQ-lfs-transfer-basic-resume-guarantee`)!
	if has, _ := s.HasPayload(ctx, resumePair); has {
		t.Fatalf("incomplete download must not appear as completed payload")
	}
	// Resume in a second call!
	lease2, claimed, err := s.ClaimIncomplete(ctx, resumePair.OID)
	if err != nil || !claimed || lease2.Size() != 8 {
		t.Fatalf("ClaimIncomplete(resume) = (size=%d, claimed=%v, err=%v)", lease2.Size(), claimed, err)
	}
	_, _ = lease2.Write(resumeContent[8:])
	if _, err := lease2.PublishVerified(ctx, resumePair, lfs.DefaultIOBounds()); err != nil {
		t.Fatalf("PublishVerified: %v", err)
	}
	if has, _ := s.HasPayload(ctx, resumePair); !has {
		t.Fatalf("expected completed payload after PublishVerified")
	}

	// 4. Single-repository server mode (`REQ-lfs-single-repository`, `REQ-lfs-store-owner`).
	single := lfsmem.New(lfsmem.Options{OwningRepository: repoA})

	if gotOwner, ok := single.OwningRepository(); !ok || gotOwner != repoA {
		t.Fatalf("OwningRepository = (%q, %v), want (%q, true)", gotOwner, ok, repoA)
	}
	if _, err := single.PutPayload(ctx, bytes.NewReader(content), lfs.DefaultPutPayloadOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("local cache write into single-repo store expected ErrInvalidOptions, got %v", err)
	}
	if _, err := single.HasAvailability(ctx, repoARecreated, pair); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("mismatched owner repo expected ErrInvalidOptions, got %v", err)
	}

	// 5. Reentrant RunUnderCollectionLock allows DeletePayload, ExpirePendingRoots, and nested RunUnderCollectionLock on lctx without self-deadlock (`REQ-lfs-retention-fenced`).
	reentContent := []byte("reentrant-collection-lock-payload\n")
	reentPair, _ := lfs.HashBytes(reentContent)
	if _, err := s.PutPayload(ctx, bytes.NewReader(reentContent), lfs.DefaultPutPayloadOptions()); err != nil {
		t.Fatalf("PutPayload(reentrant): %v", err)
	}
	if err := s.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
		return s.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
			if _, expErr := s.ExpirePendingRoots(innerCtx, t0.Add(time.Hour)); expErr != nil {
				return expErr
			}
			delRes, delErr := s.DeletePayload(innerCtx, reentPair, lfs.DefaultDeletePayloadOptions())
			if delErr != nil || delRes.Outcome != lfs.DeleteRemoved {
				t.Fatalf("DeletePayload inside RunUnderCollectionLock = (%+v, %v), want DeleteRemoved", delRes, delErr)
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("reentrant RunUnderCollectionLock: %v", err)
	}

	// Nil receiver guards.
	var nilStore *lfsmem.Store
	if _, err := nilStore.HasPayload(ctx, pair); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil Store.HasPayload expected ErrInvalidOptions, got %v", err)
	}
}

func TestMemStoreRapidDifferentialModel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-put",
		"REQ-lfs-get",
		"REQ-lfs-has",
		"REQ-lfs-association",
		"REQ-lfs-delete",
		"REQ-lfs-retention-fenced",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		store := lfsmem.New(lfsmem.DefaultOptions())

		repos := []lfs.RepositoryID{lfs.NewRepositoryID("r0"), lfs.NewRepositoryID("r1")}
		principals := []lfs.PrincipalID{lfs.NewPrincipalID("p0"), lfs.NewPrincipalID("p1")}
		now := time.Unix(1700000000, 0).UTC()

		stored := make(map[lfs.PayloadPair][]byte)
		seenPairs := make(map[lfs.PayloadPair]bool)
		avail := make(map[lfs.RepositoryID]map[lfs.PayloadPair]bool)
		leases := make(map[lfs.RetentionLeaseID]lfs.PayloadPair)
		pending := make(map[string]lfs.PayloadPair)
		cmpPair := func(a, b lfs.PayloadPair) int {
			if c := cmp.Compare(a.OID.Hex(), b.OID.Hex()); c != 0 {
				return c
			}
			return cmp.Compare(a.Size, b.Size)
		}

		// Zero-byte payload is universally present and available (`REQ-lfs-zero-payload`).
		emptyPair, err := lfs.HashBytes(nil)
		if err != nil {
			rt.Fatal(err)
		}
		if has, err := store.HasPayload(ctx, emptyPair); err != nil || !has {
			rt.Fatalf("HasPayload(empty) = (%v, %v)", has, err)
		}
		if av, err := store.HasAvailability(ctx, repos[0], emptyPair); err != nil || !av {
			rt.Fatalf("HasAvailability(empty) = (%v, %v)", av, err)
		}

		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for range steps {
			op := rapid.IntRange(0, 4).Draw(rt, "op")
			switch op {
			case 0: // UploadAvailablePayload
				payload := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(rt, "payload")
				pair, err := lfs.HashBytes(payload)
				if err != nil {
					rt.Fatal(err)
				}
				_, wasStored := stored[pair]
				repo := repos[rapid.IntRange(0, len(repos)-1).Draw(rt, "repo")]
				princ := principals[rapid.IntRange(0, len(principals)-1).Draw(rt, "princ")]
				res, err := store.UploadAvailablePayload(ctx, repo, princ, bytes.NewReader(payload), pair, lfs.DefaultIOBounds(), now)
				if err != nil {
					rt.Fatalf("UploadAvailablePayload: %v", err)
				}
				if res.AlreadyExisted != wasStored {
					rt.Fatalf("UploadAvailablePayload(%v) AlreadyExisted = %v, want %v", pair, res.AlreadyExisted, wasStored)
				}
				stored[pair] = bytes.Clone(payload)
				seenPairs[pair] = true
				if avail[repo] == nil {
					avail[repo] = make(map[lfs.PayloadPair]bool)
				}
				avail[repo][pair] = true
				if _, already := pending[res.PendingRootID]; !already && res.PendingRootID != "" {
					pending[res.PendingRootID] = pair
				}
			case 1: // AcquireRetentionLease on any stored pair
				if len(stored) == 0 {
					continue
				}
				pairs := make([]lfs.PayloadPair, 0, len(stored))
				for p := range stored {
					pairs = append(pairs, p)
				}
				slices.SortFunc(pairs, cmpPair)
				target := pairs[rapid.IntRange(0, len(pairs)-1).Draw(rt, "leaseTarget")]
				lease, err := store.AcquireRetentionLease(ctx, repos[0], []lfs.PayloadPair{target}, now)
				if err != nil || lease.ID == "" {
					rt.Fatalf("AcquireRetentionLease(%v) = (%+v, %v)", target, lease, err)
				}
				leases[lease.ID] = target
			case 2: // ReleaseRetentionLease
				if len(leases) == 0 {
					continue
				}
				leaseIDs := make([]lfs.RetentionLeaseID, 0, len(leases))
				for lid := range leases {
					leaseIDs = append(leaseIDs, lid)
				}
				slices.Sort(leaseIDs)
				lid := leaseIDs[rapid.IntRange(0, len(leaseIDs)-1).Draw(rt, "releaseIdx")]
				if err := store.ReleaseRetentionLease(ctx, lid); err != nil {
					rt.Fatalf("ReleaseRetentionLease: %v", err)
				}
				delete(leases, lid)
			case 3: // WithdrawPendingRoot
				if len(pending) == 0 {
					continue
				}
				pids := make([]string, 0, len(pending))
				for pid := range pending {
					pids = append(pids, pid)
				}
				slices.Sort(pids)
				pid := pids[rapid.IntRange(0, len(pids)-1).Draw(rt, "withdrawIdx")]
				if err := store.WithdrawPendingRoot(ctx, pid); err != nil {
					rt.Fatalf("WithdrawPendingRoot: %v", err)
				}
				delete(pending, pid)
			case 4: // DeletePayload (honoring active leases, pending roots, and already-absent pairs)
				if len(seenPairs) == 0 {
					continue
				}
				pairs := make([]lfs.PayloadPair, 0, len(seenPairs))
				for p := range seenPairs {
					pairs = append(pairs, p)
				}
				slices.SortFunc(pairs, cmpPair)
				target := pairs[rapid.IntRange(0, len(pairs)-1).Draw(rt, "deleteTarget")]
				_, isStored := stored[target]
				protected := false
				for _, lp := range leases {
					if lp == target {
						protected = true
					}
				}
				for _, pp := range pending {
					if pp == target {
						protected = true
					}
				}
				res, err := store.DeletePayload(ctx, target, lfs.DefaultDeletePayloadOptions())
				if err != nil {
					rt.Fatalf("DeletePayload: %v", err)
				}
				switch {
				case !isStored:
					if res.Outcome != lfs.DeleteAlreadyAbsent || res.RemovedAssociations != 0 {
						rt.Fatalf("expected DeleteAlreadyAbsent with 0 removed assocs, got %+v", res)
					}
				case protected:
					if res.Outcome != lfs.DeleteRetainedProtected || res.RemovedAssociations != 0 {
						rt.Fatalf("expected DeleteRetainedProtected with 0 removed assocs, got %+v", res)
					}
				default:
					wantRemoved := 0
					for _, r := range repos {
						if avail[r][target] {
							wantRemoved++
						}
					}
					if res.Outcome != lfs.DeleteRemoved || res.RemovedAssociations != wantRemoved {
						rt.Fatalf("expected DeleteRemoved with %d removed assocs, got %+v", wantRemoved, res)
					}
					delete(stored, target)
					for _, r := range repos {
						delete(avail[r], target)
					}
				}
			}

			verifyPairs := make([]lfs.PayloadPair, 0, len(stored))
			for pair := range stored {
				verifyPairs = append(verifyPairs, pair)
			}
			slices.SortFunc(verifyPairs, cmpPair)
			gotStored, err := store.StoredPayloads(ctx)
			if err != nil {
				rt.Fatalf("StoredPayloads: %v", err)
			}
			if !slices.Equal(gotStored, verifyPairs) {
				rt.Fatalf("StoredPayloads = %v, want %v", gotStored, verifyPairs)
			}

			allSeen := make([]lfs.PayloadPair, 0, len(seenPairs))
			for pair := range seenPairs {
				allSeen = append(allSeen, pair)
			}
			slices.SortFunc(allSeen, cmpPair)
			for _, pair := range allSeen {
				want, isStored := stored[pair]
				has, err := store.HasPayload(ctx, pair)
				if err != nil || has != isStored {
					rt.Fatalf("HasPayload(%v) = (%v, %v), want %v", pair, has, err, isStored)
				}
				rc, err := store.OpenPayload(ctx, pair, lfs.DefaultIOBounds())
				if !isStored {
					if rc != nil {
						_ = rc.Close()
					}
					if !errors.Is(err, lfs.ErrPayloadMissing) {
						rt.Fatalf("OpenPayload(%v) on deleted pair = %v, want ErrPayloadMissing", pair, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("OpenPayload(%v): %v", pair, err)
					}
					got, err := io.ReadAll(rc)
					_ = rc.Close()
					if err != nil || !bytes.Equal(got, want) {
						rt.Fatalf("OpenPayload(%v) mismatch", pair)
					}
				}
				for _, r := range repos {
					wantAv := isStored && avail[r][pair]
					gotAvail, err := store.HasAvailability(ctx, r, pair)
					if err != nil || gotAvail != wantAv {
						rt.Fatalf("HasAvailability(%s, %v) = (%v, %v), want %v", r, pair, gotAvail, err, wantAv)
					}
					gotLookup, lookOK, lookErr := store.LookupAvailableByOID(ctx, r, pair.OID)
					if lookErr != nil || lookOK != wantAv || (lookOK && gotLookup != pair) {
						rt.Fatalf("LookupAvailableByOID(%s, %s) = (%v, %v, %v), want ok=%v", r, pair.OID.Hex(), gotLookup, lookOK, lookErr, wantAv)
					}
				}
			}
		}
	})
}

func TestMemRunUnderCollectionLockNestedSpanSerialization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := lfsmem.New(lfsmem.DefaultOptions())
	repoA := lfs.NewRepositoryID("org/mem-reentrant")
	alice := lfs.NewPrincipalID("uid:alice")
	payload := []byte("nested-mem-collection-lock-payload")
	pair, _ := lfs.HashBytes(payload)
	t0 := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)

	var nestedDone atomic.Bool
	var escapedCtx context.Context
	childEntered := make(chan struct{})
	outerFnReturned := make(chan struct{})
	allowChildExit := make(chan struct{})
	childDone := make(chan error, 1)
	outerDone := make(chan error, 1)

	go func() {
		outerDone <- st.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
			escapedCtx = lctx
			defer close(outerFnReturned)
			if err := st.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
				_, pErr := st.UploadAvailablePayload(innerCtx, repoA, alice, bytes.NewReader(payload), pair, lfs.DefaultIOBounds(), t0)
				return pErr
			}); err != nil {
				return err
			}
			go func() {
				childDone <- st.RunUnderCollectionLock(lctx, func(innerCtx context.Context) error {
					close(childEntered)
					<-allowChildExit
					root, rErr := st.RegisterPendingRoot(innerCtx, repoA, pair, t0)
					if rErr != nil {
						return rErr
					}
					if err := st.RunUnderCollectionLock(innerCtx, func(grandCtx context.Context) error {
						return st.WithdrawPendingRoot(grandCtx, root.ID)
					}); err != nil {
						return err
					}
					nestedDone.Store(true)
					return nil
				})
			}()
			<-childEntered
			return nil
		})
	}()
	<-childEntered
	<-outerFnReturned
	select {
	case err := <-outerDone:
		t.Fatalf("outer RunUnderCollectionLock returned (%v) while nested child span was still active", err)
	default:
	}
	close(allowChildExit)
	if err := <-childDone; err != nil {
		t.Fatalf("child RunUnderCollectionLock: %v", err)
	}
	if err := <-outerDone; err != nil {
		t.Fatalf("outer RunUnderCollectionLock: %v", err)
	}
	if !nestedDone.Load() {
		t.Fatal("nestedDone = false after outer RunUnderCollectionLock returned")
	}
	if root, err := st.RegisterPendingRoot(escapedCtx, repoA, pair, t0); err != nil {
		t.Fatalf("post-drain RegisterPendingRoot(escapedCtx): %v", err)
	} else if err := st.WithdrawPendingRoot(ctx, root.ID); err != nil {
		t.Fatalf("post-drain WithdrawPendingRoot: %v", err)
	}
}
