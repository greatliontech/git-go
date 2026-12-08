package remote

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

type copyEndpointKind uint8

const (
	copyEndpointUnset copyEndpointKind = iota
	copyEndpointStores
	copyEndpointPeer
	copyEndpointURL
	copyEndpointDir
)

// CopySource identifies the source of a [Copy] replication operation across
// store-backed repositories, explicit object/reference readers,
// [transport.Peer] instances, or remote URLs.
type CopySource struct {
	kind    copyEndpointKind
	objs    object.Reader
	refs    transport.ReferenceSource
	headRef reference.Name
	reg     repository.WorktreeRegistry
	tbl     translate.MappingTable
	peer    transport.Peer
	url     string
}

func (s CopySource) effectiveHeadRef() reference.Name {
	return effectiveHeadRef(s.headRef)
}

func (s CopySource) declaredFormat() (object.Format, error) {
	var fmtFromObjs, fmtFromRefs object.Format
	if s.objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](s.objs); ok && f.Format().Valid() {
			fmtFromObjs = f.Format()
		}
	}
	if s.refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](s.refs); ok && f.Format().Valid() {
			fmtFromRefs = f.Format()
		}
	}
	if fmtFromObjs.Valid() && fmtFromRefs.Valid() && fmtFromObjs != fmtFromRefs {
		return object.FormatUnset, &object.FormatMismatchError{
			Expected: fmtFromObjs,
			Actual:   fmtFromRefs,
		}
	}
	if fmtFromObjs.Valid() {
		return fmtFromObjs, nil
	}
	return fmtFromRefs, nil
}

func resolveSourceStoreFormat(
	ctx context.Context,
	src CopySource,
	explicitFmt object.Format,
	fallbackFmt object.Format,
) (object.Format, error) {
	declFmt, err := src.declaredFormat()
	if err != nil {
		return object.FormatUnset, err
	}
	if explicitFmt != object.FormatUnset {
		if !explicitFmt.Valid() {
			return object.FormatUnset, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("invalid CopyOptions.SourceFormat %v", explicitFmt), nil)
		}
		if declFmt.Valid() && declFmt != explicitFmt {
			return object.FormatUnset, &object.FormatMismatchError{
				Expected: declFmt,
				Actual:   explicitFmt,
			}
		}
		return explicitFmt, nil
	}
	if declFmt.Valid() {
		return declFmt, nil
	}
	rawRefs := rawRefSource(src.refs)
	if rawRefs != nil {
		if hv, lErr := rawRefs.Lookup(ctx, src.effectiveHeadRef()); lErr == nil && !hv.IsSymbolic() && hv.TargetID().Format().Valid() {
			return hv.TargetID().Format(), nil
		}
		var foundFmt object.Format
		_ = rawRefs.Each(ctx, "refs/", func(ent reference.Ref) error {
			if !ent.Value.IsSymbolic() && ent.Value.TargetID().Format().Valid() {
				foundFmt = ent.Value.TargetID().Format()
				return errors.New("stop")
			}
			return nil
		})
		if foundFmt.Valid() {
			return foundFmt, nil
		}
	}
	if fallbackFmt.Valid() {
		return fallbackFmt, nil
	}
	return object.FormatUnset, nil
}

func readerHasObject(ctx context.Context, r object.Reader, id object.ID) (bool, error) {
	if r == nil {
		return false, nil
	}
	if ch, ok := object.UnwrapAs[object.Checker](r); ok {
		return ch.Has(ctx, id)
	}
	_, err := r.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) {
		return false, nil
	}
	return false, err
}

// FromRepository constructs a [CopySource] reading from repo's object and
// reference stores. A nil repo yields an invalid [CopySource].
func FromRepository(repo *repository.Repository) CopySource {
	if repo == nil {
		return CopySource{}
	}
	reg, _ := repo.RequireRegistry("Copy")
	return CopySource{
		kind:    copyEndpointStores,
		objs:    repo.Objects(),
		refs:    repo.References(),
		headRef: repo.ImplicitHead(),
		reg:     reg,
		tbl:     repo.MappingTable(),
	}
}

// FromWorktree constructs a [CopySource] reading from wt's object store,
// reference store, and per-worktree head reference. A nil wt yields an invalid
// [CopySource].
func FromWorktree(wt *worktree.Worktree) CopySource {
	if wt == nil || wt.Objects() == nil || wt.References() == nil {
		return CopySource{}
	}
	return CopySource{
		kind:    copyEndpointStores,
		objs:    wt.Objects(),
		refs:    wt.References(),
		headRef: wt.HeadRef(),
	}
}

// WithHeadRef returns a copy of s whose head reference is overridden to
// headRef. When s is invalid, WithHeadRef returns an invalid [CopySource].
func (s CopySource) WithHeadRef(headRef reference.Name) CopySource {
	if !s.Valid() {
		return CopySource{}
	}
	s.headRef = headRef
	return s
}

// HeadRef returns s's effective head reference name, defaulting to `"HEAD"`
// when unset.
func (s CopySource) HeadRef() reference.Name {
	return effectiveHeadRef(s.headRef)
}

// FromStores constructs a [CopySource] reading from objs and refs. A nil objs
// or refs yields an invalid [CopySource].
func FromStores(objs object.Reader, refs transport.ReferenceSource) CopySource {
	if objs == nil || refs == nil {
		return CopySource{}
	}
	return CopySource{
		kind: copyEndpointStores,
		objs: objs,
		refs: refs,
	}
}

func rawRefSource(src transport.ReferenceSource) transport.ReferenceSource {
	if st, ok := src.(reference.Store); ok {
		if rv := reference.RawView(st); rv != nil {
			return rv
		}
	}
	return src
}

// FromPeer constructs a [CopySource] reading from peer. A nil peer yields an
// invalid [CopySource].
func FromPeer(peer transport.Peer) CopySource {
	if peer == nil {
		return CopySource{}
	}
	return CopySource{
		kind: copyEndpointPeer,
		peer: peer,
	}
}

func (s CopySource) dialTarget() string {
	if s.kind == copyEndpointDir {
		return LocalDirDialTarget(s.url)
	}
	return s.url
}

// FromURL constructs a [CopySource] dialing rawURL through `CopyOptions.Dial`.
// An empty rawURL yields an invalid [CopySource].
func FromURL(rawURL string) CopySource {
	if rawURL == "" {
		return CopySource{}
	}
	return CopySource{
		kind: copyEndpointURL,
		url:  rawURL,
	}
}

// FromDir constructs a [CopySource] dialing a local repository directory path
// through `CopyOptions.Dial` (using the `"file"` carrier). An empty path yields
// an invalid [CopySource].
func FromDir(path string) CopySource {
	if path == "" {
		return CopySource{}
	}
	return CopySource{
		kind: copyEndpointDir,
		url:  path,
	}
}

// Valid reports whether s names a configured source endpoint.
func (s CopySource) Valid() bool {
	return s.kind != copyEndpointUnset
}

// ObjectDestination is the minimal object-store capability required on a
// [CopyDestination] or `CopyOptions.StagingObjects` quarantine store.
type ObjectDestination interface {
	object.Formatter
	object.Reader
	object.Persister
}

// CopyDestination identifies the destination of a [Copy] replication operation
// across store-backed repositories, explicit object/reference stores,
// [transport.Peer] instances, or remote URLs.
type CopyDestination struct {
	kind    copyEndpointKind
	objs    ObjectDestination
	refs    reference.Store
	headRef reference.Name
	reg     repository.WorktreeRegistry
	tbl     translate.MappingTable
	peer    transport.Peer
	url     string
}

func (d CopyDestination) effectiveHeadRef() reference.Name {
	return effectiveHeadRef(d.headRef)
}

// ToRepository constructs a [CopyDestination] writing through repo's decorated
// object, reference, and worktree-registry capabilities. A nil repo yields an
// invalid [CopyDestination].
func ToRepository(repo *repository.Repository) CopyDestination {
	if repo == nil {
		return CopyDestination{}
	}
	reg, _ := repo.RequireRegistry("Copy")
	return CopyDestination{
		kind:    copyEndpointStores,
		objs:    repo.Objects(),
		refs:    repo.References(),
		headRef: repo.ImplicitHead(),
		reg:     reg,
		tbl:     repo.MappingTable(),
	}
}

// ToWorktree constructs a [CopyDestination] writing into wt's object store,
// reference store, and per-worktree head reference. A nil wt yields an invalid
// [CopyDestination].
func ToWorktree(wt *worktree.Worktree) CopyDestination {
	if wt == nil || wt.Objects() == nil || wt.References() == nil {
		return CopyDestination{}
	}
	return CopyDestination{
		kind:    copyEndpointStores,
		objs:    wt.Objects(),
		refs:    wt.References(),
		headRef: wt.HeadRef(),
	}
}

// WithHeadRef returns a copy of d whose head reference is overridden to
// headRef. When d is invalid, WithHeadRef returns an invalid [CopyDestination].
func (d CopyDestination) WithHeadRef(headRef reference.Name) CopyDestination {
	if !d.Valid() {
		return CopyDestination{}
	}
	d.headRef = headRef
	return d
}

// HeadRef returns d's effective head reference name, defaulting to `"HEAD"`
// when unset.
func (d CopyDestination) HeadRef() reference.Name {
	return effectiveHeadRef(d.headRef)
}

// ToStores constructs a [CopyDestination] writing into objs and refs. A nil
// objs or refs yields an invalid [CopyDestination].
func ToStores(objs ObjectDestination, refs reference.Store) CopyDestination {
	if objs == nil || refs == nil {
		return CopyDestination{}
	}
	return CopyDestination{
		kind: copyEndpointStores,
		objs: objs,
		refs: refs,
	}
}

// ToPeer constructs a [CopyDestination] pushing to peer. A nil peer yields an
// invalid [CopyDestination].
func ToPeer(peer transport.Peer) CopyDestination {
	if peer == nil {
		return CopyDestination{}
	}
	return CopyDestination{
		kind: copyEndpointPeer,
		peer: peer,
	}
}

func (d CopyDestination) dialTarget() string {
	if d.kind == copyEndpointDir {
		return LocalDirDialTarget(d.url)
	}
	return d.url
}

// ToURL constructs a [CopyDestination] dialing rawURL through
// `CopyOptions.Dial`. An empty rawURL yields an invalid [CopyDestination].
func ToURL(rawURL string) CopyDestination {
	if rawURL == "" {
		return CopyDestination{}
	}
	return CopyDestination{
		kind: copyEndpointURL,
		url:  rawURL,
	}
}

// ToDir constructs a [CopyDestination] dialing a local repository directory
// path through `CopyOptions.Dial` (using the `"file"` carrier). An empty path
// yields an invalid [CopyDestination].
func ToDir(path string) CopyDestination {
	if path == "" {
		return CopyDestination{}
	}
	return CopyDestination{
		kind: copyEndpointDir,
		url:  path,
	}
}

// Valid reports whether d names a configured destination endpoint.
func (d CopyDestination) Valid() bool {
	return d.kind != copyEndpointUnset
}

// CopyOptions configures symmetric [Copy] replication using plain scalar
// toggles and narrow capability seams paired with [DefaultCopyOptions].
type CopyOptions struct {
	Specs          []refspec.Spec
	SourceFormat   object.Format
	CopyHEAD       opt.Toggle
	Force          bool
	Prune          bool
	Atomic         bool
	DryRun         bool
	Dial           transport.DialOptions
	FetchTransfer  FetchTransferOptions
	PushTransfer   PushTransferOptions
	StagingObjects ObjectDestination
	MappingTable   translate.MappingTable
	Validator      reference.Validator
	GlobCompiler   pattern.GlobCompiler
	Committer      object.Identity
	HistoryMessage string
	Events         transport.EventSink
}

// DefaultCopyOptions returns standard [CopyOptions] (`CopyHEAD: opt.ToggleUnset`,
// copying `HEAD` automatically when `Specs` is empty and leaving destination
// `HEAD` untouched when explicit non-`HEAD` `Specs` are supplied),
// [transport.DefaultDialOptions], [DefaultFetchTransferOptions], and
// [DefaultPushTransferOptions].
func DefaultCopyOptions() CopyOptions {
	return CopyOptions{
		Dial:          transport.DefaultDialOptions(),
		FetchTransfer: DefaultFetchTransferOptions(),
		PushTransfer:  DefaultPushTransferOptions(),
	}
}

func effectiveCopyHEAD(opts CopyOptions) bool {
	return opts.CopyHEAD.Resolve(len(opts.Specs) == 0)
}

func firstNonNilTable(tables ...translate.MappingTable) translate.MappingTable {
	for _, t := range tables {
		if t != nil {
			return t
		}
	}
	return nil
}

func resolveEffectiveMappingTable(
	opts CopyOptions,
	src CopySource,
	dst CopyDestination,
	srcFmt, dstFmt object.Format,
) (translate.MappingTable, error) {
	effTbl := firstNonNilTable(opts.MappingTable, src.tbl, dst.tbl)
	if effTbl == nil {
		return nil, &object.FormatMismatchError{
			Expected: dstFmt,
			Actual:   srcFmt,
		}
	}
	stFmt := effTbl.StorageFormat()
	cpFmt := effTbl.CompatFormat()
	if !((stFmt == srcFmt && cpFmt == dstFmt) || (stFmt == dstFmt && cpFmt == srcFmt)) {
		return nil, &translate.InconsistentPartsError{
			Part:           "MappingTable",
			Reason:         "MappingTable formats do not cover source and destination object formats",
			ExpectedFormat: dstFmt,
			ActualFormat:   stFmt,
		}
	}
	return effTbl, nil
}

// CopyResult summarizes the completed object transfer, optional cross-hash
// translation, reference candidate outcomes, and optional `HEAD` update of
// [Copy].
type CopyResult struct {
	SourceFormat  object.Format
	DestFormat    object.Format
	Translated    bool
	ObjectsCopied int
	Outcomes      []CandidateOutcome
	SymbolicHead  reference.Name
	DirectHeadID  object.ID
	UpdatedHead   bool
	Fetch         *FetchResult
	Push          *PushResult
}

// Copy replicates reachable objects and mapped references from src to dst
// across any combination of store-backed and transport-peer endpoints.
func Copy(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions) (CopyResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in Copy is misuse")
	}
	if !src.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Copy requires a valid CopySource", nil)
	}
	if !dst.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModePush, "", "", "", "Copy requires a valid CopyDestination", nil)
	}
	for i, s := range opts.Specs {
		if s.Mode() == 0 {
			return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("Specs[%d] is zero-valued", i), nil)
		}
	}
	if !opts.CopyHEAD.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("invalid CopyOptions.CopyHEAD %v", opts.CopyHEAD), nil)
	}
	if opts.SourceFormat != object.FormatUnset && !opts.SourceFormat.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", fmt.Sprintf("invalid CopyOptions.SourceFormat %v", opts.SourceFormat), nil)
	}
	var resolvedSrcFmt object.Format
	if src.kind == copyEndpointStores && dst.kind == copyEndpointStores {
		dstFmt := dst.objs.Format()
		if !dstFmt.Valid() {
			return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Copy destination store must declare a valid object.Format", nil)
		}
		srcFmt, sfErr := resolveSourceStoreFormat(ctx, src, opts.SourceFormat, dstFmt)
		if sfErr != nil {
			return CopyResult{}, sfErr
		}
		if !srcFmt.Valid() {
			return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Copy store endpoints must declare a valid object.Format", nil)
		}
		resolvedSrcFmt = srcFmt
		if srcFmt != dstFmt {
			effTbl, tblErr := resolveEffectiveMappingTable(opts, src, dst, srcFmt, dstFmt)
			if tblErr != nil {
				return CopyResult{}, tblErr
			}
			opts.MappingTable = effTbl
		}
	}
	if err := ctx.Err(); err != nil {
		return CopyResult{}, err
	}

	switch {
	case src.kind == copyEndpointStores && dst.kind == copyEndpointStores:
		if resolvedSrcFmt != dst.objs.Format() {
			return copyStoresTranslated(ctx, src, dst, opts, resolvedSrcFmt)
		}
		return copyStoresSameFormat(ctx, src, dst, opts, resolvedSrcFmt)

	case dst.kind == copyEndpointStores:
		return copyPeerToStores(ctx, src, dst, opts)

	case src.kind == copyEndpointStores:
		return copyStoresToPeer(ctx, src, dst, opts)

	default:
		return copyPeerToPeer(ctx, src, dst, opts)
	}
}

func convertSpecsToMode(specs []refspec.Spec, targetMode refspec.Mode, format object.Format, forceAll bool) ([]refspec.Spec, error) {
	if len(specs) == 0 {
		raw := "refs/*:refs/*"
		if forceAll {
			raw = "+refs/*:refs/*"
		}
		sp, err := refspec.Parse(raw, targetMode, format)
		if err != nil {
			return nil, err
		}
		return []refspec.Spec{sp}, nil
	}
	out := make([]refspec.Spec, 0, len(specs))
	for _, s := range specs {
		if s.Mode() == targetMode && (!forceAll || s.Negative() || s.Force()) {
			out = append(out, s)
			continue
		}
		raw := s.CanonicalString()
		if forceAll && !s.Negative() && !s.Force() {
			raw = "+" + raw
		}
		re, err := refspec.Parse(raw, targetMode, format)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

func specsTouchHEAD(specs []refspec.Spec, srcHead, dstHead reference.Name) bool {
	srcHeadName := effectiveHeadRef(srcHead).String()
	dstHeadName := effectiveHeadRef(dstHead).String()
	for _, s := range specs {
		if s.Negative() {
			continue
		}
		if dst, ok := s.MapSourceToDestination("HEAD"); ok && (dst == "HEAD" || dst == dstHeadName || dst == "") {
			return true
		}
		if srcHeadName != "HEAD" {
			if dst, ok := s.MapSourceToDestination(srcHeadName); ok && (dst == "HEAD" || dst == dstHeadName || dst == "") {
				return true
			}
		}
		if s.Destination() == "HEAD" || s.Destination() == dstHeadName {
			return true
		}
	}
	return false
}

func targetPresentOrPlanned(
	ctx context.Context,
	rawDst reference.Reader,
	target reference.Name,
	outcomes []CandidateOutcome,
) bool {
	if _, err := rawDst.Lookup(ctx, target); err == nil {
		return true
	}
	for _, oc := range outcomes {
		if oc.Destination == target && oc.Kind != ChangePruned && oc.Kind != ChangeRefused && oc.State != CandidateFailed {
			return true
		}
	}
	return false
}

func applyHeadToStore(
	ctx context.Context,
	dst CopyDestination,
	symTarget reference.Name,
	directID object.ID,
	hasSym bool,
	hasDirect bool,
	outcomes []CandidateOutcome,
	opts CopyOptions,
) (updated bool, err error) {
	if !hasSym && !hasDirect {
		return false, nil
	}
	dstRefs := dst.refs
	headRef := dst.effectiveHeadRef()
	rawDst := reference.RawView(dstRefs)
	if rawDst == nil {
		rawDst = dstRefs
	}
	curVal, lErr := rawDst.Lookup(ctx, headRef)
	if lErr != nil && !errors.Is(lErr, reference.ErrNotExist) {
		return false, lErr
	}
	hasCur := lErr == nil

	var newSpec reference.NewState
	if hasSym {
		if len(opts.Specs) > 0 && !targetPresentOrPlanned(ctx, rawDst, symTarget, outcomes) {
			return false, nil
		}
		if hasCur && curVal.IsSymbolic() && curVal.Target() == symTarget {
			return false, nil
		}
		newSpec = reference.SetSymbolic(symTarget)
	} else {
		if len(opts.Specs) > 0 && hasCur {
			return false, nil
		}
		if hasCur && !curVal.IsSymbolic() && curVal.TargetID() == directID {
			return false, nil
		}
		newSpec = reference.SetDirect(directID)
	}

	if opts.DryRun {
		return true, nil
	}

	msg := cmp.Or(opts.HistoryMessage, "copy: update HEAD")
	var logIn opt.Val[reflog.Input]
	if hasCommitterIdentity(opts.Committer) {
		logIn = opt.Of(reflog.Input{
			Committer: opts.Committer,
			Message:   msg,
		})
	}
	updCtx := reference.WithAllowCheckedOut(ctx)
	if uErr := reflog.Apply(updCtx, dstRefs, reflog.BatchUpdate{
		Name:    headRef,
		Old:     reference.ExpectAny(),
		New:     newSpec,
		NoDeref: true,
		Log:     logIn,
	}); uErr != nil {
		return false, uErr
	}
	return true, nil
}

type copyObjectCounter struct {
	mu    sync.Mutex
	base  object.Reader
	added map[object.ID]struct{}
}

func newCopyObjectCounter(base object.Reader) *copyObjectCounter {
	return &copyObjectCounter{
		base:  base,
		added: make(map[object.ID]struct{}),
	}
}

func (c *copyObjectCounter) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.added)
}

func (c *copyObjectCounter) alreadyPresent(ctx context.Context, id object.ID) bool {
	if id.IsAbsent() {
		return true
	}
	c.mu.Lock()
	_, seen := c.added[id]
	c.mu.Unlock()
	if seen {
		return true
	}
	ok, err := readerHasObject(object.WithoutPromisorFetch(ctx), c.base, id)
	return err == nil && ok
}

func (c *copyObjectCounter) filterNewIDs(ctx context.Context, ids []object.ID) []object.ID {
	if len(ids) == 0 {
		return nil
	}
	batchSeen := make(map[object.ID]struct{}, len(ids))
	var out []object.ID
	for _, id := range ids {
		if id.IsAbsent() {
			continue
		}
		if _, dup := batchSeen[id]; dup {
			continue
		}
		batchSeen[id] = struct{}{}
		if !c.alreadyPresent(ctx, id) {
			out = append(out, id)
		}
	}
	return out
}

func (c *copyObjectCounter) recordAdded(ids ...object.ID) {
	if len(ids) == 0 {
		return
	}
	c.mu.Lock()
	for _, id := range ids {
		if !id.IsAbsent() {
			c.added[id] = struct{}{}
		}
	}
	c.mu.Unlock()
}

type countingPersister struct {
	counter *copyObjectCounter
	dst     object.Persister
	reader  object.Reader
	format  object.Format
}

func newCountingPersister(counter *copyObjectCounter, dst object.Persister, fallbackReader object.Reader, fallbackFormat object.Format) *countingPersister {
	reader := fallbackReader
	if r, ok := dst.(object.Reader); ok {
		reader = r
	}
	format := fallbackFormat
	if f, ok := object.UnwrapAs[object.Formatter](dst); ok && f.Format().Valid() {
		format = f.Format()
	}
	return &countingPersister{
		counter: counter,
		dst:     dst,
		reader:  reader,
		format:  format,
	}
}

func (p *countingPersister) Format() object.Format {
	return p.format
}

func (p *countingPersister) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if p.reader == nil {
		return nil, &object.MissingObjectError{ID: id}
	}
	return p.reader.Object(ctx, id)
}

func (p *countingPersister) Persist(ctx context.Context, objs ...object.Object) error {
	ids := make([]object.ID, 0, len(objs))
	for _, o := range objs {
		if o != nil {
			ids = append(ids, o.ID())
		}
	}
	newIDs := p.counter.filterNewIDs(ctx, ids)
	if err := p.dst.Persist(ctx, objs...); err != nil {
		return err
	}
	p.counter.recordAdded(newIDs...)
	return nil
}

func (p *countingPersister) InterceptedCapabilities() []any {
	var caps []any
	if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](p.dst); ok {
		caps = append(caps, &countingPackPublisher{counter: p.counter, pub: pub})
	}
	if pm, ok := object.UnwrapAs[promisor.Persister](p.dst); ok {
		caps = append(caps, &countingPromisorStore{counter: p.counter, store: pm})
	}
	if sh, ok := object.UnwrapAs[shallow.Store](p.dst); ok {
		caps = append(caps, &countingShallowStore{counter: p.counter, store: sh, format: p.format})
	}
	return caps
}

func (p *countingPersister) UnwrapDecorator() any {
	return p.dst
}

type countingPackPublisher struct {
	counter *copyObjectCounter
	pub     pack.IndexedPackPublisher
}

func (p *countingPackPublisher) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	ids := make([]object.ID, 0, len(idxEntries))
	for _, ent := range idxEntries {
		ids = append(ids, ent.ID)
	}
	newIDs := p.counter.filterNewIDs(ctx, ids)
	name, err := p.pub.PublishPack(ctx, packBytes, idxEntries, packChecksum, opts)
	if err != nil {
		return name, err
	}
	p.counter.recordAdded(newIDs...)
	return name, nil
}

type countingPromisorStore struct {
	counter *copyObjectCounter
	store   promisor.Persister
}

func (p *countingPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return p.store.PromisorObjects(ctx)
}

func (p *countingPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return p.store.PromisedIDs(ctx)
}

func (p *countingPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	ids := make([]object.ID, 0, len(objs))
	for _, o := range objs {
		if o != nil {
			ids = append(ids, o.ID())
		}
	}
	newIDs := p.counter.filterNewIDs(ctx, ids)
	if err := p.store.PersistPromisor(ctx, objs...); err != nil {
		return err
	}
	p.counter.recordAdded(newIDs...)
	return nil
}

type countingShallowStore struct {
	counter *copyObjectCounter
	store   shallow.Store
	format  object.Format
}

func (s *countingShallowStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return s.store.ShallowBoundary(ctx)
}

func (s *countingShallowStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	ids := make([]object.ID, 0, len(opts.Objects))
	for _, o := range opts.Objects {
		if o != nil {
			ids = append(ids, o.ID())
		}
	}
	newIDs := s.counter.filterNewIDs(ctx, ids)
	if opts.Persist != nil {
		origPersist := opts.Persist
		opts.Persist = func(pCtx context.Context, scopedDst object.Persister) error {
			if scopedDst == nil {
				return origPersist(pCtx, nil)
			}
			if _, ok := scopedDst.(*countingPersister); ok {
				return origPersist(pCtx, scopedDst)
			}
			return origPersist(pCtx, newCountingPersister(s.counter, scopedDst, s.counter.base, s.format))
		}
	}
	res, err := s.store.ChangeShallow(ctx, opts)
	if err != nil {
		return res, err
	}
	s.counter.recordAdded(newIDs...)
	return res, nil
}

func populateDestinationFetchCaps(fOpts *FetchOptions, dst CopyDestination, opts CopyOptions, counter *copyObjectCounter) {
	format := dst.objs.Format()
	fOpts.Format = format
	fOpts.Objects = dst.objs
	fOpts.Persister = newCountingPersister(counter, dst.objs, dst.objs, format)
	if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](dst.objs); ok {
		fOpts.Publisher = &countingPackPublisher{counter: counter, pub: pub}
	}
	if sh, ok := object.UnwrapAs[shallow.Store](dst.objs); ok {
		fOpts.Shallow = &countingShallowStore{counter: counter, store: sh, format: format}
	}
	if pm, ok := object.UnwrapAs[promisor.Persister](dst.objs); ok {
		fOpts.Promisor = &countingPromisorStore{counter: counter, store: pm}
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](dst.objs); ok {
		fOpts.GraphAccelerator = ga
	}
	fOpts.LocalReferences = dst.refs
	fOpts.Updater = dst.refs
	fOpts.HeadRef = dst.effectiveHeadRef()
	fOpts.Validator = opts.Validator
	fOpts.Registry = dst.reg
	fOpts.GlobCompiler = opts.GlobCompiler
	fOpts.Force = opts.Force
	fOpts.Prune = opts.Prune
	fOpts.Atomic = opts.Atomic
	fOpts.DryRun = opts.DryRun
	fOpts.UpdateHeadOK = true
	fOpts.Committer = opts.Committer
	fOpts.ReflogActionPrefix = cmp.Or(opts.HistoryMessage, "copy")
	fOpts.Events = opts.Events
}

func copyStoresSameFormat(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions, format object.Format) (res CopyResult, retErr error) {
	rawSrcRefs := rawRefSource(src.refs)
	srcHead := src.effectiveHeadRef()
	peerRefs := HeadAliasedReferenceSource(rawSrcRefs, srcHead)
	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = format
	lpOpts.Objects = src.objs
	lpOpts.References = peerRefs
	lpOpts.AllReferences = rawSrcRefs
	lpOpts.Worktrees = repository.CheckedOutSource(src.reg)
	if sh, ok := object.UnwrapAs[shallow.Store](src.objs); ok {
		lpOpts.Shallow = sh
	}
	if pm, ok := object.UnwrapAs[promisor.Source](src.objs); ok {
		lpOpts.Promisor = pm
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](src.objs); ok {
		lpOpts.GraphAccelerator = ga
	}
	if ra, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](src.objs); ok {
		lpOpts.ReachabilityAccelerator = ra
	}
	lpOpts.Events = opts.Events

	localPeer, err := transport.Local(lpOpts)
	if err != nil {
		return CopyResult{}, err
	}
	defer func() {
		if cErr := localPeer.Close(); cErr != nil && retErr == nil {
			retErr = cErr
		}
	}()

	res, err = copyPeerToStoresSameFormat(ctx, FromPeer(localPeer).WithHeadRef(srcHead), dst, opts)
	if err != nil {
		return res, err
	}
	// If source HEAD is symbolic to an unborn branch (absent from advertised refs),
	// preserve the symbolic HEAD directly from src.refs when CopyHEAD is enabled.
	if effectiveCopyHEAD(opts) && !specsTouchHEAD(opts.Specs, srcHead, dst.effectiveHeadRef()) && !res.UpdatedHead {
		if hVal, hErr := rawSrcRefs.Lookup(ctx, srcHead); hErr == nil {
			if hVal.IsSymbolic() {
				upd, uErr := applyHeadToStore(ctx, dst, hVal.Target(), object.ID{}, true, false, res.Outcomes, opts)
				if uErr != nil {
					return res, uErr
				}
				if upd {
					res.SymbolicHead = hVal.Target()
					res.UpdatedHead = true
				}
			}
		}
	}
	return res, nil
}

func copyPeerToStores(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions) (CopyResult, error) {
	dstFmt := dst.objs.Format()
	if !dstFmt.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModeFetch, "", "", "", "Copy destination store must declare a valid object.Format", nil)
	}
	hasTbl := firstNonNilTable(opts.MappingTable, src.tbl, dst.tbl) != nil
	if !hasTbl && (opts.SourceFormat == object.FormatUnset || opts.SourceFormat == dstFmt) {
		return copyPeerToStoresSameFormat(ctx, src, dst, opts)
	}

	srcPeer, closeSrc, err := openCopyPeer(ctx, src.kind, src.peer, src.dialTarget(), opts.Dial)
	if err != nil {
		return CopyResult{}, err
	}
	defer closeSrc()

	listOpts := transport.DefaultListRefsOptions()
	listOpts.Service = transport.ServiceUploadPack
	listOpts.Wire = opts.FetchTransfer.Wire
	if len(opts.FetchTransfer.ServerOptions) > 0 {
		listOpts.ServerOptions = slices.Clone(opts.FetchTransfer.ServerOptions)
	}
	listOpts.Events = opts.Events
	srcList, err := srcPeer.ListRefs(ctx, listOpts)
	if err != nil {
		return CopyResult{}, err
	}
	srcFmt := cmp.Or(srcList.Format, opts.SourceFormat, dstFmt)
	if opts.SourceFormat.Valid() && srcList.Format.Valid() && opts.SourceFormat != srcList.Format {
		return CopyResult{}, &object.FormatMismatchError{
			Expected: opts.SourceFormat,
			Actual:   srcList.Format,
		}
	}
	peerSrc := FromPeer(srcPeer).WithHeadRef(src.effectiveHeadRef())
	peerSrc.tbl = src.tbl
	if srcFmt == dstFmt {
		return copyPeerToStoresSameFormat(ctx, peerSrc, dst, opts)
	}

	effTbl, err := resolveEffectiveMappingTable(opts, src, dst, srcFmt, dstFmt)
	if err != nil {
		return CopyResult{}, err
	}
	if opts.StagingObjects != nil {
		stFmt := opts.StagingObjects.Format()
		if stFmt != srcFmt && stFmt != dstFmt {
			return CopyResult{}, &object.FormatMismatchError{
				Expected: dstFmt,
				Actual:   stFmt,
			}
		}
	}

	var srcStagingObjs ObjectDestination = newRelayMemObjectStore(srcFmt)
	if opts.StagingObjects != nil && opts.StagingObjects.Format() == srcFmt {
		if opts.DryRun {
			srcStagingObjs = newOverlayMemObjectStore(srcFmt, opts.StagingObjects)
		} else {
			srcStagingObjs = opts.StagingObjects
		}
	}
	srcStagingRefs := newRelayMemRefStore(srcFmt)

	// Fetch all advertised refs matching Specs (plus HEAD if CopyHEAD is enabled) into srcStagingObjs/srcStagingRefs.
	fetchSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModeFetch, srcFmt, true)
	if err != nil {
		return CopyResult{}, err
	}
	srcListed := servedRefsToListedRefs(srcList.Refs, false)
	mapped, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     srcFmt,
		Specs:      fetchSpecs,
		RemoteRefs: srcListed,
		Validator:  opts.Validator,
	})
	if err != nil {
		return CopyResult{}, err
	}

	var stageSpecs []refspec.Spec
	seenSrc := make(map[string]bool, len(mapped))
	for _, mc := range mapped {
		if mc.SourceName == "" || !strings.HasPrefix(mc.SourceName, "refs/") {
			continue
		}
		if seenSrc[mc.SourceName] {
			continue
		}
		seenSrc[mc.SourceName] = true
		sp, pErr := refspec.Parse("+"+mc.SourceName+":"+mc.SourceName, refspec.ModeFetch, srcFmt)
		if pErr != nil {
			return CopyResult{}, pErr
		}
		stageSpecs = append(stageSpecs, sp)
	}

	var headServed *transport.ServedRef
	for i := range srcList.Refs {
		if srcList.Refs[i].Name.String() == "HEAD" {
			headServed = &srcList.Refs[i]
			break
		}
	}
	var stageDirectIntents []DirectFetchIntent
	if headServed != nil && !headServed.ID.IsAbsent() && headServed.SymrefTarget.IsZero() &&
		(effectiveCopyHEAD(opts) || specsTouchHEAD(opts.Specs, src.effectiveHeadRef(), dst.effectiveHeadRef())) {
		stageDirectIntents = append(stageDirectIntents, DirectFetchIntent{
			SourceName: "HEAD",
			SourceID:   headServed.ID,
			Force:      true,
		})
	}

	var fetchResPtr *FetchResult
	if len(stageSpecs) > 0 || len(stageDirectIntents) > 0 {
		fOpts := DefaultFetchOptions()
		fOpts.Format = srcFmt
		fOpts.Peer = srcPeer
		fOpts.RemoteURL = cmp.Or(src.dialTarget(), "peer")
		fOpts.Remote = Default()
		fOpts.Remote.Name = "source"
		fOpts.Remote.FollowRemoteHEAD = settings.FollowRemoteHeadNever
		fOpts.Transfer = opts.FetchTransfer
		fOpts.BareMirror = true
		fOpts.TagMode = TagOverrideNone
		fOpts.Force = true
		fOpts.Objects = srcStagingObjs
		fOpts.Persister = srcStagingObjs
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](srcStagingObjs); ok {
			fOpts.Publisher = pub
		}
		fOpts.LocalReferences = srcStagingRefs
		fOpts.Updater = srcStagingRefs
		fOpts.Events = opts.Events
		if len(stageSpecs) > 0 {
			fOpts.ExplicitSpecs = stageSpecs
			fRes, fErr := ExecuteFetch(ctx, fOpts)
			fetchResPtr = &fRes
			if fErr != nil {
				return CopyResult{
					SourceFormat: srcFmt,
					DestFormat:   dstFmt,
					Translated:   true,
					Fetch:        fetchResPtr,
				}, fErr
			}
		}
		if len(stageDirectIntents) > 0 {
			dOpts := fOpts
			dOpts.MappingPolicy = MappingPolicyDirect
			dOpts.ExplicitSpecs = nil
			dOpts.DirectIntents = stageDirectIntents
			dRes, dErr := ExecuteFetch(ctx, dOpts)
			if fetchResPtr == nil {
				fetchResPtr = &dRes
			}
			if dErr != nil {
				return CopyResult{
					SourceFormat: srcFmt,
					DestFormat:   dstFmt,
					Translated:   true,
					Fetch:        fetchResPtr,
				}, dErr
			}
		}
	}

	if headServed != nil {
		headName := reference.MustNewName("HEAD")
		if !headServed.SymrefTarget.IsZero() {
			_, _ = srcStagingRefs.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: headName, Old: reference.ExpectAny(), New: reference.SetSymbolic(headServed.SymrefTarget)}},
			})
		} else if !headServed.ID.IsAbsent() {
			_, _ = srcStagingRefs.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: headName, Old: reference.ExpectAny(), New: reference.SetDirect(headServed.ID)}},
			})
		}
	}

	transOpts := opts
	transOpts.MappingTable = effTbl
	out, err := copyStoresTranslated(ctx, FromStores(srcStagingObjs, srcStagingRefs), dst, transOpts, srcFmt)
	out.Fetch = fetchResPtr
	return out, err
}

func copyPeerToStoresSameFormat(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions) (CopyResult, error) {
	format := dst.objs.Format()
	fetchSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModeFetch, format, opts.Force)
	if err != nil {
		return CopyResult{}, err
	}

	counter := newCopyObjectCounter(dst.objs)

	fOpts := DefaultFetchOptions()
	fOpts.Dial = opts.Dial
	fOpts.Transfer = opts.FetchTransfer
	if src.kind == copyEndpointPeer {
		fOpts.Peer = src.peer
		fOpts.RemoteURL = "peer"
	} else {
		fOpts.RemoteURL = src.dialTarget()
	}
	fOpts.Remote = Default()
	fOpts.Remote.Name = "source"
	fOpts.Remote.FollowRemoteHEAD = settings.FollowRemoteHeadNever
	if len(opts.Specs) == 0 {
		fOpts.BareMirror = true
	}
	fOpts.TagMode = TagOverrideNone
	fOpts.ExplicitSpecs = fetchSpecs
	populateDestinationFetchCaps(&fOpts, dst, opts, counter)

	fRes, fErr := ExecuteFetch(ctx, fOpts)
	out := CopyResult{
		SourceFormat: fRes.Plan.Format,
		DestFormat:   format,
		Outcomes:     slices.Clone(fRes.Outcomes),
		Fetch:        &fRes,
	}
	if !out.SourceFormat.Valid() {
		out.SourceFormat = format
	}
	if !opts.DryRun {
		out.ObjectsCopied = counter.Count()
	}
	if fRes.Plan.Format.Valid() && fRes.Plan.Format != format {
		return out, &object.FormatMismatchError{
			Expected: format,
			Actual:   fRes.Plan.Format,
		}
	}
	if opts.SourceFormat.Valid() && out.SourceFormat != opts.SourceFormat {
		return out, &object.FormatMismatchError{
			Expected: opts.SourceFormat,
			Actual:   out.SourceFormat,
		}
	}
	if fErr != nil {
		return out, fErr
	}

	if effectiveCopyHEAD(opts) && !specsTouchHEAD(opts.Specs, src.effectiveHeadRef(), dst.effectiveHeadRef()) {
		var (
			symTarget reference.Name
			hasSym    bool
			directID  object.ID
			hasDirect bool
		)
		for _, ar := range fRes.Plan.Listing.Refs {
			if ar.Name.String() == "HEAD" {
				if !ar.SymrefTarget.IsZero() {
					symTarget = ar.SymrefTarget
					hasSym = true
				} else if !ar.ID.IsAbsent() {
					// Check whether destination holds directID (or would fetch it on DryRun) before pointing HEAD at it.
					if ok, hErr := readerHasObject(ctx, dst.objs, ar.ID); hErr == nil && ok {
						directID = ar.ID
						hasDirect = true
					} else if opts.DryRun {
						canFetchHead := false
						for _, pc := range fRes.Plan.Candidates {
							if pc.Kind == ChangeRefused {
								continue
							}
							if len(opts.Specs) == 0 || pc.SourceID == ar.ID {
								canFetchHead = true
								break
							}
						}
						if canFetchHead {
							directID = ar.ID
							hasDirect = true
						}
					}
				}
				break
			}
		}
		if hasSym {
			// Only update symbolic HEAD if either target ref exists in dst or dst is empty/unborn.
			upd, uErr := applyHeadToStore(ctx, dst, symTarget, object.ID{}, true, false, out.Outcomes, opts)
			if uErr != nil {
				return out, uErr
			}
			if upd {
				out.SymbolicHead = symTarget
				out.UpdatedHead = true
			}
		} else if hasDirect {
			upd, uErr := applyHeadToStore(ctx, dst, reference.Name{}, directID, false, true, out.Outcomes, opts)
			if uErr != nil {
				return out, uErr
			}
			if upd {
				out.DirectHeadID = directID
				out.UpdatedHead = true
			}
		}
	}

	return out, nil
}

func copyStoresToPeer(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions) (CopyResult, error) {
	srcFmt, sfErr := resolveSourceStoreFormat(ctx, src, opts.SourceFormat, object.SHA1)
	if sfErr != nil {
		return CopyResult{}, sfErr
	}
	if !srcFmt.Valid() {
		return CopyResult{}, newInvalidPlanError(refspec.ModePush, "", "", "", "Copy source stores must declare a valid object.Format", nil)
	}
	hasTbl := firstNonNilTable(opts.MappingTable, src.tbl, dst.tbl) != nil
	if !hasTbl {
		return copyStoresToPeerSameFormat(ctx, src, dst, opts, srcFmt)
	}

	dstPeer, closeDst, err := openCopyPeer(ctx, dst.kind, dst.peer, dst.dialTarget(), opts.Dial)
	if err != nil {
		return CopyResult{}, err
	}
	defer closeDst()

	dstListOpts := transport.DefaultListRefsOptions()
	dstListOpts.Service = transport.ServiceReceivePack
	dstListOpts.Events = opts.Events
	dstList, err := dstPeer.ListRefs(ctx, dstListOpts)
	if err != nil {
		return CopyResult{}, err
	}
	dstFmt := cmp.Or(dstList.Format, srcFmt)
	peerDst := ToPeer(dstPeer)
	peerDst.tbl = dst.tbl
	if dstFmt == srcFmt {
		return copyStoresToPeerSameFormat(ctx, src, peerDst, opts, srcFmt)
	}

	effTbl, err := resolveEffectiveMappingTable(opts, src, dst, srcFmt, dstFmt)
	if err != nil {
		return CopyResult{}, err
	}
	if opts.StagingObjects != nil {
		stFmt := opts.StagingObjects.Format()
		if stFmt != srcFmt && stFmt != dstFmt {
			return CopyResult{}, &object.FormatMismatchError{
				Expected: dstFmt,
				Actual:   stFmt,
			}
		}
	}
	var dstStagingObjs ObjectDestination = newRelayMemObjectStore(dstFmt)
	if opts.StagingObjects != nil && opts.StagingObjects.Format() == dstFmt {
		if opts.DryRun {
			dstStagingObjs = newOverlayMemObjectStore(dstFmt, opts.StagingObjects)
		} else {
			dstStagingObjs = opts.StagingObjects
		}
	}
	dstStagingRefs := newRelayMemRefStore(dstFmt)

	var overlayTbl *overlayMappingTable
	activeTbl := effTbl
	if opts.DryRun || opts.Atomic {
		overlayTbl = newOverlayMappingTable(effTbl)
		activeTbl = overlayTbl
	}
	stageOpts := DefaultCopyOptions()
	stageOpts.Specs = opts.Specs
	stageOpts.SourceFormat = srcFmt
	stageOpts.CopyHEAD = opt.ToggleFalse
	stageOpts.Force = true
	stageOpts.MappingTable = activeTbl
	stageOpts.Validator = opts.Validator
	stageOpts.GlobCompiler = opts.GlobCompiler
	stageRes, err := copyStoresTranslated(ctx, src, ToStores(dstStagingObjs, dstStagingRefs), stageOpts, srcFmt)
	if err != nil {
		return CopyResult{
			SourceFormat: srcFmt,
			DestFormat:   dstFmt,
			Translated:   true,
		}, err
	}

	fetchSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModeFetch, srcFmt, opts.Force)
	if err != nil {
		return CopyResult{}, err
	}
	rawSrc := rawRefSource(src.refs)
	var srcListed []refspec.ListedRef
	_ = rawSrc.Each(ctx, "refs/", func(ent reference.Ref) error {
		if ent.Value.IsSymbolic() {
			if res, rErr := reference.Resolve(ctx, rawSrc, ent.ValidName); rErr == nil && !res.Unborn && !res.ID.IsAbsent() {
				srcListed = append(srcListed, refspec.ListedRef{
					Name:         ent.Name,
					ID:           res.ID,
					SymrefTarget: ent.Value.Target().String(),
				})
			}
			return nil
		}
		var peeled object.ID
		if pid, ok := ent.Value.PeeledID(); ok && pid.Format() == srcFmt {
			peeled = pid
		}
		srcListed = append(srcListed, refspec.ListedRef{Name: ent.Name, ID: ent.Value.TargetID(), PeeledID: peeled})
		return nil
	})
	srcHead := src.effectiveHeadRef()
	if hVal, lErr := rawSrc.Lookup(ctx, srcHead); lErr == nil {
		if hVal.IsSymbolic() {
			if res, rErr := reference.Resolve(ctx, rawSrc, srcHead); rErr == nil && !res.Unborn && !res.ID.IsAbsent() {
				srcListed = slices.Insert(srcListed, 0, refspec.ListedRef{
					Name:         "HEAD",
					ID:           res.ID,
					SymrefTarget: hVal.Target().String(),
				})
			}
		} else if !hVal.TargetID().IsAbsent() {
			srcListed = slices.Insert(srcListed, 0, refspec.ListedRef{
				Name: "HEAD",
				ID:   hVal.TargetID(),
			})
		}
	}
	mappedForForce, mErr := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     srcFmt,
		Specs:      fetchSpecs,
		RemoteRefs: srcListed,
		Validator:  opts.Validator,
	})
	if mErr != nil {
		return CopyResult{}, mErr
	}
	forcedByDest := make(map[reference.Name]bool, len(mappedForForce))
	for _, mc := range mappedForForce {
		if !mc.Destination.IsZero() && (mc.Force || opts.Force) {
			forcedByDest[mc.Destination] = true
		}
	}

	stagedDests := make(map[reference.Name]bool, len(stageRes.Outcomes))
	var pushSpecs []refspec.Spec
	for _, oc := range stageRes.Outcomes {
		if oc.Destination.IsZero() {
			continue
		}
		stagedDests[oc.Destination] = true
		rawPush := oc.Destination.String() + ":" + oc.Destination.String()
		if opts.Force || forcedByDest[oc.Destination] {
			rawPush = "+" + rawPush
		}
		ps, pErr := refspec.Parse(rawPush, refspec.ModePush, dstFmt)
		if pErr != nil {
			return CopyResult{}, pErr
		}
		pushSpecs = append(pushSpecs, ps)
	}

	var pruneDeletes []reference.Name
	if opts.Prune {
		var dstListed []refspec.ListedRef
		for _, r := range dstList.Refs {
			if r.Name.String() != "HEAD" && !r.ID.IsAbsent() {
				dstListed = append(dstListed, refspec.ListedRef{Name: r.Name.String(), ID: r.ID})
			}
		}
		for _, pc := range refspec.PlanFetchPrune(fetchSpecs, srcListed, dstListed) {
			if !stagedDests[pc.LocalRef] {
				pruneDeletes = append(pruneDeletes, pc.LocalRef)
			}
		}
	}

	if len(pushSpecs) == 0 && len(pruneDeletes) == 0 {
		return CopyResult{
			SourceFormat: srcFmt,
			DestFormat:   dstFmt,
			Translated:   true,
		}, nil
	}

	pOpts := DefaultPushOptions()
	pOpts.Format = dstFmt
	pOpts.Peer = dstPeer
	pOpts.RemoteURL = cmp.Or(dst.dialTarget(), "destination-peer")
	pOpts.Remote = Default()
	pOpts.Remote.Name = "destination"
	pOpts.Transfer = opts.PushTransfer
	pOpts.Objects = dstStagingObjs
	pOpts.LocalReferences = dstStagingRefs
	pOpts.GlobCompiler = opts.GlobCompiler
	pOpts.Force = opts.Force
	pOpts.Atomic = opts.Atomic
	pOpts.DryRun = opts.DryRun
	pOpts.Committer = opts.Committer
	pOpts.Events = opts.Events
	pOpts.ExplicitSpecs = pushSpecs
	pOpts.DeleteRefs = pruneDeletes

	pRes, pErr := ExecutePush(ctx, pOpts)
	if pErr == nil && !opts.DryRun && overlayTbl != nil {
		pErr = overlayTbl.flush(ctx)
	}
	return CopyResult{
		SourceFormat:  srcFmt,
		DestFormat:    dstFmt,
		Translated:    true,
		ObjectsCopied: pRes.Transfer.PackObjectsSent,
		Outcomes:      slices.Clone(pRes.Outcomes),
		Push:          &pRes,
	}, pErr
}

func copyStoresToPeerSameFormat(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions, format object.Format) (CopyResult, error) {
	rawSrcRefs := rawRefSource(src.refs)

	pOpts := DefaultPushOptions()
	pOpts.Format = format
	pOpts.Dial = opts.Dial
	pOpts.Transfer = opts.PushTransfer
	if dst.kind == copyEndpointPeer {
		pOpts.Peer = dst.peer
		pOpts.RemoteURL = "peer"
	} else {
		pOpts.RemoteURL = dst.dialTarget()
	}
	pOpts.Remote = Default()
	pOpts.Remote.Name = "destination"
	pOpts.Objects = src.objs
	pOpts.LocalReferences = rawSrcRefs
	pOpts.HeadRef = src.effectiveHeadRef()
	if sh, ok := object.UnwrapAs[shallow.Source](src.objs); ok {
		pOpts.Shallow = sh
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](src.objs); ok {
		pOpts.GraphAccelerator = ga
	}
	pOpts.GlobCompiler = opts.GlobCompiler
	pOpts.Force = opts.Force
	pOpts.Prune = opts.Prune
	pOpts.Atomic = opts.Atomic
	pOpts.DryRun = opts.DryRun
	pOpts.Committer = opts.Committer
	pOpts.Events = opts.Events

	if len(opts.Specs) == 0 && opts.Prune && opts.Force {
		pOpts.Mirror = true
	} else {
		pushSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModePush, format, opts.Force)
		if err != nil {
			return CopyResult{}, err
		}
		pOpts.ExplicitSpecs = pushSpecs
	}

	pRes, pErr := ExecutePush(ctx, pOpts)
	out := CopyResult{
		SourceFormat:  format,
		DestFormat:    pRes.Plan.Format,
		ObjectsCopied: pRes.Transfer.PackObjectsSent,
		Outcomes:      slices.Clone(pRes.Outcomes),
		Push:          &pRes,
	}
	if !out.DestFormat.Valid() {
		out.DestFormat = format
	}
	if pRes.Plan.Format.Valid() && pRes.Plan.Format != format {
		return out, &object.FormatMismatchError{
			Expected: pRes.Plan.Format,
			Actual:   format,
		}
	}
	return out, pErr
}

type reopenBlobContent struct {
	src object.Content
}

func (c reopenBlobContent) Size(ctx context.Context) (uint64, error) {
	return c.src.Size(ctx)
}

func (c reopenBlobContent) Open(ctx context.Context) (io.ReadCloser, error) {
	return c.src.Open(ctx)
}

type overlayMappingTable struct {
	mu        sync.RWMutex
	base      translate.MappingTable
	byStorage map[object.ID]object.ID
	byCompat  map[object.ID]object.ID
	pending   []translate.Pair
}

func newOverlayMappingTable(base translate.MappingTable) *overlayMappingTable {
	return &overlayMappingTable{
		base:      base,
		byStorage: make(map[object.ID]object.ID),
		byCompat:  make(map[object.ID]object.ID),
	}
}

func (t *overlayMappingTable) Location() string             { return t.base.Location() }
func (t *overlayMappingTable) StorageFormat() object.Format { return t.base.StorageFormat() }
func (t *overlayMappingTable) CompatFormat() object.Format  { return t.base.CompatFormat() }

func (t *overlayMappingTable) LookupStorage(ctx context.Context, storageID object.ID) (object.ID, error) {
	t.mu.RLock()
	id, ok := t.byStorage[storageID]
	t.mu.RUnlock()
	if ok {
		return id, nil
	}
	return t.base.LookupStorage(ctx, storageID)
}

func (t *overlayMappingTable) LookupCompat(ctx context.Context, compatID object.ID) (object.ID, error) {
	t.mu.RLock()
	id, ok := t.byCompat[compatID]
	t.mu.RUnlock()
	if ok {
		return id, nil
	}
	return t.base.LookupCompat(ctx, compatID)
}

func (t *overlayMappingTable) MatchCompatPrefix(ctx context.Context, hexPrefix string) ([]translate.Pair, error) {
	return t.base.MatchCompatPrefix(ctx, hexPrefix)
}

func (t *overlayMappingTable) PutPairs(_ context.Context, pairs ...translate.Pair) error {
	t.mu.Lock()
	for _, p := range pairs {
		t.byStorage[p.StorageID] = p.CompatID
		t.byCompat[p.CompatID] = p.StorageID
		t.pending = append(t.pending, p)
	}
	t.mu.Unlock()
	return nil
}

func (t *overlayMappingTable) flush(ctx context.Context) error {
	t.mu.RLock()
	pairs := slices.Clone(t.pending)
	t.mu.RUnlock()
	if len(pairs) == 0 {
		return nil
	}
	return t.base.PutPairs(ctx, pairs...)
}

type relayMemContent []byte

func (c relayMemContent) Size(context.Context) (uint64, error) { return uint64(len(c)), nil }
func (c relayMemContent) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(c)), nil
}

type relayMemObjectStore struct {
	mu     sync.RWMutex
	format object.Format
	base   object.Reader
	objs   map[object.ID]object.Object
}

func newRelayMemObjectStore(format object.Format) *relayMemObjectStore {
	return &relayMemObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func newOverlayMemObjectStore(format object.Format, base object.Reader) *relayMemObjectStore {
	return &relayMemObjectStore{
		format: format,
		base:   base,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *relayMemObjectStore) Format() object.Format { return s.format }

func (s *relayMemObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	if ok || s.base == nil {
		return ok, nil
	}
	return readerHasObject(ctx, s.base, id)
}

func (s *relayMemObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	o, ok := s.objs[id]
	s.mu.RUnlock()
	if ok {
		return object.BindReader(o, s), nil
	}
	if s.base != nil {
		bo, err := s.base.Object(ctx, id)
		if err != nil {
			return nil, err
		}
		return object.BindReader(bo, s), nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *relayMemObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	seen := make(map[object.ID]struct{})
	s.mu.RLock()
	for id := range s.objs {
		if object.MatchesPrefix(id, norm) {
			seen[id] = struct{}{}
		}
	}
	s.mu.RUnlock()
	if sc, ok := object.UnwrapAs[object.Scanner](s.base); ok && sc != nil {
		_ = sc.Each(ctx, func(id object.ID) error {
			if object.MatchesPrefix(id, norm) {
				seen[id] = struct{}{}
			}
			return nil
		})
	} else if pr, ok := object.UnwrapAs[object.PrefixResolver](s.base); ok && pr != nil {
		if id, pErr := pr.ResolvePrefix(ctx, hexPrefix); pErr == nil {
			seen[id] = struct{}{}
		} else {
			var amb *object.AmbiguousPrefixError
			if errors.As(pErr, &amb) {
				for _, cid := range amb.Candidates {
					seen[cid] = struct{}{}
				}
			}
		}
	}
	matches := slices.Collect(maps.Keys(seen))
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

func (s *relayMemObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	seen := make(map[object.ID]struct{})
	s.mu.RLock()
	for id := range s.objs {
		seen[id] = struct{}{}
	}
	s.mu.RUnlock()
	if sc, ok := object.UnwrapAs[object.Scanner](s.base); ok && sc != nil {
		if err := sc.Each(ctx, func(id object.ID) error {
			seen[id] = struct{}{}
			return nil
		}); err != nil {
			return err
		}
	}
	ids := slices.Collect(maps.Keys(seen))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *relayMemObjectStore) putLazy(obj object.Object) {
	s.mu.Lock()
	s.objs[obj.ID()] = obj
	s.mu.Unlock()
}

func (s *relayMemObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		raw, err := object.ReadAll(ctx, o)
		if err != nil {
			return err
		}
		cnt := relayMemContent(slices.Clone(raw))
		id, err := object.ComputeID(ctx, s.format, o.Kind(), cnt)
		if err != nil {
			return err
		}
		if id != o.ID() {
			return &object.CorruptError{ID: o.ID(), Detail: "persisted digest mismatch"}
		}
		lazy, err := object.NewLazyObject(id, o.Kind(), cnt, s)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.objs[id] = lazy
		s.mu.Unlock()
	}
	return nil
}

func (s *relayMemObjectStore) Delete(_ context.Context, ids ...object.ID) error {
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	return nil
}

type relayMemRefStore struct {
	mu     sync.RWMutex
	format object.Format
	refs   map[reference.Name]reference.Value
}

func newRelayMemRefStore(format object.Format) *relayMemRefStore {
	return &relayMemRefStore{
		format: format,
		refs:   make(map[reference.Name]reference.Value),
	}
}

func (s *relayMemRefStore) Format() object.Format { return s.format }

func (s *relayMemRefStore) StoreIdentity() reference.StoreID { return reference.StoreID{} }

func (s *relayMemRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	s.mu.RLock()
	v, ok := s.refs[name]
	s.mu.RUnlock()
	if !ok {
		return reference.Value{}, fmt.Errorf("%w: %s", reference.ErrNotExist, name)
	}
	return v, nil
}

func (s *relayMemRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	names := slices.Collect(maps.Keys(s.refs))
	vals := maps.Clone(s.refs)
	s.mu.RUnlock()
	slices.SortFunc(names, func(a, b reference.Name) int { return cmp.Compare(a.String(), b.String()) })
	for _, n := range names {
		if prefix != "" && !strings.HasPrefix(n.String(), prefix) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(reference.Ref{Name: n.String(), ValidName: n, Value: vals[n]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *relayMemRefStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.Each(ctx, prefix, fn)
}

func (s *relayMemRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		switch u.New.Kind() {
		case reference.UpdateDelete:
			delete(s.refs, u.Name)
		case reference.UpdateSet:
			s.refs[u.Name] = u.New.Value()
		}
		outcomes[i] = reference.UpdateOutcome{
			Index:   i,
			Update:  u,
			Target:  u.Name,
			Applied: true,
		}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

func openCopyPeer(ctx context.Context, kind copyEndpointKind, peer transport.Peer, rawURL string, dial transport.DialOptions) (transport.Peer, func(), error) {
	if kind == copyEndpointPeer {
		return peer, func() {}, nil
	}
	opened, err := transport.Dial(ctx, rawURL, dial)
	if err != nil {
		return nil, nil, err
	}
	return opened, func() { _ = opened.Close() }, nil
}

func copyPeerToPeer(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions) (CopyResult, error) {
	srcPeer, closeSrc, err := openCopyPeer(ctx, src.kind, src.peer, src.dialTarget(), opts.Dial)
	if err != nil {
		return CopyResult{}, err
	}
	defer closeSrc()

	dstPeer, closeDst, err := openCopyPeer(ctx, dst.kind, dst.peer, dst.dialTarget(), opts.Dial)
	if err != nil {
		return CopyResult{}, err
	}
	defer closeDst()

	srcListOpts := transport.DefaultListRefsOptions()
	srcListOpts.Service = transport.ServiceUploadPack
	srcListOpts.Events = opts.Events
	srcList, err := srcPeer.ListRefs(ctx, srcListOpts)
	if err != nil {
		return CopyResult{}, err
	}
	dstListOpts := transport.DefaultListRefsOptions()
	dstListOpts.Service = transport.ServiceReceivePack
	dstListOpts.Events = opts.Events
	dstList, err := dstPeer.ListRefs(ctx, dstListOpts)
	if err != nil {
		return CopyResult{}, err
	}

	srcFmt := cmp.Or(srcList.Format, opts.SourceFormat, object.SHA1)
	if opts.SourceFormat.Valid() && srcList.Format.Valid() && opts.SourceFormat != srcList.Format {
		return CopyResult{}, &object.FormatMismatchError{
			Expected: opts.SourceFormat,
			Actual:   srcList.Format,
		}
	}
	dstFmt := cmp.Or(dstList.Format, srcFmt)
	translated := srcFmt != dstFmt
	var effTbl translate.MappingTable
	if translated {
		var tblErr error
		effTbl, tblErr = resolveEffectiveMappingTable(opts, src, dst, srcFmt, dstFmt)
		if tblErr != nil {
			return CopyResult{}, tblErr
		}
		if opts.StagingObjects != nil {
			stFmt := opts.StagingObjects.Format()
			if stFmt != srcFmt && stFmt != dstFmt {
				return CopyResult{}, &object.FormatMismatchError{
					Expected: dstFmt,
					Actual:   stFmt,
				}
			}
		}
	} else if opts.StagingObjects != nil && opts.StagingObjects.Format() != srcFmt {
		return CopyResult{}, &object.FormatMismatchError{
			Expected: srcFmt,
			Actual:   opts.StagingObjects.Format(),
		}
	}

	fetchSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModeFetch, srcFmt, opts.Force)
	if err != nil {
		return CopyResult{}, err
	}

	srcListed := servedRefsToListedRefs(srcList.Refs, false)
	dstByName := make(map[string]object.ID, len(dstList.Refs))
	dstListed := make([]refspec.ListedRef, 0, len(dstList.Refs))
	for _, r := range dstList.Refs {
		if !r.ID.IsAbsent() {
			dstByName[r.Name.String()] = r.ID
			if r.Name.String() != "HEAD" {
				dstListed = append(dstListed, refspec.ListedRef{Name: r.Name.String(), ID: r.ID})
			}
		}
	}

	mapped, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     srcFmt,
		Specs:      fetchSpecs,
		RemoteRefs: srcListed,
		Validator:  opts.Validator,
	})
	if err != nil {
		return CopyResult{}, err
	}

	var pruneDeletes []reference.Name
	if opts.Prune {
		mappedDests := make(map[reference.Name]bool, len(mapped))
		for _, mc := range mapped {
			if !mc.Destination.IsZero() {
				mappedDests[mc.Destination] = true
			}
		}
		for _, pc := range refspec.PlanFetchPrune(fetchSpecs, srcListed, dstListed) {
			if !mappedDests[pc.LocalRef] {
				pruneDeletes = append(pruneDeletes, pc.LocalRef)
			}
		}
	}

	var fetchStagingObjs ObjectDestination
	if opts.StagingObjects != nil && opts.StagingObjects.Format() == srcFmt {
		if opts.DryRun {
			fetchStagingObjs = newOverlayMemObjectStore(srcFmt, opts.StagingObjects)
		} else {
			fetchStagingObjs = opts.StagingObjects
		}
	} else {
		fetchStagingObjs = newRelayMemObjectStore(srcFmt)
	}
	fetchStagingRefs := newRelayMemRefStore(srcFmt)

	var pushStagingObjs ObjectDestination = fetchStagingObjs
	var pushStagingRefs *relayMemRefStore = fetchStagingRefs
	if translated {
		if opts.StagingObjects != nil && opts.StagingObjects.Format() == dstFmt {
			if opts.DryRun {
				pushStagingObjs = newOverlayMemObjectStore(dstFmt, opts.StagingObjects)
			} else {
				pushStagingObjs = opts.StagingObjects
			}
		} else {
			pushStagingObjs = newRelayMemObjectStore(dstFmt)
		}
		pushStagingRefs = newRelayMemRefStore(dstFmt)
	}

	// Identify which mapped refs actually differ from dstList so already-equal
	// references trigger zero object fetch on stateless Peer -> Peer relay!
	var needFetchSpecs []refspec.Spec
	var needTranslate []refspec.FetchCandidate
	for _, mc := range mapped {
		if mc.Destination.IsZero() {
			continue
		}
		if !translated {
			if curDstID, ok := dstByName[mc.Destination.String()]; ok && curDstID == mc.SourceID {
				// Record unchanged ref in pushStagingRefs so ExecutePush classifies it as ChangeUnchanged without fetching!
				_, _ = pushStagingRefs.Update(ctx, reference.Batch{
					Updates: []reference.Update{
						{Name: mc.Destination, Old: reference.ExpectAny(), New: reference.SetDirect(mc.SourceID)},
					},
				})
				continue
			}
		} else if mappedDstID, okMap, mErr := lookupMappedID(ctx, effTbl, mc.SourceID, srcFmt, dstFmt); mErr != nil {
			return CopyResult{}, mErr
		} else if okMap {
			if curDstID, ok := dstByName[mc.Destination.String()]; ok && curDstID == mappedDstID {
				_, _ = pushStagingRefs.Update(ctx, reference.Batch{
					Updates: []reference.Update{
						{Name: mc.Destination, Old: reference.ExpectAny(), New: reference.SetDirect(mappedDstID)},
					},
				})
				continue
			}
		}
		rawSpec := "+" + mc.SourceName + ":" + mc.Destination.String()
		sp, pErr := refspec.Parse(rawSpec, refspec.ModeFetch, srcFmt)
		if pErr != nil {
			return CopyResult{}, pErr
		}
		needFetchSpecs = append(needFetchSpecs, sp)
		needTranslate = append(needTranslate, mc)
	}

	var fetchResPtr *FetchResult
	if len(needFetchSpecs) > 0 {
		fOpts := DefaultFetchOptions()
		fOpts.Format = srcFmt
		fOpts.Peer = srcPeer
		fOpts.RemoteURL = cmp.Or(src.dialTarget(), "source-peer")
		fOpts.Remote = Default()
		fOpts.Remote.Name = "source"
		fOpts.Remote.FollowRemoteHEAD = settings.FollowRemoteHeadNever
		fOpts.Transfer = opts.FetchTransfer
		fOpts.ExplicitSpecs = needFetchSpecs
		fOpts.BareMirror = true
		fOpts.TagMode = TagOverrideNone
		fOpts.Force = true
		fOpts.Objects = fetchStagingObjs
		fOpts.Persister = fetchStagingObjs
		if pub, ok := object.UnwrapAs[pack.IndexedPackPublisher](fetchStagingObjs); ok {
			fOpts.Publisher = pub
		}
		fOpts.LocalReferences = fetchStagingRefs
		fOpts.Updater = fetchStagingRefs
		fOpts.Events = opts.Events

		fRes, fErr := ExecuteFetch(ctx, fOpts)
		fetchResPtr = &fRes
		if fErr != nil {
			return CopyResult{
				SourceFormat: srcFmt,
				DestFormat:   dstFmt,
				Translated:   translated,
				Fetch:        fetchResPtr,
			}, fErr
		}
	}

	var peerOverlayTbl *overlayMappingTable
	if translated && len(needTranslate) > 0 {
		activeTbl := effTbl
		if opts.DryRun || opts.Atomic {
			peerOverlayTbl = newOverlayMappingTable(effTbl)
			activeTbl = peerOverlayTbl
		}
		translator := newObjectGraphTranslator(fetchStagingObjs, pushStagingObjs, activeTbl, srcFmt, dstFmt, false, false)
		for _, mc := range needTranslate {
			dstID, tErr := translator.Translate(ctx, mc.SourceID)
			if tErr != nil {
				return CopyResult{
					SourceFormat: srcFmt,
					DestFormat:   dstFmt,
					Translated:   true,
					Fetch:        fetchResPtr,
				}, tErr
			}
			_, _ = pushStagingRefs.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: mc.Destination, Old: reference.ExpectAny(), New: reference.SetDirect(dstID)},
				},
			})
		}
	}

	// Push staged references to dstPeer using identity `dst:dst` specs alongside
	// any PlanFetchPrune deletions (preserving Force, Prune, Atomic, and DryRun
	// semantics against dstList across arbitrary source->destination refspecs).
	var pushSpecs []refspec.Spec
	for _, mc := range mapped {
		if mc.Destination.IsZero() {
			continue
		}
		rawPush := mc.Destination.String() + ":" + mc.Destination.String()
		if opts.Force || mc.Force {
			rawPush = "+" + rawPush
		}
		ps, pErr := refspec.Parse(rawPush, refspec.ModePush, dstFmt)
		if pErr != nil {
			return CopyResult{}, pErr
		}
		pushSpecs = append(pushSpecs, ps)
	}

	if len(pushSpecs) == 0 && len(pruneDeletes) == 0 {
		return CopyResult{
			SourceFormat: srcFmt,
			DestFormat:   dstFmt,
			Translated:   translated,
			Fetch:        fetchResPtr,
		}, nil
	}

	pOpts := DefaultPushOptions()
	pOpts.Format = dstFmt
	pOpts.Peer = dstPeer
	pOpts.RemoteURL = cmp.Or(dst.dialTarget(), "destination-peer")
	pOpts.Remote = Default()
	pOpts.Remote.Name = "destination"
	pOpts.Transfer = opts.PushTransfer
	pOpts.Objects = pushStagingObjs
	pOpts.LocalReferences = pushStagingRefs
	pOpts.GlobCompiler = opts.GlobCompiler
	pOpts.Force = opts.Force
	pOpts.Atomic = opts.Atomic
	pOpts.DryRun = opts.DryRun
	pOpts.Events = opts.Events
	pOpts.ExplicitSpecs = pushSpecs
	pOpts.DeleteRefs = pruneDeletes

	pRes, pErr := ExecutePush(ctx, pOpts)
	if pErr == nil && !opts.DryRun && peerOverlayTbl != nil {
		pErr = peerOverlayTbl.flush(ctx)
	}
	return CopyResult{
		SourceFormat:  srcFmt,
		DestFormat:    dstFmt,
		Translated:    translated,
		ObjectsCopied: pRes.Transfer.PackObjectsSent,
		Outcomes:      slices.Clone(pRes.Outcomes),
		Fetch:         fetchResPtr,
		Push:          &pRes,
	}, pErr
}

func lookupMappedID(ctx context.Context, tbl translate.MappingTable, srcID object.ID, srcFmt, dstFmt object.Format) (object.ID, bool, error) {
	if tbl.StorageFormat() == srcFmt && tbl.CompatFormat() == dstFmt {
		id, err := tbl.LookupStorage(ctx, srcID)
		if err == nil {
			return id, true, nil
		}
		if errors.Is(err, translate.ErrUnmappedID) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, err
	}
	id, err := tbl.LookupCompat(ctx, srcID)
	if err == nil {
		return id, true, nil
	}
	if errors.Is(err, translate.ErrUnmappedID) {
		return object.ID{}, false, nil
	}
	return object.ID{}, false, err
}

func recordMappedPair(ctx context.Context, tbl translate.MappingTable, srcID, dstID object.ID, srcFmt object.Format) error {
	var pair translate.Pair
	if tbl.StorageFormat() == srcFmt {
		pair = translate.Pair{StorageID: srcID, CompatID: dstID}
	} else {
		pair = translate.Pair{StorageID: dstID, CompatID: srcID}
	}
	return tbl.PutPairs(ctx, pair)
}

type transWorkItem struct {
	id       object.ID
	expanded bool
}

type stagedTranslatedObject struct {
	dstID object.ID
	kind  object.Kind
	cnt   object.Content
}

type objectGraphTranslator struct {
	srcObjs        object.Reader
	dstObjs        ObjectDestination
	tbl            translate.MappingTable
	srcFmt         object.Format
	dstFmt         object.Format
	dryRun         bool
	stageOnly      bool
	dryOverlay     *relayMemObjectStore
	staged         []stagedTranslatedObject
	ancestryReader object.Reader
	derived        map[object.ID]object.ID
	dummyDstID     object.ID
	objectsCopied  int
}

func newObjectGraphTranslator(
	srcObjs object.Reader,
	dstObjs ObjectDestination,
	tbl translate.MappingTable,
	srcFmt, dstFmt object.Format,
	dryRun bool,
	stageOnly bool,
) *objectGraphTranslator {
	var dryOverlay *relayMemObjectStore
	ancestryReader := object.Reader(dstObjs)
	if dryRun || stageOnly {
		dryOverlay = newOverlayMemObjectStore(dstFmt, dstObjs)
		ancestryReader = dryOverlay
	}
	dummyDstID, _ := object.ParseID(dstFmt, strings.Repeat("1", dstFmt.HexSize()))
	return &objectGraphTranslator{
		srcObjs:        srcObjs,
		dstObjs:        dstObjs,
		tbl:            tbl,
		srcFmt:         srcFmt,
		dstFmt:         dstFmt,
		dryRun:         dryRun,
		stageOnly:      stageOnly,
		dryOverlay:     dryOverlay,
		ancestryReader: ancestryReader,
		derived:        make(map[object.ID]object.ID),
		dummyDstID:     dummyDstID,
	}
}

func (t *objectGraphTranslator) checkMappedAndPresent(ctx context.Context, srcID object.ID) (object.ID, bool, error) {
	if dID, ok := t.derived[srcID]; ok {
		return dID, true, nil
	}
	existingDst, ok, lErr := lookupMappedID(ctx, t.tbl, srcID, t.srcFmt, t.dstFmt)
	if lErr != nil || !ok {
		return object.ID{}, false, lErr
	}
	hasDst, hErr := readerHasObject(ctx, t.ancestryReader, existingDst)
	if hErr != nil {
		return object.ID{}, false, hErr
	}
	if hasDst {
		t.derived[srcID] = existingDst
		return existingDst, true, nil
	}
	hasSrc, sErr := readerHasObject(ctx, t.srcObjs, srcID)
	if sErr != nil {
		return object.ID{}, false, sErr
	}
	if !hasSrc {
		// External gitlink commit mapped in tbl without local object payload.
		t.derived[srcID] = existingDst
		return existingDst, true, nil
	}
	return object.ID{}, false, nil
}

func (t *objectGraphTranslator) persistConverted(ctx context.Context, srcID, dstID object.ID, kind object.Kind, cnt object.Content) error {
	t.derived[srcID] = dstID
	if t.dryRun || t.stageOnly {
		lazyDry, err := object.NewLazyObject(dstID, kind, cnt, t.dryOverlay)
		if err != nil {
			return err
		}
		t.dryOverlay.putLazy(lazyDry)
		if t.stageOnly {
			t.staged = append(t.staged, stagedTranslatedObject{
				dstID: dstID,
				kind:  kind,
				cnt:   cnt,
			})
			return recordMappedPair(ctx, t.tbl, srcID, dstID, t.srcFmt)
		}
		return nil
	}
	lazyDst, err := object.NewLazyObject(dstID, kind, cnt, t.dstObjs)
	if err != nil {
		return err
	}
	hadBefore, _ := readerHasObject(object.WithoutPromisorFetch(ctx), t.dstObjs, dstID)
	if err := t.dstObjs.Persist(ctx, lazyDst); err != nil {
		return err
	}
	if !hadBefore {
		t.objectsCopied++
	}
	return recordMappedPair(ctx, t.tbl, srcID, dstID, t.srcFmt)
}

func (t *objectGraphTranslator) flushStaged(ctx context.Context) error {
	for _, item := range t.staged {
		lazyDst, err := object.NewLazyObject(item.dstID, item.kind, item.cnt, t.dstObjs)
		if err != nil {
			return err
		}
		hadBefore, _ := readerHasObject(object.WithoutPromisorFetch(ctx), t.dstObjs, item.dstID)
		if err := t.dstObjs.Persist(ctx, lazyDst); err != nil {
			return err
		}
		if !hadBefore {
			t.objectsCopied++
		}
	}
	t.staged = nil
	return nil
}

// Translate converts srcID and all reachable descendants iteratively in
// post-order without Go call-stack recursion, streaming KindBlob payloads via
// object.ComputeID + reopenBlobContent without buffering blobs in memory and
// releasing raw metadata bytes before descending into unvisited children.
func (t *objectGraphTranslator) Translate(ctx context.Context, rootID object.ID) (object.ID, error) {
	if dID, ok, err := t.checkMappedAndPresent(ctx, rootID); err != nil || ok {
		return dID, err
	}

	stack := []transWorkItem{{id: rootID}}
	inStack := make(map[object.ID]bool)

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return object.ID{}, err
		}
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if item.expanded {
			delete(inStack, item.id)
			if _, ok := t.derived[item.id]; ok {
				continue
			}
			obj, oErr := t.srcObjs.Object(ctx, item.id)
			if oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) {
					return object.ID{}, &translate.UnmappedIDError{ID: item.id, TargetFormat: t.dstFmt}
				}
				return object.ID{}, oErr
			}
			rawBytes, rErr := object.ReadAll(ctx, obj)
			if rErr != nil {
				return object.ID{}, rErr
			}
			convRes, cErr := translate.ConvertObject(ctx, obj.Kind(), rawBytes, t.srcFmt, t.dstFmt, func(_ context.Context, sID object.ID, dFmt object.Format) (object.ID, error) {
				if dFmt != t.dstFmt {
					return object.ID{}, &object.FormatMismatchError{Expected: t.dstFmt, Actual: dFmt}
				}
				if dID, ok := t.derived[sID]; ok {
					return dID, nil
				}
				return object.ID{}, &translate.UnmappedIDError{ID: sID, TargetFormat: dFmt}
			})
			if cErr != nil {
				return object.ID{}, cErr
			}
			if pErr := t.persistConverted(ctx, item.id, convRes.ID, obj.Kind(), relayMemContent(convRes.Content)); pErr != nil {
				return object.ID{}, pErr
			}
			continue
		}

		if _, ok, err := t.checkMappedAndPresent(ctx, item.id); err != nil {
			return object.ID{}, err
		} else if ok {
			continue
		}
		if inStack[item.id] {
			return object.ID{}, &object.CorruptError{ID: item.id, Detail: "cycle detected during cross-format object translation"}
		}

		obj, oErr := t.srcObjs.Object(ctx, item.id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) {
				return object.ID{}, &translate.UnmappedIDError{ID: item.id, TargetFormat: t.dstFmt}
			}
			return object.ID{}, oErr
		}
		if obj.Kind() == object.KindBlob {
			streamCnt := reopenBlobContent{src: obj}
			dstID, hErr := object.ComputeID(ctx, t.dstFmt, object.KindBlob, streamCnt)
			if hErr != nil {
				return object.ID{}, hErr
			}
			if pErr := t.persistConverted(ctx, item.id, dstID, object.KindBlob, streamCnt); pErr != nil {
				return object.ID{}, pErr
			}
			continue
		}

		rawBytes, rErr := object.ReadAll(ctx, obj)
		if rErr != nil {
			return object.ID{}, rErr
		}
		var missing []object.ID
		seenMissing := make(map[object.ID]bool)
		convRes, cErr := translate.ConvertObject(ctx, obj.Kind(), rawBytes, t.srcFmt, t.dstFmt, func(lCtx context.Context, sID object.ID, dFmt object.Format) (object.ID, error) {
			if dFmt != t.dstFmt {
				return object.ID{}, &object.FormatMismatchError{Expected: t.dstFmt, Actual: dFmt}
			}
			if dID, ok, mErr := t.checkMappedAndPresent(lCtx, sID); mErr != nil {
				return object.ID{}, mErr
			} else if ok {
				return dID, nil
			}
			if inStack[sID] || sID == item.id {
				return object.ID{}, &object.CorruptError{ID: sID, Detail: "cycle detected during cross-format object translation"}
			}
			if !seenMissing[sID] {
				seenMissing[sID] = true
				missing = append(missing, sID)
			}
			return t.dummyDstID, nil
		})
		rawBytes = nil
		if cErr != nil {
			return object.ID{}, cErr
		}
		if len(missing) == 0 {
			if pErr := t.persistConverted(ctx, item.id, convRes.ID, obj.Kind(), relayMemContent(convRes.Content)); pErr != nil {
				return object.ID{}, pErr
			}
			continue
		}

		inStack[item.id] = true
		stack = append(stack, transWorkItem{id: item.id, expanded: true})
		for i := len(missing) - 1; i >= 0; i-- {
			stack = append(stack, transWorkItem{id: missing[i]})
		}
	}

	return t.derived[rootID], nil
}

func copyStoresTranslated(ctx context.Context, src CopySource, dst CopyDestination, opts CopyOptions, srcFmt object.Format) (CopyResult, error) {
	dstFmt := dst.objs.Format()
	tbl := opts.MappingTable

	rawSrc := rawRefSource(src.refs)
	rawDst := reference.RawView(dst.refs)
	if rawDst == nil {
		rawDst = dst.refs
	}

	fetchSpecs, err := convertSpecsToMode(opts.Specs, refspec.ModeFetch, srcFmt, opts.Force)
	if err != nil {
		return CopyResult{}, err
	}

	var srcListed []refspec.ListedRef
	var symHeadTarget reference.Name
	var hasSymHead bool
	var directHeadSrcID object.ID
	var hasDirectHead bool
	var headPeeledID object.ID

	srcHead := src.effectiveHeadRef()
	dstHead := dst.effectiveHeadRef()
	if err := rawSrc.Each(ctx, "", func(ent reference.Ref) error {
		if ent.Name == srcHead.String() {
			if ent.Value.IsSymbolic() {
				symHeadTarget = ent.Value.Target()
				hasSymHead = true
			} else {
				directHeadSrcID = ent.Value.TargetID()
				if pid, ok := ent.Value.PeeledID(); ok && pid.Format() == srcFmt {
					headPeeledID = pid
				}
				hasDirectHead = true
			}
			if !strings.HasPrefix(ent.Name, "refs/") {
				return nil
			}
		}
		if ent.Name == "HEAD" {
			return nil
		}
		if ent.Value.IsSymbolic() {
			if res, rErr := reference.Resolve(ctx, rawSrc, ent.ValidName); rErr == nil && !res.Unborn && !res.ID.IsAbsent() {
				srcListed = append(srcListed, refspec.ListedRef{
					Name:         ent.Name,
					ID:           res.ID,
					SymrefTarget: ent.Value.Target().String(),
				})
			}
			return nil
		}
		var peeled object.ID
		if pid, ok := ent.Value.PeeledID(); ok && pid.Format() == srcFmt {
			peeled = pid
		}
		srcListed = append(srcListed, refspec.ListedRef{Name: ent.Name, ID: ent.Value.TargetID(), PeeledID: peeled})
		return nil
	}); err != nil {
		return CopyResult{}, err
	}
	if !hasSymHead && !hasDirectHead {
		if hVal, lErr := rawSrc.Lookup(ctx, srcHead); lErr == nil {
			if hVal.IsSymbolic() {
				symHeadTarget = hVal.Target()
				hasSymHead = true
			} else {
				directHeadSrcID = hVal.TargetID()
				if pid, ok := hVal.PeeledID(); ok && pid.Format() == srcFmt {
					headPeeledID = pid
				}
				hasDirectHead = true
			}
		}
	}
	if hasSymHead {
		if res, rErr := reference.Resolve(ctx, rawSrc, srcHead); rErr == nil && !res.Unborn && !res.ID.IsAbsent() {
			var peeled object.ID
			if !res.Name.IsZero() {
				if tVal, tErr := rawSrc.Lookup(ctx, res.Name); tErr == nil {
					if pid, ok := tVal.PeeledID(); ok && pid.Format() == srcFmt {
						peeled = pid
					}
				}
			}
			srcListed = slices.Insert(srcListed, 0, refspec.ListedRef{
				Name:         "HEAD",
				ID:           res.ID,
				PeeledID:     peeled,
				SymrefTarget: symHeadTarget.String(),
			})
		}
	} else if hasDirectHead && !directHeadSrcID.IsAbsent() {
		srcListed = slices.Insert(srcListed, 0, refspec.ListedRef{
			Name:     "HEAD",
			ID:       directHeadSrcID,
			PeeledID: headPeeledID,
		})
	}

	var dstSymRefs []refspec.ListedRef
	_ = rawDst.Each(ctx, "", func(ent reference.Ref) error {
		if ent.Value.IsSymbolic() {
			if ent.Name == dstHead.String() {
				dstSymRefs = append(dstSymRefs, refspec.ListedRef{
					Name:         "HEAD",
					SymrefTarget: ent.Value.Target().String(),
				})
			}
			if ent.Name != "HEAD" {
				dstSymRefs = append(dstSymRefs, refspec.ListedRef{
					Name:         ent.Name,
					SymrefTarget: ent.Value.Target().String(),
				})
			}
		}
		return nil
	})
	if hv, lErr := rawDst.Lookup(ctx, dstHead); lErr == nil && hv.IsSymbolic() {
		dstSymRefs = append(dstSymRefs, refspec.ListedRef{
			Name:         "HEAD",
			SymrefTarget: hv.Target().String(),
		})
		if dstHead.String() != "HEAD" {
			dstSymRefs = append(dstSymRefs, refspec.ListedRef{
				Name:         dstHead.String(),
				SymrefTarget: hv.Target().String(),
			})
		}
	}

	mapped, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format:     srcFmt,
		Specs:      fetchSpecs,
		RemoteRefs: srcListed,
		LocalRefs:  dstSymRefs,
		Validator:  opts.Validator,
	})
	if err != nil {
		return CopyResult{}, err
	}

	var pruneCands []refspec.PruneCandidate
	if opts.Prune {
		var dstListed []refspec.ListedRef
		if err := rawDst.Each(ctx, "refs/", func(ent reference.Ref) error {
			if !ent.Value.IsSymbolic() {
				dstListed = append(dstListed, refspec.ListedRef{Name: ent.Name, ID: ent.Value.TargetID()})
			}
			return nil
		}); err != nil {
			return CopyResult{}, err
		}
		pruneCands = refspec.PlanFetchPrune(fetchSpecs, srcListed, dstListed)
	}

	var (
		checkedSlots map[reference.SlotIdentity]bool
		checkedNames map[string]bool
	)
	if dst.reg != nil && dst.refs != nil {
		var cErr error
		checkedSlots, checkedNames, cErr = collectCheckedOutTargets(object.WithoutPromisorFetch(ctx), dst.reg)
		if cErr != nil {
			return CopyResult{}, cErr
		}
	}
	isDestCheckedOut := func(resolved reference.Name) bool {
		if checkedSlots == nil && checkedNames == nil {
			return false
		}
		slot := reference.ResolveSlotIdentity(dst.refs, resolved.String())
		if slot.Store.IsSet() {
			return checkedSlots[slot]
		}
		return checkedNames[slot.FullName]
	}

	resolveDstTarget := func(dest reference.Name) (reference.Name, object.ID, bool, error) {
		cur := dest
		if cur.String() == "HEAD" {
			cur = dstHead
		}
		visited := map[string]bool{cur.String(): true}
		for range 16 {
			val, lErr := rawDst.Lookup(ctx, cur)
			if lErr != nil {
				if errors.Is(lErr, reference.ErrNotExist) {
					return cur, object.ID{}, false, nil
				}
				return reference.Name{}, object.ID{}, false, lErr
			}
			if !val.IsSymbolic() {
				return cur, val.TargetID(), true, nil
			}
			nxt := val.Target()
			if visited[nxt.String()] {
				return cur, object.ID{}, false, &reference.UnresolvableError{
					Start:   dest,
					IsCycle: true,
				}
			}
			visited[nxt.String()] = true
			cur = nxt
		}
		return cur, object.ID{}, false, &reference.UnresolvableError{
			Start:    dest,
			HopLimit: 16,
		}
	}

	// Refuse pruning any checked-out worktree branch upfront before translating or writing objects.
	if len(pruneCands) > 0 && (checkedSlots != nil || checkedNames != nil) {
		mappedTargetSet := make(map[reference.Name]bool, len(mapped))
		for _, mc := range mapped {
			if mc.Destination.IsZero() {
				continue
			}
			effDest, _, _, lErr := resolveDstTarget(mc.Destination)
			if lErr != nil {
				return CopyResult{}, lErr
			}
			mappedTargetSet[effDest] = true
		}
		for _, pc := range pruneCands {
			if mappedTargetSet[pc.LocalRef] {
				continue
			}
			if _, lErr := rawDst.Lookup(ctx, pc.LocalRef); lErr != nil {
				continue
			}
			if isDestCheckedOut(pc.LocalRef) {
				return CopyResult{}, newInvalidPlanError(
					refspec.ModeFetch,
					"",
					"",
					pc.LocalRef.String(),
					fmt.Sprintf("refusing to prune checked-out branch %s", pc.LocalRef),
					&repository.CheckedOutBranchError{
						Update: reference.Update{Name: pc.LocalRef, New: reference.Delete()},
						Reason: "cannot prune checked-out branch",
					},
				)
			}
		}
	}

	stageAtomic := opts.Atomic && !opts.DryRun
	var atomicOverlayTbl *overlayMappingTable
	activeTbl := tbl
	if opts.DryRun || stageAtomic {
		atomicOverlayTbl = newOverlayMappingTable(tbl)
		activeTbl = atomicOverlayTbl
	}
	translator := newObjectGraphTranslator(src.objs, dst.objs, activeTbl, srcFmt, dstFmt, opts.DryRun, stageAtomic)
	ancestryReader := translator.ancestryReader

	type plannedTransRef struct {
		source string
		dest   reference.Name
		oldID  object.ID
		hadOld bool
		newID  object.ID
		delete bool
		force  bool
		kind   ChangeKind
	}
	var planned []plannedTransRef
	var refusals []RefusalRecord

	for _, mc := range mapped {
		if mc.Destination.IsZero() {
			continue
		}
		dstID, tErr := translator.Translate(ctx, mc.SourceID)
		if tErr != nil {
			return CopyResult{}, tErr
		}
		effDest, oldID, hadOld, lErr := resolveDstTarget(mc.Destination)
		if lErr != nil {
			return CopyResult{}, lErr
		}

		switch {
		case !hadOld:
			planned = append(planned, plannedTransRef{
				source: mc.SourceName,
				dest:   effDest,
				newID:  dstID,
				force:  mc.Force || opts.Force,
				kind:   ChangeNew,
			})
		case oldID == dstID:
			planned = append(planned, plannedTransRef{
				source: mc.SourceName,
				dest:   effDest,
				oldID:  oldID,
				hadOld: true,
				newID:  dstID,
				kind:   ChangeUnchanged,
			})
		default:
			isFF := false
			oldObj, oErr1 := ancestryReader.Object(ctx, oldID)
			newObj, oErr2 := ancestryReader.Object(ctx, dstID)
			if oErr1 == nil && oErr2 == nil {
				oldC, _ := peelObjectToCommit(ctx, oldObj, ancestryReader)
				newC, _ := peelObjectToCommit(ctx, newObj, ancestryReader)
				if oldC != nil && newC != nil {
					if ff, aErr := revision.IsAncestor(ctx, oldC, newC); aErr == nil && ff.IsAncestor {
						isFF = true
					}
				}
			}
			if isFF {
				planned = append(planned, plannedTransRef{
					source: mc.SourceName,
					dest:   effDest,
					oldID:  oldID,
					hadOld: true,
					newID:  dstID,
					kind:   ChangeFastForward,
				})
			} else if mc.Force || opts.Force {
				planned = append(planned, plannedTransRef{
					source: mc.SourceName,
					dest:   effDest,
					oldID:  oldID,
					hadOld: true,
					newID:  dstID,
					force:  true,
					kind:   ChangeForced,
				})
			} else {
				refErr := &ChangeRefusedError{
					Remote:      "source",
					Source:      mc.SourceName,
					Destination: effDest,
					OldID:       oldID,
					NewID:       dstID,
					Reason:      "non-fast-forward",
				}
				refusals = append(refusals, RefusalRecord{
					Source:      mc.SourceName,
					Destination: effDest,
					OldID:       oldID,
					NewID:       dstID,
					Reason:      "non-fast-forward",
					Cause:       refErr,
				})
				planned = append(planned, plannedTransRef{
					source: mc.SourceName,
					dest:   effDest,
					oldID:  oldID,
					hadOld: true,
					newID:  dstID,
					kind:   ChangeRefused,
				})
			}
		}
	}

	plannedDests := make(map[reference.Name]bool, len(planned))
	for _, pr := range planned {
		if !pr.dest.IsZero() {
			plannedDests[pr.dest] = true
		}
	}
	for _, pc := range pruneCands {
		if plannedDests[pc.LocalRef] {
			continue
		}
		oldVal, lErr := rawDst.Lookup(ctx, pc.LocalRef)
		if lErr != nil {
			continue
		}
		var oldID object.ID
		if !oldVal.IsSymbolic() {
			oldID = oldVal.TargetID()
		}
		planned = append(planned, plannedTransRef{
			dest:   pc.LocalRef,
			oldID:  oldID,
			hadOld: !oldVal.IsSymbolic(),
			delete: true,
			kind:   ChangePruned,
		})
	}

	out := CopyResult{
		SourceFormat:  srcFmt,
		DestFormat:    dstFmt,
		Translated:    true,
		ObjectsCopied: translator.objectsCopied,
	}

	if opts.Atomic && len(refusals) > 0 {
		for _, pr := range planned {
			st := CandidateNotApplied
			reason := ""
			if pr.kind == ChangeRefused {
				st = CandidateFailed
				reason = "non-fast-forward"
			}
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:      pr.source,
				Destination: pr.dest,
				Kind:        pr.kind,
				State:       st,
				Reason:      reason,
			})
		}
		return out, &ApplicationRefusedError{
			Remote:   "source",
			Phase:    "copy",
			Atomic:   true,
			Reason:   "atomic translated copy refused due to rejected candidate",
			Refusals: refusals,
		}
	}

	dstUpdater := reference.Updater(dst.refs)
	if opts.Validator != nil {
		dstUpdater = reference.WrapValidator(dst.refs, opts.Validator)
	}
	if stageAtomic {
		for _, pr := range planned {
			if pr.kind == ChangeUnchanged || pr.kind == ChangeRefused {
				continue
			}
			var oldExp reference.Expectation
			if pr.hadOld {
				oldExp = reference.ExpectID(pr.oldID)
			} else if !pr.delete {
				oldExp = reference.ExpectNoRef()
			} else {
				oldExp = reference.ExpectAny()
			}
			var newSpec reference.NewState
			if pr.delete {
				newSpec = reference.Delete()
			} else {
				newSpec = reference.SetDirect(pr.newID)
			}
			vReq := reference.ValidationRequest{
				Op:              reference.ValidateOpUpdateOperand,
				OriginalName:    pr.dest,
				TargetName:      pr.dest,
				Old:             oldExp,
				New:             newSpec,
				NoDeref:         true,
				SkipObjectCheck: true,
			}
			if opts.Validator != nil {
				if vErr := opts.Validator.Validate(ctx, vReq); vErr != nil {
					return out, vErr
				}
			}
			if stVal := reference.ValidatorOf(dst.refs); stVal != nil {
				if vErr := stVal.Validate(ctx, vReq); vErr != nil {
					return out, vErr
				}
			}
		}
		if effectiveCopyHEAD(opts) && !specsTouchHEAD(opts.Specs, srcHead, dst.effectiveHeadRef()) &&
			!hasSymHead && hasDirectHead && !directHeadSrcID.IsAbsent() && len(opts.Specs) == 0 {
			if _, tErr := translator.Translate(ctx, directHeadSrcID); tErr != nil {
				return out, tErr
			}
		}
		if fErr := translator.flushStaged(ctx); fErr != nil {
			return out, fErr
		}
		if atomicOverlayTbl != nil {
			if fErr := atomicOverlayTbl.flush(ctx); fErr != nil {
				return out, fErr
			}
		}
		out.ObjectsCopied = translator.objectsCopied
	}

	hp, hasHP := reflog.HistoryPolicyOf(dstUpdater)
	var exemptedRefs []reference.Name
	for _, pr := range planned {
		if pr.delete || pr.kind == ChangeUnchanged || pr.kind == ChangeRefused {
			continue
		}
		if !slices.Contains(exemptedRefs, pr.dest) {
			exemptedRefs = append(exemptedRefs, pr.dest)
		}
		if sc, ok := reference.UnwrapAs[reference.Scanner](dstUpdater); ok {
			if sl := reference.ResolveSlotIdentity(sc, pr.dest.String()); sl.FullName != "" && sl.FullName != pr.dest.String() {
				rn := reference.RawName(sl.FullName)
				if !slices.Contains(exemptedRefs, rn) {
					exemptedRefs = append(exemptedRefs, rn)
				}
			}
		}
	}
	updCtx := ctx
	if len(exemptedRefs) > 0 {
		updCtx = reference.WithAllowCheckedOutRefs(ctx, exemptedRefs...)
	}

	var batchUpdates []reflog.BatchUpdate
	var batchWillLog []bool
	for _, pr := range planned {
		if pr.kind == ChangeUnchanged {
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:      pr.source,
				Destination: pr.dest,
				Kind:        ChangeUnchanged,
				State:       CandidateApplied,
			})
			continue
		}
		if pr.kind == ChangeRefused {
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:      pr.source,
				Destination: pr.dest,
				Kind:        ChangeRefused,
				State:       CandidateFailed,
				Reason:      "non-fast-forward",
			})
			continue
		}
		if opts.DryRun {
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:      pr.source,
				Destination: pr.dest,
				Kind:        pr.kind,
				State:       CandidateNotApplied,
			})
			continue
		}
		var oldExp reference.Expectation
		if pr.hadOld {
			oldExp = reference.ExpectID(pr.oldID)
		} else if !pr.delete {
			oldExp = reference.ExpectNoRef()
		} else {
			oldExp = reference.ExpectAny()
		}
		var newSpec reference.NewState
		if pr.delete {
			newSpec = reference.Delete()
		} else {
			newSpec = reference.SetDirect(pr.newID)
		}
		var logIn opt.Val[reflog.Input]
		willLog := false
		if hasCommitterIdentity(opts.Committer) {
			should := !pr.delete
			if hasHP {
				if okLog, lErr := hp.ShouldLog(updCtx, pr.dest, pr.hadOld); lErr == nil {
					should = okLog
				}
			}
			if should {
				willLog = true
				msg := cmp.Or(opts.HistoryMessage, "copy")
				logIn = opt.Of(reflog.Input{
					Committer: opts.Committer,
					Message:   msg,
				})
			}
		}
		upd := reflog.BatchUpdate{
			Name:    pr.dest,
			Old:     oldExp,
			New:     newSpec,
			NoDeref: true,
			Log:     logIn,
		}
		if opts.Atomic {
			batchUpdates = append(batchUpdates, upd)
			batchWillLog = append(batchWillLog, willLog)
		} else {
			if _, uErr := reflog.Update(updCtx, dstUpdater, reflog.Batch{Updates: []reflog.BatchUpdate{upd}}); uErr != nil {
				return out, uErr
			}
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:          pr.source,
				Destination:     pr.dest,
				Kind:            pr.kind,
				State:           CandidateApplied,
				HistoryRecorded: willLog,
			})
		}
	}

	if opts.Atomic && len(batchUpdates) > 0 && !opts.DryRun {
		if _, uErr := reflog.Update(updCtx, dstUpdater, reflog.Batch{Updates: batchUpdates}); uErr != nil {
			return out, uErr
		}
		logIdx := 0
		for _, pr := range planned {
			if pr.kind == ChangeUnchanged || pr.kind == ChangeRefused {
				continue
			}
			willLog := false
			if logIdx < len(batchWillLog) {
				willLog = batchWillLog[logIdx]
				logIdx++
			}
			out.Outcomes = append(out.Outcomes, CandidateOutcome{
				Source:          pr.source,
				Destination:     pr.dest,
				Kind:            pr.kind,
				State:           CandidateApplied,
				HistoryRecorded: willLog,
			})
		}
	}

	if len(refusals) > 0 {
		return out, &ApplicationRefusedError{
			Remote:   "source",
			Phase:    "copy",
			Reason:   "one or more candidates refused during translated copy",
			Refusals: refusals,
		}
	}

	if effectiveCopyHEAD(opts) && !specsTouchHEAD(opts.Specs, srcHead, dst.effectiveHeadRef()) {
		if hasSymHead {
			upd, uErr := applyHeadToStore(ctx, dst, symHeadTarget, object.ID{}, true, false, out.Outcomes, opts)
			if uErr != nil {
				return out, uErr
			}
			if upd {
				out.SymbolicHead = symHeadTarget
				out.UpdatedHead = true
			}
		} else if hasDirectHead && !directHeadSrcID.IsAbsent() {
			var dstHeadID object.ID
			canApplyDirect := false
			if len(opts.Specs) == 0 {
				var tErr error
				dstHeadID, tErr = translator.Translate(ctx, directHeadSrcID)
				if tErr != nil {
					return out, tErr
				}
				out.ObjectsCopied = translator.objectsCopied
				canApplyDirect = true
			} else if dID, ok := translator.derived[directHeadSrcID]; ok {
				dstHeadID = dID
				canApplyDirect = true
			}
			if canApplyDirect {
				upd, uErr := applyHeadToStore(ctx, dst, reference.Name{}, dstHeadID, false, true, out.Outcomes, opts)
				if uErr != nil {
					return out, uErr
				}
				if upd {
					out.DirectHeadID = dstHeadID
					out.UpdatedHead = true
				}
			}
		}
	}

	return out, nil
}
