package git_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

var benchRootCopyResultSink git.CopyResult

func BenchmarkCopy1000Commits1000FilesToMemStores(b *testing.B) {
	ctx := context.Background()
	srcDir := buildBenchRoot1000Commit1000FileRepo(b)
	src := remote.FromDir(srcDir)
	copyOpts := git.DefaultCopyOptions()

	dstObjs := make([]*objmem.Store, b.N)
	dstRefs := make([]*refmem.Store, b.N)
	for i := range b.N {
		var err error
		dstObjs[i], err = objmem.New(object.SHA1, objmem.DefaultOptions())
		if err != nil {
			b.Fatalf("objmem.New: %v", err)
		}
		dstRefs[i], err = refmem.New(object.SHA1, refmem.DefaultOptions())
		if err != nil {
			b.Fatalf("refmem.New: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		res, err := git.Copy(ctx, src, remote.ToStores(dstObjs[i], dstRefs[i]), copyOpts)
		if err != nil {
			b.Fatalf("git.Copy: %v", err)
		}
		benchRootCopyResultSink = res
	}
}
