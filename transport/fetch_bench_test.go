package transport_test

import (
	"context"
	"maps"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

var benchTransportFetchResultSink transport.FetchResult

func BenchmarkProtocolV2FetchInMemory(b *testing.B) {
	ctx := context.Background()
	srvRepo := newServingTestRepo(object.SHA1)
	chain := buildLinearCommitChain(ctx, srvRepo.objs, 40, 1700000000, "bench")
	tip := chain[len(chain)-1]
	srvRepo.refs.putDirect("refs/heads/main", tip)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.objs
	upOpts.References = srvRepo.refs
	upOpts.Features.RefInWant = true
	upOpts.Features.SidebandAll = true

	dialOpts := transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
	}

	mainRef := reference.MustNewName("refs/heads/main")
	clientRepo := newServingTestRepo(object.SHA1)

	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = clientRepo.objs
	fOpts.Persister = clientRepo.objs
	fOpts.WantRefs = []reference.Name{mainRef}

	samplePeer, err := transport.InMemoryDialer(ctx, dialOpts)
	if err != nil {
		b.Fatal(err)
	}
	sampleRes, err := samplePeer.Fetch(ctx, fOpts)
	cErr := samplePeer.Close()
	if err != nil || cErr != nil || len(sampleRes.Receipts) == 0 {
		b.Fatalf("sample Fetch=%v Close=%v", err, cErr)
	}
	packBytes := int64(sampleRes.Receipts[0].BytesConsumed)

	b.SetBytes(packBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		clear(clientRepo.objs.objs)
		peer, err := transport.InMemoryDialer(ctx, dialOpts)
		if err != nil {
			b.Fatal(err)
		}
		res, fErr := peer.Fetch(ctx, fOpts)
		closeErr := peer.Close()
		if fErr != nil || closeErr != nil || len(res.ObtainedIDs) != 120 {
			b.Fatalf("Fetch=%v Close=%v obtained=%d", fErr, closeErr, len(res.ObtainedIDs))
		}
		benchTransportFetchResultSink = res
	}
}

func BenchmarkProtocolV2FetchIncrementalInMemory(b *testing.B) {
	ctx := context.Background()
	srvRepo := newServingTestRepo(object.SHA1)
	chain := buildLinearCommitChain(ctx, srvRepo.objs, 40, 1700000000, "bench")
	baseTip := chain[29]
	tip := chain[len(chain)-1]
	srvRepo.refs.putDirect("refs/heads/main", tip)

	baseClient := newServingTestRepo(object.SHA1)
	_ = buildLinearCommitChain(ctx, baseClient.objs, 30, 1700000000, "bench")

	var deltaIDs []object.ID
	for id := range srvRepo.objs.objs {
		if _, ok := baseClient.objs.objs[id]; !ok {
			deltaIDs = append(deltaIDs, id)
		}
	}

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.objs
	upOpts.References = srvRepo.refs
	upOpts.Features.RefInWant = true
	upOpts.Features.SidebandAll = true

	dialOpts := transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
	}

	mainRef := reference.MustNewName("refs/heads/main")
	clientRepo := newServingTestRepo(object.SHA1)
	maps.Copy(clientRepo.objs.objs, baseClient.objs.objs)

	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = clientRepo.objs
	fOpts.Persister = clientRepo.objs
	fOpts.WantRefs = []reference.Name{mainRef}
	fOpts.LocalTips = []transport.NamedTip{{Name: mainRef, ID: baseTip}}

	samplePeer, err := transport.InMemoryDialer(ctx, dialOpts)
	if err != nil {
		b.Fatal(err)
	}
	sampleRes, err := samplePeer.Fetch(ctx, fOpts)
	cErr := samplePeer.Close()
	if err != nil || cErr != nil || len(sampleRes.Receipts) == 0 {
		b.Fatalf("sample incremental Fetch=%v Close=%v", err, cErr)
	}
	packBytes := int64(sampleRes.Receipts[0].BytesConsumed)

	b.SetBytes(packBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, id := range deltaIDs {
			delete(clientRepo.objs.objs, id)
		}
		peer, err := transport.InMemoryDialer(ctx, dialOpts)
		if err != nil {
			b.Fatal(err)
		}
		res, fErr := peer.Fetch(ctx, fOpts)
		closeErr := peer.Close()
		if fErr != nil || closeErr != nil || len(res.ObtainedIDs) != 30 {
			b.Fatalf("Fetch=%v Close=%v obtained=%d", fErr, closeErr, len(res.ObtainedIDs))
		}
		benchTransportFetchResultSink = res
	}
}
