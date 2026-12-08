package refreftable_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"pgregory.net/rapid"
)

func TestOpenPhysicalStackSnapshotCorruptPrefixAndUnexaminedEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	insp, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](store)
	if !ok {
		t.Fatal("Store must implement reftable.PhysicalStackInspector via UnwrapAs")
	}

	// Empty stack with no tables.list returns empty snapshot.
	emptySnap, err := insp.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack empty: %v", err)
	}
	if emptySnap.Format != object.SHA1 || len(emptySnap.Tables) != 0 || emptySnap.FailedCorruptTableName != "" || len(emptySnap.UnexaminedPaths) != 0 {
		t.Fatalf("unexpected empty PhysicalStackSnapshot: %+v", emptySnap)
	}
	if err := emptySnap.Close(); err != nil {
		t.Fatalf("emptySnap.Close(): %v", err)
	}

	c1 := testID(object.SHA1, 0x11)
	c2 := testID(object.SHA1, 0x22)
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/a"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, store,
		reference.Update{Name: reference.MustNewName("refs/heads/b"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
	); err != nil {
		t.Fatal(err)
	}

	// Stage unlisted regular file, symlink, and subdirectory (subdirectories and tables.list are excluded).
	unlistedReg := filepath.Join(stackDir, "orphan.tmp")
	if err := os.WriteFile(unlistedReg, []byte("stray"), 0o644); err != nil {
		t.Fatal(err)
	}
	unlistedSym := filepath.Join(stackDir, "dangling.link")
	if err := os.Symlink("nowhere", unlistedSym); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stackDir, "nested-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	snap, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack healthy: %v", err)
	}
	if len(snap.Tables) != 2 || snap.FailedCorruptTableName != "" || snap.FailedCorruptErr != nil || len(snap.RemainingNames) != 0 {
		_ = snap.Close()
		t.Fatalf("unexpected healthy snapshot: %+v", snap)
	}
	wantUnexamined := []string{"dangling.link", "orphan.tmp"}
	if !slices.Equal(snap.UnexaminedPaths, wantUnexamined) {
		_ = snap.Close()
		t.Fatalf("UnexaminedPaths = %v, want %v", snap.UnexaminedPaths, wantUnexamined)
	}
	if err := snap.Close(); err != nil {
		t.Fatalf("snap.Close() first: %v", err)
	}
	if err := snap.Close(); err != nil {
		t.Fatalf("snap.Close() idempotent second: %v", err)
	}

	// Corrupt a middle listed table and append a third valid table: OpenPhysicalStack stops at the corrupt table.
	t3Name := reftable.FormatTableName(3, 3, 0x11223344)
	t3Bytes, err := reftable.WriteTable(object.SHA1, 3, 3, []reftable.RefRecord{{
		Name:        "refs/heads/c",
		UpdateIndex: 3,
		Type:        reftable.RefTypeDirect,
		ID:          c1,
	}}, nil, reftable.DefaultWriterOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, t3Name), t3Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	corruptName := "0x000000000002-0x000000000002-badbad00.ref"
	if err := os.WriteFile(filepath.Join(stackDir, corruptName), []byte("not-a-valid-reftable"), 0o644); err != nil {
		t.Fatal(err)
	}
	listNames := []string{snap.Tables[0].Name, corruptName, t3Name}
	listData, err := reftable.FormatTablesList(listNames)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), listData, 0o644); err != nil {
		t.Fatal(err)
	}

	corruptSnap, err := store.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatalf("OpenPhysicalStack with corrupt table returned error %v, want snapshot with FailedCorruptTableName", err)
	}
	defer func() { _ = corruptSnap.Close() }()
	if len(corruptSnap.Tables) != 1 || corruptSnap.Tables[0].Name != snap.Tables[0].Name {
		t.Fatalf("corruptSnap.Tables = %+v, want [%s]", corruptSnap.Tables, snap.Tables[0].Name)
	}
	if corruptSnap.FailedCorruptTableName != corruptName || !errors.Is(corruptSnap.FailedCorruptErr, reference.ErrCorrupt) {
		t.Fatalf("corruptSnap FailedCorrupt = (%q, %v), want (%q, ErrCorrupt)", corruptSnap.FailedCorruptTableName, corruptSnap.FailedCorruptErr, corruptName)
	}
	if !slices.Equal(corruptSnap.RemainingNames, []string{t3Name}) {
		t.Fatalf("corruptSnap.RemainingNames = %v, want [%s]", corruptSnap.RemainingNames, t3Name)
	}
}

func TestOpenPhysicalStackRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		stackDir := filepath.Join(t.TempDir(), "reftable")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			rt.Fatal(err)
		}
		store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}
		nTables := rapid.IntRange(0, 4).Draw(rt, "nTables")
		for i := range nTables {
			name := reference.MustNewName("refs/heads/b" + string(rune('a'+i)))
			if err := reference.Apply(ctx, store, reference.Update{
				Name: name,
				New:  reference.SetDirect(testID(object.SHA1, byte(i+1))),
			}); err != nil {
				rt.Fatal(err)
			}
		}
		nExtras := rapid.IntRange(0, 3).Draw(rt, "nExtras")
		var wantExtra []string
		for i := range nExtras {
			base := "extra_" + string(rune('a'+i)) + ".junk"
			p := filepath.Join(stackDir, base)
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				rt.Fatal(err)
			}
			wantExtra = append(wantExtra, base)
		}
		slices.Sort(wantExtra)

		snap, err := store.OpenPhysicalStack(ctx)
		if err != nil {
			rt.Fatalf("OpenPhysicalStack: %v", err)
		}
		defer func() { _ = snap.Close() }()
		if len(snap.Tables) != nTables {
			rt.Fatalf("len(Tables) = %d, want %d", len(snap.Tables), nTables)
		}
		if !slices.Equal(snap.UnexaminedPaths, wantExtra) {
			rt.Fatalf("UnexaminedPaths = %v, want %v", snap.UnexaminedPaths, wantExtra)
		}
	})
}
