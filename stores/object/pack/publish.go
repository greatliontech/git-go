package objpack

import (
	"context"
	"io"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

var (
	_ pack.IndexedPackPublisher = (*Store)(nil)
	_ pack.PackStreamPublisher  = (*Store)(nil)
)

// PublishPack publishes pre-ingested pack bytes and index entries into s and
// returns the published pack base name.
func (s *Store) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	pf, err := s.PublishIndexedPack(ctx, packBytes, idxEntries, packChecksum, PackPublishOptions{
		Promisor:          opts.Promisor,
		PromisorRefs:      opts.PromisorRefs,
		Keep:              opts.Keep,
		KeepReason:        opts.KeepReason,
		WriteReverseIndex: opts.WriteReverseIndex,
		ModTime:           opts.ModTime,
		MaxObjects:        opts.MaxObjects,
	})
	if err != nil || pf == nil {
		return "", err
	}
	return pf.Name(), nil
}

// PublishPackStream streams pre-ingested pack bytes from r into a staged
// packfile, verifies them against idxEntries and packChecksum, and publishes
// the pack and its sidecars into s without buffering the pack in memory.
func (s *Store) PublishPackStream(
	ctx context.Context,
	r io.Reader,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	pf, err := s.PublishIndexedPackStream(ctx, r, idxEntries, packChecksum, PackPublishOptions{
		Promisor:          opts.Promisor,
		PromisorRefs:      opts.PromisorRefs,
		Keep:              opts.Keep,
		KeepReason:        opts.KeepReason,
		WriteReverseIndex: opts.WriteReverseIndex,
		ModTime:           opts.ModTime,
		MaxObjects:        opts.MaxObjects,
	})
	if err != nil || pf == nil {
		return "", err
	}
	return pf.Name(), nil
}
