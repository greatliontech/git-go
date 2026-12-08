package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
)

const maxCapabilityUnwrapDepth = 64

// IOBounds bounds payload read and write streams using plain scalar fields
// whose zero value admits zero payload bytes (`MaxPayloadBytes == 0`).
type IOBounds struct {
	MaxPayloadBytes int64
	IdleTimeout     time.Duration
}

// DefaultIOBounds returns [IOBounds] with `MaxPayloadBytes` set to
// [MaxPayloadHashDomainBytes] (`2^61 - 1`) and a 60s idle timeout.
func DefaultIOBounds() IOBounds {
	return IOBounds{
		MaxPayloadBytes: MaxPayloadHashDomainBytes,
		IdleTimeout:     60 * time.Second,
	}
}

// ValidateIOBounds checks that b carries non-negative bounds within the SHA-256
// message domain.
func ValidateIOBounds(op string, b IOBounds) error {
	if b.IdleTimeout < 0 {
		return &InvalidOptionsError{
			Op:     op,
			Option: "IdleTimeout",
			Reason: "IdleTimeout must be non-negative",
		}
	}
	if b.MaxPayloadBytes < 0 {
		return &InvalidOptionsError{
			Op:     op,
			Option: "MaxPayloadBytes",
			Value:  strconv.FormatInt(b.MaxPayloadBytes, 10),
			Reason: "MaxPayloadBytes must be non-negative",
		}
	}
	if b.MaxPayloadBytes > MaxPayloadHashDomainBytes {
		return &InvalidOptionsError{
			Op:     op,
			Option: "MaxPayloadBytes",
			Value:  strconv.FormatInt(b.MaxPayloadBytes, 10),
			Reason: "MaxPayloadBytes exceeds 2^61 - 1",
		}
	}
	return nil
}

// CheckKnownSizeAdmission checks that size is within `[0, 2^61 - 1]`
// ([ErrInvalidOptions]) and within `b.MaxPayloadBytes` ([ErrLimitExceeded])
// before payload I/O begins.
func CheckKnownSizeAdmission(op string, size int64, b IOBounds) error {
	if err := ValidateIOBounds(op, b); err != nil {
		return err
	}
	if size < 0 {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Size",
			Value:  strconv.FormatInt(size, 10),
			Reason: "payload size must be non-negative",
		}
	}
	if size > MaxPayloadHashDomainBytes {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Size",
			Value:  strconv.FormatInt(size, 10),
			Reason: "payload size reaches or exceeds 2^61 bytes",
		}
	}
	if size > b.MaxPayloadBytes {
		return &LimitExceededError{
			Op:          op,
			LimitName:   "MaxPayloadBytes",
			Limit:       b.MaxPayloadBytes,
			Observed:    size,
			HasObserved: true,
			Reason:      "declared payload size exceeds MaxPayloadBytes",
		}
	}
	return nil
}

// PayloadPresence reports whether a `(SHA-256, size)` payload is stored locally
// without treating presence as repository availability or a retention promise.
type PayloadPresence interface {
	HasPayload(ctx context.Context, pair PayloadPair) (bool, error)
}

// PayloadPresenceFunc adapts a function to [PayloadPresence].
type PayloadPresenceFunc func(ctx context.Context, pair PayloadPair) (bool, error)

// HasPayload validates pair against storage domain invariants and invokes
// f(ctx, pair), returning `(false, ctx.Err())` when f is nil.
func (f PayloadPresenceFunc) HasPayload(ctx context.Context, pair PayloadPair) (bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in PayloadPresenceFunc.HasPayload is misuse")
	}
	if err := pair.ValidateForStorage("has"); err != nil {
		return false, err
	}
	if f == nil {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, pair)
}

// PayloadReader opens a verified payload byte stream for pair within bounds.
type PayloadReader interface {
	OpenPayload(ctx context.Context, pair PayloadPair, bounds IOBounds) (io.ReadCloser, error)
}

// RangePayloadReader is optionally implemented by payload stores (such as
// `stores/lfs/fs` and `stores/lfs/mem`) to open a bounded `[offset,
// offset+length)` byte subrange of `pair` directly without reading and hashing
// preceding unrequested bytes.
type RangePayloadReader interface {
	OpenPayloadRange(ctx context.Context, pair PayloadPair, offset, length int64, bounds IOBounds) (io.ReadCloser, error)
}

// RangePayloadReaderFunc adapts a function to [RangePayloadReader].
type RangePayloadReaderFunc func(ctx context.Context, pair PayloadPair, offset, length int64, bounds IOBounds) (io.ReadCloser, error)

// OpenPayloadRange validates pair, subrange bounds, and IOBounds before
// invoking f, failing with [*InvalidOptionsError] when f is nil.
func (f RangePayloadReaderFunc) OpenPayloadRange(ctx context.Context, pair PayloadPair, offset, length int64, bounds IOBounds) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in RangePayloadReaderFunc.OpenPayloadRange is misuse")
	}
	if err := pair.ValidateForStorage("get-range"); err != nil {
		return nil, err
	}
	if err := CheckKnownSizeAdmission("get-range", pair.Size, bounds); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 || offset > pair.Size || length > pair.Size-offset {
		return nil, &InvalidOptionsError{
			Op:     "get-range",
			Option: "Range",
			Reason: fmt.Sprintf("byte range [%d, %d+%d) out of bounds for payload size %d", offset, offset, length, pair.Size),
		}
	}
	if f == nil {
		return nil, &InvalidOptionsError{Op: "get-range", Option: "RangePayloadReaderFunc", Reason: "nil RangePayloadReaderFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, pair, offset, length, bounds)
}

// PutPayloadOptions configures [PayloadWriter.PutPayload] using plain scalar
// fields.
//
// When `!Expected.IsZero`, the consumed stream must match `Expected.OID` and
// `Expected.Size`.
type PutPayloadOptions struct {
	Expected            PayloadPair
	Bounds              IOBounds
	Repo                RepositoryID
	Uploader            PrincipalID
	RecordAvailability  bool
	RegisterPendingRoot bool
	Now                 time.Time
}

// DefaultPutPayloadOptions returns [PutPayloadOptions] initialized with
// [DefaultIOBounds].
func DefaultPutPayloadOptions() PutPayloadOptions {
	return PutPayloadOptions{
		Bounds: DefaultIOBounds(),
	}
}

// PutPayloadResult summarizes a completed [PayloadWriter.PutPayload] or
// [AvailabilityWriter.UploadAvailablePayload] call.
type PutPayloadResult struct {
	Pair                 PayloadPair
	AlreadyExisted       bool
	AvailabilityRecorded bool
	PendingRootID        string
}

// PayloadWriter consumes and hashes an input stream, atomically publishing the
// verified payload.
type PayloadWriter interface {
	PutPayload(ctx context.Context, r io.Reader, opts PutPayloadOptions) (PutPayloadResult, error)
}

// PayloadReadWriter groups [PayloadReader] and [PayloadWriter] for bidirectional
// payload transfer adapters that do not require [PayloadPresence].
type PayloadReadWriter interface {
	PayloadReader
	PayloadWriter
}

// FilterPayloadStore groups the three local payload capabilities used by
// [Clean], [Smudge], [NewFilterDriver], and multi-request filter-process handlers.
type FilterPayloadStore interface {
	PayloadPresence
	PayloadReader
	PayloadWriter
}

// DeleteOutcome classifies the result of [PayloadDeleter.DeletePayload].
type DeleteOutcome uint8

const (
	// DeleteRemoved indicates the payload and its availability associations were atomically removed.
	DeleteRemoved DeleteOutcome = 1
	// DeleteRetainedProtected indicates the payload was retained because an active root or lease protects it.
	DeleteRetainedProtected DeleteOutcome = 2
	// DeleteAlreadyAbsent indicates the payload was already absent.
	DeleteAlreadyAbsent DeleteOutcome = 3
)

// Valid reports whether o is a defined [DeleteOutcome].
func (o DeleteOutcome) Valid() bool {
	return o >= DeleteRemoved && o <= DeleteAlreadyAbsent
}

// String returns the canonical name of o.
func (o DeleteOutcome) String() string {
	switch o {
	case DeleteRemoved:
		return "removed"
	case DeleteRetainedProtected:
		return "retained-protected"
	case DeleteAlreadyAbsent:
		return "already-absent"
	default:
		return fmt.Sprintf("DeleteOutcome(%d)", o)
	}
}

// DeletePayloadOptions configures [PayloadDeleter.DeletePayload]. When
// `!GraceCutoff.IsZero`, only pending-upload roots created at or after
// `GraceCutoff` protect the payload.
type DeletePayloadOptions struct {
	GraceCutoff time.Time
}

// DefaultDeletePayloadOptions returns zero-valued [DeletePayloadOptions].
func DefaultDeletePayloadOptions() DeletePayloadOptions {
	return DeletePayloadOptions{}
}

// DeletePayloadResult summarizes a [PayloadDeleter.DeletePayload] call.
type DeletePayloadResult struct {
	Pair                PayloadPair
	Outcome             DeleteOutcome
	RemovedAssociations int
}

// PayloadDeleter deletes unreferenced payloads serialized under the store's
// collection lock.
type PayloadDeleter interface {
	DeletePayload(ctx context.Context, pair PayloadPair, opts DeletePayloadOptions) (DeletePayloadResult, error)
}

// AvailabilityRecord records repository-scoped payload availability and the
// stable principal identities of verified uploaders.
type AvailabilityRecord struct {
	Repo      RepositoryID
	Pair      PayloadPair
	Uploaders []PrincipalID
	UpdatedAt time.Time
}

// AvailabilityReader inspects repository-scoped payload availability or
// immutable single-repository ownership without requiring write methods.
type AvailabilityReader interface {
	OwningRepository() (RepositoryID, bool)
	HasAvailability(ctx context.Context, repo RepositoryID, pair PayloadPair) (bool, error)
	Availability(ctx context.Context, repo RepositoryID, pair PayloadPair) (AvailabilityRecord, bool, error)
}

// AvailabilityWriter uploads and verifies payload bytes and records
// repository-scoped availability, uploader identity, and a pending-upload root.
type AvailabilityWriter interface {
	UploadAvailablePayload(ctx context.Context, repo RepositoryID, uploader PrincipalID, r io.Reader, expected PayloadPair, bounds IOBounds, now time.Time) (PutPayloadResult, error)
}

// AvailabilityStore combines [AvailabilityReader] and [AvailabilityWriter].
type AvailabilityStore interface {
	AvailabilityReader
	AvailabilityWriter
}

// CheckStoreOwner verifies that store's immutable owning repository (when
// single-repository server mode is active) matches repo before lookup or
// mutation, failing with [*InvalidOptionsError] on mismatch.
func CheckStoreOwner(store AvailabilityReader, repo RepositoryID, op string) error {
	if repo.IsZero() {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Repo",
			Reason: "repository identity is required",
		}
	}
	if store == nil {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Store",
			Reason: "nil AvailabilityReader",
		}
	}
	if owner, single := store.OwningRepository(); single && owner != repo {
		return &InvalidOptionsError{
			Op:     op,
			Option: "Repo",
			Repo:   repo,
			Reason: "request repository identity does not match single-repository store owner",
		}
	}
	return nil
}

// PendingUploadRoot represents a durable pending-upload retention root in a
// [PayloadStore].
type PendingUploadRoot struct {
	ID        string
	Repo      RepositoryID
	Pair      PayloadPair
	CreatedAt time.Time
}

// RetentionLease represents an active push-verdict retention lease held in a
// [PayloadStore].
type RetentionLease struct {
	ID        RetentionLeaseID
	Repo      RepositoryID
	Pairs     []PayloadPair
	CreatedAt time.Time
}

// PendingRootStore manages durable pending-upload retention roots.
type PendingRootStore interface {
	RegisterPendingRoot(ctx context.Context, repo RepositoryID, pair PayloadPair, now time.Time) (PendingUploadRoot, error)
	RefreshPendingRoot(ctx context.Context, rootID string, now time.Time) error
	WithdrawPendingRoot(ctx context.Context, rootID string) error
	ExpirePendingRoots(ctx context.Context, cutoff time.Time) ([]string, error)
	PendingRoots(ctx context.Context) ([]PendingUploadRoot, error)
}

// RetentionLeaseStore manages push-verdict retention leases.
type RetentionLeaseStore interface {
	AcquireRetentionLease(ctx context.Context, repo RepositoryID, pairs []PayloadPair, now time.Time) (RetentionLease, error)
	ReleaseRetentionLease(ctx context.Context, leaseID RetentionLeaseID) error
	ActiveRetentionLeases(ctx context.Context) ([]RetentionLease, error)
}

// RetentionRootStore combines [PendingRootStore] and [RetentionLeaseStore].
type RetentionRootStore interface {
	PendingRootStore
	RetentionLeaseStore
}

// PayloadEnumerator lists stored completed payloads.
type PayloadEnumerator interface {
	StoredPayloads(ctx context.Context) ([]PayloadPair, error)
}

// CollectionLocker serializes collection checks, retention lease registration,
// and deletions.
type CollectionLocker interface {
	RunUnderCollectionLock(ctx context.Context, fn func(ctx context.Context) error) error
}

// CollectionScanner combines [PayloadEnumerator] and [CollectionLocker].
type CollectionScanner interface {
	PayloadEnumerator
	CollectionLocker
}

// PointerVerdictStore groups the narrow capabilities required for
// collection-locked resolvable-pointer verification.
type PointerVerdictStore interface {
	PayloadPresence
	AvailabilityReader
	RetentionLeaseStore
	CollectionLocker
}

// PrunePayloadStore groups the narrow capabilities required for LFS payload
// pruning.
type PrunePayloadStore interface {
	PayloadEnumerator
	PayloadDeleter
	PendingRootStore
	RetentionLeaseStore
	CollectionLocker
}

// PayloadStore combines the full capability set of an LFS payload store.
type PayloadStore interface {
	PayloadPresence
	PayloadReader
	PayloadWriter
	PayloadDeleter
	AvailabilityStore
	RetentionRootStore
	CollectionScanner
}

// IncompleteLease is an exclusively held partial-download progress handle
// (`incomplete/<oid>.part`).
type IncompleteLease interface {
	OID() OID
	Size() int64
	HashExisting(ctx context.Context) (OID, int64, error)
	Reset() error
	Write(p []byte) (int, error)
	PublishVerified(ctx context.Context, expected PayloadPair, bounds IOBounds) (PutPayloadResult, error)
	CloseRetain() error
	Abandon() error
}

// IncompleteDownloadStore is optionally implemented by payload stores (such as
// `stores/lfs/mem` and `stores/lfs/fs`) that retain resumable partial
// downloads.
type IncompleteDownloadStore interface {
	ClaimIncomplete(ctx context.Context, oid OID) (IncompleteLease, bool, error)
}

// PayloadFileBorrower is optionally implemented by directory-backed payload
// stores so custom transfer agents can read verified complete payload files
// directly while holding collection protection until released.
type PayloadFileBorrower interface {
	BorrowPayloadFile(ctx context.Context, pair PayloadPair) (hostPath string, release func() error, ok bool, err error)
}

// PayloadFileLinker is optionally implemented by directory-backed payload
// stores so local-file transfer compositions can atomically hard-link an
// external regular file after size, SHA-256, and inode verification, falling
// back with `linked == false, err == nil` when hard-linking is unavailable.
type PayloadFileLinker interface {
	LinkVerifiedPayload(ctx context.Context, srcHostPath string, opts PutPayloadOptions) (res PutPayloadResult, linked bool, err error)
}

// RepositoryAvailabilityLookup resolves a repository-available `(OID, Size)`
// pair for `oid` in `repo` without scanning shared storage across repositories.
type RepositoryAvailabilityLookup interface {
	LookupAvailableByOID(ctx context.Context, repo RepositoryID, oid OID) (PayloadPair, bool, error)
}

// PayloadStoreUnwrapper is implemented by payload-store decorators to preserve
// optional capabilities through [UnwrapPayloadAs].
type PayloadStoreUnwrapper interface {
	UnwrapPayloadStore() any
}

// UnwrapPayloadAs traverses [PayloadStoreUnwrapper] chains up to a bounded
// depth and returns the first layer implementing T.
func UnwrapPayloadAs[T any](s any) (T, bool) {
	var zero T
	cur := s
	for depth := 0; cur != nil && depth <= maxCapabilityUnwrapDepth; depth++ {
		if matched, ok := cur.(T); ok {
			return matched, true
		}
		u, ok := cur.(PayloadStoreUnwrapper)
		if !ok {
			return zero, false
		}
		cur = u.UnwrapPayloadStore()
	}
	return zero, false
}

// NewVerifiedPayloadReader wraps rc so reading to EOF verifies both exact
// `expected.Size` and `expected.OID`, enforcing `bounds` (`MaxPayloadBytes` and
// `IdleTimeout`) and reporting mismatches as [*PayloadCorruptError] or
// [*LimitExceededError].
func NewVerifiedPayloadReader(ctx context.Context, op string, expected PayloadPair, bounds IOBounds, rc io.ReadCloser) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in NewVerifiedPayloadReader is misuse")
	}
	if rc == nil {
		return nil, &InvalidOptionsError{Op: op, Option: "Reader", Reason: "nil payload stream"}
	}
	if err := expected.ValidateForStorage(op); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if err := CheckKnownSizeAdmission(op, expected.Size, bounds); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return &verifiedPayloadStream{
		ctx:      ctx,
		op:       op,
		expected: expected,
		bounds:   bounds,
		rc:       rc,
		idleR:    NewIdleBoundedReader(ctx, op, bounds.IdleTimeout, rc),
		hasher:   NewPayloadHasher(),
	}, nil
}

type verifiedPayloadStream struct {
	ctx      context.Context
	op       string
	expected PayloadPair
	bounds   IOBounds
	rc       io.ReadCloser
	idleR    io.ReadCloser
	hasher   *PayloadHasher
	done     bool
	closed   bool
	sticky   error
}

func (s *verifiedPayloadStream) Read(p []byte) (int, error) {
	if s.sticky != nil {
		return 0, s.sticky
	}
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if s.done {
		return 0, io.EOF
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.Close()
		s.sticky = err
		return 0, err
	}

	n, rErr := s.idleR.Read(p)
	if n > 0 {
		newTotal := s.hasher.Size() + int64(n)
		if newTotal > s.bounds.MaxPayloadBytes {
			_ = s.Close()
			s.sticky = &LimitExceededError{
				Op:          s.op,
				LimitName:   "MaxPayloadBytes",
				Limit:       s.bounds.MaxPayloadBytes,
				Observed:    newTotal,
				HasObserved: true,
				Reason:      "payload stream exceeded MaxPayloadBytes",
			}
			return 0, s.sticky
		}
		if newTotal > s.expected.Size {
			_ = s.Close()
			s.sticky = &PayloadCorruptError{
				Op:            s.op,
				Expected:      s.expected,
				ActualSize:    newTotal,
				HasActualSize: true,
				Reason:        "stored payload exceeds expected size",
			}
			return 0, s.sticky
		}
		if _, hErr := s.hasher.Write(p[:n]); hErr != nil {
			_ = s.Close()
			s.sticky = hErr
			return 0, hErr
		}
	}
	if rErr != nil {
		if errors.Is(rErr, io.EOF) {
			gotPair, hErr := s.hasher.SumPair()
			if hErr != nil {
				_ = s.Close()
				s.sticky = hErr
				return 0, hErr
			}
			if gotPair.Size != s.expected.Size || gotPair.OID != s.expected.OID {
				_ = s.Close()
				s.sticky = &PayloadCorruptError{
					Op:            s.op,
					Expected:      s.expected,
					ActualOID:     gotPair.OID,
					HasActualOID:  true,
					ActualSize:    gotPair.Size,
					HasActualSize: true,
					Reason:        "payload digest or size mismatch",
				}
				return 0, s.sticky
			}
			s.done = true
			return n, io.EOF
		}
		_ = s.Close()
		s.sticky = rErr
		return n, rErr
	}
	return n, nil
}

func (s *verifiedPayloadStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.idleR != nil {
		_ = s.idleR.Close()
	}
	return s.rc.Close()
}

// NewBoundedRangeReader wraps rc positioned at `offset` within `expected` so
// reading returns exactly `length` bytes within `bounds` (`MaxPayloadBytes` and
// `IdleTimeout`), failing with [*PayloadCorruptError] if `rc` reaches EOF
// prematurely before `length` bytes are read.
func NewBoundedRangeReader(
	ctx context.Context,
	op string,
	expected PayloadPair,
	offset int64,
	length int64,
	bounds IOBounds,
	rc io.ReadCloser,
) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in NewBoundedRangeReader is misuse")
	}
	if rc == nil {
		return nil, &InvalidOptionsError{Op: op, Option: "Reader", Reason: "nil payload range stream"}
	}
	if err := expected.ValidateForStorage(op); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if err := CheckKnownSizeAdmission(op, expected.Size, bounds); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if offset < 0 || length < 0 || offset > expected.Size || length > expected.Size-offset {
		_ = rc.Close()
		return nil, &InvalidOptionsError{
			Op:     op,
			Option: "Range",
			Reason: fmt.Sprintf("byte range [%d, %d+%d) out of bounds for payload size %d", offset, offset, length, expected.Size),
		}
	}
	if err := ctx.Err(); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return &boundedRangeStream{
		ctx:      ctx,
		op:       op,
		expected: expected,
		offset:   offset,
		length:   length,
		bounds:   bounds,
		rc:       rc,
		idleR:    NewIdleBoundedReader(ctx, op, bounds.IdleTimeout, rc),
		done:     length == 0,
	}, nil
}

type boundedRangeStream struct {
	ctx      context.Context
	op       string
	expected PayloadPair
	offset   int64
	length   int64
	read     int64
	bounds   IOBounds
	rc       io.ReadCloser
	idleR    io.ReadCloser
	done     bool
	closed   bool
	sticky   error
}

func (s *boundedRangeStream) Read(p []byte) (int, error) {
	if s.sticky != nil {
		return 0, s.sticky
	}
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if s.done {
		return 0, io.EOF
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.Close()
		s.sticky = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := s.length - s.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, rErr := s.idleR.Read(p)
	if n > 0 {
		s.read += int64(n)
	}
	if rErr != nil {
		if errors.Is(rErr, io.EOF) {
			if s.read >= s.length {
				s.done = true
				return n, io.EOF
			}
			_ = s.Close()
			s.sticky = &PayloadCorruptError{
				Op:            s.op,
				Expected:      s.expected,
				ActualSize:    s.offset + s.read,
				HasActualSize: true,
				Reason:        "stored payload truncated before end of requested byte range",
			}
			return n, s.sticky
		}
		_ = s.Close()
		s.sticky = rErr
		return n, rErr
	}
	if s.read >= s.length {
		s.done = true
		return n, io.EOF
	}
	return n, nil
}

func (s *boundedRangeStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.idleR != nil {
		_ = s.idleR.Close()
	}
	return s.rc.Close()
}

// ConsumeAndVerifyInput streams r to EOF, enforcing `bounds` and SHA-256 hash
// domain limits (`< 2^61`), calling sink (when non-nil) for each chunk, and
// verifying `expected` when `!expected.IsZero`.
func ConsumeAndVerifyInput(
	ctx context.Context,
	op string,
	r io.Reader,
	expected PayloadPair,
	bounds IOBounds,
	sink io.Writer,
) (PayloadPair, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in ConsumeAndVerifyInput is misuse")
	}
	if err := ValidateIOBounds(op, bounds); err != nil {
		return PayloadPair{}, err
	}
	hasExpected := !expected.IsZero()
	if hasExpected {
		if err := expected.ValidateForStorage(op); err != nil {
			return PayloadPair{}, err
		}
		if err := CheckKnownSizeAdmission(op, expected.Size, bounds); err != nil {
			return PayloadPair{}, err
		}
	}
	if r == nil {
		return PayloadPair{}, &InvalidOptionsError{Op: op, Option: "Reader", Reason: "nil input reader"}
	}
	if err := ctx.Err(); err != nil {
		return PayloadPair{}, err
	}

	idleR := NewIdleBoundedReader(ctx, op, bounds.IdleTimeout, r)
	defer func() { _ = idleR.Close() }()
	h := NewPayloadHasher()
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return PayloadPair{}, err
		}
		n, rErr := idleR.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if int64(n) > MaxPayloadHashDomainBytes-h.Size() {
				return PayloadPair{}, &InvalidOptionsError{
					Op:     op,
					Option: "Size",
					Reason: "payload stream reaches or exceeds 2^61 bytes",
				}
			}
			newSize := h.Size() + int64(n)
			if newSize > bounds.MaxPayloadBytes {
				return PayloadPair{}, &LimitExceededError{
					Op:          op,
					LimitName:   "MaxPayloadBytes",
					Limit:       bounds.MaxPayloadBytes,
					Observed:    newSize,
					HasObserved: true,
					Reason:      "payload input exceeds MaxPayloadBytes",
				}
			}
			if _, wErr := h.Write(chunk); wErr != nil {
				return PayloadPair{}, wErr
			}
			if sink != nil {
				if _, sErr := sink.Write(chunk); sErr != nil {
					return PayloadPair{}, sErr
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return PayloadPair{}, rErr
		}
	}

	got, err := h.SumPair()
	if err != nil {
		return PayloadPair{}, err
	}
	if hasExpected && (got.Size != expected.Size || got.OID != expected.OID) {
		return PayloadPair{}, &PayloadCorruptError{
			Op:            op,
			Expected:      expected,
			ActualOID:     got.OID,
			HasActualOID:  true,
			ActualSize:    got.Size,
			HasActualSize: true,
			Reason:        "uploaded payload digest or size does not match declared pair",
		}
	}
	return got, nil
}

// NewIdleBoundedReader wraps r so blocking Read calls abort with
// [*LimitExceededError] (`LimitName: "IdleTimeout"`) if no progress occurs
// within `idle` (or with `ctx.Err` on context cancellation), without discarding
// bytes returned by completed reads and without closing caller-borrowed streams.
func NewIdleBoundedReader(ctx context.Context, op string, idle time.Duration, r io.Reader) io.ReadCloser {
	if ctx == nil {
		panic("lfs: nil context.Context in NewIdleBoundedReader is misuse")
	}
	var cr *iobound.ContextReader
	if r != nil && (idle > 0 || ctx.Done() != nil) && !iobound.IsImmediateReader(r) {
		cr = iobound.NewContextReader(ctx, r, idle, iobound.ReaderOptions{})
	}
	return &idleBoundedReader{
		ctx:  ctx,
		op:   op,
		idle: idle,
		r:    r,
		cr:   cr,
	}
}

type idleBoundedReader struct {
	ctx       context.Context
	op        string
	idle      time.Duration
	r         io.Reader
	cr        *iobound.ContextReader
	mu        sync.Mutex
	closed    bool
	stickyErr error
}

func (b *idleBoundedReader) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if b.stickyErr != nil {
		err := b.stickyErr
		b.mu.Unlock()
		return 0, err
	}
	b.mu.Unlock()

	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if b.r == nil {
		return 0, &InvalidOptionsError{Op: b.op, Option: "Reader", Reason: "nil input reader"}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.cr == nil {
		return b.r.Read(p)
	}
	n, err := b.cr.Read(p)
	if errors.Is(err, iobound.ErrIdleTimeout) {
		limErr := &LimitExceededError{
			Op:        b.op,
			LimitName: "IdleTimeout",
			Limit:     b.idle.Milliseconds(),
			Reason:    "payload stream read exceeded IdleTimeout",
			Cause:     err,
		}
		b.mu.Lock()
		if b.stickyErr == nil {
			b.stickyErr = limErr
		}
		b.mu.Unlock()
		return n, limErr
	}
	return n, err
}

func (b *idleBoundedReader) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	cr := b.cr
	b.mu.Unlock()
	if cr != nil {
		return cr.Close()
	}
	return nil
}
