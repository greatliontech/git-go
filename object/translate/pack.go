package translate

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"io"
	"math"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// PackIngestOptions configures stream pack ingestion and publication through
// [IngestPack].
type PackIngestOptions struct {
	Ingest  pack.IngestOptions
	Publish pack.PublishOptions
}

// DefaultPackIngestOptions returns [PackIngestOptions] with
// [pack.DefaultPublishOptions] set on Publish.
func DefaultPackIngestOptions() PackIngestOptions {
	return PackIngestOptions{
		Publish: pack.DefaultPublishOptions(),
	}
}

// PackPublishResult reports the result of [IngestPack].
type PackPublishResult struct {
	Ingest   *pack.IngestResult
	PackName string
}

type packStageCollector struct {
	object.Store
	format object.Format
	staged []object.Object
}

func (c *packStageCollector) Format() object.Format { return c.format }

func (c *packStageCollector) Persist(_ context.Context, objs ...object.Object) error {
	c.staged = append(c.staged, objs...)
	return nil
}

type deferredResetBacking struct {
	pack.BackingStorage
}

func (deferredResetBacking) Reset() error { return nil }

type translatingPackPublisher struct {
	s   *TranslatingStore
	pub pack.IndexedPackPublisher
}

type translatingPackStreamPublisher struct {
	s    *TranslatingStore
	spub pack.PackStreamPublisher
}

type translatingPackFullPublisher struct {
	translatingPackPublisher
	translatingPackStreamPublisher
}

func (p translatingPackPublisher) PublishPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	must(ctx != nil)
	if opts.Promisor || len(opts.PromisorRefs) > 0 {
		return "", cmp.Or(ctx.Err(), error(&TranslationUnavailableError{
			PromisorProvenance: true,
			Publication:        "PublishPack",
			Reason:             "promisor pack publication is unavailable while translation is active",
		}))
	}
	effFormat, maxObjs, err := pack.PreflightPublish(p.s.storageFormat, idxEntries, packChecksum, opts)
	if err != nil {
		return "", err
	}
	collector := &packStageCollector{Store: p.s.store, format: effFormat}
	ingRes, err := pack.Ingest(object.WithoutPromisorFetch(ctx), effFormat, bytes.NewReader(packBytes), pack.IngestOptions{
		Store:         collector,
		BaseSource:    p.s.store,
		RecordEntries: false,
		Policy:        object.ValidatorOf(p.s.store),
	})
	if err != nil {
		return "", err
	}
	if uint64(len(packBytes)) != ingRes.ConsumedBytes {
		return "", &pack.InvalidError{Reason: "pack byte slice has trailing unconsumed bytes"}
	}
	if err := pack.CheckPublishedIngestMatch(ingRes, uint64(len(collector.staged)), maxObjs, idxEntries, packChecksum); err != nil {
		return "", err
	}
	if err := p.s.TranslateObjects(ctx, collector.staged...); err != nil {
		return "", err
	}
	return p.pub.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
}

func (p translatingPackStreamPublisher) PublishPackStream(ctx context.Context, r io.Reader, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	must(ctx != nil && r != nil)
	if opts.Promisor || len(opts.PromisorRefs) > 0 {
		return "", cmp.Or(ctx.Err(), error(&TranslationUnavailableError{
			PromisorProvenance: true,
			Publication:        "PublishPackStream",
			Reason:             "promisor pack publication is unavailable while translation is active",
		}))
	}
	collector := &packStageCollector{Store: p.s.store, format: p.s.storageFormat}
	return pack.VerifyAndReplayPackStream(ctx, pack.VerifyPackStreamRequest{
		ExpectedFormat: p.s.storageFormat,
		Stream:         r,
		IndexEntries:   idxEntries,
		PackChecksum:   packChecksum,
		Options:        opts,
		Ingest: pack.IngestOptions{
			Store:         collector,
			BaseSource:    p.s.store,
			RecordEntries: false,
			Policy:        object.ValidatorOf(p.s.store),
		},
		StagedCount: func() uint64 { return uint64(len(collector.staged)) },
		BeforePublish: func(trCtx context.Context) error {
			return p.s.TranslateObjects(trCtx, collector.staged...)
		},
		Publish: func(pubCtx context.Context, verified io.Reader) (string, error) {
			return p.spub.PublishPackStream(pubCtx, verified, idxEntries, packChecksum, opts)
		},
	})
}

// IngestPack ingests a pack stream through a [TranslatingStore], deriving and
// recording compatibility IDs for all incoming objects before publishing the
// native pack or objects into the underlying store.
func IngestPack(ctx context.Context, ts *TranslatingStore, r io.Reader, opts PackIngestOptions) (PackPublishResult, error) {
	if ctx == nil || ts == nil || r == nil {
		panic("translate: nil context, TranslatingStore, or io.Reader in IngestPack is misuse")
	}
	if opts.Publish.Promisor || len(opts.Publish.PromisorRefs) > 0 {
		return PackPublishResult{}, cmp.Or(ctx.Err(), error(&TranslationUnavailableError{
			PromisorProvenance: true,
			Publication:        "IngestPack",
			Reason:             "promisor pack ingestion is unavailable while translation is active",
		}))
	}
	store := ts.Store()
	storageFormat := ts.Format()
	pub, hasPublisher := object.UnwrapAs[pack.IndexedPackPublisher](store)

	var rawBuf bytes.Buffer
	collector := &packStageCollector{Store: store, format: storageFormat}
	ingOpts := opts.Ingest
	if origBacking := ingOpts.Backing; origBacking != nil {
		defer func() { _ = origBacking.Reset() }()
		ingOpts.Backing = deferredResetBacking{BackingStorage: origBacking}
	}
	ingOpts.Store = collector
	ingOpts.BaseSource = cmp.Or[object.Reader](ingOpts.BaseSource, store)
	ingOpts.Policy = object.ChainValidators(object.ValidatorOf(store), ingOpts.Policy)
	if hasPublisher {
		ingOpts.FixThin = ingOpts.FixThin || ingOpts.AllowThin
	}
	packInput := pack.WrapPublishStreamReader(r)
	if hasPublisher && ingOpts.FixedThinDest == nil {
		packInput = pack.WrapTeePublishStreamReader(packInput, &rawBuf)
	}
	ingRes, err := pack.Ingest(ctx, storageFormat, packInput, ingOpts)
	if err != nil {
		return PackPublishResult{}, err
	}
	maxObjs := cmp.Or(opts.Publish.MaxObjects, uint64(math.MaxUint32))
	if entryCount := max(uint64(len(ingRes.Entries)), uint64(len(collector.staged))); entryCount > maxObjs {
		return PackPublishResult{}, &pack.WritingOverflowError{
			Count:  entryCount,
			Limit:  maxObjs,
			Reason: "self-contained pack object count exceeds 2^32 - 1",
		}
	}
	allObjs := slices.Clone(collector.staged)
	if ingOpts.FixThin {
		for _, extID := range ingRes.ExternalBaseIDs {
			extObj, err := ingOpts.BaseSource.Object(ctx, extID)
			if err != nil {
				return PackPublishResult{}, err
			}
			allObjs = append(allObjs, extObj)
		}
	}
	if err := ts.TranslateObjects(ctx, allObjs...); err != nil {
		return PackPublishResult{}, err
	}
	var packName string
	if hasPublisher {
		idxEntries := pack.IndexEntriesFromReceived(ingRes.Entries)
		switch {
		case ingOpts.FixedThinDest != nil:
			streamSize := cmp.Or(ingRes.FixedThinSize, ingRes.ConsumedBytes)
			if streamSize > uint64(math.MaxInt64) {
				return PackPublishResult{}, &object.StorageFailureError{Cause: io.ErrUnexpectedEOF}
			}
			sec := io.NewSectionReader(ingOpts.FixedThinDest, 0, int64(streamSize))
			if spub, hasStreamPub := object.UnwrapAs[pack.PackStreamPublisher](store); hasStreamPub {
				packName, err = spub.PublishPackStream(ctx, bufio.NewReader(sec), idxEntries, ingRes.PackChecksum, opts.Publish)
			} else {
				fixedBytes, rErr := io.ReadAll(sec)
				if rErr != nil {
					return PackPublishResult{}, pack.ClassifyPublishStreamError(rErr)
				}
				packName, err = pub.PublishPack(ctx, fixedBytes, idxEntries, ingRes.PackChecksum, opts.Publish)
			}
		case len(ingRes.FixedThinPack) > 0:
			packName, err = pub.PublishPack(ctx, ingRes.FixedThinPack, idxEntries, ingRes.PackChecksum, opts.Publish)
		default:
			finalBytes := rawBuf.Bytes()[:min(uint64(rawBuf.Len()), ingRes.ConsumedBytes)]
			packName, err = pub.PublishPack(ctx, finalBytes, idxEntries, ingRes.PackChecksum, opts.Publish)
		}
		if err != nil {
			return PackPublishResult{}, err
		}
	} else if len(collector.staged) > 0 {
		err = store.Persist(ctx, collector.staged...)
	}
	return PackPublishResult{Ingest: ingRes, PackName: packName}, err
}
