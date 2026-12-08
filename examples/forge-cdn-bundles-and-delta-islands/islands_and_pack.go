package main

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	regexstdlib "github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

type packedForkPool struct {
	packStore     *objpack.Store
	publishedPack *objpack.Packfile
	accelReader   *bitmap.Reader
}

func (p *packedForkPool) Close() error {
	return p.packStore.Close()
}

type islandReachStats struct {
	upstreamObjects int
	bloblessObjects int
	coreIslandSpans int
}

// packPoolWithIslandsAndBitmap writes the fork pool into one packfile using
// Delta Islands (with "upstream" marked as CoreIsland) plus an EWAH .bitmap
// sidecar, preventing upstream objects from deltifying against private fork objects.
func packPoolWithIslandsAndBitmap(
	ctx context.Context,
	packDir string,
	pool *forkPoolFixture,
) (*packedForkPool, error) {
	// Delta island rules use POSIX regular expressions, so opt into POSIX dialects
	// on the stdlib regex compiler.
	reOpts := regexstdlib.DefaultOptions()
	reOpts.AllowPOSIXDialects = true
	reCompiler := regexstdlib.NewCompiler(reOpts)

	islands, err := island.Compile(ctx, reCompiler, []island.Rule{
		{Prefix: "upstream", Pattern: `^refs/heads/`},
		{Prefix: "upstream", Pattern: `^refs/tags/`},
		{Prefix: "fork", Pattern: `^refs/forks/([^/]+)/refs/heads/`},
	}, island.DefaultOptions())
	if err != nil {
		return nil, err
	}

	packOpts := objpack.DefaultOptions()
	// Reverse indexes (.rev) let pack chunks and bitmaps map pack offsets back to OIDs quickly.
	packOpts.WriteReverseIndex = true
	packStore, err := objpack.Open(ctx, packDir, object.SHA1, packOpts)
	if err != nil {
		return nil, err
	}

	wOpts := pack.DefaultWriteOptions()
	wOpts.IslandClassifier = islands
	wOpts.IslandRefs = map[string]object.ID{
		pool.mainRef.String():  pool.c2.ID(),
		pool.forkARef.String(): pool.forkACommit.ID(),
		pool.forkBRef.String(): pool.forkBCommit.ID(),
	}
	// CoreIsland groups upstream objects together at the front of the pack so
	// public clones can stream them as one contiguous pack chunk without re-deltifying.
	wOpts.CoreIsland = opt.Of("upstream")

	pubOpts := objpack.DefaultPackPublishOptions()
	pubOpts.WriteReverseIndex = true
	publishedPF, err := packStore.WriteAndPublishPackWithOptions(ctx, pool.stageObjs, pool.allPoolIDs, wOpts, pubOpts)
	if err != nil {
		_ = packStore.Close()
		return nil, err
	}

	bmOpts := objpack.DefaultBitmapWriteOptions()
	bmOpts.Build.References = []bitmap.ReferenceTip{
		{Name: pool.mainRef.String(), TargetID: pool.c2.ID()},
		{Name: pool.forkARef.String(), TargetID: pool.forkACommit.ID()},
		{Name: pool.forkBRef.String(), TargetID: pool.forkBCommit.ID()},
	}
	bmRes, err := packStore.WritePackBitmap(ctx, packStore, publishedPF.Name(), bmOpts)
	if err != nil {
		_ = packStore.Close()
		return nil, err
	}

	// BindInventoryReader connects the bitmap family to packStore so upload-pack
	// can answer reachability and filtered clone requests without walking commit graphs.
	bmRes.Family.BindInventoryReader(packStore, func() bool { return true })
	accelReader, err := bitmap.WrapReader(
		packStore,
		bitmap.SourceFunc(func(_ context.Context) (*bitmap.Family, error) { return bmRes.Family, nil }),
		bitmap.DefaultReaderOptions(),
	)
	if err != nil {
		_ = packStore.Close()
		return nil, err
	}

	return &packedForkPool{
		packStore:     packStore,
		publishedPack: publishedPF,
		accelReader:   accelReader,
	}, nil
}

// verifyIslandContiguityAndBitmaps proves the upstream CoreIsland forms one
// contiguous self-contained pack span and verifies bitmap-accelerated blob:none filtering.
func verifyIslandContiguityAndBitmaps(
	ctx context.Context,
	pool *forkPoolFixture,
	packed *packedForkPool,
) (islandReachStats, error) {
	reachFull, covered, err := packed.accelReader.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Objects: packed.accelReader,
		Format:  object.SHA1,
		Starts:  []object.Commit{pool.c2},
	})
	if err != nil || !covered {
		return islandReachStats{}, fmt.Errorf("expected full bitmap coverage for upstream c2, got covered=%v err=%v", covered, err)
	}

	var upstreamIDs []object.ID
	reachFull.Bits.ForEachSetBit(func(bit uint32) bool {
		if id, ok := reachFull.Family.Space().IDAtBit(bit); ok {
			upstreamIDs = append(upstreamIDs, id)
		}
		return true
	})

	spans, uncoveredIDs, err := packed.packStore.PlanPackChunks(ctx, upstreamIDs, pack.DefaultChunkOptions())
	if err != nil {
		return islandReachStats{}, err
	}
	if len(spans) != 1 || len(uncoveredIDs) != 0 {
		return islandReachStats{}, fmt.Errorf("expected CoreIsland upstream closure to form 1 contiguous self-contained span, got spans=%d uncovered=%d",
			len(spans), len(uncoveredIDs))
	}

	reachBlobless, coveredBlobless, err := packed.accelReader.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Objects: packed.accelReader,
		Format:  object.SHA1,
		Starts:  []object.Commit{pool.c2},
		Filter:  revision.FilterBlobNone(),
	})
	if err != nil || !coveredBlobless {
		return islandReachStats{}, fmt.Errorf("expected blob:none bitmap coverage, got covered=%v err=%v", coveredBlobless, err)
	}

	return islandReachStats{
		upstreamObjects: reachFull.Bits.PopCount(),
		bloblessObjects: reachBlobless.Bits.PopCount(),
		coreIslandSpans: len(spans),
	}, nil
}
