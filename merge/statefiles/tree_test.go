package statefiles_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge/statefiles"
	"pgregory.net/rapid"
)

func TestEntryKindAndStateTreeContract(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind  statefiles.EntryKind
		valid bool
		name  string
	}{
		{0, false, "unknown"},
		{statefiles.EntryRegular, true, "regular"},
		{statefiles.EntryDir, true, "dir"},
		{statefiles.EntrySymlink, true, "symlink"},
		{statefiles.EntryOther, true, "other"},
		{statefiles.EntryKind(99), false, "unknown"},
	}
	for _, tc := range cases {
		if tc.kind.Valid() != tc.valid {
			t.Fatalf("EntryKind(%d).Valid() = %v, want %v", tc.kind, tc.kind.Valid(), tc.valid)
		}
		if tc.kind.String() != tc.name {
			t.Fatalf("EntryKind(%d).String() = %q, want %q", tc.kind, tc.kind.String(), tc.name)
		}
	}

	ctx := context.Background()
	var tree statefiles.StateTree = newMemStateTree()
	if _, err := tree.Lstat(ctx, "missing"); !errors.Is(err, statefiles.ErrNoEntry) {
		t.Fatalf("Lstat(missing) = %v, want ErrNoEntry", err)
	}
	if _, err := tree.ReadFile(ctx, "missing"); !errors.Is(err, statefiles.ErrNoEntry) {
		t.Fatalf("ReadFile(missing) = %v, want ErrNoEntry", err)
	}
	if _, err := tree.ReadDir(ctx, "missing"); !errors.Is(err, statefiles.ErrNoEntry) {
		t.Fatalf("ReadDir(missing) = %v, want ErrNoEntry", err)
	}

	var wtree statefiles.WritableStateTree = newMemStateTree()
	if err := wtree.MkdirAll(ctx, "sequencer"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	lk, err := wtree.AcquireLock(ctx, "sequencer/todo", 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if _, err := wtree.AcquireLock(ctx, "sequencer/todo", 0); !errors.Is(err, statefiles.ErrLockHeld) {
		t.Fatalf("second AcquireLock = %v, want ErrLockHeld", err)
	}
	_, _ = lk.Write([]byte("pick 1111111 a\n"))
	if err := lk.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestMemStateTreeIsolationRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		mt := newMemStateTree()
		name := rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "name")
		payload := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "payload")

		mt.putBytes("rebase-merge/"+name, payload)
		info, err := mt.Lstat(ctx, "rebase-merge/"+name)
		if err != nil {
			rt.Fatalf("Lstat: %v", err)
		}
		if info.Name != name || info.Kind != statefiles.EntryRegular || info.Size != int64(len(payload)) {
			rt.Fatalf("EntryInfo = %+v", info)
		}
		got, err := mt.ReadFile(ctx, "rebase-merge/"+name)
		if err != nil || !bytes.Equal(got, payload) {
			rt.Fatalf("ReadFile = (%v, %v), want %v", got, err, payload)
		}
		if len(got) > 0 {
			got[0] ^= 0xff
			again, _ := mt.ReadFile(ctx, "rebase-merge/"+name)
			if !bytes.Equal(again, payload) {
				rt.Fatalf("ReadFile returned aliased buffer")
			}
		}
	})
}
