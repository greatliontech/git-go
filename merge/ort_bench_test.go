package merge_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
)

func BenchmarkOrtMergeTreesCleanAndContentAndRename(b *testing.B) {
	ctx := context.Background()
	store := newMemObjStore(object.SHA1)

	var sharedLines []string
	for line := range 80 {
		sharedLines = append(sharedLines, fmt.Sprintf("line %03d: shared context\n", line))
	}
	baseFiles := make(map[string]fileSpec, 240)
	oursFiles := make(map[string]fileSpec, 240)
	theirsFiles := make(map[string]fileSpec, 240)

	for i := range 240 {
		p := fmt.Sprintf("pkg_%02d/file_%03d.go", i/20, i)
		content := strings.Join(sharedLines, "") + fmt.Sprintf("// file %d\n", i)
		baseFiles[p] = regFile(content)
		oursFiles[p] = regFile(content)
		theirsFiles[p] = regFile(content)
	}

	// Non-overlapping 3-way content merges across 8 files.
	for k := range 8 {
		p := fmt.Sprintf("pkg_%02d/file_%03d.go", k, k*20)
		oursLines := append([]string(nil), sharedLines...)
		oursLines[2] = "// ours top edit\n"
		theirsLines := append([]string(nil), sharedLines...)
		theirsLines[len(theirsLines)-2] = "// theirs bottom edit\n"
		oursFiles[p] = regFile(strings.Join(oursLines, "") + fmt.Sprintf("// file %d\n", k*20))
		theirsFiles[p] = regFile(strings.Join(theirsLines, "") + fmt.Sprintf("// file %d\n", k*20))
	}

	// Rename on ours + content tweak on theirs.
	renOld := "pkg_05/file_105.go"
	renNew := "pkg_05/renamed_105.go"
	delete(oursFiles, renOld)
	oursFiles[renNew] = baseFiles[renOld]
	theirsLines := append([]string(nil), sharedLines...)
	theirsLines[40] = "// theirs edit on renamed file\n"
	theirsFiles[renOld] = regFile(strings.Join(theirsLines, "") + "// file 105\n")

	baseTree := mustTreeFromFiles(ctx, store, baseFiles)
	oursTree := mustTreeFromFiles(ctx, store, oursFiles)
	theirsTree := mustTreeFromFiles(ctx, store, theirsFiles)
	opts := merge.DefaultTreeOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := merge.Trees(ctx, store, baseTree, oursTree, theirsTree, opts)
		if err != nil {
			b.Fatalf("merge.Trees: %v", err)
		}
		if !res.Clean() {
			b.Fatal("merge.Trees: expected clean merge")
		}
	}
}
