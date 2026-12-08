package pack

import (
	"cmp"
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

// RecoveryEntryStatus describes the outcome of a single entry in Recover.
type RecoveryEntryStatus uint8

// Status codes reported per pack entry by [Recover].
const (
	RecoveryPublished RecoveryEntryStatus = iota + 1
	RecoveryRejected
	RecoveryUnresolved
	RecoveryUnattempted
	RecoveryOutcomeUnknown
)

// RecoveryEntryOutcome records the recovery outcome of one pack entry.
type RecoveryEntryOutcome struct {
	Index        uint32
	Offset, Size uint64
	WireType     WireEntryType
	ID           object.ID
	Kind         object.Kind
	Status       RecoveryEntryStatus
	Err          error
}

// RecoveryOptions configures pack recovery ([Recover]).
type RecoveryOptions struct {
	Store                                                   object.Persister
	ValidateLinks                                           bool
	Policy                                                  object.Validator
	BaseSource                                              object.Reader
	DisallowExternalBases                                   bool
	ExternalBaseAdmission                                   BaseAdmitter
	MaxInputBytes, MaxWholeObjectBytes, MaxDeltaResultBytes uint64
}

// DefaultRecoveryOptions returns [RecoveryOptions] with structural link validation enabled.
func DefaultRecoveryOptions() RecoveryOptions {
	return RecoveryOptions{
		ValidateLinks: true,
	}
}

// RecoveryResult reports the outcomes and terminal error (if any) of Recover.
type RecoveryResult struct {
	Entries       []RecoveryEntryOutcome
	PublishedIDs  []object.ID
	ConsumedBytes uint64
	Err           error
}

// Recover executes damaged-pack salvage in format over r.
func Recover(ctx context.Context, format object.Format, r io.Reader, opts RecoveryOptions) (*RecoveryResult, error) {
	res := &RecoveryResult{}
	format, err := resolvePackFormat(format, opts.Store, false)
	if err := cmp.Or(err, checkContext(ctx)); err != nil {
		res.Err = err
		return res, err
	}
	if r == nil {
		panic("pack: nil io.Reader in Recover is misuse")
	}

	deltaLimit := cmp.Or(opts.MaxDeltaResultBytes, opts.MaxWholeObjectBytes)
	validateLinks := opts.Policy == nil && opts.ValidateLinks
	pr, rawHasher, _, entryCount, err := openPackInput(ctx, r, format, opts.MaxInputBytes, nil)
	defer func() { _ = pr.rewind() }()
	failRecover := func(err error) (*RecoveryResult, error) {
		res.ConsumedBytes, res.Err = pr.bytesConsumed, err
		return res, err
	}
	if err != nil {
		return failRecover(err)
	}

	res.Entries = make([]RecoveryEntryOutcome, entryCount)
	for i := range entryCount {
		res.Entries[i] = RecoveryEntryOutcome{Index: i, Status: RecoveryUnattempted}
	}

	byOffset, byID := make(map[uint64]externalBaseRecord), make(map[object.ID]externalBaseRecord)
	var pending []ReceivedEntry
	childrenByOffset := make(map[uint64][]int)
	refWaitersByID := make(map[object.ID][]int)
	seenRefBase := make(map[object.ID]bool)
	var refBaseCandidates []object.ID
	var readyQueue []int
	var firstEntryErr error

	recordEntryOutcome := func(idx uint32, offset uint64, wType WireEntryType, id object.ID, kind object.Kind, size uint64, status RecoveryEntryStatus, err error) {
		res.Entries[idx] = RecoveryEntryOutcome{Index: idx, Offset: offset, WireType: wType, ID: id, Kind: kind, Size: size, Status: status, Err: err}
		firstEntryErr = cmp.Or(firstEntryErr, err)
	}
	isControlStop := func(err error) bool {
		return isContextErr(err) || errors.Is(err, ErrLimitExceeded) || errors.Is(err, ErrBaseRefused)
	}

	publishOne := func(idx uint32, offset uint64, wType WireEntryType, kind object.Kind, data []byte) (object.ID, bool, error) {
		id, err := hashBytesObject(ctx, format, kind, data)
		var lazyObj object.Object
		if err == nil {
			lazyObj, err = makeValidatedLazyObject(ctx, format, id, kind, data, opts.Policy, validateLinks)
		}
		if err != nil {
			if isControlStop(err) {
				return object.ID{}, false, err
			}
			if cErr := checkContext(ctx); cErr != nil {
				return object.ID{}, false, cErr
			}
			recordEntryOutcome(idx, offset, wType, id, kind, uint64(len(data)), RecoveryRejected, err)
			return object.ID{}, false, nil
		}
		if opts.Store != nil {
			if pErr := opts.Store.Persist(ctx, lazyObj); pErr != nil {
				status := RecoveryRejected
				if errors.Is(pErr, object.ErrOutcomeUnknown) {
					status = RecoveryOutcomeUnknown
				}
				recordEntryOutcome(idx, offset, wType, id, kind, uint64(len(data)), status, pErr)
				if isContextErr(pErr) || errors.Is(pErr, object.ErrStorageFailure) || errors.Is(pErr, object.ErrOutcomeUnknown) {
					return object.ID{}, false, pErr
				}
				return object.ID{}, false, nil
			}
		}
		rec := externalBaseRecord{id: id, kind: kind, data: data}
		byOffset[offset], byID[id] = rec, rec
		recordEntryOutcome(idx, offset, wType, id, kind, uint64(len(data)), RecoveryPublished, nil)
		res.PublishedIDs = append(res.PublishedIDs, id)
		return id, true, nil
	}

	for i := range entryCount {
		if err := checkContext(ctx); err != nil {
			return failRecover(err)
		}
		f, fErr := readStreamEntry(pr, format, opts.MaxWholeObjectBytes, deltaLimit, false, false, nil)
		if fErr != nil {
			if isControlStop(fErr) {
				return failRecover(fErr)
			}
			recordEntryOutcome(i, f.entryOffset, f.wType, object.ID{}, object.KindInvalid, 0, RecoveryRejected, fErr)
			if len(f.hdrRaw) == 0 {
				break
			}
			continue
		}
		if !f.wType.IsDelta() {
			kind, _ := f.wType.ObjectKind()
			pubID, published, stopErr := publishOne(i, f.entryOffset, f.wType, kind, f.inflated)
			if stopErr != nil {
				return failRecover(stopErr)
			}
			if published {
				if waiters := refWaitersByID[pubID]; len(waiters) > 0 {
					readyQueue = append(readyQueue, waiters...)
					delete(refWaitersByID, pubID)
				}
			}
		} else {
			pIdx := len(pending)
			pending = append(pending, ReceivedEntry{
				Index: i, Offset: f.entryOffset, WireType: f.wType, BaseOffset: f.baseOffset, BaseID: f.baseID, CompressedBytes: f.inflated,
			})
			if f.wType == EntryOFSDelta {
				if _, ok := byOffset[f.baseOffset]; ok {
					readyQueue = append(readyQueue, pIdx)
				} else {
					childrenByOffset[f.baseOffset] = append(childrenByOffset[f.baseOffset], pIdx)
				}
			} else {
				if !seenRefBase[f.baseID] {
					seenRefBase[f.baseID] = true
					refBaseCandidates = append(refBaseCandidates, f.baseID)
				}
				if _, ok := byID[f.baseID]; ok {
					readyQueue = append(readyQueue, pIdx)
				} else {
					refWaitersByID[f.baseID] = append(refWaitersByID[f.baseID], pIdx)
				}
			}
		}
	}

	drainReady := func() error {
		for len(readyQueue) > 0 {
			if (len(readyQueue) & 0xff) == 0 {
				if err := checkContext(ctx); err != nil {
					return err
				}
			}
			pIdx := readyQueue[0]
			readyQueue = readyQueue[1:]
			pd := &pending[pIdx]
			if pd.CompressedBytes == nil {
				continue
			}
			baseRec, hasBase := byID[pd.BaseID]
			if pd.WireType == EntryOFSDelta {
				baseRec, hasBase = byOffset[pd.BaseOffset]
			}
			if !hasBase {
				continue
			}
			prog := pd.CompressedBytes
			pd.CompressedBytes = nil
			resBytes, aErr := delta.Apply(baseRec.data, prog, pd.Offset, deltaLimit)
			if aErr != nil {
				recordEntryOutcome(pd.Index, pd.Offset, pd.WireType, object.ID{}, object.KindInvalid, 0, RecoveryRejected, translateDeltaError(aErr))
				continue
			}
			pubID, published, stopErr := publishOne(pd.Index, pd.Offset, pd.WireType, baseRec.kind, resBytes)
			if stopErr != nil {
				return stopErr
			}
			if published {
				if kids := childrenByOffset[pd.Offset]; len(kids) > 0 {
					readyQueue = append(readyQueue, kids...)
					delete(childrenByOffset, pd.Offset)
				}
				if waiters := refWaitersByID[pubID]; len(waiters) > 0 {
					readyQueue = append(readyQueue, waiters...)
					delete(refWaitersByID, pubID)
				}
			}
		}
		return nil
	}

	if stopErr := drainReady(); stopErr != nil {
		return failRecover(stopErr)
	}

	baseSrc := resolveBaseSource(opts.BaseSource, opts.Store)
	var fatalExtErr error
	extErrByBaseID := make(map[object.ID]error)
	for _, baseID := range refBaseCandidates {
		if err := checkContext(ctx); err != nil {
			return failRecover(err)
		}
		waiters := refWaitersByID[baseID]
		hasPending := false
		for _, pIdx := range waiters {
			if pending[pIdx].CompressedBytes != nil {
				hasPending = true
				break
			}
		}
		if !hasPending {
			continue
		}
		rec, isFatal, fErr := fetchExternalBase(ctx, baseID, baseSrc, opts.DisallowExternalBases, opts.ExternalBaseAdmission)
		if isContextErr(fErr) {
			return failRecover(fErr)
		} else if fErr != nil {
			if isFatal {
				fatalExtErr = cmp.Or(fatalExtErr, fErr)
			} else {
				extErrByBaseID[baseID] = fErr
			}
			continue
		}
		byID[baseID] = rec
		readyQueue = append(readyQueue, waiters...)
		delete(refWaitersByID, baseID)
		if stopErr := drainReady(); stopErr != nil {
			return failRecover(stopErr)
		}
	}

	hasUnresolved := false
	for _, pd := range pending {
		if pd.CompressedBytes != nil {
			hasUnresolved = true
			break
		}
	}
	if hasUnresolved {
		if fatalExtErr != nil {
			return failRecover(fatalExtErr)
		}
		for _, pd := range pending {
			if pd.CompressedBytes != nil {
				var extErr error
				if pd.WireType == EntryRefDelta {
					extErr = extErrByBaseID[pd.BaseID]
				}
				uErr := cmp.Or[error](extErr, &UnresolvedBaseError{BaseID: pd.BaseID, BaseOffset: pd.BaseOffset, Reason: "unresolved delta base during recovery"})
				recordEntryOutcome(pd.Index, pd.Offset, pd.WireType, object.ID{}, object.KindInvalid, 0, RecoveryUnresolved, uErr)
			}
		}
	}

	if _, trErr := verifyStreamTrailer(pr, rawHasher, format); trErr != nil {
		return failRecover(trErr)
	}
	if err := pr.rewind(); err != nil {
		return failRecover(&object.StorageFailureError{Cause: err})
	}
	res.ConsumedBytes, res.Err = pr.bytesConsumed, firstEntryErr
	return res, firstEntryErr
}

func makeValidatedLazyObject(ctx context.Context, format object.Format, id object.ID, kind object.Kind, data []byte, validator object.Validator, validateLinks bool) (object.Object, error) {
	lazyObj, err := object.NewLazyObject(id, kind, object.NewBytesContent(data), nil)
	if err != nil {
		return nil, err
	}
	if validator != nil {
		return lazyObj, validator.ValidateObject(ctx, lazyObj)
	}
	if validateLinks && kind != object.KindBlob {
		_, err = object.ReadLinks(format, kind, data)
	}
	return lazyObj, err
}
