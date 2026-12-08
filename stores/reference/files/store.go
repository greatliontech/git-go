// Package reffiles implements a files-layout reference store brick
// over loose reference files, packed-refs, and logs/ reflogs using native Git
// .lock files and crash-durable file and directory syncs.
//
// Both directory-backed handles ([Open]) and confined relative-path tree handles
// ([OpenTree]) execute through a single internal storage and lockfile host seam
// sharing the same transaction, reflog, packing, expiry, transfer, recovery, and
// physical-inspection engine. Unshadowed packed-refs lookups read from an
// immutable snapshot validated by file stamp or confined-entry identity so
// filtered and partitioned views resolve packed references in O(1) without
// copying the packed map.
//
// With zero [Options], reffiles enforces only brick-own physical layout safety:
// relative slash-separated components without "." or "..", [Options.AccessBoundary]
// confinement, reservation of brick-own control paths ("packed-refs",
// "packed-refs.new", "logs", "logs/*", ".*", and "*.lock"), read-only auto-probing
// of filesystem case sensitivity ([CaseSensitivityAuto]), non-waiting zero lock
// timeouts, and loose-only storage ([Options.EnablePackedRefs] false). Use
// [DefaultOptions] for standard files-layout defaults (enabling
// packed-refs and default lock wait bounds). Structural neighbor exclusion
// ([Options.IgnorePath]), view-scoped member filtering ([Options.MemberFilter]),
// empty-directory retention ([Options.RetainEmptyDir]), physical-inspection name
// syntax ([Options.VerifyRefName]), legacy symlink-ref target recognition
// ([Options.SymlinkTargetMatcher]), packed-refs peel-trait matching
// ([PackOptions.PeelTraitMatcher]), reference-format validation
// ([Options.Validator]), and symbolic-reference dual-logging or rename retargeting
// ([Options.TrackedSymref], [Options.RetargetSymref]) are opt-in.
package reffiles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
)

// Default lock wait bounds for a files-layout reference store.
const (
	DefaultLooseLockTimeout        = 100 * time.Millisecond
	DefaultPackedLockTimeout       = time.Second
	DefaultCoordinationLockTimeout = time.Second
)

// CaseSensitivity configures how [Open] and [OpenTree] determine whether the
// underlying filesystem can exhibit case-folding reference path collisions.
type CaseSensitivity uint8

const (
	// CaseSensitivityAuto probes the root directory read-only at [Open] or [OpenTree] time.
	CaseSensitivityAuto CaseSensitivity = iota
	// CaseSensitive treats the store directory as case-sensitive without probing.
	CaseSensitive
	// CaseInsensitive treats the store directory as case-insensitive without probing.
	CaseInsensitive
)

// Options configures [Open] and [OpenTree] for a files reference store brick.
type Options struct {
	Validator               reference.Validator
	Perm                    fsio.SharedPerm
	CompanionPID            int
	LooseLockTimeout        time.Duration
	PackedLockTimeout       time.Duration
	CoordinationLockTimeout time.Duration
	CaseSensitivity         CaseSensitivity
	EnablePackedRefs        bool
	// IgnorePath optionally excludes structural non-reference neighbor files or
	// subdirectories sharing rootDir (returning true to ignore). Excluded paths
	// and subtrees are pruned in O(1) during scans and WalkPhysical, refused
	// with *reference.InvalidNameError on Lookup, Update, and History operations,
	// and remain excluded across RawStore.
	IgnorePath func(relPath string, isDir bool) bool
	// MemberFilter optionally restricts which relative paths and subdirectories
	// belong to this store view (returning true to admit), pruning rejected
	// directories in O(1) during scans and WalkPhysical and refusing writes or
	// deletions of non-member paths unless admitted by the bound validator. Nil
	// admits all paths not reserved by reffiles's layout or excluded by IgnorePath.
	MemberFilter func(relPath string, isDir bool) bool
	// VerifyRefName optionally supplies a reference-name syntax predicate exposed
	// via [Store.WalkPhysical] to physical-verification consumers.
	VerifyRefName func(refName string, packed bool) bool
	// RetainEmptyDir optionally retains empty loose or reflog subdirectories
	// matching relPath (slash-separated path relative to rootDir or logs/) when
	// pruning empty parent directories. Nil prunes all empty subdirectories up to
	// rootDir and logs/.
	RetainEmptyDir func(relPath string) bool
	// SymlinkTargetMatcher optionally classifies legacy symbolic-link reference
	// targets (core.preferSymlinkRefs); targets for which it returns true are
	// interpreted as symbolic reference names rather than followed as OS files.
	SymlinkTargetMatcher func(linkText string) bool
	ExcludeNames         func(reference.Name) bool
	ExcludePackedNames   func(reference.Name) bool
	// TrackedSymref optionally names the symbolic reference (such as HEAD) that
	// batch updates inspect and dual-log when updating its resolved direct target.
	// Zero disables implicit symbolic-reference dual-logging unless overridden per batch.
	TrackedSymref reference.Name
	// RetargetSymref optionally names the symbolic reference (such as HEAD) that
	// rename transfers inspect, retarget, and dual-log when its direct target is
	// Source. Zero disables implicit rename retargeting unless overridden per call.
	RetargetSymref      reference.Name
	AccessBoundary      string
	RepoDir             string
	CoordinationOwner   reference.StoreID
	Now                 func() time.Time
	TransferGracePeriod time.Duration
}

// DefaultOptions returns the standard [Options] for a files-layout
// reference store brick, enabling packed-refs, auto-probing filesystem case
// sensitivity, and applying Git's default lock wait bounds.
func DefaultOptions() Options {
	return Options{
		LooseLockTimeout:        DefaultLooseLockTimeout,
		PackedLockTimeout:       DefaultPackedLockTimeout,
		CoordinationLockTimeout: DefaultCoordinationLockTimeout,
		CaseSensitivity:         CaseSensitivityAuto,
		EnablePackedRefs:        true,
	}
}

type sharedState struct {
	host                 filesHost
	format               object.Format
	looseTimeout         time.Duration
	packedTimeout        time.Duration
	coordTimeout         time.Duration
	caseInsensitive      bool
	disablePackedRefs    bool
	ignorePath           func(relPath string, isDir bool) bool
	verifyRefName        func(refName string, packed bool) bool
	retainEmptyDir       func(relPath string) bool
	symlinkTargetMatcher func(linkText string) bool
	excludePackedNames   func(reference.Name) bool
	trackedSymref        reference.Name
	retargetSymref       reference.Name
	coordOwner           reference.StoreID
	now                  func() time.Time
	transferGrace        time.Duration
	openOpts             Options

	coordCh chan struct{}
	packed  packedSnapshotCache
}

// Store is a single-directory or single-tree files-layout [reference.Store] and [reflog.Store].
type Store struct {
	shared          *sharedState
	validator       reference.Validator
	memberFilter    func(relPath string, isDir bool) bool
	excludeNames    func(reference.Name) bool
	partitionFilter func(reference.Name) bool
	peer            *Store
	ownerFor        func(string) *Store
	readLayoutVal   filesLayoutValidator
}

type storeIdentityKey struct {
	root string
}

var (
	_ reference.Store                 = (*Store)(nil)
	_ reference.PeeledScanner         = (*Store)(nil)
	_ reflog.Store                    = (*Store)(nil)
	_ reference.PropertyReporter      = (*Store)(nil)
	_ reflog.PropertyReporter         = (*Store)(nil)
	_ reference.ValidatorReporter     = (*Store)(nil)
	_ reference.ValidatorBindable     = (*Store)(nil)
	_ reference.RawViewProvider       = (*Store)(nil)
	_ reference.StoreIdentityReporter = (*Store)(nil)
	_ reference.ObjectIndexReader     = (*Store)(nil)
	_ reference.ExtraRootSource       = (*Store)(nil)
	_ files.PhysicalInspector         = (*Store)(nil)
)

func validateOptionTimeout(d time.Duration, path, name string) (time.Duration, error) {
	if d < 0 {
		return 0, &reference.StorageFailureError{
			Path: path,
			Op:   "validate-" + name,
			Err:  errors.New("negative lock timeout"),
		}
	}
	return d, nil
}

func resolveOverrideTimeout(override opt.Val[time.Duration], def time.Duration, path, name string) (time.Duration, error) {
	if d, ok := override.Get(); ok {
		return validateOptionTimeout(d, path, name)
	}
	return def, nil
}

func validateOpenCommonOptions(errPath string, format object.Format, opts Options) (looseTimeout, packedTimeout, coordTimeout time.Duration, err error) {
	if !format.Valid() {
		return 0, 0, 0, &object.InvalidIDError{Format: format}
	}
	for _, symOpt := range []reference.Name{opts.TrackedSymref, opts.RetargetSymref} {
		if !symOpt.IsZero() {
			if _, err := reference.NewName(symOpt.String()); err != nil {
				return 0, 0, 0, err
			}
			if !files.IsSafeRelativeRefPath(symOpt.String()) {
				return 0, 0, 0, &reference.InvalidNameError{
					Name:   symOpt.String(),
					Reason: "unsafe files-layout reference path",
				}
			}
		}
	}
	looseTimeout, err = validateOptionTimeout(opts.LooseLockTimeout, errPath, "loose-lock-timeout")
	if err != nil {
		return 0, 0, 0, err
	}
	packedTimeout, err = validateOptionTimeout(opts.PackedLockTimeout, errPath, "packed-lock-timeout")
	if err != nil {
		return 0, 0, 0, err
	}
	coordTimeout, err = validateOptionTimeout(opts.CoordinationLockTimeout, errPath, "coord-lock-timeout")
	if err != nil {
		return 0, 0, 0, err
	}
	switch opts.CaseSensitivity {
	case CaseSensitivityAuto, CaseSensitive, CaseInsensitive:
	default:
		return 0, 0, 0, &reference.StorageFailureError{
			Path: errPath,
			Op:   "validate-case-sensitivity",
			Err:  errors.New("invalid CaseSensitivity mode"),
		}
	}
	return looseTimeout, packedTimeout, coordTimeout, nil
}

func validateOpenOptions(rootDir string, format object.Format, opts Options) (looseTimeout, packedTimeout, coordTimeout time.Duration, err error) {
	looseTimeout, packedTimeout, coordTimeout, err = validateOpenCommonOptions(rootDir, format, opts)
	if err != nil {
		return 0, 0, 0, err
	}
	if rootDir == "" || strings.IndexByte(rootDir, 0) >= 0 {
		return 0, 0, 0, &reference.StorageFailureError{Path: rootDir, Op: "open", Err: os.ErrInvalid}
	}
	return looseTimeout, packedTimeout, coordTimeout, nil
}

func openWithHost(
	ctx context.Context,
	host filesHost,
	caseInsensitive bool,
	format object.Format,
	opts Options,
	looseTimeout, packedTimeout, coordTimeout time.Duration,
) (*Store, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	opts.Validator = reference.NormalizeValidator(opts.Validator)
	savedOpts := opts

	st := &sharedState{
		host:                 host,
		format:               format,
		looseTimeout:         looseTimeout,
		packedTimeout:        packedTimeout,
		coordTimeout:         coordTimeout,
		caseInsensitive:      caseInsensitive,
		disablePackedRefs:    !opts.EnablePackedRefs,
		ignorePath:           opts.IgnorePath,
		verifyRefName:        opts.VerifyRefName,
		retainEmptyDir:       opts.RetainEmptyDir,
		symlinkTargetMatcher: opts.SymlinkTargetMatcher,
		excludePackedNames:   opts.ExcludePackedNames,
		trackedSymref:        opts.TrackedSymref,
		retargetSymref:       opts.RetargetSymref,
		coordOwner:           opts.CoordinationOwner,
		now:                  nowFn,
		transferGrace:        opts.TransferGracePeriod,
		openOpts:             savedOpts,
		coordCh:              make(chan struct{}, 1),
	}
	if th, ok := host.(*treeHost); ok {
		th.bindShared(st)
	}
	s := &Store{
		shared:       st,
		validator:    opts.Validator,
		memberFilter: opts.MemberFilter,
		excludeNames: opts.ExcludeNames,
	}
	s.initReadValidator()

	if !st.disablePackedRefs {
		if _, err := s.loadPackedSnapshot(ctx); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Open opens a files reference store brick rooted at rootDir without creating
// or modifying any files.
func Open(ctx context.Context, rootDir string, format object.Format, opts Options) (*Store, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Open is misuse")
	}
	looseTimeout, packedTimeout, coordTimeout, err := validateOpenOptions(rootDir, format, opts)
	if err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	host, caseInsensitive, err := openOSHost(rootDir, opts)
	if err != nil {
		return nil, err
	}
	return openWithHost(ctx, host, caseInsensitive, format, opts, looseTimeout, packedTimeout, coordTimeout)
}

func probeCaseInsensitiveReadOnly(cleanRoot string, rootID fsio.FileIdentity, rootEntries []string) bool {
	existing := make(map[string]struct{}, len(rootEntries))
	for _, e := range rootEntries {
		existing[e] = struct{}{}
	}
	for _, e := range rootEntries {
		flipped, ok := flipFirstASCIILetter(e)
		if !ok {
			continue
		}
		if _, collision := existing[flipped]; collision {
			continue
		}
		_, origID, err1 := fsio.LstatWithIdentity(filepath.Join(cleanRoot, e))
		_, flipID, err2 := fsio.LstatWithIdentity(filepath.Join(cleanRoot, flipped))
		if err1 == nil && err2 == nil && origID.SameAs(flipID) {
			return true
		}
		return false
	}
	base := filepath.Base(cleanRoot)
	parent := filepath.Dir(cleanRoot)
	if flipped, ok := flipFirstASCIILetter(base); ok && parent != cleanRoot {
		if parentEntries, err := os.ReadDir(parent); err == nil {
			hasSibling := false
			for _, pe := range parentEntries {
				if pe.Name() == flipped {
					hasSibling = true
					break
				}
			}
			if !hasSibling {
				if _, flipID, err := fsio.StatWithIdentity(filepath.Join(parent, flipped)); err == nil && rootID.SameAs(flipID) {
					return true
				}
			}
		}
	}
	return false
}

func flipFirstASCIILetter(s string) (string, bool) {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
			return string(b), true
		}
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			return string(b), true
		}
	}
	return "", false
}

// RootDir returns the store's filesystem root directory, or "" when opened
// over a non-OS confined [filetree.Tree] or when s is nil/uninitialized.
func (s *Store) RootDir() string {
	if s == nil || s.shared == nil {
		return ""
	}
	return s.shared.host.rootDir()
}

func (s *Store) errRootPath() string {
	return s.shared.host.displayPath("")
}

func (s *Store) displayPath(rel string) string {
	return s.shared.host.displayPath(rel)
}

func (s *Store) displayLockPath(targetRel string) string {
	return s.shared.host.displayLockPath(targetRel)
}

func (s *Store) samePhysicalStore(other *Store) bool {
	if s == nil || other == nil || s.shared == nil || other.shared == nil {
		return false
	}
	return s.shared == other.shared || s.StoreIdentity() == other.StoreIdentity()
}

func (s *Store) transferEndpointKey() string {
	if s == nil || s.shared == nil {
		return ""
	}
	if root := s.RootDir(); root != "" {
		return root
	}
	return "//" + s.shared.host.orderKey()
}

// Format returns the repository hash format of s, or [object.FormatUnset]
// when s is nil or uninitialized.
func (s *Store) Format() object.Format {
	if s == nil || s.shared == nil {
		return object.FormatUnset
	}
	return s.shared.format
}

// StoreIdentity returns the comparable identity key of s's underlying directory
// or confined tree for self-migration and slot-identity checks, or the zero
// [reference.StoreID] when s is nil or uninitialized.
func (s *Store) StoreIdentity() reference.StoreID {
	if s == nil || s.shared == nil {
		return reference.StoreID{}
	}
	return s.shared.host.storeIdentity()
}

// Validator returns the bound [reference.Validator], if any.
func (s *Store) Validator() reference.Validator {
	if s == nil {
		return nil
	}
	return s.validator
}

// WithValidator returns a shallow view over s bound to v, implementing
// [reference.ValidatorBindable].
func (s *Store) WithValidator(v reference.Validator) reference.Store {
	return s.BindValidator(v)
}

func (s *Store) openOptions() Options {
	out := s.shared.openOpts
	out.Validator = s.validator
	out.MemberFilter = s.memberFilter
	out.ExcludeNames = s.excludeNames
	return out
}

// BindValidator returns a typed shallow view over s sharing the same underlying
// coordination and packed-refs cache while using v for admission.
func (s *Store) BindValidator(v reference.Validator) *Store {
	v = reference.NormalizeValidator(v)
	selfView := &Store{
		shared:          s.shared,
		validator:       v,
		memberFilter:    s.memberFilter,
		excludeNames:    s.excludeNames,
		partitionFilter: s.partitionFilter,
		ownerFor:        s.ownerFor,
	}
	selfView.initReadValidator()
	if s.peer != nil {
		peerView := &Store{
			shared:          s.peer.shared,
			validator:       v,
			memberFilter:    s.peer.memberFilter,
			excludeNames:    s.peer.excludeNames,
			partitionFilter: s.peer.partitionFilter,
			peer:            selfView,
			ownerFor:        s.peer.ownerFor,
		}
		peerView.initReadValidator()
		selfView.peer = peerView
	}
	return selfView
}

func (s *Store) withBatchContext(v reference.Validator, ownerFor func(string) *Store) *Store {
	cp := s.BindValidator(v)
	cp.ownerFor = ownerFor
	if cp.peer != nil {
		cp.peer.ownerFor = ownerFor
	}
	return cp
}

// WithExcludeNames returns a typed shallow view over s sharing the same
// underlying coordination and packed-refs cache while filtering enumerated and
// looked-up names with fn.
func (s *Store) WithExcludeNames(fn func(reference.Name) bool) *Store {
	selfView := &Store{
		shared:          s.shared,
		validator:       s.validator,
		memberFilter:    s.memberFilter,
		excludeNames:    fn,
		partitionFilter: s.partitionFilter,
		ownerFor:        s.ownerFor,
	}
	selfView.initReadValidator()
	if s.peer != nil {
		peerView := &Store{
			shared:          s.peer.shared,
			validator:       s.peer.validator,
			memberFilter:    s.peer.memberFilter,
			excludeNames:    s.peer.excludeNames,
			partitionFilter: s.peer.partitionFilter,
			peer:            selfView,
			ownerFor:        s.peer.ownerFor,
		}
		peerView.initReadValidator()
		selfView.peer = peerView
	}
	return selfView
}

// WithPartitionFilter returns a typed shallow view over s sharing the same
// underlying coordination and packed-refs cache while enforcing fn as a
// structural partition exclusion filter across reads, scans, mutations, and
// [Store.RawStore] views.
func (s *Store) WithPartitionFilter(fn func(reference.Name) bool) *Store {
	selfView := &Store{
		shared:          s.shared,
		validator:       s.validator,
		memberFilter:    s.memberFilter,
		excludeNames:    s.excludeNames,
		partitionFilter: fn,
		ownerFor:        s.ownerFor,
	}
	selfView.initReadValidator()
	if s.peer != nil {
		peerView := &Store{
			shared:          s.peer.shared,
			validator:       s.peer.validator,
			memberFilter:    s.peer.memberFilter,
			excludeNames:    s.peer.excludeNames,
			partitionFilter: s.peer.partitionFilter,
			peer:            selfView,
			ownerFor:        s.peer.ownerFor,
		}
		peerView.initReadValidator()
		selfView.peer = peerView
	}
	return selfView
}

// RawStore returns an unvalidated view over s sharing the same underlying
// coordination, packed-refs cache, structural IgnorePath, and structural
// partition filter while clearing Validator, ExcludeNames, and MemberFilter.
func (s *Store) RawStore() reference.Store {
	selfView := &Store{
		shared:          s.shared,
		partitionFilter: s.partitionFilter,
	}
	selfView.initReadValidator()
	if s.peer != nil {
		peerView := &Store{
			shared:          s.peer.shared,
			partitionFilter: s.peer.partitionFilter,
			peer:            selfView,
		}
		peerView.initReadValidator()
		selfView.peer = peerView
	}
	return selfView
}

// BindPeerPair returns typed shallow views of a and b symmetrically linked as
// sibling worktree/common files bricks so cross-brick transfer cleanup,
// roll-forward, and conflict checks inspect both bricks regardless of which
// view initiates the operation.
func BindPeerPair(a, b *Store) (*Store, *Store) {
	if a == nil || b == nil || a.samePhysicalStore(b) {
		return a, b
	}
	aView := &Store{
		shared:          a.shared,
		validator:       a.validator,
		memberFilter:    a.memberFilter,
		excludeNames:    a.excludeNames,
		partitionFilter: a.partitionFilter,
	}
	bView := &Store{
		shared:          b.shared,
		validator:       b.validator,
		memberFilter:    b.memberFilter,
		excludeNames:    b.excludeNames,
		partitionFilter: b.partitionFilter,
		peer:            aView,
	}
	aView.peer = bView
	aView.initReadValidator()
	bView.initReadValidator()
	return aView, bView
}

// Properties states the behavioral guarantees of s.
func (s *Store) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:           reference.AtomicPerRef,
		ScanSnapshot:          false,
		CaseConflictsPossible: s.shared.caseInsensitive,
		RefusedTransitions:    nil,
	}
}

// ReflogProperties states the Git reflog retention, entry-size, and symref
// dual-logging guarantees of s.
func (s *Store) ReflogProperties() reflog.Properties {
	var tracked, retarget reference.Name
	if !s.shared.trackedSymref.IsZero() && !s.isExcludedRaw(s.shared.trackedSymref.String()) {
		tracked = s.shared.trackedSymref
	}
	if !s.shared.retargetSymref.IsZero() && !s.isExcludedRaw(s.shared.retargetSymref.String()) {
		retarget = s.shared.retargetSymref
	}
	return reflog.Properties{
		Retention:      reflog.RetentionDeletedOnRefDelete,
		MaxEntryBytes:  reflog.MaxHistoryEntryBytes,
		TrackedSymref:  tracked,
		RetargetSymref: retarget,
	}
}

func (s *Store) hasExclusionFilter() bool {
	return s.partitionFilter != nil || s.excludeNames != nil
}

func (s *Store) isExcludedName(n reference.Name) bool {
	return (s.partitionFilter != nil && s.partitionFilter(n)) ||
		(s.excludeNames != nil && s.excludeNames(n))
}

func (s *Store) isExcludedRaw(raw string) bool {
	if !s.hasExclusionFilter() || raw == "" {
		return false
	}
	return s.isExcludedName(reference.RawName(raw))
}

type filesLayoutValidator struct {
	owner    *Store
	ownerFor func(raw string) *Store
	base     reference.Validator
}

func newFilesLayoutValidator(ownerFor func(raw string) *Store, base reference.Validator) reference.Validator {
	return &filesLayoutValidator{ownerFor: ownerFor, base: base}
}

func (v *filesLayoutValidator) resolveOwner(raw string) *Store {
	if v.ownerFor != nil {
		return v.ownerFor(raw)
	}
	if v.owner != nil {
		return v.owner.layoutOwner(raw)
	}
	return nil
}

func (v *filesLayoutValidator) ProfileName() string {
	if pr, ok := v.base.(reference.ValidationProfileReporter); ok {
		return pr.ProfileName()
	}
	return ""
}

func (v *filesLayoutValidator) CompareResolvedOnNoDeref() bool {
	if nr, ok := v.base.(reference.NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

func (v *filesLayoutValidator) IncludeInScan(raw string) bool {
	st := v.resolveOwner(raw)
	if st != nil && !st.isMemberPath(raw, false) {
		return false
	}
	return reference.IncludeInScan(v.base, raw)
}

func (v *filesLayoutValidator) IsNonReferenceMetadata(raw string) bool {
	return reference.IsNonReferenceMetadata(v.base, raw)
}

func (v *filesLayoutValidator) AdmitsNonMemberOperands() bool {
	return reference.AdmitsNonMemberOperands(v.base)
}

func (v *filesLayoutValidator) checkLayoutName(raw string) error {
	if _, err := reference.NewName(raw); err != nil {
		return err
	}
	if !files.IsSafeRelativeRefPath(raw) {
		return &reference.InvalidNameError{
			Name:   raw,
			Reason: "reserved or unsafe files-backend path",
		}
	}
	st := v.resolveOwner(raw)
	if st != nil && st.isIgnoredPath(raw, false) {
		return &reference.InvalidNameError{
			Name:   raw,
			Reason: "excluded by store IgnorePath",
		}
	}
	if !reference.AdmitsNonMemberOperands(v.base) && st != nil && !st.isMemberPath(raw, false) {
		return &reference.InvalidNameError{
			Name:   raw,
			Reason: "excluded by store MemberFilter",
		}
	}
	return nil
}

func (v *filesLayoutValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		if err := v.checkLayoutName(req.OriginalName.String()); err != nil {
			return err
		}
	case reference.ValidateOpStoredTarget:
		if err := v.checkLayoutName(req.StoredTarget); err != nil {
			return err
		}
	case reference.ValidateOpUpdateOperand:
		if err := v.checkLayoutName(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := v.checkLayoutName(req.New.Value().Target().String()); err != nil {
				var inv *reference.InvalidNameError
				reason := err.Error()
				if errors.As(err, &inv) {
					reason = inv.Reason
				}
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: "symbolic target: " + reason,
				}
			}
		}
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			if err := v.checkLayoutName(req.TargetName.String()); err != nil {
				return err
			}
		}
	}
	if v.base != nil {
		return v.base.Validate(ctx, req)
	}
	return nil
}

func (s *Store) layoutOwner(raw string) *Store {
	if s.ownerFor != nil {
		if st := s.ownerFor(raw); st != nil {
			return st
		}
	}
	if s.peer != nil && s.isExcludedRaw(raw) && !s.peer.isExcludedRaw(raw) {
		return s.peer
	}
	return s
}

func (s *Store) initReadValidator() {
	s.readLayoutVal = filesLayoutValidator{owner: s, base: s.validator}
}

func (s *Store) readValidator() reference.Validator {
	if s != nil && s.readLayoutVal.owner == s {
		return &s.readLayoutVal
	}
	return &filesLayoutValidator{owner: s, base: s.validator}
}

func (s *Store) mutationValidator() reference.Validator {
	base := s.validator
	if s.hasExclusionFilter() {
		base = reference.NewExcludeValidator(base, s.isExcludedName)
	}
	return &filesLayoutValidator{owner: s, base: base}
}

func looseRel(rawName string) (string, bool) {
	if !files.IsSafeRelativeRefPath(rawName) {
		return "", false
	}
	return rawName, true
}

func logRel(rawName string) (string, bool) {
	if !files.IsSafeRelativeRefPath(rawName) {
		return "", false
	}
	return "logs/" + rawName, true
}

func (s *Store) isIgnoredPath(raw string, isDir bool) bool {
	return isIgnoredRelPath(s.shared.ignorePath, raw, isDir)
}

func (s *Store) isMemberPath(raw string, isDir bool) bool {
	if !files.IsSafeRelativeRefPath(raw) {
		return false
	}
	if s.isIgnoredPath(raw, isDir) {
		return false
	}
	if s.memberFilter == nil {
		return true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '/' && !s.memberFilter(raw[:i], true) {
			return false
		}
	}
	return s.memberFilter(raw, isDir)
}

type looseReadState uint8

const (
	looseAbsent looseReadState = iota
	loosePresent
	looseRaceRetry
)

func (s *Store) readLooseEntry(ctx context.Context, rawName string) (reference.SnapshotEntry, looseReadState, error) {
	rel, ok := looseRel(rawName)
	if !ok {
		return reference.SnapshotEntry{}, looseAbsent, nil
	}
	dispPath := s.displayPath(rel)
	lfi, exists, err := s.shared.host.lstat(ctx, rel)
	if err != nil {
		return reference.SnapshotEntry{}, looseAbsent, mapTreeErrorToReference(err, dispPath, "lstat")
	}
	if !exists || lfi.isDir() {
		return reference.SnapshotEntry{}, looseAbsent, nil
	}

	if lfi.isSymlink() {
		linkText, rlExists, rlErr := s.shared.host.readlink(ctx, rel)
		if rlErr != nil {
			return reference.SnapshotEntry{}, looseAbsent, mapTreeErrorToReference(rlErr, dispPath, "readlink")
		}
		if !rlExists {
			return reference.SnapshotEntry{}, looseRaceRetry, nil
		}
		slashLink := filepath.ToSlash(linkText)
		if s.shared.symlinkTargetMatcher != nil && s.shared.symlinkTargetMatcher(slashLink) {
			if tName, nErr := reference.NewName(slashLink); nErr == nil {
				val, _ := reference.NewSymbolic(tName)
				se, effErr := reference.EffectiveSnapshotEntry(ctx, rawName, reference.SnapshotEntry{
					Value:    val,
					RawBytes: []byte(slashLink),
				}, s.readValidator())
				if effErr != nil {
					return reference.SnapshotEntry{}, looseAbsent, effErr
				}
				return se, loosePresent, nil
			}
		}

		data, state, detail, sErr := s.shared.host.resolveLooseSymlink(ctx, rel, linkText)
		if sErr != nil {
			return reference.SnapshotEntry{}, looseAbsent, sErr
		}
		switch state {
		case symlinkDisappeared:
			return reference.SnapshotEntry{}, looseRaceRetry, nil
		case symlinkTargetDir:
			return reference.SnapshotEntry{}, looseAbsent, nil
		case symlinkTargetNonRegular:
			if !strings.Contains(rawName, "/") {
				return reference.SnapshotEntry{}, looseAbsent, nil
			}
			return reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: detail,
			}, loosePresent, nil
		case symlinkDanglingOrLoop:
			if !strings.Contains(rawName, "/") {
				return reference.SnapshotEntry{}, looseAbsent, nil
			}
			return reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: detail,
				RawBytes:     []byte(linkText),
			}, loosePresent, nil
		}
		se, dErr := s.decodeLooseBytes(ctx, rawName, data)
		if dErr != nil {
			return reference.SnapshotEntry{}, looseAbsent, dErr
		}
		return se, loosePresent, nil
	}

	if !lfi.isRegular() {
		if !strings.Contains(rawName, "/") {
			return reference.SnapshotEntry{}, looseAbsent, nil
		}
		return reference.SnapshotEntry{
			Broken:       true,
			BrokenDetail: "loose reference entry is neither regular file nor symlink",
		}, loosePresent, nil
	}

	data, rExists, rErr := s.shared.host.readFile(ctx, rel)
	if rErr != nil {
		return reference.SnapshotEntry{}, looseAbsent, mapTreeErrorToReference(rErr, dispPath, "read")
	}
	if !rExists {
		return reference.SnapshotEntry{}, looseRaceRetry, nil
	}
	se, dErr := s.decodeLooseBytes(ctx, rawName, data)
	if dErr != nil {
		return reference.SnapshotEntry{}, looseAbsent, dErr
	}
	return se, loosePresent, nil
}

func (s *Store) decodeLooseBytes(ctx context.Context, rawName string, data []byte) (reference.SnapshotEntry, error) {
	val, err := files.ParseLoose(ctx, s.shared.format, rawName, data, s.readValidator())
	if err != nil {
		if !errors.Is(err, reference.ErrCorrupt) {
			return reference.SnapshotEntry{}, err
		}
		return reference.SnapshotEntry{
			Broken:       true,
			BrokenDetail: err.Error(),
			RawBytes:     slices.Clone(data),
		}, nil
	}
	return reference.SnapshotEntry{
		Value:    val,
		RawBytes: slices.Clone(data),
	}, nil
}

func (s *Store) loadPackedSnapshot(ctx context.Context) (*packedSnapshot, error) {
	if s.shared.disablePackedRefs {
		return &emptyPackedSnapshot, nil
	}
	return s.shared.host.loadPackedSnapshot(
		ctx,
		&s.shared.packed,
		s.shared.format,
		s.shared.ignorePath,
		s.shared.excludePackedNames,
	)
}

func (s *Store) lookupPackedRef(ctx context.Context, rawName string) (files.PackedRecord, bool, error) {
	if s.shared.disablePackedRefs || s.isExcludedRaw(rawName) {
		return files.PackedRecord{}, false, nil
	}
	snap, err := s.loadPackedSnapshot(ctx)
	if err != nil || !snap.present {
		return files.PackedRecord{}, false, err
	}
	rec, ok := snap.records[rawName]
	return rec, ok, nil
}

func (s *Store) findPackedPrefixConflict(ctx context.Context, name string) (string, bool, error) {
	if s.shared.disablePackedRefs {
		return "", false, nil
	}
	snap, err := s.loadPackedSnapshot(ctx)
	if err != nil || !snap.present || len(snap.records) == 0 {
		return "", false, err
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			anc := name[:i]
			if !s.isExcludedRaw(anc) {
				if _, ok := snap.records[anc]; ok {
					return anc, true, nil
				}
			}
		}
	}
	desc, err := s.firstPackedDescendantInSnapshot(snap, name)
	if err != nil {
		return "", false, err
	}
	return desc, desc != "", nil
}

func (s *Store) firstPackedDescendant(ctx context.Context, prefixName string) (string, error) {
	if s.shared.disablePackedRefs {
		return "", nil
	}
	snap, err := s.loadPackedSnapshot(ctx)
	if err != nil || !snap.present || len(snap.records) == 0 {
		return "", err
	}
	return s.firstPackedDescendantInSnapshot(snap, prefixName)
}

func (s *Store) firstPackedDescendantInSnapshot(snap *packedSnapshot, prefixName string) (string, error) {
	descPrefix := prefixName + "/"
	if snap.file.Traits.Sorted {
		startIdx, _ := slices.BinarySearchFunc(snap.file.Records, descPrefix, func(r files.PackedRecord, target string) int {
			return strings.Compare(r.Name.String(), target)
		})
		for j := startIdx; j < len(snap.file.Records); j++ {
			k := snap.file.Records[j].Name.String()
			if !strings.HasPrefix(k, descPrefix) {
				break
			}
			if _, ok := snap.records[k]; ok && !s.isExcludedRaw(k) {
				return k, nil
			}
		}
		return "", nil
	}

	var match string
	for k := range snap.records {
		if strings.HasPrefix(k, descPrefix) && !s.isExcludedRaw(k) {
			if match == "" || k < match {
				match = k
			}
		}
	}
	return match, nil
}

func validatePackedRecordPaths(packedPath string, records []files.PackedRecord) error {
	for _, r := range records {
		if !files.IsSafeRelativeRefPath(r.Name.String()) {
			return &reference.CorruptError{
				Location: packedPath,
				Detail:   "packed-refs record " + r.Name.String() + " uses reserved or unsafe files-backend path",
			}
		}
	}
	return nil
}

// InvalidateCache evicts the cached `packed-refs` snapshot held by s so the
// next read reloads `packed-refs` unconditionally. Safe to call on a nil or
// uninitialized receiver.
func (s *Store) InvalidateCache() {
	if s == nil || s.shared == nil {
		return
	}
	s.shared.packed.invalidate()
}

func (s *Store) invalidatePackedCache() {
	s.InvalidateCache()
}

// Lookup reads name's stored value without following symbolic targets, selecting
// loose before packed-refs and retrying transient loose/packed moves.
func (s *Store) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in Lookup is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, s.readValidator()); err != nil {
		return reference.Value{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reference.Value{}, err
	}

	raw := name.String()
	if s.isExcludedRaw(raw) {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	for attempt := 0; attempt < 8; attempt++ {
		if err := checkContext(ctx); err != nil {
			return reference.Value{}, err
		}
		se, state, err := s.readLooseEntry(ctx, raw)
		if err != nil {
			return reference.Value{}, err
		}
		if state == looseRaceRetry {
			continue
		}
		if state == loosePresent {
			if se.Broken {
				return reference.Value{}, &reference.CorruptError{Location: raw, Detail: se.BrokenDetail}
			}
			return se.Value, nil
		}

		rec, ok, pErr := s.lookupPackedRef(ctx, raw)
		if pErr != nil {
			return reference.Value{}, pErr
		}
		if ok {
			val, vErr := rec.Value()
			if vErr != nil {
				return reference.Value{}, &reference.CorruptError{Location: raw, Detail: vErr.Error()}
			}
			return val, nil
		}

		// Re-probe loose in case a writer installed a loose file and removed its
		// packed record while we were reading packed-refs.
		if rel, ok := looseRel(raw); ok {
			if lfi, exists, stErr := s.shared.host.lstat(ctx, rel); stErr == nil && exists && !lfi.isDir() {
				continue
			}
		}
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (s *Store) acquireCoordOverride(ctx context.Context, name string, override opt.Val[time.Duration]) (func(), error) {
	if d, ok := override.Get(); ok {
		return s.acquireCoord(ctx, name, &d)
	}
	return s.acquireCoord(ctx, name, nil)
}

func (s *Store) acquireCoord(ctx context.Context, _ string, override *time.Duration) (func(), error) {
	bound := s.shared.coordTimeout
	if override != nil {
		if *override < 0 {
			return nil, &reference.StorageFailureError{Path: s.errRootPath(), Op: "coord-lock", Err: errors.New("negative lock timeout")}
		}
		bound = *override
	}
	return reference.AcquireChannelLock(ctx, s.shared.coordCh, bound, "files-coordination", s.errRootPath())
}
