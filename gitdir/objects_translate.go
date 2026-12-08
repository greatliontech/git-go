package gitdir

import (
	"context"
	"io"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/translate"
	objlooseidx "github.com/greatliontech/git-go/stores/object/looseidx"
)

// LoadLooseObjectIdx reads and validates `loose-object-idx` compatibility pairs
// from s and any same-format alternates.
func (s *ObjectStore) LoadLooseObjectIdx(ctx context.Context) ([]translate.Pair, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	compatFormat, err := translate.OppositeFormat(s.format)
	if err != nil {
		return nil, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	var combined []translate.Pair
	for _, st := range append([]*ObjectStore{s}, s.alternatesList()...) {
		if st.Format() != s.format {
			continue
		}
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		pairs, rErr := objlooseidx.Read(st.objectsDir, s.format, compatFormat)
		if rErr != nil {
			return nil, rErr
		}
		combined = append(combined, pairs...)
		if combined, err = translate.ValidatePairs(s.format, compatFormat, combined, objlooseidx.Path(st.objectsDir)); err != nil {
			return nil, err
		}
	}
	return combined, nil
}

// ImportLooseObjectIdx loads, verifies against stored object payloads, and
// imports `loose-object-idx` mappings into ts.
func (s *ObjectStore) ImportLooseObjectIdx(ctx context.Context, ts *translate.TranslatingStore) error {
	candidates, err := s.LoadLooseObjectIdx(ctx)
	if err != nil || len(candidates) == 0 {
		return err
	}
	return translate.VerifyAndImportPairs(ctx, &s.authView, ts, candidates, objlooseidx.Path(s.objectsDir))
}

// HasPromisorEvidence reports whether s or any alternate contains `.promisor`
// packfile evidence, returning the evidence path when present.
func (s *ObjectStore) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	if err := checkContext(ctx); err != nil {
		return "", false, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return "", false, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	for _, st := range append([]*ObjectStore{s}, s.alternatesList()...) {
		ev, ok, err := st.packStore.HasPromisorEvidence(ctx)
		if err != nil || ok {
			return ev, ok, err
		}
	}
	return "", false, nil
}

// TranslatedOpenOptions configures [OpenTranslated].
type TranslatedOpenOptions struct {
	Store                ObjectOptions
	VerifiedInitialPairs []translate.Pair
	LockWaitBound        time.Duration
}

// DefaultTranslatedOpenOptions returns standard [TranslatedOpenOptions] with
// [DefaultObjectOptions] and a 10s mapping-table lock wait bound.
func DefaultTranslatedOpenOptions() TranslatedOpenOptions {
	return TranslatedOpenOptions{
		Store:         DefaultObjectOptions(),
		LockWaitBound: 10 * time.Second,
	}
}

var (
	_ corepack.IndexedPackPublisher = (*ObjectStore)(nil)
	_ corepack.PackStreamPublisher  = (*ObjectStore)(nil)
)

// PublishPack publishes pre-indexed pack bytes into s's local pack directory and
// durably syncs s.objectsDir, satisfying [corepack.IndexedPackPublisher].
func (s *ObjectStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []corepack.IndexEntry,
	packChecksum object.ID,
	opts corepack.PublishOptions,
) (string, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return "", err
		}
	}
	name, err := s.packStore.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
	if err != nil {
		return "", err
	}
	if sErr := fsio.SyncDir(s.objectsDir); sErr != nil {
		return "", &object.OutcomeUnknownError{Subject: name, Cause: sErr}
	}
	return name, nil
}

// PublishPackStream streams pre-ingested pack bytes from r into a staged packfile
// in s's pack directory and durably syncs s.objectsDir, satisfying
// [corepack.PackStreamPublisher].
func (s *ObjectStore) PublishPackStream(
	ctx context.Context,
	r io.Reader,
	idxEntries []corepack.IndexEntry,
	packChecksum object.ID,
	opts corepack.PublishOptions,
) (string, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return "", err
		}
	}
	name, err := s.packStore.PublishPackStream(ctx, r, idxEntries, packChecksum, opts)
	if err != nil {
		return "", err
	}
	if sErr := fsio.SyncDir(s.objectsDir); sErr != nil {
		return "", &object.OutcomeUnknownError{Subject: name, Cause: sErr}
	}
	return name, nil
}

// OpenTranslated opens an [*ObjectStore] at objectsDir paired with a
// [*translate.TranslatingStore] configured for opposite-format hash translation.
func OpenTranslated(ctx context.Context, objectsDir string, storageFormat object.Format, opts TranslatedOpenOptions) (*translate.TranslatingStore, *ObjectStore, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenTranslated is misuse")
	}
	if !storageFormat.Valid() {
		return nil, nil, &object.InvalidIDError{Format: storageFormat}
	}
	if err := checkContext(ctx); err != nil {
		return nil, nil, err
	}
	store, err := OpenObjects(ctx, objectsDir, storageFormat, opts.Store)
	if err != nil {
		return nil, nil, err
	}
	compatFormat, err := translate.OppositeFormat(storageFormat)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	looseOpts := objlooseidx.DefaultOptions()
	looseOpts.SharedPerm = opts.Store.SharedPerm
	looseOpts.CompanionPID = opts.Store.CompanionPID
	// Unverified on-disk loose-object-idx records must not be trusted before
	// ImportLooseObjectIdx verifies object digests.
	looseOpts.SkipInitialLoad = true
	if opts.LockWaitBound > 0 {
		looseOpts.LockTimeout = opts.LockWaitBound
	}
	looseTbl, tErr := objlooseidx.Open(ctx, objectsDir, storageFormat, compatFormat, looseOpts, opts.VerifiedInitialPairs...)
	if tErr != nil {
		_ = store.Close()
		return nil, nil, tErr
	}
	ts, err := translate.OpenTranslatingStore(ctx, store, translate.OpenOptions{
		Table:         looseTbl,
		LockWaitBound: opts.LockWaitBound,
	})
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return ts, store, nil
}
