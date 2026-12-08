package repository

import (
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

const maxReaderCapabilityHops = 16

// ObjectOptions configures object-store read decoration, persistence admission,
// and on-demand promisor fetching for a [Repository].
type ObjectOptions struct {
	Validator           object.Validator
	WrapReader          func(object.Reader) object.Reader
	PromisorFetcher     promisor.Fetcher
	PromisorSizeFetcher promisor.SizeFetcher
}

// DefaultObjectOptions returns standard [ObjectOptions] with zero read
// decoration, admission validation, or implicit promisor fetching.
func DefaultObjectOptions() ObjectOptions {
	return ObjectOptions{}
}

// PackIngestOptions configures streaming pack ingestion into a [Repository] via
// [Repository.IngestPack].
type PackIngestOptions struct {
	AllowThin             bool
	RecordEntries         bool
	FixThin               bool
	ExternalBaseAdmission pack.BaseAdmitter
	Policy                object.Validator
	MaxInputBytes         uint64
	MaxWholeObjectBytes   uint64
	MaxDeltaResultBytes   uint64
	MaxDeltaChainDepth    uint64
	MaxWorkspaceBytes     uint64
	Backing               pack.BackingStorage
	FixedThinDest         pack.RandomAccessStorage
}

// DefaultPackIngestOptions returns standard [PackIngestOptions].
func DefaultPackIngestOptions() PackIngestOptions {
	return PackIngestOptions{}
}

type repoObjectStore struct {
	repo           *Repository
	reader         object.Reader
	hasReaderChain bool
}

var (
	_ object.Store                        = (*repoObjectStore)(nil)
	_ object.StoreUnwrapper               = (*repoObjectStore)(nil)
	_ object.GuardedCapabilityInterceptor = (*repoObjectStore)(nil)
	_ object.ValidatorReporter            = (*repoObjectStore)(nil)
	_ object.CapabilityRestrictor         = (*repoObjectStore)(nil)
)

func buildObjectStores(repo *Repository, wrappedReader object.Reader, opts ObjectOptions) (decorated, raw *repoObjectStore) {
	readBase := object.Reader(repo.baseObjs)
	if wrappedReader != nil {
		readBase = wrappedReader
	}
	effReader := readBase
	hasPromisor := opts.PromisorFetcher != nil || opts.PromisorSizeFetcher != nil
	if hasPromisor {
		effReader = promisor.NewReaderWithSizeFetcher(readBase, opts.PromisorFetcher, opts.PromisorSizeFetcher)
	}
	decorated = &repoObjectStore{
		repo:           repo,
		reader:         effReader,
		hasReaderChain: wrappedReader != nil || hasPromisor,
	}
	raw = &repoObjectStore{
		repo:           repo,
		reader:         repo.baseObjs,
		hasReaderChain: false,
	}
	return decorated, raw
}

func (s *repoObjectStore) Format() object.Format {
	if s == nil || s.repo == nil || s.repo.baseObjs == nil {
		return 0
	}
	return s.repo.baseObjs.Format()
}

func (s *repoObjectStore) Validator() object.Validator {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.objValidator
}

func (s *repoObjectStore) hasActiveReaderReplacements() bool {
	if s == nil || s.repo == nil {
		return false
	}
	return revision.HasActiveReplacements(s.reader, s.Format())
}

func isVerifyingObjectReader(v any) bool {
	vr, ok := v.(interface{ IsVerifyingReader() bool })
	return ok && vr.IsVerifyingReader()
}

func (s *repoObjectStore) readerChainRestrictions() (object.CapabilityRestriction, bool) {
	if s == nil || s.repo == nil || s.repo.baseObjs == nil {
		return object.RestrictNone, false
	}
	var mask object.CapabilityRestriction
	hasRestrictAll := false
	if s.hasActiveReaderReplacements() {
		mask |= object.RestrictConcrete | object.RestrictAccelerators
	}
	if s.hasReaderChain {
		startFmt := s.Format()
		for cur, hops := any(s.reader), 0; cur != nil && hops < maxReaderCapabilityHops; hops++ {
			if cr, isR := cur.(object.Reader); isR && object.SameReader(cr, s.repo.baseObjs) {
				break
			}
			if isVerifyingObjectReader(cur) {
				mask |= object.RestrictConcrete | object.RestrictRawPackAccess
			}
			if cr, hasCR := cur.(object.CapabilityRestrictor); hasCR {
				rMask := cr.CapabilityRestrictions()
				if rMask&object.RestrictAll != 0 {
					hasRestrictAll = true
					mask = object.RestrictAll
					break
				}
				// Read-only WrapReader decorators must not strip store-level write,
				// delete, or maintenance capabilities on baseObjs.
				mask |= rMask &^ (object.RestrictUnvalidatedWrites | object.RestrictDeletes | object.RestrictMaintenance)
			}
			next, ok := revision.StepReaderCapabilityChain(cur, startFmt)
			if !ok {
				break
			}
			cur = next
		}
	}
	return mask, hasRestrictAll
}

func (s *repoObjectStore) CapabilityRestrictions() object.CapabilityRestriction {
	mask, _ := s.readerChainRestrictions()
	return mask
}

func (s *repoObjectStore) UnwrapStore() object.Reader {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.baseObjs
}

func (s *repoObjectStore) ResolveChunkSourceDelegate() (object.Reader, bool) {
	if s == nil || s.repo == nil || s.repo.baseObjs == nil {
		return nil, false
	}
	if s.hasReaderChain && s.reader != nil {
		return s.reader, true
	}
	return s.repo.baseObjs, true
}

func (s *repoObjectStore) ResolveStoredEntrySource(ctx context.Context, _ object.ID) (object.Reader, bool, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ResolveStoredEntrySource is misuse")
	}
	if s == nil || s.repo == nil || s.repo.baseObjs == nil {
		return nil, false, &object.InvalidIDError{Format: object.FormatUnset}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.hasReaderChain && s.reader != nil {
		return s.reader, true, nil
	}
	return s.repo.baseObjs, true, nil
}

type repoDeleterAdapter struct {
	del object.Deleter
}

func (a repoDeleterAdapter) Delete(ctx context.Context, ids ...object.ID) error {
	return a.del.Delete(ctx, ids...)
}

type repoIndexedPackPublisherAdapter struct {
	pub pack.IndexedPackPublisher
}

func (a repoIndexedPackPublisherAdapter) PublishPack(ctx context.Context, packBytes []byte, entries []pack.IndexEntry, checksum object.ID, opts pack.PublishOptions) (string, error) {
	return a.pub.PublishPack(ctx, packBytes, entries, checksum, opts)
}

type repoPackStreamPublisherAdapter struct {
	pub pack.PackStreamPublisher
}

func (a repoPackStreamPublisherAdapter) PublishPackStream(ctx context.Context, r io.Reader, entries []pack.IndexEntry, checksum object.ID, opts pack.PublishOptions) (string, error) {
	return a.pub.PublishPackStream(ctx, r, entries, checksum, opts)
}

type repoDualPackPublisherAdapter struct {
	repoIndexedPackPublisherAdapter
	repoPackStreamPublisherAdapter
}

func wrapNarrowPackPublisher(idxPub pack.IndexedPackPublisher, streamPub pack.PackStreamPublisher) any {
	switch {
	case idxPub != nil && streamPub != nil:
		return repoDualPackPublisherAdapter{
			repoIndexedPackPublisherAdapter: repoIndexedPackPublisherAdapter{pub: idxPub},
			repoPackStreamPublisherAdapter:  repoPackStreamPublisherAdapter{pub: streamPub},
		}
	case idxPub != nil:
		return repoIndexedPackPublisherAdapter{pub: idxPub}
	case streamPub != nil:
		return repoPackStreamPublisherAdapter{pub: streamPub}
	default:
		return nil
	}
}

func (s *repoObjectStore) GuardedInterceptedCapabilities() []object.GuardedCapability {
	if s == nil || s.repo == nil || s.repo.baseObjs == nil {
		return nil
	}
	base := s.repo.baseObjs
	startFmt := s.Format()
	hasValidator := s.repo.objValidator != nil
	_, hasRestrictAll := s.readerChainRestrictions()
	var guarded []object.GuardedCapability

	if s.hasReaderChain {
		// WrapReader is strictly a read-path decorator chain: guard every node and
		// intercepted capability against concrete unwrapping and write, delete, or
		// maintenance mutations so read-only stubs (such as translate.TranslatingReader)
		// never shadow or refuse store-level mutations owned by baseObjs.
		chainMask := object.RestrictConcrete |
			object.RestrictUnvalidatedWrites |
			object.RestrictDeletes |
			object.RestrictMaintenance
		cur := any(s.reader)
		for hops := 0; cur != nil && hops < maxReaderCapabilityHops; hops++ {
			if cr, isR := cur.(object.Reader); isR && object.SameReader(cr, base) {
				break
			}
			if chainMask&object.RestrictAll != 0 {
				break
			}
			emitCandidate := func(v any, innerMask object.CapabilityRestriction) {
				effMask := chainMask | innerMask
				if v == nil || effMask&object.RestrictAll != 0 {
					return
				}
				guarded = append(guarded, object.GuardedCapability{
					Value:        v,
					Restrictions: effMask,
				})
			}
			if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
				for _, gc := range gci.GuardedInterceptedCapabilities() {
					val, innerMask := object.UnwrapGuardedCapability(gc)
					emitCandidate(val, innerMask)
				}
			} else if ci, ok := cur.(object.CapabilityInterceptor); ok {
				for _, capVal := range ci.InterceptedCapabilities() {
					val, innerMask := object.UnwrapGuardedCapability(capVal)
					emitCandidate(val, innerMask)
				}
			}
			guarded = append(guarded, object.GuardedCapability{
				Value:        cur,
				Restrictions: chainMask,
			})
			if revision.NodeHasActiveReplacements(cur) {
				chainMask |= object.RestrictConcrete | object.RestrictAccelerators
			}
			if isVerifyingObjectReader(cur) {
				chainMask |= object.RestrictConcrete | object.RestrictRawPackAccess
			}
			if cr, hasCR := cur.(object.CapabilityRestrictor); hasCR {
				chainMask |= cr.CapabilityRestrictions()
			}
			next, ok := revision.StepReaderCapabilityChain(cur, startFmt)
			if !ok {
				break
			}
			cur = next
		}
	}

	appendBaseCap := func(v any) {
		if v == nil {
			return
		}
		guarded = append(guarded, object.GuardedCapability{
			Value:        v,
			Restrictions: object.RestrictConcrete,
		})
	}
	if hasRestrictAll {
		// Propagate RestrictAll to block all baseObjs read/custom capabilities via
		// UnwrapStore(), while keeping pure store-level delete and pack-publish
		// capabilities reachable through narrow single-capability adapters.
		if del, ok := object.UnwrapAs[object.Deleter](base); ok {
			appendBaseCap(repoDeleterAdapter{del: del})
		}
		var idxPub pack.IndexedPackPublisher
		var streamPub pack.PackStreamPublisher
		if hasValidator {
			for _, c := range object.BuildValidatorCapabilities(base, s, s.repo.objValidator) {
				if idxPub == nil {
					if p, ok := c.(pack.IndexedPackPublisher); ok {
						idxPub = p
					}
				}
				if streamPub == nil {
					if p, ok := c.(pack.PackStreamPublisher); ok {
						streamPub = p
					}
				}
			}
		} else {
			if p, ok := object.UnwrapAs[pack.IndexedPackPublisher](base); ok {
				idxPub = p
			}
			if p, ok := object.UnwrapAs[pack.PackStreamPublisher](base); ok {
				streamPub = p
			}
		}
		appendBaseCap(wrapNarrowPackPublisher(idxPub, streamPub))
		return guarded
	}

	if hasValidator {
		if ps, ok := object.UnwrapAs[promisor.Persister](base); ok {
			if pc, hasPC := object.UnwrapAs[promisor.Checker](base); hasPC {
				appendBaseCap(&validatedPromisorStoreWithChecker{
					validatedPromisorStore: validatedPromisorStore{
						owner: s,
						ps:    ps,
					},
					pc: pc,
				})
			} else {
				appendBaseCap(&validatedPromisorStore{
					owner: s,
					ps:    ps,
				})
			}
		}
		for _, c := range object.BuildValidatorCapabilities(base, s, s.repo.objValidator) {
			appendBaseCap(c)
		}
	}
	return guarded
}

func (s *repoObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Has is misuse")
	}
	return s.repo.baseObjs.Has(ctx, id)
}

func (s *repoObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("repository: nil context.Context in Object is misuse")
	}
	obj, err := s.reader.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, s), nil
}

func (s *repoObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if ctx == nil {
		panic("repository: nil context.Context in ResolvePrefix is misuse")
	}
	return s.repo.baseObjs.ResolvePrefix(ctx, hexPrefix)
}

func (s *repoObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if ctx == nil {
		panic("repository: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("repository: nil callback in Each is misuse")
	}
	return s.repo.baseObjs.Each(ctx, fn)
}

func (s *repoObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := validateObjectsForPersist(ctx, s.repo.format, s.repo.baseObjs, s.repo.objValidator, objs...); err != nil {
		return err
	}
	return s.repo.baseObjs.Persist(ctx, objs...)
}

type validatedPromisorStore struct {
	owner *repoObjectStore
	ps    promisor.Persister
}

func (v *validatedPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("repository: nil context.Context in PromisorObjects is misuse")
	}
	return v.ps.PromisorObjects(ctx)
}

func (v *validatedPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("repository: nil context.Context in PromisedIDs is misuse")
	}
	return v.ps.PromisedIDs(ctx)
}

func (v *validatedPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	r := v.owner.repo
	if err := validateObjectsForPersist(ctx, r.format, r.baseObjs, r.objValidator, objs...); err != nil {
		return err
	}
	return v.ps.PersistPromisor(ctx, objs...)
}

type validatedPromisorStoreWithChecker struct {
	validatedPromisorStore
	pc promisor.Checker
}

func (v *validatedPromisorStoreWithChecker) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if ctx == nil {
		panic("repository: nil context.Context in IsPromised is misuse")
	}
	return v.pc.IsPromised(ctx, id)
}

type emptyObjectChecker struct{}

func (emptyObjectChecker) Has(context.Context, object.ID) (bool, error) { return false, nil }

func validateObjectsForPersist(
	ctx context.Context,
	format object.Format,
	checker object.Checker,
	v object.Validator,
	roots ...object.Object,
) error {
	if ctx == nil {
		panic("repository: nil context.Context in Persist is misuse")
	}
	rootSet := make(map[object.ID]struct{}, len(roots))
	for _, obj := range roots {
		if obj == nil {
			panic("repository: nil object.Object in Persist is misuse")
		}
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := object.ValidateKind(obj.Kind()); err != nil {
			return err
		}
		rootSet[obj.ID()] = struct{}{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v == nil || len(roots) == 0 {
		return nil
	}

	effChecker := checker
	if effChecker == nil {
		effChecker = emptyObjectChecker{}
	}
	localCtx := promisor.WithoutFetch(ctx)
	return object.WalkUnpersisted(localCtx, effChecker, func(obj object.Object) error {
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := v.ValidateObject(localCtx, obj); err != nil {
			if _, isRoot := rootSet[obj.ID()]; !isRoot && !object.HasInMemoryPayload(obj) && (errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)) {
				return nil
			}
			return err
		}
		return nil
	}, roots...)
}
