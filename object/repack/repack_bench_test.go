package repack_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/repack"
)

var benchRepackResultSink repack.RemovalRoundResult

func buildBench1000ObjectPacks(b *testing.B, packCounts []int) (*memPackHost, []*memPack) {
	b.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	host := newMemPackHost(object.SHA1, now)
	seq := 0
	for pIdx, count := range packCounts {
		objs := make([]object.Object, 0, count)
		for range count {
			seq++
			blob := mustBlob(fmt.Sprintf("package bench\n// shared header line for delta window\nconst Value = %d\n", seq))
			objs = append(objs, blob)
		}
		host.addPack(objs, now.Add(time.Duration(pIdx)*time.Second), repack.PackPublishSpec{})
	}
	basePacks := slices.Clone(host.packs)
	return host, basePacks
}

func BenchmarkRepackAllIntoOne1000Objects(b *testing.B) {
	ctx := context.Background()
	host, basePacks := buildBench1000ObjectPacks(b, []int{250, 250, 250, 250})
	opts := repack.DefaultOptions()
	opts.Selector = repack.AllIntoOneSelector(false)
	opts.WriteMIDX = true

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		host.packs = slices.Clone(basePacks)
		host.packSeq = len(basePacks)
		host.midx.single = nil
		host.midx.layers = nil
		res, err := repack.Repack(ctx, host, opts)
		if err != nil {
			b.Fatalf("Repack(AllIntoOne): %v", err)
		}
		benchRepackResultSink = res
	}
}

func BenchmarkRepackGeometric1000Objects(b *testing.B) {
	ctx := context.Background()
	// Pack sizes [600, 200, 120, 80]: 120 >= 2*80 is false (120 < 160), triggering geometric merge of the tail.
	host, basePacks := buildBench1000ObjectPacks(b, []int{600, 200, 120, 80})
	opts := repack.DefaultOptions()
	opts.Selector = repack.GeometricSelector(2)
	opts.WriteMIDX = true

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		host.packs = slices.Clone(basePacks)
		host.packSeq = len(basePacks)
		host.midx.single = nil
		host.midx.layers = nil
		res, err := repack.Repack(ctx, host, opts)
		if err != nil {
			b.Fatalf("Repack(Geometric): %v", err)
		}
		benchRepackResultSink = res
	}
}
