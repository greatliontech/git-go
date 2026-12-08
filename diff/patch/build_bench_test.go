package patch

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/diff"
)

func BenchmarkBuildMultiHunkPatch(b *testing.B) {
	ctx := context.Background()
	_, _, td, _ := buildBenchPatchFixture(b)
	buildOpts := DefaultBuildOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		built, err := Build(ctx, []diff.TreeDifference{td}, buildOpts)
		if err != nil {
			b.Fatalf("Build: %v", err)
		}
		if len(built.Files) == 0 {
			b.Fatal("Build returned 0 files")
		}
	}
}
