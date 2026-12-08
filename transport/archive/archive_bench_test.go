package archive_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/archive"
)

var benchArchiveResultSink archive.GenerateResult

func buildBenchArchiveTree(b *testing.B, fileCount int) (*memObjectStore, object.Tree, object.Commit) {
	b.Helper()
	store := newMemObjectStore(object.SHA1)
	specs := make([]treeFileSpec, fileCount)
	for i := range fileCount {
		specs[i] = treeFileSpec{
			path: fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", i/20, (i/4)%5, i),
			mode: object.ModeRegular,
			data: bytes.Repeat(fmt.Appendf(nil, "// file %04d line content\n", i), 24),
		}
	}
	tr := mustBuildTree(b, store, specs)
	cm := mustBuildCommit(b, store, tr, nil, 1700000000, "archive bench\n")
	return store, tr, cm
}

func BenchmarkGenerateTarArchive200Files(b *testing.B) {
	ctx := context.Background()
	store, tr, cm := buildBenchArchiveTree(b, 200)

	tarOpts := archive.DefaultGenerateOptions()
	tarOpts.Tree = tr
	tarOpts.Commit = cm
	tarOpts.Objects = store
	tarOpts.Output = io.Discard
	tarOpts.Format = archive.FormatTar
	tarOpts.Prefix = "repo-0.1.0/"

	sample, err := archive.Generate(ctx, tarOpts)
	if err != nil || sample.BytesDelivered <= 0 {
		b.Fatalf("sample Generate(tar): %v", err)
	}

	b.SetBytes(sample.BytesDelivered)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := archive.Generate(ctx, tarOpts)
		if err != nil || len(res.CompletedEntries) == 0 {
			b.Fatalf("Generate(tar): %v", err)
		}
		benchArchiveResultSink = res
	}
}

func BenchmarkGenerateZipArchive200Files(b *testing.B) {
	ctx := context.Background()
	store, tr, cm := buildBenchArchiveTree(b, 200)

	zipOpts := archive.DefaultGenerateOptions()
	zipOpts.Tree = tr
	zipOpts.Commit = cm
	zipOpts.Objects = store
	zipOpts.Output = io.Discard
	zipOpts.Format = archive.FormatZip
	zipOpts.Prefix = "repo-0.1.0/"

	sample, err := archive.Generate(ctx, zipOpts)
	if err != nil || sample.BytesDelivered <= 0 {
		b.Fatalf("sample Generate(zip): %v", err)
	}

	b.SetBytes(sample.BytesDelivered)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := archive.Generate(ctx, zipOpts)
		if err != nil || len(res.CompletedEntries) == 0 {
			b.Fatalf("Generate(zip): %v", err)
		}
		benchArchiveResultSink = res
	}
}
