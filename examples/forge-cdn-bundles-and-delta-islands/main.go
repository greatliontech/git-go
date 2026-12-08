// Command forge-cdn-bundles-and-delta-islands demonstrates fork-network pack
// generation with Delta Islands and EWAH reachability bitmaps, Protocol v2
// object-info queries, CDN bundle-uri bootstrap with incremental fetch, and
// blob:none partial clone transfers.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	tmpRoot, err := os.MkdirTemp("", "forge-islands-cdn-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	// 1. Build a fork-network object graph (upstream c1 -> c2 + fork-a + fork-b).
	pool, err := seedForkPool(ctx)
	if err != nil {
		return err
	}

	// 2. Pack the shared object pool with Delta Islands ("upstream" as CoreIsland)
	// and write an EWAH reachability bitmap sidecar.
	packed, err := packPoolWithIslandsAndBitmap(ctx, filepath.Join(tmpRoot, "pool-packs"), pool)
	if err != nil {
		return err
	}
	defer func() { _ = packed.Close() }()

	// 3. Prove CoreIsland objects sit in one contiguous self-contained pack chunk
	// and that blob:none queries are satisfied directly from bitmap type masks.
	reachStats, err := verifyIslandContiguityAndBitmaps(ctx, pool, packed)
	if err != nil {
		return err
	}

	// 4. Generate a v3 CDN bootstrap bundle for c1 and serve CDN + Protocol v2 Forge HTTP.
	cdnBundleBytes, err := buildBootstrapBundle(ctx, packed.accelReader, pool.c1.ID(), pool.mainRef.String())
	if err != nil {
		return err
	}
	servers, err := startCDNAndForgeServers(ctx, packed.accelReader, pool.mainRef, pool.c2.ID(), cdnBundleBytes, 1700010100)
	if err != nil {
		return err
	}
	defer servers.Close()

	dialOpts, err := newHTTPProtocolV2DialOpts()
	if err != nil {
		return err
	}

	// 5. Client #1: Query Protocol v2 object-info metadata without cloning.
	infoRes, err := queryObjectInfo(ctx, servers.ForgeURL(), dialOpts, []object.ID{pool.c2.ID(), pool.c2BlobID})
	if err != nil {
		return err
	}

	// 6. Client #2: Bootstrap c1 from CDN bundle-uri, then fetch only incremental c2 objects.
	cdnFetchRes, err := fetchWithCDNBundle(ctx, tmpRoot, servers, dialOpts, pool.mainRef, pool.c2.ID())
	if err != nil {
		return err
	}

	// 7. Client #3: Run a bitmap-accelerated blob:none partial clone into a promisor store.
	if err := fetchBloblessPartial(ctx, servers.ForgeURL(), dialOpts, pool.mainRef, pool.c2.ID(), pool.c2BlobID); err != nil {
		return err
	}

	fmt.Fprintf(out, "pool_objects=%d upstream_objects=%d blobless_objects=%d core_island_spans=%d\n",
		packed.publishedPack.Count(), reachStats.upstreamObjects, reachStats.bloblessObjects, reachStats.coreIslandSpans)
	fmt.Fprintf(out, "object_info_items=%d blob_kind=%s blob_size=%d\n",
		len(infoRes.Items), infoRes.Items[1].Kind, infoRes.Items[1].Size)
	fmt.Fprintf(out, "cdn_bundle_downloads=%d incremental_common=%d partial_blob_omitted=true\n",
		servers.CDNDownloads(), len(cdnFetchRes.CommonIDs))
	return nil
}
