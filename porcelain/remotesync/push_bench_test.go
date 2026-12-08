package remotesync_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
)

var benchRemoteSyncPushSink remotesync.PushResult

func BenchmarkPushIncremental20CommitsOver1000Base(b *testing.B) {
	ctx := context.Background()
	remoteBase, localAhead := buildBenchSync1000BasePlus20Delta(b)

	baseSet := make(map[object.ID]struct{}, 5100)
	if err := remoteBase.objs.Each(ctx, func(id object.ID) error {
		baseSet[id] = struct{}{}
		return nil
	}); err != nil {
		b.Fatalf("Each(base): %v", err)
	}
	var deltaIDs []object.ID
	if err := localAhead.objs.Each(ctx, func(id object.ID) error {
		if _, ok := baseSet[id]; !ok {
			deltaIDs = append(deltaIDs, id)
		}
		return nil
	}); err != nil {
		b.Fatalf("Each(localAhead): %v", err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, remoteBase.refs, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(remoteBase.baseTip.ID()),
	}); err != nil {
		b.Fatalf("seed remote main: %v", err)
	}

	spec, err := refspec.Parse("refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)
	if err != nil {
		b.Fatalf("refspec.Parse: %v", err)
	}
	tgt, err := remotesync.ForRepository(localAhead.repo)
	if err != nil {
		b.Fatalf("ForRepository: %v", err)
	}
	peer := makeBenchLocalPeer(b, remoteBase)

	opts := remotesync.DefaultPushOptions()
	opts.Peer = peer
	opts.Target = remotesync.PushOperand("mem://origin")
	opts.ExplicitSpecs = []refspec.Spec{spec}
	opts.GlobCompiler = wildmatchGlobCompiler()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := remoteBase.objs.Delete(ctx, deltaIDs...); err != nil {
			b.Fatalf("Delete(delta): %v", err)
		}
		if err := reference.Apply(ctx, remoteBase.refs, reference.Update{
			Name: mainRef,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(remoteBase.baseTip.ID()),
		}); err != nil {
			b.Fatalf("reset remote main: %v", err)
		}

		res, err := remotesync.Push(ctx, tgt, opts)
		if err != nil {
			b.Fatalf("Push: %v", err)
		}
		benchRemoteSyncPushSink = res
	}
}
