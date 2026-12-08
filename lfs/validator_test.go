package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestResolvablePointerValidator(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-ordinary-blob",
		"REQ-lfs-pointer-validator",
		"REQ-lfs-pointer-validator-check",
		"REQ-lfs-zero-payload",
		"REQ-lfs-miss-private",
	)

	ctx := context.Background()
	rawObjs := newTier1MemObjStore(object.SHA1)
	payloads := newTier1TestPayloadStore()
	repo1 := lfs.NewRepositoryID("repo-1")
	repo2 := lfs.NewRepositoryID("repo-2")
	alice := lfs.NewPrincipalID("uid:alice")
	bob := lfs.NewPrincipalID("uid:bob")

	payloadBytes := []byte("large media asset bytes\n")
	pairA, err := lfs.HashBytes(payloadBytes)
	if err != nil {
		t.Fatal(err)
	}
	ptrBytesA, err := lfs.EncodePointer(pairA.OID, pairA.Size, nil)
	if err != nil {
		t.Fatal(err)
	}
	ptrBlobA, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrBytesA))
	zeroPtrBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("version "+lfs.VersionSpecV1+"\noid "+lfs.EmptyPayloadOID().Prefixed()+"\nsize 0\n"))
	plainBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ordinary readme\n"))

	// 1. Default object store persists pointer blobs without LFS checks (`REQ-lfs-ordinary-blob`).
	unwrappedStore := newTier1MemObjStore(object.SHA1)
	if err := unwrappedStore.Persist(ctx, ptrBlobA); err != nil {
		t.Fatalf("default object store must admit pointer as ordinary blob, got %v", err)
	}

	// 2. InspectBlobPointer identifies valid LFS pointers and ignores ordinary blobs.
	gotPtr, isPtr, err := lfs.InspectBlobPointer(ctx, ptrBlobA)
	if err != nil || !isPtr || gotPtr.Pair() != pairA {
		t.Fatalf("InspectBlobPointer(ptrBlobA) = (%+v, %v, %v)", gotPtr, isPtr, err)
	}
	if _, isPlainPtr, err := lfs.InspectBlobPointer(ctx, plainBlob); err != nil || isPlainPtr {
		t.Fatalf("InspectBlobPointer(plainBlob) = (%v, %v), want (false, nil)", isPlainPtr, err)
	}

	// 3. `object.WrapValidator` with `NewResolvablePointerValidator` (`REQ-lfs-pointer-validator`, `REQ-lfs-pointer-validator-check`, `REQ-lfs-zero-payload`, `REQ-lfs-miss-private`).
	// Pass ONLY `Availability` + `Repo` (without explicit `Presence`) to verify `UnwrapPayloadAs[PayloadPresence]` fallback!
	t0 := time.Unix(1700000000, 0).UTC()
	if _, err := payloads.UploadAvailablePayload(ctx, repo2, bob, bytes.NewReader(payloadBytes), pairA, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatal(err)
	}
	valRepo1, err := lfs.NewResolvablePointerValidator(lfs.ResolvablePointerValidatorOptions{
		Availability: payloads,
		Repo:         repo1,
	})
	if err != nil {
		t.Fatal(err)
	}
	checkedObjs := object.WrapValidator(rawObjs, valRepo1)
	if err := checkedObjs.Persist(ctx, plainBlob, zeroPtrBlob); err != nil {
		t.Fatalf("plain and zero-size pointer blobs must pass validator, got %v", err)
	}
	err = checkedObjs.Persist(ctx, ptrBlobA)
	var missErr *lfs.PayloadMissingError
	if !errors.Is(err, lfs.ErrPayloadMissing) || errors.Is(err, lfs.ErrPayloadUnavailable) || !errors.As(err, &missErr) {
		t.Fatalf("expected client-safe *PayloadMissingError for cross-repo unavailable payload, got %v", err)
	}
	if unav, reason := missErr.HostPrivateUnavailable(); !unav || reason == "" {
		t.Fatalf("expected HostPrivateUnavailable() == true via UnwrapPayloadAs[PayloadPresence], got (%v, %q)", unav, reason)
	}

	if _, err := payloads.UploadAvailablePayload(ctx, repo1, alice, bytes.NewReader(payloadBytes), pairA, lfs.DefaultIOBounds(), t0); err != nil {
		t.Fatal(err)
	}
	if err := checkedObjs.Persist(ctx, ptrBlobA); err != nil {
		t.Fatalf("Persist(ptrBlobA) after repo1 upload failed: %v", err)
	}
}
