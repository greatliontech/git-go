package bundle_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/bundle"
)

var (
	benchBundleWriteSink    bundle.WriteResult
	benchBundleUnbundleSink bundle.UnbundleResult
)

func buildBenchBundle50Commits(b *testing.B) (*bundleMemStore, bundle.WriteOptions, []byte) {
	b.Helper()
	ctx := context.Background()
	src := newBundleMemStore(object.SHA1)
	chain := src.putCommitChain(ctx, 50)

	wOpts := bundle.DefaultWriteOptions()
	wOpts.Objects = src
	wOpts.Header = bundle.Header{
		Version: bundle.VersionAuto,
		Format:  object.SHA1,
		Heads:   []bundle.Head{{ID: chain[len(chain)-1], Name: "refs/heads/main"}},
	}

	var buf bytes.Buffer
	res, err := bundle.WriteBundle(ctx, &buf, wOpts)
	if err != nil || res.BytesWritten <= 0 {
		b.Fatalf("WriteBundle(seed): %v", err)
	}
	return src, wOpts, bytes.Clone(buf.Bytes())
}

func BenchmarkWriteBundle50Commits(b *testing.B) {
	ctx := context.Background()
	_, wOpts, bundleBytes := buildBenchBundle50Commits(b)

	b.SetBytes(int64(len(bundleBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := bundle.WriteBundle(ctx, io.Discard, wOpts)
		if err != nil || res.BytesWritten != int64(len(bundleBytes)) {
			b.Fatalf("WriteBundle: written=%d want=%d err=%v", res.BytesWritten, len(bundleBytes), err)
		}
		benchBundleWriteSink = res
	}
}

func BenchmarkUnbundle50Commits(b *testing.B) {
	ctx := context.Background()
	_, _, bundleBytes := buildBenchBundle50Commits(b)
	dst := newBundleMemStore(object.SHA1)
	uOpts := bundle.DefaultUnbundleOptions()
	uOpts.Format = object.SHA1
	uOpts.Objects = dst
	uOpts.Store = dst

	b.SetBytes(int64(len(bundleBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		clear(dst.objs)
		res, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBytes), uOpts)
		if err != nil || len(res.Header.Heads) != 1 {
			b.Fatalf("Unbundle: %v", err)
		}
		benchBundleUnbundleSink = res
	}
}
