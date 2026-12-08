// Command forge-online-repack-and-gc demonstrates zero-downtime online pack
// compaction, cruft-pack separation, multi-pack-index and reachability bitmap
// refresh, and deferred pack retirement using PackPinRegistry while concurrent
// readers stream objects.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/bitmap"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	tmpRoot, err := os.MkdirTemp("", "forge-online-gc-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	objectsDir := filepath.Join(tmpRoot, "objects")
	packDir := filepath.Join(objectsDir, "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		return err
	}

	pins := objpack.NewPackPinRegistry()

	looseStore, err := objloose.Open(ctx, objectsDir, object.SHA1, objloose.DefaultOptions())
	if err != nil {
		return err
	}

	packOpts := objpack.DefaultOptions()
	packOpts.Pins = pins
	packOpts.WriteReverseIndex = true
	packStore, err := objpack.Open(ctx, packDir, object.SHA1, packOpts)
	if err != nil {
		return err
	}
	defer func() { _ = packStore.Close() }()

	midxStore, err := objmidx.Open(ctx, packDir, object.SHA1, packStore, objmidx.DefaultOptions())
	if err != nil {
		return err
	}

	host := repack.ComposeHost(repack.HostConfig{
		Subject: "forge-online-pool",
		Packs:   packStore,
		Loose:   looseStore,
		MIDX:    midxStore,
	})

	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		return err
	}

	// 1. Seed fragmented storage across two separate packs + loose reachable objects + recent unreachable loose cruft.
	pinnedPayload := bytes.Repeat([]byte("active-clone-stream-block-012345"), 512) // 16,384 bytes
	c1, pinnedBlobID, err := persistCommit(ctx, packStore, nil, nil, "assets/streamed.bin", string(pinnedPayload), "commit 1 in pack 1\n", 1700030100)
	if err != nil {
		return err
	}
	c1Tree, err := c1.Tree(ctx)
	if err != nil {
		return err
	}

	packsAfterC1 := packStore.Packs()
	if len(packsAfterC1) != 1 {
		return fmt.Errorf("expected 1 pack after c1, got %d", len(packsAfterC1))
	}
	pinnedPack := packsAfterC1[0]

	c2, _, err := persistCommit(ctx, packStore, c1Tree, []object.Commit{c1}, "pkg/service.go", "package service\n\nconst V = 2\n", "commit 2 in pack 2\n", 1700030200)
	if err != nil {
		return err
	}
	c2Tree, err := c2.Tree(ctx)
	if err != nil {
		return err
	}

	var unpinnedPack repack.HostPack
	for _, hp := range packStore.Packs() {
		if hp.Name != pinnedPack.Name {
			unpinnedPack = hp
		}
	}
	if unpinnedPack.Name == "" {
		return errors.New("expected second pack after c2")
	}

	// Persist c3 as loose reachable objects in looseStore.
	c3, _, err := persistCommit(ctx, looseStore, c2Tree, []object.Commit{c2}, "pkg/handler.go", "package service\n\nfunc Ready() bool { return true }\n", "commit 3 loose reachable\n", 1700030300)
	if err != nil {
		return err
	}

	// Persist recent unreachable objects (within grace window) in looseStore -> destined for the .mtimes cruft pack!
	cruftCommit, cruftBlobID, err := persistCommit(ctx, looseStore, nil, nil, "scratch/abandoned.txt", "recent unreachable draft\n", "abandoned draft commit\n", 1700030400)
	if err != nil {
		return err
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, refs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c3.ID())},
		reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		return err
	}

	// 2. Launch a concurrent reader goroutine streaming pinnedBlobID from pinnedPack while GC runs!
	pinAcquired := make(chan struct{})
	finishReading := make(chan struct{})
	var readerErr error
	var streamedBytes []byte
	var readerWg sync.WaitGroup
	readerWg.Add(1)
	go func() {
		defer readerWg.Done()
		obj, oErr := packStore.Object(ctx, pinnedBlobID)
		if oErr != nil {
			readerErr = oErr
			close(pinAcquired)
			return
		}
		rc, oErr := obj.Open(ctx)
		if oErr != nil {
			readerErr = oErr
			close(pinAcquired)
			return
		}
		defer func() { _ = rc.Close() }()

		// Read the first half (8 KiB) while holding the active PackPinRegistry pin!
		firstHalf := make([]byte, 8192)
		if _, rErr := io.ReadFull(rc, firstHalf); rErr != nil {
			readerErr = rErr
			close(pinAcquired)
			return
		}
		close(pinAcquired)

		// Wait until online GC + MIDX + bitmap refresh finishes while our stream is mid-flight!
		<-finishReading

		rest, rErr := io.ReadAll(rc)
		if rErr != nil {
			readerErr = rErr
			return
		}
		streamedBytes = append(firstHalf, rest...)
	}()

	<-pinAcquired
	if readerErr != nil {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("concurrent reader setup: %w", readerErr)
	}
	if !pins.HasActivePins(pinnedPack.Name) {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("expected active pin on %s", pinnedPack.Name)
	}

	// 3. Execute online repack.GC with SeparateCruft + WriteMIDX while pinnedPack is actively streamed!
	rootSrc := gc.RootSourceFunc(func(_ context.Context) ([]object.ID, error) {
		return []object.ID{c3.ID()}, nil
	})
	gcOpts := repack.DefaultGCOptions()
	gcOpts.RootSources = []gc.RootSource{rootSrc}
	gcOpts.GracePeriod = 14 * 24 * time.Hour
	gcOpts.Selector = repack.AllIntoOneSelector(true)
	gcOpts.SeparateCruft = true
	gcOpts.MaxCruftPackSize = 512 << 20
	gcOpts.PackWriteReverseIndex = true
	gcOpts.WriteMIDX = true

	gcRes, err := repack.GC(ctx, host, gcOpts)
	if err != nil {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("online repack.GC: %w", err)
	}

	// Publish refreshed multi-pack-index .bitmap sidecar alongside the active MIDX.
	bmWriteOpts := objmidx.DefaultBitmapWriteOptions()
	bmWriteOpts.Build.References = []bitmap.ReferenceTip{{
		Name:     mainRef.String(),
		TargetID: c3.ID(),
	}}
	bmWriteRes, err := midxStore.WriteActiveBitmap(ctx, host.Reader(), bmWriteOpts)
	if err != nil {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("WriteActiveBitmap: %w", err)
	}

	// Verify mid-flight invariants BEFORE the concurrent reader closes its stream:
	//  - unpinnedPack was retired immediately
	//  - pinnedPack was deferred (NOT unlinked under the active reader!)
	if len(gcRes.RetiredPacks) != 1 {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("expected 1 immediately retired pack, got %v", gcRes.RetiredPacks)
	}
	if !slices.ContainsFunc(gcRes.DeferredPacks, func(s string) bool { return strings.Contains(s, pinnedPack.Name) }) || !pins.IsDeferred(pinnedPack.Name) {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("expected %s in DeferredPacks (%v) and IsDeferred=true", pinnedPack.Name, gcRes.DeferredPacks)
	}

	// Verify cruft pack separation (.mtimes sidecar) and reachable retention.
	var cruftPackCount int
	for _, hp := range packStore.Packs() {
		if len(hp.Mtimes) > 0 {
			cruftPackCount++
		}
	}
	if cruftPackCount != 1 {
		close(finishReading)
		readerWg.Wait()
		return fmt.Errorf("expected 1 .mtimes cruft pack, got %d", cruftPackCount)
	}

	// 4. Let the in-flight reader finish streaming the remaining 8 KiB undisturbed!
	close(finishReading)
	readerWg.Wait()
	if readerErr != nil {
		return fmt.Errorf("concurrent reader mid-flight read failed: %w", readerErr)
	}
	if !bytes.Equal(streamedBytes, pinnedPayload) {
		return errors.New("concurrent reader payload mismatch")
	}
	if pins.HasActivePins(pinnedPack.Name) {
		return fmt.Errorf("expected zero active pins on %s after stream close", pinnedPack.Name)
	}

	// 5. Run a zero-rewrite follow-up sweep round to retire the now-unpinned deferred pack and refresh MIDX + bitmap!
	sweepOpts := repack.DefaultRemovalRoundOptions()
	sweepOpts.Retention = gc.RetentionRetainAll
	sweepOpts.Rewrite = repack.RewriteNone
	sweepOpts.PackWriteReverseIndex = true
	sweepOpts.WriteMIDX = true
	sweepRes, err := repack.RunRemovalRound(ctx, host, sweepOpts)
	if err != nil {
		return fmt.Errorf("deferred retirement sweep: %w", err)
	}
	if !slices.ContainsFunc(sweepRes.RetiredPacks, func(s string) bool { return strings.Contains(s, pinnedPack.Name) }) {
		return fmt.Errorf("expected %s to retire in sweep round, got %v", pinnedPack.Name, sweepRes.RetiredPacks)
	}
	if _, err := midxStore.WriteActiveBitmap(ctx, host.Reader(), bmWriteOpts); err != nil {
		return fmt.Errorf("post-sweep WriteActiveBitmap: %w", err)
	}

	bmOpen, err := midxStore.OpenActiveBitmap(ctx, objmidx.DefaultBitmapOpenOptions())
	if err != nil || bmOpen.Absent || bmOpen.Family == nil {
		return fmt.Errorf("expected active MIDX bitmap after sweep, absent=%v err=%v", bmOpen.Absent, err)
	}

	// Confirm both reachable (c3, pinnedBlobID) and grace-protected cruft objects remain readable via host.Reader()!
	for _, checkID := range []object.ID{c3.ID(), pinnedBlobID, cruftCommit.ID(), cruftBlobID} {
		if _, err := host.Reader().Object(ctx, checkID); err != nil {
			return fmt.Errorf("post-GC lookup %s failed: %w", checkID, err)
		}
	}

	fmt.Fprintf(out, "gc_written_packs=%d cruft_packs=%d immediate_retired=%d deferred_while_pinned=%d\n",
		len(gcRes.WrittenPacks), cruftPackCount, len(gcRes.RetiredPacks), len(gcRes.DeferredPacks))
	fmt.Fprintf(out, "concurrent_stream_bytes=%d post_unpin_swept=%d active_packs_final=%d\n",
		len(streamedBytes), len(sweepRes.RetiredPacks), len(packStore.Packs()))
	fmt.Fprintf(out, "midx_bitmap_commits=%d midx_bitmap_live=%v\n",
		len(bmWriteRes.SelectedCommits), bmOpen.Family != nil)
	return nil
}

func persistCommit(
	ctx context.Context,
	store object.Store,
	baseTree object.Tree,
	parents []object.Commit,
	relPath string,
	content string,
	msg string,
	unixSec int64,
) (object.Commit, object.ID, error) {
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
	if err != nil {
		return nil, object.ID{}, err
	}
	tree, err := object.PutPaths(ctx, object.SHA1, baseTree, object.MustNewPathEntry(relPath, object.ModeRegular, blob))
	if err != nil {
		return nil, object.ID{}, err
	}
	ident := object.Identity{
		Name:  "Forge Storage",
		Email: "storage@acme.example",
		When:  object.RecordedTime{Seconds: unixSec},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		return nil, object.ID{}, err
	}
	if err := store.Persist(ctx, commit); err != nil {
		return nil, object.ID{}, err
	}
	return commit, blob.ID(), nil
}
