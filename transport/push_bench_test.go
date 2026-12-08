package transport_test

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

var benchTransportPushResultSink transport.PushResult

func BenchmarkReceivePackPushInMemory(b *testing.B) {
	ctx := context.Background()

	baseRepo := newServingTestRepo(object.SHA1)
	baseChain := buildLinearCommitChain(ctx, baseRepo.objs, 10, 1700000000, "base")
	baseTip := baseChain[len(baseChain)-1]

	clientRepo := newServingTestRepo(object.SHA1)
	_ = buildLinearCommitChain(ctx, clientRepo.objs, 10, 1700000000, "base")
	curParent := baseTip
	var pushedIDs []object.ID
	for i := range 20 {
		bl := clientRepo.objs.putBlob(ctx, fmt.Sprintf("pushed-blob-payload-%04d\n", i))
		tr := clientRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "pushed.txt", id: bl})
		curParent = clientRepo.objs.putCommitFull(ctx, tr, []object.ID{curParent}, int64(1700010000+i*60), fmt.Sprintf("push commit %d\n", i))
		pushedIDs = append(pushedIDs, bl, tr, curParent)
	}
	newTip := curParent
	mainRef := reference.MustNewName("refs/heads/main")

	srvRepo := newServingTestRepo(object.SHA1)
	maps.Copy(srvRepo.objs.objs, baseRepo.objs.objs)
	srvRepo.refs.putDirect("refs/heads/main", baseTip)

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = object.SHA1
	rpOpts.Objects = srvRepo.objs
	rpOpts.Persister = srvRepo.objs
	rpOpts.References = srvRepo.refs
	rpOpts.Updater = srvRepo.refs

	dialOpts := transport.InMemoryDialerOptions{
		Bounds:      transport.DefaultCarrierBounds(),
		Wire:        transport.DefaultWireLimits(),
		Mode:        transport.ConversationStream,
		ReceivePack: rpOpts,
	}

	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = clientRepo.objs
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        mainRef,
		ExpectKind: transport.PushExpectID,
		ExpectedID: baseTip,
		NewID:      newTip,
	}}

	// Sample deterministic pack wire bytes once before timing.
	samplePeer, err := transport.InMemoryDialer(ctx, dialOpts)
	if err != nil {
		b.Fatal(err)
	}
	sampleRes, err := samplePeer.Push(ctx, pushOpts)
	cErr := samplePeer.Close()
	if err != nil || cErr != nil || sampleRes.PackBytesSent <= 0 {
		b.Fatalf("sample Push=%v Close=%v bytes=%d", err, cErr, sampleRes.PackBytesSent)
	}

	b.SetBytes(sampleRes.PackBytesSent)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, id := range pushedIDs {
			delete(srvRepo.objs.objs, id)
		}
		srvRepo.refs.putDirect("refs/heads/main", baseTip)

		peer, err := transport.InMemoryDialer(ctx, dialOpts)
		if err != nil {
			b.Fatal(err)
		}
		res, pErr := peer.Push(ctx, pushOpts)
		closeErr := peer.Close()
		if pErr != nil || closeErr != nil || len(res.SentCommands) != 1 {
			b.Fatalf("Push=%v Close=%v", pErr, closeErr)
		}
		benchTransportPushResultSink = res
	}
}
