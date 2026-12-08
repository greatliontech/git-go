package rerere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

const (
	// DefaultCacheDir is the relative directory name inside a repository's
	// common directory holding rerere recordings (`rr-cache`).
	DefaultCacheDir = "rr-cache"

	// DefaultResolvedDays is the standard 60-day resolved-recording retention
	// window.
	DefaultResolvedDays = 60

	// DefaultUnresolvedDays is the standard 15-day unresolved-recording retention
	// window.
	DefaultUnresolvedDays = 15
)

// VariantState classifies the completeness of one numbered variant under a
// [ConflictIdentity].
type VariantState uint8

const (
	// VariantAbsent indicates neither preimage nor postimage exists (`thisimage`
	// alone does not reserve a variant).
	VariantAbsent VariantState = 0
	// VariantUnresolved indicates preimage exists without postimage.
	VariantUnresolved VariantState = 1
	// VariantIncomplete indicates postimage exists without preimage.
	VariantIncomplete VariantState = 2
	// VariantReplayable indicates both preimage and postimage exist.
	VariantReplayable VariantState = 3
)

// String returns the canonical name of s.
func (s VariantState) String() string {
	switch s {
	case VariantAbsent:
		return "absent"
	case VariantUnresolved:
		return "unresolved"
	case VariantIncomplete:
		return "incomplete"
	case VariantReplayable:
		return "replayable"
	default:
		return "unknown"
	}
}

// Replayable reports whether s is [VariantReplayable].
func (s VariantState) Replayable() bool {
	return s == VariantReplayable
}

// Image holds one complete recording image and its same-instance modification
// time.
type Image struct {
	Bytes      []byte
	ModTime    time.Time
	HasModTime bool
}

// VariantInfo summarizes the observed state and timestamps of one variant under
// a [ConflictIdentity].
type VariantInfo struct {
	Variant             int
	State               VariantState
	HasPreimage         bool
	PreimageModTime     time.Time
	HasPreimageModTime  bool
	HasPostimage        bool
	PostimageModTime    time.Time
	HasPostimageModTime bool
	HasThisimage        bool
}

// VariantRef identifies a specific `(Identity, Variant)` pair.
type VariantRef struct {
	Identity ConflictIdentity
	Variant  int
}

// Cutoffs holds the resolved and unresolved staleness cutoffs for rerere expiry
// and maintenance inquiry.
type Cutoffs struct {
	Resolved   gitdate.ExpiryCutoff
	Unresolved gitdate.ExpiryCutoff
}

// DefaultCutoffs returns standard 60-day resolved and 15-day unresolved cutoffs
// evaluated at now.
func DefaultCutoffs(now time.Time) Cutoffs {
	return Cutoffs{
		Resolved:   gitdate.DaysAgoCutoff(now, DefaultResolvedDays),
		Unresolved: gitdate.DaysAgoCutoff(now, DefaultUnresolvedDays),
	}
}

// DefaultStaleThreshold is the standard stale-variant count threshold (`512`)
// at or above which rerere garbage collection is considered due.
const DefaultStaleThreshold = 512

// CountStaleOptions configures [Store.CountStale] using plain scalar fields.
type CountStaleOptions struct {
	Cutoffs   Cutoffs
	Threshold int
}

// DefaultCountStaleOptions returns standard [CountStaleOptions] evaluated at
// now with [DefaultCutoffs] and `Threshold: 512`.
func DefaultCountStaleOptions(now time.Time) CountStaleOptions {
	return CountStaleOptions{
		Cutoffs:   DefaultCutoffs(now),
		Threshold: DefaultStaleThreshold,
	}
}

// StaleCount holds the result of bounded stale-variant counting across all
// valid identity directories in a rerere store.
type StaleCount struct {
	Count      int
	Threshold  int
	LowerBound bool
	Due        bool
	Cutoffs    Cutoffs
}

// ExpireOptions configures [Store.Expire] using plain scalar fields.
type ExpireOptions struct {
	Cutoffs       Cutoffs
	LockWaitBound time.Duration
}

// DefaultExpireOptions returns standard [ExpireOptions] evaluated at now with
// [DefaultCutoffs].
func DefaultExpireOptions(now time.Time) ExpireOptions {
	return ExpireOptions{
		Cutoffs: DefaultCutoffs(now),
	}
}

// ExpireResult reports completed variant/image/directory removals, retained
// variants, failed items, and unattempted items from [Store.Expire].
type ExpireResult struct {
	Completed        []CacheStep
	RemovedVariants  []VariantRef
	RemovedDirs      []ConflictIdentity
	RetainedVariants []VariantRef
	Failed           []VariantRef
	Unattempted      []VariantRef
	Unknown          []CacheStep
}

// Store is the explicit capability seam for rerere recording storage, satisfied
// symmetrically by in-memory ([MemStore]) and confined-directory ([TreeStore])
// realizations.
type Store interface {
	Format() object.Format
	ListVariants(ctx context.Context, id ConflictIdentity) ([]VariantInfo, error)
	ReadPreimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error)
	ReadPostimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error)
	ClaimPreimage(ctx context.Context, id ConflictIdentity, preferredVariant int, hasPreferred bool, preimage []byte, modTime time.Time, waitBound time.Duration) (int, []CacheStep, error)
	PublishPostimage(ctx context.Context, id ConflictIdentity, variant int, postimage []byte, modTime time.Time, waitBound time.Duration) ([]CacheStep, error)
	TouchPostimage(ctx context.Context, id ConflictIdentity, variant int, modTime time.Time, waitBound time.Duration) ([]CacheStep, error)
	DiscardVariant(ctx context.Context, id ConflictIdentity, variant int, waitBound time.Duration) ([]CacheStep, error)
	ClearUnresolvedVariant(ctx context.Context, id ConflictIdentity, variant int, waitBound time.Duration) ([]CacheStep, error)
	ForgetVariant(ctx context.Context, id ConflictIdentity, selectFn func(ctx context.Context, variant int, preimage, postimage Image) (bool, error), reconstructedPreimage []byte, modTime time.Time, waitBound time.Duration) (int, bool, []CacheStep, error)
	CountStale(ctx context.Context, opts CountStaleOptions) (StaleCount, error)
	Expire(ctx context.Context, opts ExpireOptions) (ExpireResult, error)
}

// IsVariantStale evaluates whether a variant with the given `postimage` and
// `preimage` modification times is stale under cutoffs:
//   - if `hasPost && postModTime.Unix > 0`, stale iff strictly before `cutoffs.Resolved`,
//   - else if `hasPre && preModTime.Unix > 0`, stale iff strictly before `cutoffs.Unresolved`,
//   - otherwise not stale; exact equality with a cutoff is retained.
func IsVariantStale(
	hasPost bool,
	postModTime time.Time,
	hasPre bool,
	preModTime time.Time,
	cutoffs Cutoffs,
) bool {
	if hasPost && postModTime.Unix() > 0 {
		return beforeCutoff(postModTime.Unix(), cutoffs.Resolved)
	}
	if hasPre && preModTime.Unix() > 0 {
		return beforeCutoff(preModTime.Unix(), cutoffs.Unresolved)
	}
	return false
}

func beforeCutoff(tsUnix int64, cutoff gitdate.ExpiryCutoff) bool {
	if tsUnix <= 0 {
		return false
	}
	switch cutoff.Kind {
	case gitdate.ExpiryNever, gitdate.ExpiryUnset:
		return false
	case gitdate.ExpiryAll:
		return true
	default:
		return tsUnix < cutoff.Unix
	}
}

func validateStoreIDAndVariant(op string, storeFmt object.Format, id ConflictIdentity, variant int, checkVariant bool) error {
	if id.IsZero() {
		return &MalformedDataError{
			Operation: op,
			Field:     "identity",
			Reason:    "zero ConflictIdentity",
		}
	}
	if id.Format() != storeFmt {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Identity",
			Reason:    fmt.Sprintf("ConflictIdentity format %s != store format %s", id.Format(), storeFmt),
		}
	}
	if checkVariant && variant < 0 {
		return &MalformedDataError{
			Operation:  op,
			Identity:   id,
			Variant:    variant,
			HasVariant: true,
			Field:      "variant",
			Reason:     "negative variant index",
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// In-Memory Store
// -----------------------------------------------------------------------------

type memVariant struct {
	hasPre   bool
	pre      []byte
	preTime  time.Time
	hasPost  bool
	post     []byte
	postTime time.Time
	hasThis  bool
	thisImg  []byte
	thisTime time.Time
}

func (v *memVariant) state() VariantState {
	if v == nil {
		return VariantAbsent
	}
	switch {
	case v.hasPre && v.hasPost:
		return VariantReplayable
	case v.hasPre:
		return VariantUnresolved
	case v.hasPost:
		return VariantIncomplete
	default:
		return VariantAbsent
	}
}

func (v *memVariant) empty() bool {
	return v == nil || (!v.hasPre && !v.hasPost && !v.hasThis)
}

func validateCutoffs(op string, cutoffs Cutoffs) error {
	if !cutoffs.Resolved.Valid() {
		return &InvalidOptionsError{Operation: op, Option: "Cutoffs.Resolved", Reason: "invalid expiry cutoff"}
	}
	if !cutoffs.Unresolved.Valid() {
		return &InvalidOptionsError{Operation: op, Option: "Cutoffs.Unresolved", Reason: "invalid expiry cutoff"}
	}
	return nil
}

// MemStore is an in-memory [Store] preserving identical variant, image,
// timestamp, counting, and expiry semantics without requiring a host path.
type MemStore struct {
	format object.Format
	mu     sync.RWMutex
	dirs   map[ConflictIdentity]map[int]*memVariant
}

var _ Store = (*MemStore)(nil)

// NewMemStore constructs an empty [MemStore] for format.
func NewMemStore(format object.Format) (*MemStore, error) {
	if !format.Valid() {
		return nil, &InvalidOptionsError{
			Operation: "NewMemStore",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	return &MemStore{
		format: format,
		dirs:   make(map[ConflictIdentity]map[int]*memVariant),
	}, nil
}

// Format returns s's hash algorithm.
func (s *MemStore) Format() object.Format { return s.format }

// PutThisimage stores a `thisimage` artifact in memory (used by tests verifying
// that `thisimage` alone does not reserve a variant and is cleaned by `Clear`
// and `Expire`).
func (s *MemStore) PutThisimage(id ConflictIdentity, variant int, data []byte, modTime time.Time) error {
	if err := validateStoreIDAndVariant("PutThisimage", s.format, id, variant, true); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.dirs[id]
	if vm == nil {
		vm = make(map[int]*memVariant)
		s.dirs[id] = vm
	}
	mv := vm[variant]
	if mv == nil {
		mv = &memVariant{}
		vm[variant] = mv
	}
	mv.hasThis = true
	mv.thisImg = bytes.Clone(data)
	mv.thisTime = modTime
	return nil
}

// HasIdentityDir reports whether id's directory entry exists in s.
func (s *MemStore) HasIdentityDir(id ConflictIdentity) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.dirs[id]
	return ok
}

// ListVariants returns all observed variants for id in ascending variant order.
func (s *MemStore) ListVariants(ctx context.Context, id ConflictIdentity) ([]VariantInfo, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ListVariants is misuse")
	}
	if err := validateStoreIDAndVariant("ListVariants", s.format, id, 0, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	vm := s.dirs[id]
	if len(vm) == 0 {
		return nil, nil
	}
	keys := make([]int, 0, len(vm))
	for k := range vm {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]VariantInfo, 0, len(keys))
	for _, k := range keys {
		mv := vm[k]
		if mv.empty() {
			continue
		}
		out = append(out, VariantInfo{
			Variant:             k,
			State:               mv.state(),
			HasPreimage:         mv.hasPre,
			PreimageModTime:     mv.preTime,
			HasPreimageModTime:  mv.hasPre && !mv.preTime.IsZero(),
			HasPostimage:        mv.hasPost,
			PostimageModTime:    mv.postTime,
			HasPostimageModTime: mv.hasPost && !mv.postTime.IsZero(),
			HasThisimage:        mv.hasThis,
		})
	}
	return out, nil
}

// ReadPreimage reads variant's preimage from s.
func (s *MemStore) ReadPreimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ReadPreimage is misuse")
	}
	if err := validateStoreIDAndVariant("ReadPreimage", s.format, id, variant, true); err != nil {
		return Image{}, err
	}
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	vm := s.dirs[id]
	mv := vm[variant]
	if mv == nil || !mv.hasPre {
		return Image{}, &filetree.NoEntryError{Path: formatRelImagePath(DefaultCacheDir, id, variant, "preimage")}
	}
	return Image{
		Bytes:      bytes.Clone(mv.pre),
		ModTime:    mv.preTime,
		HasModTime: !mv.preTime.IsZero(),
	}, nil
}

// ReadPostimage reads variant's postimage from s.
func (s *MemStore) ReadPostimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ReadPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("ReadPostimage", s.format, id, variant, true); err != nil {
		return Image{}, err
	}
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	vm := s.dirs[id]
	mv := vm[variant]
	if mv == nil || !mv.hasPost {
		return Image{}, &filetree.NoEntryError{Path: formatRelImagePath(DefaultCacheDir, id, variant, "postimage")}
	}
	return Image{
		Bytes:      bytes.Clone(mv.post),
		ModTime:    mv.postTime,
		HasModTime: !mv.postTime.IsZero(),
	}, nil
}

// ClaimPreimage claims or replaces a variant's preimage in s, invalidating any
// stray postimage before publishing preimage.
func (s *MemStore) ClaimPreimage(
	ctx context.Context,
	id ConflictIdentity,
	preferredVariant int,
	hasPreferred bool,
	preimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) (int, []CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ClaimPreimage is misuse")
	}
	if err := validateStoreIDAndVariant("ClaimPreimage", s.format, id, max(0, preferredVariant), false); err != nil {
		return 0, nil, err
	}
	if hasPreferred && preferredVariant < 0 {
		return 0, nil, &MalformedDataError{
			Operation:  "ClaimPreimage",
			Identity:   id,
			Variant:    preferredVariant,
			HasVariant: true,
			Field:      "variant",
			Reason:     "negative preferred variant",
		}
	}
	if waitBound < 0 {
		return 0, nil, &InvalidOptionsError{Operation: "ClaimPreimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.dirs[id]
	if vm == nil {
		vm = make(map[int]*memVariant)
		s.dirs[id] = vm
	}
	chosen := preferredVariant
	if !hasPreferred {
		for v := 0; ; v++ {
			mv := vm[v]
			if mv == nil || (!mv.hasPre && !mv.hasPost) {
				chosen = v
				break
			}
		}
	}
	mv := vm[chosen]
	if mv == nil {
		mv = &memVariant{}
		vm[chosen] = mv
	}
	var steps []CacheStep
	if mv.hasPost {
		mv.hasPost = false
		mv.post = nil
		mv.postTime = time.Time{}
		steps = append(steps, CacheStep{
			Kind:       StepRemovePostimage,
			Path:       formatRelImagePath(DefaultCacheDir, id, chosen, "postimage"),
			Identity:   id,
			Variant:    chosen,
			HasVariant: true,
		})
	}
	stepKind := StepClaimPreimage
	if mv.hasPre {
		stepKind = StepPublishPreimage
	}
	mv.hasPre = true
	mv.pre = bytes.Clone(preimage)
	mv.preTime = modTime
	steps = append(steps, CacheStep{
		Kind:       stepKind,
		Path:       formatRelImagePath(DefaultCacheDir, id, chosen, "preimage"),
		Identity:   id,
		Variant:    chosen,
		HasVariant: true,
		ModTime:    modTime,
		HasModTime: !modTime.IsZero(),
	})
	return chosen, steps, nil
}

// PublishPostimage publishes postimage for `(id, variant)` in s.
func (s *MemStore) PublishPostimage(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	postimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.PublishPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("PublishPostimage", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "PublishPostimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.dirs[id]
	if vm == nil {
		vm = make(map[int]*memVariant)
		s.dirs[id] = vm
	}
	mv := vm[variant]
	if mv == nil {
		mv = &memVariant{}
		vm[variant] = mv
	}
	mv.hasPost = true
	mv.post = bytes.Clone(postimage)
	mv.postTime = modTime
	return []CacheStep{{
		Kind:       StepPublishPostimage,
		Path:       formatRelImagePath(DefaultCacheDir, id, variant, "postimage"),
		Identity:   id,
		Variant:    variant,
		HasVariant: true,
		ModTime:    modTime,
		HasModTime: !modTime.IsZero(),
	}}, nil
}

// TouchPostimage updates the modification time of an existing postimage in s.
func (s *MemStore) TouchPostimage(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	modTime time.Time,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.TouchPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("TouchPostimage", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "TouchPostimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := formatRelImagePath(DefaultCacheDir, id, variant, "postimage")
	vm := s.dirs[id]
	mv := vm[variant]
	if mv == nil || !mv.hasPost {
		return nil, &filetree.NoEntryError{Path: p}
	}
	mv.postTime = modTime
	return []CacheStep{{
		Kind:       StepTouchPostimage,
		Path:       p,
		Identity:   id,
		Variant:    variant,
		HasVariant: true,
		ModTime:    modTime,
		HasModTime: !modTime.IsZero(),
	}}, nil
}

// DiscardVariant removes `postimage` and `preimage` for `(id, variant)` in s.
func (s *MemStore) DiscardVariant(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.DiscardVariant is misuse")
	}
	if err := validateStoreIDAndVariant("DiscardVariant", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "DiscardVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.dirs[id]
	if vm == nil {
		return nil, nil
	}
	mv := vm[variant]
	if mv == nil {
		return nil, nil
	}
	mv.hasPost = false
	mv.post = nil
	mv.postTime = time.Time{}
	mv.hasPre = false
	mv.pre = nil
	mv.preTime = time.Time{}
	if mv.empty() {
		delete(vm, variant)
	}
	return []CacheStep{
		{Kind: StepRemovePostimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "postimage"), Identity: id, Variant: variant, HasVariant: true},
		{Kind: StepRemovePreimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "preimage"), Identity: id, Variant: variant, HasVariant: true},
	}, nil
}

// ClearUnresolvedVariant removes `thisimage`, `postimage`, and `preimage` of
// `(id, variant)` when it is NOT a complete replayable `(preimage, postimage)`
// pair, and removes id's directory if now empty.
func (s *MemStore) ClearUnresolvedVariant(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ClearUnresolvedVariant is misuse")
	}
	if err := validateStoreIDAndVariant("ClearUnresolvedVariant", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "ClearUnresolvedVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm, dirExists := s.dirs[id]
	if !dirExists {
		return []CacheStep{
			{Kind: StepRemoveThisimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "thisimage"), Identity: id, Variant: variant, HasVariant: true},
			{Kind: StepRemovePostimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "postimage"), Identity: id, Variant: variant, HasVariant: true},
			{Kind: StepRemovePreimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "preimage"), Identity: id, Variant: variant, HasVariant: true},
		}, nil
	}
	mv := vm[variant]
	if mv != nil && mv.state() == VariantReplayable {
		return nil, nil
	}
	delete(vm, variant)
	steps := []CacheStep{
		{Kind: StepRemoveThisimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "thisimage"), Identity: id, Variant: variant, HasVariant: true},
		{Kind: StepRemovePostimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "postimage"), Identity: id, Variant: variant, HasVariant: true},
		{Kind: StepRemovePreimage, Path: formatRelImagePath(DefaultCacheDir, id, variant, "preimage"), Identity: id, Variant: variant, HasVariant: true},
	}
	if len(vm) == 0 {
		delete(s.dirs, id)
		steps = append(steps, CacheStep{
			Kind:     StepRemoveDir,
			Path:     DefaultCacheDir + "/" + id.Hex(),
			Identity: id,
		})
	}
	return steps, nil
}

// ForgetVariant selects the lowest replayable variant matching selectFn,
// durably removes its postimage, and replaces its preimage with
// reconstructedPreimage.
func (s *MemStore) ForgetVariant(
	ctx context.Context,
	id ConflictIdentity,
	selectFn func(ctx context.Context, variant int, preimage, postimage Image) (bool, error),
	reconstructedPreimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) (int, bool, []CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.ForgetVariant is misuse")
	}
	if err := validateStoreIDAndVariant("ForgetVariant", s.format, id, 0, false); err != nil {
		return 0, false, nil, err
	}
	if waitBound < 0 {
		return 0, false, nil, &InvalidOptionsError{Operation: "ForgetVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return 0, false, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.dirs[id]
	if len(vm) == 0 {
		return 0, false, nil, nil
	}
	keys := make([]int, 0, len(vm))
	for k := range vm {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	chosen := -1
	for _, k := range keys {
		mv := vm[k]
		if mv == nil || mv.state() != VariantReplayable {
			continue
		}
		preImg := Image{Bytes: bytes.Clone(mv.pre), ModTime: mv.preTime, HasModTime: !mv.preTime.IsZero()}
		postImg := Image{Bytes: bytes.Clone(mv.post), ModTime: mv.postTime, HasModTime: !mv.postTime.IsZero()}
		ok, err := selectFn(ctx, k, preImg, postImg)
		if err != nil {
			return 0, false, nil, err
		}
		if ok {
			chosen = k
			break
		}
	}
	if chosen < 0 {
		return 0, false, nil, nil
	}
	mv := vm[chosen]
	mv.hasPost = false
	mv.post = nil
	mv.postTime = time.Time{}
	mv.hasPre = true
	mv.pre = bytes.Clone(reconstructedPreimage)
	mv.preTime = modTime
	steps := []CacheStep{
		{
			Kind:       StepRemovePostimage,
			Path:       formatRelImagePath(DefaultCacheDir, id, chosen, "postimage"),
			Identity:   id,
			Variant:    chosen,
			HasVariant: true,
		},
		{
			Kind:       StepPublishPreimage,
			Path:       formatRelImagePath(DefaultCacheDir, id, chosen, "preimage"),
			Identity:   id,
			Variant:    chosen,
			HasVariant: true,
			ModTime:    modTime,
			HasModTime: !modTime.IsZero(),
		},
	}
	return chosen, true, steps, nil
}

// CountStale counts stale variants across all identities in s, stopping early
// once a positive Threshold is reached.
func (s *MemStore) CountStale(ctx context.Context, opts CountStaleOptions) (StaleCount, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.CountStale is misuse")
	}
	if opts.Threshold < 0 {
		return StaleCount{}, &InvalidOptionsError{Operation: "CountStale", Option: "Threshold", Reason: "negative Threshold"}
	}
	if err := validateCutoffs("CountStale", opts.Cutoffs); err != nil {
		return StaleCount{}, err
	}
	if err := ctx.Err(); err != nil {
		return StaleCount{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ids := make([]ConflictIdentity, 0, len(s.dirs))
	for id := range s.dirs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, ConflictIdentity.Compare)

	res := StaleCount{
		Threshold: opts.Threshold,
		Cutoffs:   opts.Cutoffs,
	}
	for idIdx, id := range ids {
		if err := ctx.Err(); err != nil {
			return StaleCount{}, err
		}
		vm := s.dirs[id]
		vKeys := make([]int, 0, len(vm))
		for k := range vm {
			vKeys = append(vKeys, k)
		}
		slices.Sort(vKeys)
		for vIdx, k := range vKeys {
			mv := vm[k]
			if mv == nil || (!mv.hasPre && !mv.hasPost) {
				continue
			}
			if IsVariantStale(mv.hasPost, mv.postTime, mv.hasPre, mv.preTime, opts.Cutoffs) {
				res.Count++
				if opts.Threshold > 0 && res.Count >= opts.Threshold {
					res.Due = true
					hasRemaining := vIdx+1 < len(vKeys) || idIdx+1 < len(ids)
					res.LowerBound = hasRemaining
					return res, nil
				}
			}
		}
	}
	if opts.Threshold > 0 {
		res.Due = res.Count >= opts.Threshold
	}
	return res, nil
}

// Expire prunes stale variants across all identities in s and removes empty
// identity directories.
func (s *MemStore) Expire(ctx context.Context, opts ExpireOptions) (ExpireResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in MemStore.Expire is misuse")
	}
	if opts.LockWaitBound < 0 {
		return ExpireResult{}, &InvalidOptionsError{Operation: "Expire", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := validateCutoffs("Expire", opts.Cutoffs); err != nil {
		return ExpireResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ExpireResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ids := make([]ConflictIdentity, 0, len(s.dirs))
	for id := range s.dirs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, ConflictIdentity.Compare)

	var res ExpireResult
	for idIdx, id := range ids {
		if err := ctx.Err(); err != nil {
			for _, remID := range ids[idIdx:] {
				remVM := s.dirs[remID]
				remKeys := make([]int, 0, len(remVM))
				for v, mv := range remVM {
					if mv == nil || (!mv.hasPre && !mv.hasPost) {
						continue
					}
					remKeys = append(remKeys, v)
				}
				slices.Sort(remKeys)
				for _, v := range remKeys {
					res.Unattempted = append(res.Unattempted, VariantRef{Identity: remID, Variant: v})
				}
			}
			return res, wrapOpFailure("Expire", "", id, 0, false, err, res.Completed, nil)
		}
		vm := s.dirs[id]
		vKeys := make([]int, 0, len(vm))
		for k := range vm {
			vKeys = append(vKeys, k)
		}
		slices.Sort(vKeys)
		for _, k := range vKeys {
			mv := vm[k]
			if mv == nil || (!mv.hasPre && !mv.hasPost) {
				continue
			}
			if IsVariantStale(mv.hasPost, mv.postTime, mv.hasPre, mv.preTime, opts.Cutoffs) {
				delete(vm, k)
				res.RemovedVariants = append(res.RemovedVariants, VariantRef{Identity: id, Variant: k})
				res.Completed = append(res.Completed,
					CacheStep{Kind: StepRemoveThisimage, Path: formatRelImagePath(DefaultCacheDir, id, k, "thisimage"), Identity: id, Variant: k, HasVariant: true},
					CacheStep{Kind: StepRemovePostimage, Path: formatRelImagePath(DefaultCacheDir, id, k, "postimage"), Identity: id, Variant: k, HasVariant: true},
					CacheStep{Kind: StepRemovePreimage, Path: formatRelImagePath(DefaultCacheDir, id, k, "preimage"), Identity: id, Variant: k, HasVariant: true},
				)
			} else {
				res.RetainedVariants = append(res.RetainedVariants, VariantRef{Identity: id, Variant: k})
			}
		}
		// Check whether any remaining entry exists in vm.
		anyLeft := false
		for _, rem := range vm {
			if !rem.empty() {
				anyLeft = true
				break
			}
		}
		if !anyLeft {
			delete(s.dirs, id)
			res.RemovedDirs = append(res.RemovedDirs, id)
			res.Completed = append(res.Completed, CacheStep{
				Kind:     StepRemoveDir,
				Path:     DefaultCacheDir + "/" + id.Hex(),
				Identity: id,
			})
		}
	}
	return res, nil
}

// -----------------------------------------------------------------------------
// Confined-Directory Store (`rr-cache/<hex>/` over `filetree.Tree`)
// -----------------------------------------------------------------------------

// TreeStoreOptions configures [NewTreeStore] using plain scalar fields.
type TreeStoreOptions struct {
	Format   object.Format
	CacheDir string
}

// DefaultTreeStoreOptions returns standard [TreeStoreOptions] (`CacheDir: "rr-cache"`).
func DefaultTreeStoreOptions(format object.Format) TreeStoreOptions {
	return TreeStoreOptions{
		Format:   format,
		CacheDir: DefaultCacheDir,
	}
}

// TreeStore implements [Store] over a confined [filetree.Tree] rooted at a
// repository's common directory (`rr-cache/<hex>/`), deriving per-identity
// exclusion from `rr-cache/<hex>.lock` and whole-image publication from
// temporary-file atomic rename with initial modification timestamps.
type TreeStore struct {
	tree     filetree.Tree
	format   object.Format
	cacheDir string
}

var _ Store = (*TreeStore)(nil)

// NewTreeStore constructs a [TreeStore] over tree without creating `rr-cache`
// until the first mutating operation.
func NewTreeStore(tree filetree.Tree, opts TreeStoreOptions) (*TreeStore, error) {
	if tree == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "filetree.Tree",
			Subject:    "rerere.NewTreeStore",
		}
	}
	if !opts.Format.Valid() {
		return nil, &InvalidOptionsError{
			Operation: "NewTreeStore",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	cacheDir := opts.CacheDir
	if cacheDir == "" {
		cacheDir = DefaultCacheDir
	}
	if _, err := filetree.ValidatePath(cacheDir, false); err != nil {
		return nil, &InvalidOptionsError{
			Operation: "NewTreeStore",
			Option:    "CacheDir",
			Value:     cacheDir,
			Reason:    "invalid relative CacheDir",
			Cause:     err,
		}
	}
	return &TreeStore{
		tree:     tree,
		format:   opts.Format,
		cacheDir: cacheDir,
	}, nil
}

// Format returns s's hash algorithm.
func (s *TreeStore) Format() object.Format { return s.format }

func formatRelImagePath(cacheDir string, id ConflictIdentity, variant int, kind string) string {
	base := cacheDir + "/" + id.Hex() + "/" + kind
	if variant <= 0 {
		return base
	}
	return base + "." + strconv.Itoa(variant)
}

func (s *TreeStore) idDirPath(id ConflictIdentity) string {
	return s.cacheDir + "/" + id.Hex()
}

func (s *TreeStore) idLockPath(id ConflictIdentity) string {
	return s.cacheDir + "/" + id.Hex() + ".lock"
}

func (s *TreeStore) imagePath(id ConflictIdentity, variant int, kind string) string {
	return formatRelImagePath(s.cacheDir, id, variant, kind)
}

func (s *TreeStore) acquireIdentityLock(ctx context.Context, id ConflictIdentity, waitBound time.Duration) (func() error, error) {
	targetPath := s.cacheDir + "/" + id.Hex()
	lk, err := s.tree.LockFile(ctx, targetPath, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			CreateParents: true,
			OwnerOnly:     true,
		},
		WaitBound:    max(time.Duration(0), waitBound),
		SentinelOnly: true,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrLockHeld) {
			return nil, &statefiles.LockHeldError{Path: targetPath + ".lock", Cause: err}
		}
		return nil, err
	}
	return lk.Rollback, nil
}

func parseImageEntryName(name string) (kind string, variant int, ok bool) {
	for _, prefix := range []string{"preimage", "postimage", "thisimage"} {
		if name == prefix {
			return prefix, 0, true
		}
		if strings.HasPrefix(name, prefix+".") {
			suffix := name[len(prefix)+1:]
			v, err := parsePositiveDecimalVariant(suffix)
			if err != nil {
				return "", 0, false
			}
			return prefix, v, true
		}
	}
	return "", 0, false
}

// readSameInstanceImage reads complete regular-file bytes together with their
// same-instance modification time.
func readSameInstanceImage(ctx context.Context, tree filetree.Reader, path string) (Image, error) {
	rc, err := tree.Open(ctx, path)
	if err != nil {
		return Image{}, err
	}
	if statter, ok := rc.(interface{ Stat() (fs.FileInfo, error) }); ok {
		st, sErr := statter.Stat()
		if sErr != nil {
			_ = rc.Close()
			return Image{}, sErr
		}
		data, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if jErr := errors.Join(rErr, cErr); jErr != nil {
			return Image{}, jErr
		}
		mt := st.ModTime()
		return Image{
			Bytes:      data,
			ModTime:    mt,
			HasModTime: !mt.IsZero(),
		}, nil
	}
	_ = rc.Close()

	// Fallback for non-OS filetree.Reader implementations (such as MemTree):
	// bracket ReadFile with Lstat and verify inode/mtime+size stability.
	for attempt := 0; attempt < 8; attempt++ {
		if err := ctx.Err(); err != nil {
			return Image{}, err
		}
		fi1, err := tree.Lstat(ctx, path)
		if err != nil {
			return Image{}, err
		}
		if fi1.Kind != filetree.KindRegular {
			return Image{}, &filetree.NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		data, err := tree.ReadFile(ctx, path)
		if err != nil {
			return Image{}, err
		}
		fi2, err := tree.Lstat(ctx, path)
		if err != nil {
			return Image{}, err
		}
		if fi2.Kind != filetree.KindRegular {
			return Image{}, &filetree.NoEntryError{Path: path, Reason: "entry is not a regular file"}
		}
		same := false
		if fi1.HasIdentity && fi2.HasIdentity {
			same = filetree.SameFile(fi1, fi2) && fi1.ModTime.Equal(fi2.ModTime) && fi2.Size == uint64(len(data))
		} else {
			same = fi1.ModTime.Equal(fi2.ModTime) && fi1.Size == fi2.Size && fi2.Size == uint64(len(data))
		}
		if same {
			return Image{
				Bytes:      data,
				ModTime:    fi2.ModTime,
				HasModTime: fi2.HasModTime && !fi2.ModTime.IsZero(),
			}, nil
		}
	}
	return Image{}, &filetree.StorageFailureError{
		Path: path,
		Op:   "read-image",
		Err:  errors.New("concurrent replacement prevented stable image+timestamp read"),
	}
}

func (s *TreeStore) scanIdentityDir(ctx context.Context, id ConflictIdentity) ([]VariantInfo, bool, error) {
	dirPath := s.idDirPath(id)
	entries, err := s.tree.ReadDir(ctx, dirPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, err
	}
	byVar := make(map[int]*VariantInfo)
	for _, ent := range entries {
		kind, v, ok := parseImageEntryName(ent.Name)
		if !ok || ent.Kind != filetree.KindRegular {
			continue
		}
		vi := byVar[v]
		if vi == nil {
			vi = &VariantInfo{Variant: v}
			byVar[v] = vi
		}
		switch kind {
		case "preimage":
			vi.HasPreimage = true
			if ent.HasModTime && !ent.ModTime.IsZero() {
				vi.PreimageModTime = ent.ModTime
				vi.HasPreimageModTime = true
			}
		case "postimage":
			vi.HasPostimage = true
			if ent.HasModTime && !ent.ModTime.IsZero() {
				vi.PostimageModTime = ent.ModTime
				vi.HasPostimageModTime = true
			}
		case "thisimage":
			vi.HasThisimage = true
		}
	}
	keys := make([]int, 0, len(byVar))
	for k := range byVar {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]VariantInfo, 0, len(keys))
	for _, k := range keys {
		vi := byVar[k]
		switch {
		case vi.HasPreimage && vi.HasPostimage:
			vi.State = VariantReplayable
		case vi.HasPreimage:
			vi.State = VariantUnresolved
		case vi.HasPostimage:
			vi.State = VariantIncomplete
		default:
			vi.State = VariantAbsent
		}
		out = append(out, *vi)
	}
	return out, len(entries) == 0, nil
}

// ListVariants inspects `rr-cache/<hex>/` without creating directories or
// locks.
func (s *TreeStore) ListVariants(ctx context.Context, id ConflictIdentity) ([]VariantInfo, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ListVariants is misuse")
	}
	if err := validateStoreIDAndVariant("ListVariants", s.format, id, 0, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	variants, _, err := s.scanIdentityDir(ctx, id)
	return variants, err
}

// ReadPreimage reads a single complete published preimage and its same-instance
// modification time from `rr-cache/<hex>/preimage[.<N>]` without creating
// directories or locks.
func (s *TreeStore) ReadPreimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ReadPreimage is misuse")
	}
	if err := validateStoreIDAndVariant("ReadPreimage", s.format, id, variant, true); err != nil {
		return Image{}, err
	}
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	return readSameInstanceImage(ctx, s.tree, s.imagePath(id, variant, "preimage"))
}

// ReadPostimage reads a single complete published postimage and its
// same-instance modification time from `rr-cache/<hex>/postimage[.<N>]` without
// creating directories or locks.
func (s *TreeStore) ReadPostimage(ctx context.Context, id ConflictIdentity, variant int) (Image, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ReadPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("ReadPostimage", s.format, id, variant, true); err != nil {
		return Image{}, err
	}
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	return readSameInstanceImage(ctx, s.tree, s.imagePath(id, variant, "postimage"))
}

// ClaimPreimage selects or retains a variant under `rr-cache/<hex>.lock`,
// durably removes any stray postimage first, and claims the preimage via
// create-only `AddFile` (retrying variant selection on `ErrEntryExists` when
// `hasPreferred == false`) or atomic `PublishFile` replacement when updating an
// already-assigned variant, supplying `modTime` via `WriteOptions.ModTime`.
func (s *TreeStore) ClaimPreimage(
	ctx context.Context,
	id ConflictIdentity,
	preferredVariant int,
	hasPreferred bool,
	preimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) (int, []CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ClaimPreimage is misuse")
	}
	if err := validateStoreIDAndVariant("ClaimPreimage", s.format, id, max(0, preferredVariant), false); err != nil {
		return 0, nil, err
	}
	if hasPreferred && preferredVariant < 0 {
		return 0, nil, &MalformedDataError{
			Operation:  "ClaimPreimage",
			Identity:   id,
			Variant:    preferredVariant,
			HasVariant: true,
			Field:      "variant",
			Reason:     "negative preferred variant",
		}
	}
	if waitBound < 0 {
		return 0, nil, &InvalidOptionsError{Operation: "ClaimPreimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = unlock() }()

	wOpts := filetree.WriteOptions{
		CreateParents: true,
		ModTime:       modTime,
	}

	var completed []CacheStep
	if hasPreferred {
		postPath := s.imagePath(id, preferredVariant, "postimage")
		if rErr := s.tree.Remove(ctx, postPath); rErr == nil {
			completed = append(completed, CacheStep{
				Kind:       StepRemovePostimage,
				Path:       postPath,
				Identity:   id,
				Variant:    preferredVariant,
				HasVariant: true,
			})
		} else if !errors.Is(rErr, filetree.ErrNoEntry) {
			return 0, completed, wrapOpFailure("ClaimPreimage", postPath, id, preferredVariant, true, rErr, completed, nil)
		}

		prePath := s.imagePath(id, preferredVariant, "preimage")
		if pErr := s.tree.PublishFile(ctx, prePath, preimage, wOpts); pErr != nil {
			var unk []CacheStep
			if errors.Is(pErr, filetree.ErrOutcomeUnknown) {
				unk = append(unk, CacheStep{Kind: StepPublishPreimage, Path: prePath, Identity: id, Variant: preferredVariant, HasVariant: true, ModTime: modTime, HasModTime: !modTime.IsZero()})
			}
			return 0, completed, wrapOpFailure("ClaimPreimage", prePath, id, preferredVariant, true, pErr, completed, unk)
		}
		completed = append(completed, CacheStep{
			Kind:       StepPublishPreimage,
			Path:       prePath,
			Identity:   id,
			Variant:    preferredVariant,
			HasVariant: true,
			ModTime:    modTime,
			HasModTime: !modTime.IsZero(),
		})
		if uErr := unlock(); uErr != nil {
			return preferredVariant, completed, wrapOpFailure("ClaimPreimage", s.idLockPath(id), id, preferredVariant, true, uErr, completed, nil)
		}
		return preferredVariant, completed, nil
	}

	variants, _, err := s.scanIdentityDir(ctx, id)
	if err != nil {
		return 0, nil, err
	}
	occupied := make(map[int]bool, len(variants))
	for _, vi := range variants {
		if vi.HasPreimage || vi.HasPostimage {
			occupied[vi.Variant] = true
		}
	}

	for v := 0; ; v++ {
		if occupied[v] {
			continue
		}
		// Ensure no stray postimage exists before claiming preimage.
		postPath := s.imagePath(id, v, "postimage")
		if rErr := s.tree.Remove(ctx, postPath); rErr == nil {
			completed = append(completed, CacheStep{
				Kind:       StepRemovePostimage,
				Path:       postPath,
				Identity:   id,
				Variant:    v,
				HasVariant: true,
			})
		} else if !errors.Is(rErr, filetree.ErrNoEntry) {
			return 0, completed, wrapOpFailure("ClaimPreimage", postPath, id, v, true, rErr, completed, nil)
		}

		prePath := s.imagePath(id, v, "preimage")
		aErr := s.tree.AddFile(ctx, prePath, preimage, wOpts)
		if aErr == nil {
			completed = append(completed, CacheStep{
				Kind:       StepClaimPreimage,
				Path:       prePath,
				Identity:   id,
				Variant:    v,
				HasVariant: true,
				ModTime:    modTime,
				HasModTime: !modTime.IsZero(),
			})
			if uErr := unlock(); uErr != nil {
				return v, completed, wrapOpFailure("ClaimPreimage", s.idLockPath(id), id, v, true, uErr, completed, nil)
			}
			return v, completed, nil
		}
		if errors.Is(aErr, filetree.ErrEntryExists) {
			// Concurrent writer claimed `v`; retry with next unoccupied variant.
			occupied[v] = true
			continue
		}
		var unk []CacheStep
		if errors.Is(aErr, filetree.ErrOutcomeUnknown) {
			unk = append(unk, CacheStep{Kind: StepClaimPreimage, Path: prePath, Identity: id, Variant: v, HasVariant: true, ModTime: modTime, HasModTime: !modTime.IsZero()})
		}
		return 0, completed, wrapOpFailure("ClaimPreimage", prePath, id, v, true, aErr, completed, unk)
	}
}

// PublishPostimage atomically publishes postimage with `modTime` under
// `rr-cache/<hex>.lock`.
func (s *TreeStore) PublishPostimage(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	postimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.PublishPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("PublishPostimage", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "PublishPostimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	postPath := s.imagePath(id, variant, "postimage")
	pErr := s.tree.PublishFile(ctx, postPath, postimage, filetree.WriteOptions{
		CreateParents: true,
		ModTime:       modTime,
	})
	if pErr != nil {
		var unk []CacheStep
		if errors.Is(pErr, filetree.ErrOutcomeUnknown) {
			unk = append(unk, CacheStep{Kind: StepPublishPostimage, Path: postPath, Identity: id, Variant: variant, HasVariant: true, ModTime: modTime, HasModTime: !modTime.IsZero()})
		}
		return nil, wrapOpFailure("PublishPostimage", postPath, id, variant, true, pErr, nil, unk)
	}
	completed := []CacheStep{{
		Kind:       StepPublishPostimage,
		Path:       postPath,
		Identity:   id,
		Variant:    variant,
		HasVariant: true,
		ModTime:    modTime,
		HasModTime: !modTime.IsZero(),
	}}
	if uErr := unlock(); uErr != nil {
		return completed, wrapOpFailure("PublishPostimage", s.idLockPath(id), id, variant, true, uErr, completed, nil)
	}
	return completed, nil
}

// TouchPostimage updates the modification time of `(id, variant)`'s postimage
// under `rr-cache/<hex>.lock` via [filetree.Tree.SetModTime].
func (s *TreeStore) TouchPostimage(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	modTime time.Time,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.TouchPostimage is misuse")
	}
	if err := validateStoreIDAndVariant("TouchPostimage", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "TouchPostimage", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	postPath := s.imagePath(id, variant, "postimage")
	appliedTime, sErr := s.tree.SetModTime(ctx, postPath, modTime)
	if sErr != nil {
		return nil, wrapOpFailure("TouchPostimage", postPath, id, variant, true, sErr, nil, nil)
	}
	completed := []CacheStep{{
		Kind:       StepTouchPostimage,
		Path:       postPath,
		Identity:   id,
		Variant:    variant,
		HasVariant: true,
		ModTime:    appliedTime,
		HasModTime: !appliedTime.IsZero(),
	}}
	if uErr := unlock(); uErr != nil {
		return completed, wrapOpFailure("TouchPostimage", s.idLockPath(id), id, variant, true, uErr, completed, nil)
	}
	return completed, nil
}

// DiscardVariant durably removes `postimage` then `preimage` of `(id, variant)`
// under `rr-cache/<hex>.lock`, treating already-absent images as completed
// removals.
func (s *TreeStore) DiscardVariant(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.DiscardVariant is misuse")
	}
	if err := validateStoreIDAndVariant("DiscardVariant", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "DiscardVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// If `rr-cache` does not exist at all, avoid creating `rr-cache/<hex>.lock`.
	if _, lErr := s.tree.Lstat(ctx, s.cacheDir); errors.Is(lErr, filetree.ErrNoEntry) {
		return nil, nil
	} else if lErr != nil {
		return nil, lErr
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	var completed []CacheStep
	for _, item := range []struct {
		name string
		kind CacheStepKind
	}{
		{"postimage", StepRemovePostimage},
		{"preimage", StepRemovePreimage},
	} {
		p := s.imagePath(id, variant, item.name)
		rErr := s.tree.Remove(ctx, p)
		if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
			var unk []CacheStep
			if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
				unk = append(unk, CacheStep{Kind: item.kind, Path: p, Identity: id, Variant: variant, HasVariant: true})
			}
			return completed, wrapOpFailure("DiscardVariant", p, id, variant, true, rErr, completed, unk)
		}
		completed = append(completed, CacheStep{
			Kind:       item.kind,
			Path:       p,
			Identity:   id,
			Variant:    variant,
			HasVariant: true,
		})
	}
	if uErr := unlock(); uErr != nil {
		return completed, wrapOpFailure("DiscardVariant", s.idLockPath(id), id, variant, true, uErr, completed, nil)
	}
	return completed, nil
}

// ClearUnresolvedVariant removes `thisimage`, `postimage`, and `preimage` of
// `(id, variant)` when it is not a complete `(preimage, postimage)` pair, then
// removes `rr-cache/<hex>` only when empty.
func (s *TreeStore) ClearUnresolvedVariant(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	waitBound time.Duration,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ClearUnresolvedVariant is misuse")
	}
	if err := validateStoreIDAndVariant("ClearUnresolvedVariant", s.format, id, variant, true); err != nil {
		return nil, err
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{Operation: "ClearUnresolvedVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if _, lErr := s.tree.Lstat(ctx, s.cacheDir); errors.Is(lErr, filetree.ErrNoEntry) {
		return []CacheStep{
			{Kind: StepRemoveThisimage, Path: s.imagePath(id, variant, "thisimage"), Identity: id, Variant: variant, HasVariant: true},
			{Kind: StepRemovePostimage, Path: s.imagePath(id, variant, "postimage"), Identity: id, Variant: variant, HasVariant: true},
			{Kind: StepRemovePreimage, Path: s.imagePath(id, variant, "preimage"), Identity: id, Variant: variant, HasVariant: true},
		}, nil
	} else if lErr != nil {
		return nil, lErr
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	variants, _, err := s.scanIdentityDir(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, vi := range variants {
		if vi.Variant == variant && vi.State == VariantReplayable {
			return nil, nil
		}
	}

	var completed []CacheStep
	for _, item := range []struct {
		name string
		kind CacheStepKind
	}{
		{"thisimage", StepRemoveThisimage},
		{"postimage", StepRemovePostimage},
		{"preimage", StepRemovePreimage},
	} {
		p := s.imagePath(id, variant, item.name)
		rErr := s.tree.Remove(ctx, p)
		if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
			var unk []CacheStep
			if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
				unk = append(unk, CacheStep{Kind: item.kind, Path: p, Identity: id, Variant: variant, HasVariant: true})
			}
			return completed, wrapOpFailure("ClearUnresolvedVariant", p, id, variant, true, rErr, completed, unk)
		}
		completed = append(completed, CacheStep{
			Kind:       item.kind,
			Path:       p,
			Identity:   id,
			Variant:    variant,
			HasVariant: true,
		})
	}

	dirPath := s.idDirPath(id)
	entries, dErr := s.tree.ReadDir(ctx, dirPath)
	if dErr == nil && len(entries) == 0 {
		if rErr := s.tree.Remove(ctx, dirPath); rErr == nil || errors.Is(rErr, filetree.ErrNoEntry) {
			completed = append(completed, CacheStep{
				Kind:     StepRemoveDir,
				Path:     dirPath,
				Identity: id,
			})
		} else if !errors.Is(rErr, filetree.ErrEntryExists) {
			var unk []CacheStep
			if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
				unk = append(unk, CacheStep{Kind: StepRemoveDir, Path: dirPath, Identity: id})
			}
			return completed, wrapOpFailure("ClearUnresolvedVariant", dirPath, id, variant, true, rErr, completed, unk)
		}
	}

	if uErr := unlock(); uErr != nil {
		return completed, wrapOpFailure("ClearUnresolvedVariant", s.idLockPath(id), id, variant, true, uErr, completed, nil)
	}
	return completed, nil
}

// ForgetVariant selects the first replayable variant under
// `rr-cache/<hex>.lock` for which selectFn reports clean replay, durably
// removes its `postimage`, and publishes `reconstructedPreimage` as its
// `preimage`.
func (s *TreeStore) ForgetVariant(
	ctx context.Context,
	id ConflictIdentity,
	selectFn func(ctx context.Context, variant int, preimage, postimage Image) (bool, error),
	reconstructedPreimage []byte,
	modTime time.Time,
	waitBound time.Duration,
) (int, bool, []CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.ForgetVariant is misuse")
	}
	if err := validateStoreIDAndVariant("ForgetVariant", s.format, id, 0, false); err != nil {
		return 0, false, nil, err
	}
	if waitBound < 0 {
		return 0, false, nil, &InvalidOptionsError{Operation: "ForgetVariant", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := ctx.Err(); err != nil {
		return 0, false, nil, err
	}

	if _, lErr := s.tree.Lstat(ctx, s.idDirPath(id)); errors.Is(lErr, filetree.ErrNoEntry) {
		return 0, false, nil, nil
	} else if lErr != nil {
		return 0, false, nil, lErr
	}

	unlock, err := s.acquireIdentityLock(ctx, id, waitBound)
	if err != nil {
		return 0, false, nil, err
	}
	defer func() { _ = unlock() }()

	variants, _, err := s.scanIdentityDir(ctx, id)
	if err != nil {
		return 0, false, nil, err
	}
	chosen := -1
	for _, vi := range variants {
		if vi.State != VariantReplayable {
			continue
		}
		preImg, pErr := readSameInstanceImage(ctx, s.tree, s.imagePath(id, vi.Variant, "preimage"))
		if pErr != nil {
			return 0, false, nil, pErr
		}
		postImg, oErr := readSameInstanceImage(ctx, s.tree, s.imagePath(id, vi.Variant, "postimage"))
		if oErr != nil {
			return 0, false, nil, oErr
		}
		ok, sErr := selectFn(ctx, vi.Variant, preImg, postImg)
		if sErr != nil {
			return 0, false, nil, sErr
		}
		if ok {
			chosen = vi.Variant
			break
		}
	}
	if chosen < 0 {
		return 0, false, nil, nil
	}

	var completed []CacheStep
	postPath := s.imagePath(id, chosen, "postimage")
	if rErr := s.tree.Remove(ctx, postPath); rErr != nil {
		var unk []CacheStep
		if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
			unk = append(unk, CacheStep{Kind: StepRemovePostimage, Path: postPath, Identity: id, Variant: chosen, HasVariant: true})
		}
		return chosen, false, completed, wrapOpFailure("ForgetVariant", postPath, id, chosen, true, rErr, completed, unk)
	}
	completed = append(completed, CacheStep{
		Kind:       StepRemovePostimage,
		Path:       postPath,
		Identity:   id,
		Variant:    chosen,
		HasVariant: true,
	})

	prePath := s.imagePath(id, chosen, "preimage")
	if pErr := s.tree.PublishFile(ctx, prePath, reconstructedPreimage, filetree.WriteOptions{
		CreateParents: true,
		ModTime:       modTime,
	}); pErr != nil {
		var unk []CacheStep
		if errors.Is(pErr, filetree.ErrOutcomeUnknown) {
			unk = append(unk, CacheStep{Kind: StepPublishPreimage, Path: prePath, Identity: id, Variant: chosen, HasVariant: true, ModTime: modTime, HasModTime: !modTime.IsZero()})
		}
		return chosen, false, completed, wrapOpFailure("ForgetVariant", prePath, id, chosen, true, pErr, completed, unk)
	}
	completed = append(completed, CacheStep{
		Kind:       StepPublishPreimage,
		Path:       prePath,
		Identity:   id,
		Variant:    chosen,
		HasVariant: true,
		ModTime:    modTime,
		HasModTime: !modTime.IsZero(),
	})

	if uErr := unlock(); uErr != nil {
		return chosen, true, completed, wrapOpFailure("ForgetVariant", s.idLockPath(id), id, chosen, true, uErr, completed, nil)
	}
	return chosen, true, completed, nil
}

// CountStale counts stale variants across all valid full-hash identity
// directories under `rr-cache`, stopping early once a positive Threshold is
// reached without creating `rr-cache` or locks, and propagating genuine
// read/stat errors rather than treating unreadable storage as zero.
func (s *TreeStore) CountStale(ctx context.Context, opts CountStaleOptions) (StaleCount, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.CountStale is misuse")
	}
	if opts.Threshold < 0 {
		return StaleCount{}, &InvalidOptionsError{Operation: "CountStale", Option: "Threshold", Reason: "negative Threshold"}
	}
	if err := validateCutoffs("CountStale", opts.Cutoffs); err != nil {
		return StaleCount{}, err
	}
	if err := ctx.Err(); err != nil {
		return StaleCount{}, err
	}

	res := StaleCount{
		Threshold: opts.Threshold,
		Cutoffs:   opts.Cutoffs,
	}

	dirEntries, err := s.tree.ReadDir(ctx, s.cacheDir)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return res, nil
		}
		return StaleCount{}, err
	}

	var allIDs []ConflictIdentity
	for _, ent := range dirEntries {
		if ent.Kind != filetree.KindDirectory {
			continue
		}
		id, pErr := NewConflictIdentity(s.format, ent.Name)
		if pErr != nil {
			continue
		}
		allIDs = append(allIDs, id)
	}
	slices.SortFunc(allIDs, ConflictIdentity.Compare)

	for idIdx, id := range allIDs {
		if err := ctx.Err(); err != nil {
			return StaleCount{}, err
		}
		variants, _, vErr := s.scanIdentityDir(ctx, id)
		if vErr != nil {
			return StaleCount{}, vErr
		}
		for vIdx, vi := range variants {
			if !vi.HasPreimage && !vi.HasPostimage {
				continue
			}
			stale, stErr := s.checkVariantStaleStat(ctx, id, vi.Variant, opts.Cutoffs)
			if stErr != nil {
				return StaleCount{}, stErr
			}
			if stale {
				res.Count++
				if opts.Threshold > 0 && res.Count >= opts.Threshold {
					res.Due = true
					hasRemaining := vIdx+1 < len(variants) || idIdx+1 < len(allIDs)
					res.LowerBound = hasRemaining
					return res, nil
				}
			}
		}
	}
	if opts.Threshold > 0 {
		res.Due = res.Count >= opts.Threshold
	}
	return res, nil
}

func (s *TreeStore) checkVariantStaleStat(
	ctx context.Context,
	id ConflictIdentity,
	variant int,
	cutoffs Cutoffs,
) (bool, error) {
	postInfo, postErr := s.tree.Lstat(ctx, s.imagePath(id, variant, "postimage"))
	hasPost := false
	var postTime time.Time
	if postErr == nil {
		if postInfo.Kind == filetree.KindRegular && postInfo.HasModTime {
			hasPost = true
			postTime = postInfo.ModTime
		}
	} else if !errors.Is(postErr, filetree.ErrNoEntry) {
		return false, postErr
	}

	preInfo, preErr := s.tree.Lstat(ctx, s.imagePath(id, variant, "preimage"))
	hasPre := false
	var preTime time.Time
	if preErr == nil {
		if preInfo.Kind == filetree.KindRegular && preInfo.HasModTime {
			hasPre = true
			preTime = preInfo.ModTime
		}
	} else if !errors.Is(preErr, filetree.ErrNoEntry) {
		return false, preErr
	}

	return IsVariantStale(hasPost, postTime, hasPre, preTime, cutoffs), nil
}

// Expire examines all recognized full-hash recording directories in `rr-cache`,
// rechecks each variant's staleness under `rr-cache/<hex>.lock`, durably
// removes `thisimage`, `postimage`, and `preimage` of stale variants, and
// removes only empty identity directories.
func (s *TreeStore) Expire(ctx context.Context, opts ExpireOptions) (ExpireResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in TreeStore.Expire is misuse")
	}
	if opts.LockWaitBound < 0 {
		return ExpireResult{}, &InvalidOptionsError{Operation: "Expire", Option: "LockWaitBound", Reason: "negative LockWaitBound"}
	}
	if err := validateCutoffs("Expire", opts.Cutoffs); err != nil {
		return ExpireResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ExpireResult{}, err
	}

	var res ExpireResult
	dirEntries, err := s.tree.ReadDir(ctx, s.cacheDir)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return res, nil
		}
		return res, err
	}

	var ids []ConflictIdentity
	for _, ent := range dirEntries {
		if ent.Kind != filetree.KindDirectory {
			continue
		}
		id, pErr := NewConflictIdentity(s.format, ent.Name)
		if pErr != nil {
			continue
		}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, ConflictIdentity.Compare)

	appendRemainingUnattempted := func(fromIDIdx int) {
		for _, remID := range ids[fromIDIdx:] {
			if vars, _, sErr := s.scanIdentityDir(context.WithoutCancel(ctx), remID); sErr == nil {
				for _, vi := range vars {
					if vi.HasPreimage || vi.HasPostimage {
						res.Unattempted = append(res.Unattempted, VariantRef{Identity: remID, Variant: vi.Variant})
					}
				}
			}
		}
	}

	for idIdx, id := range ids {
		if err := ctx.Err(); err != nil {
			appendRemainingUnattempted(idIdx)
			return res, wrapOpFailure("Expire", s.idDirPath(id), id, 0, false, err, res.Completed, res.Unknown)
		}

		unlock, lErr := s.acquireIdentityLock(ctx, id, opts.LockWaitBound)
		if lErr != nil {
			appendRemainingUnattempted(idIdx)
			return res, wrapOpFailure("Expire", s.idLockPath(id), id, 0, false, lErr, res.Completed, res.Unknown)
		}

		variants, _, vErr := s.scanIdentityDir(ctx, id)
		if vErr != nil {
			appendRemainingUnattempted(idIdx + 1)
			_ = unlock()
			return res, wrapOpFailure("Expire", s.idDirPath(id), id, 0, false, vErr, res.Completed, res.Unknown)
		}

		for vIdx, vi := range variants {
			if !vi.HasPreimage && !vi.HasPostimage {
				continue
			}
			stale, stErr := s.checkVariantStaleStat(ctx, id, vi.Variant, opts.Cutoffs)
			if stErr != nil {
				res.Failed = append(res.Failed, VariantRef{Identity: id, Variant: vi.Variant})
				for _, remV := range variants[vIdx+1:] {
					if remV.HasPreimage || remV.HasPostimage {
						res.Unattempted = append(res.Unattempted, VariantRef{Identity: id, Variant: remV.Variant})
					}
				}
				appendRemainingUnattempted(idIdx + 1)
				_ = unlock()
				return res, wrapOpFailure("Expire", s.idDirPath(id), id, vi.Variant, true, stErr, res.Completed, res.Unknown)
			}
			if !stale {
				res.RetainedVariants = append(res.RetainedVariants, VariantRef{Identity: id, Variant: vi.Variant})
				continue
			}

			for _, item := range []struct {
				name string
				kind CacheStepKind
			}{
				{"thisimage", StepRemoveThisimage},
				{"postimage", StepRemovePostimage},
				{"preimage", StepRemovePreimage},
			} {
				p := s.imagePath(id, vi.Variant, item.name)
				rErr := s.tree.Remove(ctx, p)
				if rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) {
					res.Failed = append(res.Failed, VariantRef{Identity: id, Variant: vi.Variant})
					if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
						res.Unknown = append(res.Unknown, CacheStep{Kind: item.kind, Path: p, Identity: id, Variant: vi.Variant, HasVariant: true})
					}
					for _, remV := range variants[vIdx+1:] {
						if remV.HasPreimage || remV.HasPostimage {
							res.Unattempted = append(res.Unattempted, VariantRef{Identity: id, Variant: remV.Variant})
						}
					}
					appendRemainingUnattempted(idIdx + 1)
					_ = unlock()
					return res, wrapOpFailure("Expire", p, id, vi.Variant, true, rErr, res.Completed, res.Unknown)
				}
				res.Completed = append(res.Completed, CacheStep{
					Kind:       item.kind,
					Path:       p,
					Identity:   id,
					Variant:    vi.Variant,
					HasVariant: true,
				})
			}
			res.RemovedVariants = append(res.RemovedVariants, VariantRef{Identity: id, Variant: vi.Variant})
		}

		// Remove `rr-cache/<hex>` only when completely empty.
		dirPath := s.idDirPath(id)
		remEntries, dErr := s.tree.ReadDir(ctx, dirPath)
		if dErr == nil && len(remEntries) == 0 {
			if rErr := s.tree.Remove(ctx, dirPath); rErr == nil || errors.Is(rErr, filetree.ErrNoEntry) {
				res.RemovedDirs = append(res.RemovedDirs, id)
				res.Completed = append(res.Completed, CacheStep{
					Kind:     StepRemoveDir,
					Path:     dirPath,
					Identity: id,
				})
			} else if !errors.Is(rErr, filetree.ErrEntryExists) {
				if errors.Is(rErr, filetree.ErrOutcomeUnknown) {
					res.Unknown = append(res.Unknown, CacheStep{Kind: StepRemoveDir, Path: dirPath, Identity: id})
				}
				_ = unlock()
				appendRemainingUnattempted(idIdx + 1)
				return res, wrapOpFailure("Expire", dirPath, id, 0, false, rErr, res.Completed, res.Unknown)
			}
		}

		if uErr := unlock(); uErr != nil {
			appendRemainingUnattempted(idIdx + 1)
			return res, wrapOpFailure("Expire", s.idLockPath(id), id, 0, false, uErr, res.Completed, res.Unknown)
		}
	}

	return res, nil
}
