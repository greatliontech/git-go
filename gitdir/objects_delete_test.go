package gitdir_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFSStoreDeleteSafetyRefusalsAndRetirementOrder(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700090000, 0).UTC()

	mustBlob := func(s string) object.Blob {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(s)))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// 1. Refusal when target is in a .keep pack (without unlinking any co-existing loose copy).
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	keepBlob := mustBlob("delete-keep-protected-blob\n")
	if err := store.LooseStore().Persist(ctx, keepBlob); err != nil {
		t.Fatal(err)
	}
	_, _ = publishBlobPack(t, ctx, store, []string{"delete-keep-protected-blob\n"}, objpack.PackPublishOptions{
		Keep:       true,
		KeepReason: "protected",
		ModTime:    t0,
	})
	if err := store.Delete(ctx, keepBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Delete on .keep pack object = %v, want ErrRemovalRefused", err)
	}
	if hasLoose, lErr := store.LooseStore().Has(ctx, keepBlob.ID()); lErr != nil || !hasLoose {
		t.Fatalf("loose copy must remain intact when Delete is refused by .keep pack: has=%v err=%v", hasLoose, lErr)
	}

	// 2. Refusal when target is in an actively pinned pack (without unlinking loose copy).
	pinDir := filepath.Join(t.TempDir(), "objects")
	pinStore, err := openTestObjects(t, context.Background(), pinDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinStore.Close() }()

	pinBlob := mustBlob("delete-pinned-pack-blob\n")
	if err := pinStore.LooseStore().Persist(ctx, pinBlob); err != nil {
		t.Fatal(err)
	}
	_, _ = publishBlobPack(t, ctx, pinStore, []string{"delete-pinned-pack-blob\n"}, objpack.PackPublishOptions{ModTime: t0})
	sePin, avail, err := pinStore.ReadStoredEntry(ctx, pinBlob.ID())
	if err != nil || !avail {
		t.Fatalf("ReadStoredEntry(pinBlob): avail=%v err=%v", avail, err)
	}
	if err := pinStore.Delete(ctx, pinBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		_ = sePin.Close()
		t.Fatalf("Delete on actively pinned pack object = %v, want ErrRemovalRefused", err)
	}
	_ = sePin.Close()
	if hasLoose, lErr := pinStore.LooseStore().Has(ctx, pinBlob.ID()); lErr != nil || !hasLoose {
		t.Fatalf("loose copy must remain intact when Delete is refused by active pin: has=%v err=%v", hasLoose, lErr)
	}

	// 3. Refusal when target is held in an alternate store (without unlinking local loose copy).
	altDir := filepath.Join(t.TempDir(), "alt-objects")
	altStore, err := openTestObjects(t, context.Background(), altDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = altStore.Close() }()
	altBlob := mustBlob("delete-alternate-held-blob\n")
	if err := altStore.LooseStore().Persist(ctx, altBlob); err != nil {
		t.Fatal(err)
	}
	if err := pinStore.LooseStore().Persist(ctx, altBlob); err != nil {
		t.Fatal(err)
	}
	if _, err := pinStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{{Op: gitdir.AlternateAdd, Path: altDir}}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := pinStore.Delete(ctx, altBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("Delete on alternate-held object = %v, want ErrRemovalRefused", err)
	}
	if hasLoose, lErr := pinStore.LooseStore().Has(ctx, altBlob.ID()); lErr != nil || !hasLoose {
		t.Fatalf("local loose copy must remain intact when Delete is refused by alternate: has=%v err=%v", hasLoose, lErr)
	}
	if _, err := pinStore.EditAlternates(ctx, pinStore.Alternates(), []gitdir.AlternateEdit{{Op: gitdir.AlternateRemove, Path: altDir}}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}

	// 4. Deleting from a packed store updates existing objects/info/packs and retires MIDX.
	keepCompanion := mustBlob("delete-companion-survives\n")
	_, _ = publishBlobPack(t, ctx, pinStore, []string{"delete-pinned-pack-blob\n", "delete-companion-survives\n"}, objpack.PackPublishOptions{ModTime: t0})
	if _, err := pinStore.UpdateInfoPacks(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := pinStore.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := pinStore.Delete(ctx, pinBlob.ID()); err != nil {
		t.Fatalf("Delete(pinBlob) after pin release: %v", err)
	}
	if has, hErr := pinStore.Has(ctx, pinBlob.ID()); hErr != nil || has {
		t.Fatalf("Has(pinBlob) after Delete = (%v, %v), want (false, nil)", has, hErr)
	}
	if has, hErr := pinStore.Has(ctx, keepCompanion.ID()); hErr != nil || !has {
		t.Fatalf("Has(keepCompanion) after Delete = (%v, %v), want (true, nil)", has, hErr)
	}
	infoPacksBytes, err := os.ReadFile(filepath.Join(pinDir, "info", "packs"))
	if err != nil {
		t.Fatal(err)
	}
	currentPacks := pinStore.Packs()
	if len(currentPacks) != 1 || !strings.Contains(string(infoPacksBytes), currentPacks[0].Name()+".pack") {
		t.Fatalf("objects/info/packs not updated after Delete: %q vs packs=%v", string(infoPacksBytes), currentPacks)
	}
	if gotAge, aErr := pinStore.Age(ctx, keepCompanion.ID()); aErr != nil || !gotAge.Equal(t0) {
		t.Fatalf("Age(keepCompanion) after Delete = (%v, %v), want preserved pack ModTime %v", gotAge, aErr, t0)
	}
}
