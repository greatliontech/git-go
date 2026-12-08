package index_test

import (
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustIndexID(t testing.TB, format object.Format, b byte) object.ID {
	t.Helper()
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = b + byte(i)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func TestCollectObjectRootsEntriesStagesSparseDirsAndCacheTree(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-object-walk-index-roots")

	if got := index.CollectObjectRoots(nil, nil); len(got) != 0 {
		t.Fatalf("CollectObjectRoots(nil, nil) = %v, want empty", got)
	}

	bReg := mustIndexID(t, object.SHA1, 1)
	bExec := mustIndexID(t, object.SHA1, 2)
	bSym := mustIndexID(t, object.SHA1, 3)
	bSub := mustIndexID(t, object.SHA1, 4)
	bOurs := mustIndexID(t, object.SHA1, 5)
	bTheirs := mustIndexID(t, object.SHA1, 6)
	tSparse := mustIndexID(t, object.SHA1, 7)
	tRoot := mustIndexID(t, object.SHA1, 8)
	tChild := mustIndexID(t, object.SHA1, 9)
	tLinked := mustIndexID(t, object.SHA1, 10)
	bLinked := mustIndexID(t, object.SHA1, 11)

	snap1, err := index.NewFromOrderedEntriesWithOptions(object.SHA1, []index.Entry{
		{Path: "a/exec.sh", Mode: object.ModeExecutable, ID: bExec, Stage: index.StageMerged},
		{Path: "conflict.txt", Mode: object.ModeRegular, ID: bOurs, Stage: index.StageOurs},
		{Path: "conflict.txt", Mode: object.ModeRegular, ID: bTheirs, Stage: index.StageTheirs},
		{Path: "link", Mode: object.ModeSymlink, ID: bSym, Stage: index.StageMerged},
		{Path: "readme.md", Mode: object.ModeRegular, ID: bReg, Stage: index.StageMerged},
		{Path: "sparse-dir/", Mode: object.ModeDir, ID: tSparse, Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "submod", Mode: object.ModeGitlink, ID: bSub, Stage: index.StageMerged},
	}, index.OrderedOptions{AllowSparseDirs: true})
	if err != nil {
		t.Fatalf("NewFromOrderedEntriesWithOptions: %v", err)
	}

	// Root cache-tree invalidated (-1), child "a" valid, child "invalid" (-1) with valid grandchild "leaf".
	snap1.SetCacheTree(&index.CacheTree{
		EntryCount: -1,
		Subtrees: []index.CacheTreeSubtree{
			{Name: "a", Tree: &index.CacheTree{EntryCount: 1, ID: tChild}},
			{
				Name: "inv",
				Tree: &index.CacheTree{
					EntryCount: -1,
					Subtrees: []index.CacheTreeSubtree{
						{Name: "leaf", Tree: &index.CacheTree{EntryCount: 2, ID: tRoot}},
					},
				},
			},
		},
	})

	snap2 := index.New(object.SHA1)
	if err := snap2.Set(index.Entry{Path: "wt2.txt", Mode: object.ModeRegular, ID: bLinked, Stage: index.StageMerged}); err != nil {
		t.Fatalf("snap2.Set: %v", err)
	}
	snap2.SetCacheTree(&index.CacheTree{EntryCount: 1, ID: tLinked})

	got := index.CollectObjectRoots(nil, snap1, nil, snap2)
	want := []index.ObjectRoot{
		{ID: bExec, Kind: object.KindBlob, Mode: object.ModeExecutable, Path: "a/exec.sh"},
		{ID: bOurs, Kind: object.KindBlob, Mode: object.ModeRegular, Path: "conflict.txt"},
		{ID: bTheirs, Kind: object.KindBlob, Mode: object.ModeRegular, Path: "conflict.txt"},
		{ID: bSym, Kind: object.KindBlob, Mode: object.ModeSymlink, Path: "link"},
		{ID: bReg, Kind: object.KindBlob, Mode: object.ModeRegular, Path: "readme.md"},
		{ID: tSparse, Kind: object.KindTree, Mode: object.ModeDir, Path: "sparse-dir"},
		{ID: tChild, Kind: object.KindTree, Mode: object.ModeDir, Path: "a"},
		{ID: tRoot, Kind: object.KindTree, Mode: object.ModeDir, Path: "inv/leaf"},
		{ID: bLinked, Kind: object.KindBlob, Mode: object.ModeRegular, Path: "wt2.txt"},
		{ID: tLinked, Kind: object.KindTree, Mode: object.ModeDir, Path: ""},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CollectObjectRoots =\n  %v\nwant\n  %v", got, want)
	}
}

func TestCollectObjectRootsSubmoduleExclusionRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-object-walk-index-roots")

	rapid.Check(t, func(rt *rapid.T) {
		idx := index.New(object.SHA1)
		n := rapid.IntRange(0, 8).Draw(rt, "n")
		var expectedBlobs int
		for i := range n {
			mode := rapid.SampledFrom([]object.Mode{
				object.ModeRegular,
				object.ModeExecutable,
				object.ModeSymlink,
				object.ModeGitlink,
			}).Draw(rt, "mode")
			id := mustIndexID(t, object.SHA1, byte(i+1))
			p := string(rune('a'+i)) + ".item"
			if err := idx.Set(index.Entry{Path: p, Mode: mode, ID: id, Stage: index.StageMerged}); err != nil {
				rt.Fatalf("Set(%s): %v", p, err)
			}
			if mode != object.ModeGitlink {
				expectedBlobs++
			}
		}
		roots := index.CollectObjectRoots(idx)
		if len(roots) != expectedBlobs {
			rt.Fatalf("len(roots) = %d, want %d", len(roots), expectedBlobs)
		}
		for _, r := range roots {
			if r.Mode == object.ModeGitlink || r.Kind != object.KindBlob {
				rt.Fatalf("unexpected root %+v", r)
			}
		}
	})
}
