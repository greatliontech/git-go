package merge_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConflictNoticeOptionsAndFavorPathResolver(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-inputs",
		"REQ-merge-tree-results",
		"REQ-merge-tree-conflict-descriptors",
		"REQ-merge-tree-stage-data",
		"REQ-merge-tree-clean",
		"REQ-merge-tree-detection-policy",
		"REQ-merge-tree-rename-defaults",
		"REQ-merge-tree-directory-policy",
		"REQ-merge-tree-messages",
		"REQ-merge-tree-message-types",
		"REQ-merge-tree-resolver",
		"REQ-merge-tree-resolver-footprint",
	)

	conflictKinds := []merge.ConflictKind{
		merge.ConflictBothModified,
		merge.ConflictModifyDelete,
		merge.ConflictAddAdd,
		merge.ConflictDirectoryFile,
		merge.ConflictMetadata,
	}
	for _, ck := range conflictKinds {
		if !ck.Valid() || ck.String() == "" {
			t.Fatalf("ConflictKind %q invalid", ck)
		}
	}
	if merge.ConflictKind("bogus").Valid() {
		t.Fatalf("bogus ConflictKind reported Valid")
	}

	noticeTypes := []merge.NoticeType{
		merge.NoticeAutoMerging,
		merge.NoticeConflictContents,
		merge.NoticeConflictBinary,
		merge.NoticeConflictFileDirectory,
		merge.NoticeConflictDistinctModes,
		merge.NoticeConflictModifyDelete,
		merge.NoticeConflictRenameRename,
		merge.NoticeConflictRenameCollides,
		merge.NoticeConflictRenameDelete,
		merge.NoticeConflictDirRenameSuggested,
		merge.NoticePathUpdatedDirRename,
		merge.NoticeDirRenameSkippedBothSides,
		merge.NoticeConflictDirRenameFileInWay,
		merge.NoticeConflictDirRenameCollision,
		merge.NoticeConflictDirRenameUnclearSplit,
		merge.NoticeFastForwardingSubmodule,
		merge.NoticeConflictSubmodule,
		merge.NoticeConflictSubmodulePossibleResolve,
		merge.NoticeConflictSubmoduleNotInitialized,
		merge.NoticeConflictSubmoduleNoHistory,
		merge.NoticeConflictSubmoduleMayHaveRewinds,
		merge.NoticeConflictSubmoduleLacksMergeBase,
		merge.NoticeErrorSubmoduleCorrupt,
		merge.NoticeErrorThreeWayContentMergeFailed,
		merge.NoticeErrorObjectWriteFailed,
		merge.NoticeErrorObjectReadFailed,
		merge.NoticeErrorObjectNotABlob,
	}
	if len(noticeTypes) != 27 {
		t.Fatalf("expected 27 NoticeType values, got %d", len(noticeTypes))
	}
	seenNotices := make(map[merge.NoticeType]struct{}, len(noticeTypes))
	for _, nt := range noticeTypes {
		if !nt.Valid() || nt.String() == "" {
			t.Fatalf("NoticeType %q invalid", nt)
		}
		seenNotices[nt] = struct{}{}
	}
	if len(seenNotices) != 27 || merge.NoticeType("CONFLICT (unknown)").Valid() {
		t.Fatalf("NoticeType distinctness/validation check failed")
	}

	for _, dp := range []merge.DirectoryRenamePolicy{
		merge.DirectoryRenamesFalse,
		merge.DirectoryRenamesTrue,
		merge.DirectoryRenamesConflict,
	} {
		if !dp.Valid() || dp.String() == "" {
			t.Fatalf("DirectoryRenamePolicy %v invalid", dp)
		}
	}
	if merge.DirectoryRenamePolicy(99).Valid() {
		t.Fatalf("out-of-range DirectoryRenamePolicy reported Valid")
	}

	defOpts := merge.DefaultTreeOptions()
	if defOpts.DirectoryRenames != merge.DirectoryRenamesConflict ||
		defOpts.MaterializeConflicts ||
		defOpts.Content != merge.DefaultTreeContentOptions() {
		t.Fatalf("DefaultTreeOptions = %+v", defOpts)
	}

	var (
		nilDirInf merge.DirectoryInferencePolicyFunc
		nilRes    merge.PathResolverFunc
		nilRenorm merge.RenormalizerFunc
	)
	ctx := context.Background()
	if _, err := nilDirInf.InferDirectoryRenames(ctx, merge.DirectoryInferenceRequest{}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("nil DirectoryInferencePolicyFunc = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := nilRes.ResolvePaths(ctx, merge.PathResolveRequest{}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("nil PathResolverFunc = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := nilRenorm.Renormalize(ctx, "a", []byte("x")); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("nil RenormalizerFunc = %v, want ErrInvalidMergeOptions", err)
	}

	cache := merge.NewRenameCache()
	if cache == nil {
		t.Fatalf("NewRenameCache returned nil")
	}

	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)

	// FavorPathResolver settles outer modify/delete on favored side, declines inner context,
	// and declines directory-context conflicts.
	oursFav := merge.FavorPathResolver(mergetext.FavorOurs)
	ansInner, err := oursFav.ResolvePaths(ctx, merge.PathResolveRequest{
		Inner:         true,
		AffectedPaths: []string{"a.txt"},
		Conflicts: []merge.Conflict{{
			Path: "a.txt",
			Kind: merge.ConflictModifyDelete,
			Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id2},
		}},
	})
	if err != nil || ansInner.Settled {
		t.Fatalf("FavorPathResolver on Inner = (%+v, %v), want unsettled", ansInner, err)
	}

	ansDF, err := oursFav.ResolvePaths(ctx, merge.PathResolveRequest{
		AffectedPaths:    []string{"a"},
		DirectoryContext: []string{"a"},
		Conflicts: []merge.Conflict{{
			Path: "a",
			Kind: merge.ConflictDirectoryFile,
			Ours: &merge.StageEntry{Path: "a", Mode: object.ModeRegular, ID: id2},
		}},
	})
	if err != nil || ansDF.Settled {
		t.Fatalf("FavorPathResolver on D/F = (%+v, %v), want unsettled", ansDF, err)
	}

	ansKeep, err := oursFav.ResolvePaths(ctx, merge.PathResolveRequest{
		AffectedPaths: []string{"a.txt"},
		Conflicts: []merge.Conflict{{
			Path: "a.txt",
			Kind: merge.ConflictModifyDelete,
			Base: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id1},
			Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id2},
		}},
	})
	if err != nil || !ansKeep.Settled || len(ansKeep.Assignments) != 1 || !ansKeep.Assignments[0].Present || ansKeep.Assignments[0].ID != id2 {
		t.Fatalf("FavorPathResolver(Ours, ModifyDelete keep) = (%+v, %v)", ansKeep, err)
	}

	theirsFav := merge.FavorPathResolver(mergetext.FavorTheirs)
	ansDel, err := theirsFav.ResolvePaths(ctx, merge.PathResolveRequest{
		AffectedPaths: []string{"a.txt"},
		Conflicts: []merge.Conflict{{
			Path: "a.txt",
			Kind: merge.ConflictModifyDelete,
			Base: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id1},
			Ours: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id2},
		}},
	})
	if err != nil || !ansDel.Settled || len(ansDel.Assignments) != 1 || ansDel.Assignments[0].Present {
		t.Fatalf("FavorPathResolver(Theirs, ModifyDelete delete) = (%+v, %v)", ansDel, err)
	}

	// HigherStages returns sorted (Path, Stage) entries.
	res := merge.TreeResult{
		Conflicts: []merge.Conflict{
			{
				Path:   "z.txt",
				Kind:   merge.ConflictBothModified,
				Base:   &merge.StageEntry{Path: "z.txt", Mode: object.ModeRegular, ID: id1},
				Ours:   &merge.StageEntry{Path: "z.txt", Mode: object.ModeRegular, ID: id2},
				Theirs: &merge.StageEntry{Path: "z.txt", Mode: object.ModeRegular, ID: id3},
			},
			{
				Path:   "a.txt",
				Kind:   merge.ConflictAddAdd,
				Ours:   &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id2},
				Theirs: &merge.StageEntry{Path: "a.txt", Mode: object.ModeRegular, ID: id3},
			},
		},
	}
	if res.Clean() || res.TreeID().IsSet() {
		t.Fatalf("conflicted TreeResult with nil Tree reported Clean or set ID")
	}
	stages := res.HigherStages()
	if len(stages) != 5 ||
		stages[0].Path != "a.txt" || stages[0].Stage != 2 ||
		stages[1].Path != "a.txt" || stages[1].Stage != 3 ||
		stages[2].Path != "z.txt" || stages[2].Stage != 1 {
		t.Fatalf("HigherStages = %+v", stages)
	}
}
