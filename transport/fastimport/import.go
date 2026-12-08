package fastimport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// EventKind classifies structured fast-import and fast-export events.
type EventKind uint8

const (
	// EventProgress reports a stream progress message.
	EventProgress EventKind = 0
	// EventWarning reports a non-fatal stream warning (such as warn-verbatim or warn-strip signature handling).
	EventWarning EventKind = 1
	// EventCheckpoint reports completion of a stream checkpoint interval.
	EventCheckpoint EventKind = 2
	// EventOption reports an observed or ignored stream option directive.
	EventOption EventKind = 3
)

// Valid reports whether k is a defined [EventKind] constant.
func (k EventKind) Valid() bool {
	return k <= EventOption
}

// String returns "progress", "warning", "checkpoint", or "option".
func (k EventKind) String() string {
	switch k {
	case EventProgress:
		return "progress"
	case EventWarning:
		return "warning"
	case EventCheckpoint:
		return "checkpoint"
	case EventOption:
		return "option"
	default:
		return fmt.Sprintf("EventKind(%d)", k)
	}
}

// Event carries a structured progress line, signing/encoding warning,
// checkpoint notification, or stream tuning option notice.
type Event struct {
	Kind    EventKind
	Message string
	Option  string
	Value   string
}

// EventSink receives ordered [Event] notifications.
type EventSink interface {
	OnEvent(ev Event)
}

// EventSinkFunc adapts a plain function to [EventSink]. A nil function is a
// no-op.
type EventSinkFunc func(ev Event)

// OnEvent invokes f(ev) when f is non-nil.
func (f EventSinkFunc) OnEvent(ev Event) {
	if f == nil {
		return
	}
	f(ev)
}

// MarksReader reads named marks files under explicit caller file authority.
type MarksReader interface {
	ReadMarks(ctx context.Context, name string, relative bool, ignoreMissing bool) (data []byte, exists bool, err error)
}

// MarksReaderFunc adapts a plain function to [MarksReader].
type MarksReaderFunc func(ctx context.Context, name string, relative bool, ignoreMissing bool) ([]byte, bool, error)

// ReadMarks invokes f, failing when f is nil.
func (f MarksReaderFunc) ReadMarks(ctx context.Context, name string, relative bool, ignoreMissing bool) ([]byte, bool, error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in MarksReaderFunc.ReadMarks is misuse")
	}
	if f == nil {
		return nil, false, &InvalidImportStreamError{Field: "MarksReader", Reason: "nil MarksReaderFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return f(ctx, name, relative, ignoreMissing)
}

// MarksWriter publishes named marks files atomically by whole-file replacement
// under explicit caller file authority.
type MarksWriter interface {
	WriteMarks(ctx context.Context, name string, relative bool, data []byte) error
}

// MarksWriterFunc adapts a plain function to [MarksWriter].
type MarksWriterFunc func(ctx context.Context, name string, relative bool, data []byte) error

// WriteMarks invokes f, failing when f is nil.
func (f MarksWriterFunc) WriteMarks(ctx context.Context, name string, relative bool, data []byte) error {
	if ctx == nil {
		panic("fastimport: nil context.Context in MarksWriterFunc.WriteMarks is misuse")
	}
	if f == nil {
		return &InvalidImportStreamError{Field: "MarksWriter", Reason: "nil MarksWriterFunc"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, name, relative, data)
}

// MarksAuthority combines [MarksReader] and [MarksWriter] for stream marks and
// submodule-rewrite marks files.
type MarksAuthority interface {
	MarksReader
	MarksWriter
}

// RevisionResolver resolves non-mark, non-branch revision expressions in
// fast-import `from`, `merge`, `N`, `tag`, `reset`, and `alias` operands.
type RevisionResolver interface {
	ResolveRevision(ctx context.Context, expr string, objects object.Reader, refs reference.Reader) (object.ID, error)
}

// RevisionResolverFunc adapts a plain function to [RevisionResolver].
type RevisionResolverFunc func(ctx context.Context, expr string, objects object.Reader, refs reference.Reader) (object.ID, error)

// ResolveRevision invokes f, failing when f is nil.
func (f RevisionResolverFunc) ResolveRevision(ctx context.Context, expr string, objects object.Reader, refs reference.Reader) (object.ID, error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in RevisionResolverFunc.ResolveRevision is misuse")
	}
	if f == nil {
		return object.ID{}, &InvalidImportStreamError{Field: "RevisionResolver", Reason: "nil RevisionResolverFunc"}
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	return f(ctx, expr, objects, refs)
}

// KeyedSignerResolver resolves a [signature.Signer] for an explicit
// `sign-if-invalid=<keyid>` key identifier.
type KeyedSignerResolver interface {
	SignerForKey(ctx context.Context, keyID string) (signature.Signer, error)
}

// KeyedSignerResolverFunc adapts a plain function to [KeyedSignerResolver].
type KeyedSignerResolverFunc func(ctx context.Context, keyID string) (signature.Signer, error)

// SignerForKey invokes f, failing when f is nil.
func (f KeyedSignerResolverFunc) SignerForKey(ctx context.Context, keyID string) (signature.Signer, error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in KeyedSignerResolverFunc.SignerForKey is misuse")
	}
	if f == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "KeyedSignerResolver", Subject: keyID}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, keyID)
}

// SubmoduleRewritePair pairs source submodule export marks (`From`, which may
// use a different hash format) with destination submodule import marks (`To`,
// in the target hash format) for a colon-free submodule label.
type SubmoduleRewritePair struct {
	Name string
	From map[uint64]object.ID
	To   map[uint64]object.ID
}

// StreamTuning records tuning suggestions parsed from `option git...` lines or
// supplied explicitly on [ImportOptions].
type StreamTuning struct {
	Depth            int
	ActiveBranches   int
	BigFileThreshold int64
	MaxPackSize      int64
	ExportPackEdges  string
	Quiet            bool
	Stats            bool
}

// PendingRefChange describes a reference update or deletion accumulated by an
// unpromoted fast-import stream.
type PendingRefChange struct {
	Name     reference.Name
	Expected reference.Expectation
	NewState reference.NewState
	IsTag    bool
}

// ReferenceImportOutcome records one applied or attempted reference change
// during a fast-import checkpoint or final interval.
type ReferenceImportOutcome struct {
	Name    reference.Name
	OldID   object.ID
	NewID   object.ID
	Deleted bool
	Applied bool
}

// UnpromotedImport holds the staged objects, union reader, marks, and pending
// reference changes returned when `ImportOptions.UnpromotedDelivery` is true.
type UnpromotedImport struct {
	mu          sync.Mutex
	format      object.Format
	overlay     *multi.StagingOverlay
	staged      []object.Object
	marks       map[uint64]object.ID
	pendingRefs []PendingRefChange
	maxPackSize int64
	packTemp    pack.RandomAccessStorage
	closed      bool
}

// Format returns the hash format of u.
func (u *UnpromotedImport) Format() object.Format {
	if u == nil {
		return object.FormatUnset
	}
	return u.format
}

// UnionView returns an [object.Reader] reading staged objects ahead of the
// underlying base store without promoting them.
func (u *UnpromotedImport) UnionView() object.Reader {
	if u == nil || u.overlay == nil {
		return nil
	}
	return u.overlay.View()
}

// StagedObjects returns a copy of the staged objects in dependency order.
func (u *UnpromotedImport) StagedObjects() []object.Object {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.staged)
}

// Marks returns a copy of the accumulated stream mark bindings.
func (u *UnpromotedImport) Marks() map[uint64]object.ID {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return maps.Clone(u.marks)
}

// PendingRefs returns a copy of the pending reference updates and deletions.
func (u *UnpromotedImport) PendingRefs() []PendingRefChange {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.pendingRefs)
}

// Promote persists all staged objects into persister (or packPub when eligible
// above unpackLimit) and closes the private staging overlay.
func (u *UnpromotedImport) Promote(ctx context.Context, persister object.Persister, packPub pack.IndexedPackPublisher, unpackLimit int) error {
	if ctx == nil {
		panic("fastimport: nil context.Context in UnpromotedImport.Promote is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return &object.StaleError{Detail: "unpromoted import quarantine already closed"}
	}
	if err := promoteObjects(ctx, u.format, u.staged, persister, packPub, u.packTemp, unpackLimit, u.maxPackSize); err != nil {
		return err
	}
	u.closed = true
	if u.overlay != nil {
		u.overlay.Discard()
	}
	return nil
}

// Close discards the unpromoted staging overlay without promoting any objects.
func (u *UnpromotedImport) Close() error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	if u.overlay != nil {
		u.overlay.Discard()
	}
	return nil
}

// ImportOptions configures [Import] using plain scalar fields and narrow
// object, reference, signature, and marks capabilities.
//
// Zero bounds in `Bounds` mean literal 0; use [DefaultImportOptions] for
// standard finite bounds. Unset `DateMode` ([DateModeUnset]), `SignedCommits`
// ([SignUnset]), `SignedTags` ([SignUnset]), `RelativeMarks` ([opt.ToggleUnset]),
// `Tuning`, and `nil` `ImportedMarks` allow stream `feature` and `option git`
// records to negotiate those settings; any explicit caller value overrides
// stream suggestions.
type ImportOptions struct {
	Format                object.Format
	Objects               object.Reader
	Persister             object.Persister
	PackPublisher         pack.IndexedPackPublisher
	PackTemp              pack.RandomAccessStorage
	Refs                  reference.Reader
	Updater               reference.Updater
	RefValidator          reference.Validator
	Worktrees             reference.CheckedOutWorktreeSource
	AllowCheckedOut       bool
	ReferenceExpectations map[reference.Name]reference.Expectation
	Input                 io.Reader
	CloseInput            bool
	ReplyWriter           io.Writer
	ImportedMarks         map[uint64]object.ID
	ExportMarksPath       string
	RelativeMarks         opt.Toggle
	MarksAuthority        MarksAuthority
	SubmoduleRewrites     []SubmoduleRewritePair
	DateMode              DateMode
	DateParser            DateParser
	Clock                 object.Clock
	SignedCommits         SigningMode
	SignedCommitsKeyID    string
	SignedTags            SigningMode
	SignedTagsKeyID       string
	Verifier              signature.Verifier
	Signer                signature.Signer
	KeyedSigners          KeyedSignerResolver
	SignatureFormats      []signature.Format
	RevisionResolver      RevisionResolver
	Force                 bool
	RequireDone           bool
	UnpromotedDelivery    bool
	UnpackLimit           int
	Tuning                opt.Val[StreamTuning]
	Bounds                StreamBounds
	Events                EventSink
}

// DefaultImportOptions returns [ImportOptions] initialized with
// [DefaultStreamBounds], leaving stream-negotiable modes unset so they default
// to [DateRaw] and [SignVerbatim] unless specified by the caller or stream.
func DefaultImportOptions() ImportOptions {
	return ImportOptions{
		Bounds: DefaultStreamBounds(),
	}
}

// ImportResult reports the objects, marks, original-oid provenance, completed
// checkpoints, reference outcomes, and optional unpromoted handle produced by
// [Import].
type ImportResult struct {
	ObjectIDs            []object.ID
	Marks                map[uint64]object.ID
	ExportedMarksBytes   []byte
	OriginalOIDs         map[object.ID]string
	ReferenceOutcomes    []ReferenceImportOutcome
	CheckpointsCompleted int
	StreamCheckpoints    int
	Tuning               StreamTuning
	Features             []string
	Unpromoted           *UnpromotedImport
}

// Import consumes a fast-import stream from `opts.Input`, staging constructed
// objects per publication interval and applying reference updates and marks
// exports at checkpoints and stream completion.
func Import(ctx context.Context, opts ImportOptions) (res ImportResult, retErr error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in Import is misuse")
	}
	if opts.CloseInput && opts.Input != nil {
		if c, ok := opts.Input.(io.Closer); ok {
			defer func() {
				if cErr := c.Close(); cErr != nil && retErr == nil {
					retErr = cErr
				}
			}()
		}
	}

	// 1. Local preflight: format mismatch first, then invalid options, then
	// cancellation.
	format, err := resolveImportFormat(opts)
	if err != nil {
		return ImportResult{}, err
	}
	if err := validateImportOptions(format, opts); err != nil {
		return ImportResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ImportResult{}, err
	}

	sr, err := NewStreamReader(opts.Input, opts.Bounds)
	if err != nil {
		return ImportResult{}, err
	}

	st := newImportEngine(format, opts, sr)
	defer func() {
		if retErr != nil || !opts.UnpromotedDelivery || res.Unpromoted == nil {
			st.discardActiveInterval()
		}
	}()

	if err := st.initExplicitMarksAndRewrites(ctx); err != nil {
		return st.partialResult(), err
	}
	if err := st.openInterval(); err != nil {
		return st.partialResult(), err
	}

	seenDone := false
	for {
		line, eof, rErr := sr.ReadLine(ctx, "")
		if rErr != nil {
			return st.partialResult(), st.wrapStreamError("", sr.Offset(), rErr)
		}
		if eof {
			break
		}
		done, cErr := st.dispatchTopLevel(ctx, line)
		if cErr != nil {
			return st.partialResult(), cErr
		}
		if done {
			seenDone = true
			break
		}
	}

	if st.requireDone && !seenDone {
		return st.partialResult(), st.invalidStream("done", sr.Offset(), "", "EOF before required 'done' command")
	}

	if err := st.finalizeSubmoduleRewrites(ctx, sr.Offset()); err != nil {
		return st.partialResult(), err
	}

	if opts.UnpromotedDelivery {
		u, uErr := st.buildUnpromoted(ctx)
		if uErr != nil {
			return st.partialResult(), uErr
		}
		out := st.partialResult()
		out.Unpromoted = u
		out.ExportedMarksBytes = FormatMarks(st.marks)
		return out, nil
	}

	if err := st.publishInterval(ctx, false, sr.Offset()); err != nil {
		return st.partialResult(), err
	}
	out := st.partialResult()
	out.ExportedMarksBytes = FormatMarks(st.marks)
	return out, nil
}

func resolveImportFormat(opts ImportOptions) (object.Format, error) {
	format := opts.Format
	checkFmt := func(got object.Format) error {
		if !got.Valid() {
			return nil
		}
		if !format.Valid() {
			format = got
			return nil
		}
		if got != format {
			return &object.FormatMismatchError{Expected: format, Actual: got}
		}
		return nil
	}
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if opts.Persister != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if opts.Refs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](opts.Refs); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	if opts.Updater != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](opts.Updater); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, id := range opts.ImportedMarks {
		if id.IsSet() {
			if err := checkFmt(id.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, exp := range opts.ReferenceExpectations {
		if exp.ID().IsSet() {
			if err := checkFmt(exp.ID().Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, pair := range opts.SubmoduleRewrites {
		for _, id := range pair.To {
			if id.IsSet() {
				if err := checkFmt(id.Format()); err != nil {
					return object.FormatUnset, err
				}
			}
		}
	}
	if !format.Valid() {
		return object.FormatUnset, &object.InvalidIDError{Format: opts.Format}
	}
	return format, nil
}

func validateImportOptions(format object.Format, opts ImportOptions) error {
	if opts.Input == nil {
		return &InvalidImportStreamError{Field: "Input", Reason: "nil Input stream"}
	}
	if !opts.UnpromotedDelivery && opts.Persister == nil && opts.PackPublisher == nil {
		return &InvalidImportStreamError{Field: "Persister", Reason: "nil Persister when UnpromotedDelivery is false"}
	}
	if !opts.RelativeMarks.Valid() {
		return &InvalidImportStreamError{Field: "RelativeMarks", Reason: "invalid RelativeMarks toggle"}
	}
	if opts.DateMode != DateModeUnset && !opts.DateMode.Valid() {
		return &InvalidImportStreamError{Field: "DateMode", Reason: "invalid DateMode"}
	}
	if opts.SignedCommits != SignUnset && !opts.SignedCommits.Valid() {
		return &InvalidImportStreamError{Field: "SignedCommits", Reason: "invalid SignedCommits mode"}
	}
	if opts.SignedTags != SignUnset && !opts.SignedTags.Valid() {
		return &InvalidImportStreamError{Field: "SignedTags", Reason: "invalid SignedTags mode"}
	}
	if tun, ok := opts.Tuning.Get(); ok {
		if tun.Depth < 0 || tun.Depth > 4095 {
			return &InvalidImportStreamError{Field: "Tuning.Depth", Reason: "Depth must be in 0..4095"}
		}
		if tun.ActiveBranches < 0 {
			return &InvalidImportStreamError{Field: "Tuning.ActiveBranches", Reason: "negative ActiveBranches"}
		}
		if tun.BigFileThreshold < 0 {
			return &InvalidImportStreamError{Field: "Tuning.BigFileThreshold", Reason: "negative BigFileThreshold"}
		}
		if tun.MaxPackSize < 0 {
			return &InvalidImportStreamError{Field: "Tuning.MaxPackSize", Reason: "negative MaxPackSize"}
		}
	}
	if opts.UnpackLimit < 0 {
		return &InvalidImportStreamError{Field: "UnpackLimit", Reason: "negative UnpackLimit"}
	}
	if err := validateImportBounds(opts.Bounds); err != nil {
		return err
	}
	for k, id := range opts.ImportedMarks {
		if k == 0 || id.IsAbsent() {
			return &InvalidImportStreamError{Field: "ImportedMarks", Mark: k, Reason: "mark number must be > 0 and bound to a non-zero ID"}
		}
	}
	for _, pair := range opts.SubmoduleRewrites {
		if pair.Name == "" || strings.IndexByte(pair.Name, ':') >= 0 {
			return &InvalidImportStreamError{Field: "SubmoduleRewrites", Reason: fmt.Sprintf("invalid submodule rewrite name %q", pair.Name)}
		}
	}
	return nil
}

type importBranchState struct {
	name      string
	oid       object.ID
	hasOID    bool
	deleteRef bool
	modified  bool
	observed  reference.Expectation
	hasObs    bool
	tree      *importTreeNode
	treeDirty bool
}

type pendingTagState struct {
	name     string
	fullName reference.Name
	oid      object.ID
	observed reference.Expectation
}

type importCheckpointRefView struct {
	format  object.Format
	base    reference.Reader
	updated map[reference.Name]reference.Value
	deleted map[reference.Name]bool
}

func (v *importCheckpointRefView) Format() object.Format { return v.format }

func (v *importCheckpointRefView) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	if v.deleted[name] {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if val, ok := v.updated[name]; ok {
		return val, nil
	}
	if v.base == nil {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v.base.Lookup(ctx, name)
}

type importEngine struct {
	format             object.Format
	opts               ImportOptions
	sr                 *StreamReader
	baseStore          *importStagingBase
	overlay            *multi.StagingOverlay
	stageStore         *memStagingStore
	intervalStaged     []object.Object
	intervalStagedSet  map[object.ID]object.Kind
	seenObjectIDs      map[object.ID]bool
	allObjectIDs       []object.ID
	knownKinds         map[object.ID]object.Kind
	marks              map[uint64]object.ID
	originalOIDs       map[object.ID]string
	branches           map[string]*importBranchState
	branchOrder        []string
	pendingTags        []pendingTagState
	checkpointRefs     *importCheckpointRefView
	refOutcomes        []ReferenceImportOutcome
	checkpointsDone    int
	streamCheckpoints  int
	seenDataCommand    bool
	seenStreamMarksIn  bool
	requireDone        bool
	force              bool
	relativeMarks      bool
	exportMarksPath    string
	dateMode           DateMode
	signedCommits      SigningMode
	signedCommitsKeyID string
	signedTags         SigningMode
	signedTagsKeyID    string
	tuning             StreamTuning
	features           []string
	subFromByLabel     map[string]map[uint64]object.ID
	subToByLabel       map[string]map[uint64]object.ID
	submoduleMapBuilt  bool
	submoduleOIDMap    map[string]object.ID
	emptyTree          object.Tree
}

func newImportEngine(format object.Format, opts ImportOptions, sr *StreamReader) *importEngine {
	var chkRefs *importCheckpointRefView
	if opts.Updater == nil {
		chkRefs = &importCheckpointRefView{
			format:  format,
			base:    opts.Refs,
			updated: make(map[reference.Name]reference.Value),
			deleted: make(map[reference.Name]bool),
		}
	}
	effDateMode := opts.DateMode
	if effDateMode == DateModeUnset {
		effDateMode = DateRaw
	}
	effSignedCommits := opts.SignedCommits
	if effSignedCommits == SignUnset {
		effSignedCommits = SignVerbatim
	}
	effSignedTags := opts.SignedTags
	if effSignedTags == SignUnset {
		effSignedTags = SignVerbatim
	}
	tun, _ := opts.Tuning.Get()
	return &importEngine{
		format:             format,
		opts:               opts,
		sr:                 sr,
		baseStore:          &importStagingBase{format: format, reader: opts.Objects, persister: opts.Persister},
		seenObjectIDs:      make(map[object.ID]bool),
		knownKinds:         make(map[object.ID]object.Kind),
		marks:              make(map[uint64]object.ID),
		originalOIDs:       make(map[object.ID]string),
		branches:           make(map[string]*importBranchState),
		checkpointRefs:     chkRefs,
		requireDone:        opts.RequireDone,
		force:              opts.Force,
		relativeMarks:      opts.RelativeMarks.IsTrue(),
		exportMarksPath:    opts.ExportMarksPath,
		dateMode:           effDateMode,
		signedCommits:      effSignedCommits,
		signedCommitsKeyID: opts.SignedCommitsKeyID,
		signedTags:         effSignedTags,
		signedTagsKeyID:    opts.SignedTagsKeyID,
		tuning:             tun,
		subFromByLabel:     make(map[string]map[uint64]object.ID),
		subToByLabel:       make(map[string]map[uint64]object.ID),
		submoduleOIDMap:    make(map[string]object.ID),
	}
}

func (st *importEngine) effectiveRefs() reference.Reader {
	if st.checkpointRefs != nil {
		return st.checkpointRefs
	}
	return st.opts.Refs
}

func (st *importEngine) emitEvent(ev Event) {
	if st.opts.Events != nil {
		st.opts.Events.OnEvent(ev)
	}
}

func (st *importEngine) partialResult() ImportResult {
	return ImportResult{
		ObjectIDs:            slices.Clone(st.allObjectIDs),
		Marks:                maps.Clone(st.marks),
		OriginalOIDs:         maps.Clone(st.originalOIDs),
		ReferenceOutcomes:    slices.Clone(st.refOutcomes),
		CheckpointsCompleted: st.checkpointsDone,
		StreamCheckpoints:    st.streamCheckpoints,
		Tuning:               st.tuning,
		Features:             slices.Clone(st.features),
	}
}

func (st *importEngine) invalidStream(cmd string, offset int64, field string, reason string) error {
	return &InvalidImportStreamError{
		Command:    cmd,
		Offset:     offset,
		Field:      field,
		Reason:     reason,
		Completed:  st.checkpointsDone,
		ObjectIDs:  slices.Clone(st.allObjectIDs),
		MarksCount: len(st.marks),
	}
}

func (st *importEngine) wrapStreamError(cmd string, offset int64, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ierr *InvalidImportStreamError
	if errors.As(err, &ierr) {
		if ierr.Command == "" {
			ierr.Command = cmd
		}
		if ierr.Offset == 0 {
			ierr.Offset = offset
		}
		ierr.Completed = st.checkpointsDone
		ierr.ObjectIDs = slices.Clone(st.allObjectIDs)
		ierr.MarksCount = len(st.marks)
		return ierr
	}
	return &ImportDependencyError{
		Phase:   "stream",
		Command: cmd,
		Offset:  offset,
		Cause:   err,
		Partial: st.partialResult(),
	}
}

func (st *importEngine) wrapDepError(phase, cmd string, offset int64, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrInvalidImportStream) || errors.Is(err, object.ErrFormatMismatch) {
		return err
	}
	cause := err
	var fiCO *CheckedOutBranchError
	if !errors.As(cause, &fiCO) {
		if upd, wtID, wtPath, reason, ok := findCheckedOutBranchErr(cause); ok {
			if reason == "" {
				reason = cause.Error()
			}
			cause = &CheckedOutBranchError{
				Update:       upd,
				WorktreeID:   wtID,
				WorktreePath: wtPath,
				Reason:       reason,
				Cause:        cause,
			}
		}
	}
	return &ImportDependencyError{
		Phase:   phase,
		Command: cmd,
		Offset:  offset,
		Cause:   cause,
		Partial: st.partialResult(),
	}
}

func findCheckedOutBranchErr(err error) (upd reference.Update, wtID, wtPath, reason string, ok bool) {
	if err == nil {
		return reference.Update{}, "", "", "", false
	}
	if d, hasD := err.(interface {
		CheckedOutBranchDetails() (reference.Update, string, string, string)
	}); hasD {
		if m, isCO := err.(interface{ IsCheckedOutBranch() bool }); !isCO || m.IsCheckedOutBranch() {
			u, id, path, r := d.CheckedOutBranchDetails()
			return u, id, path, r, true
		}
	}
	if u, hasU := err.(interface{ Unwrap() error }); hasU {
		if uUpd, id, path, r, found := findCheckedOutBranchErr(u.Unwrap()); found {
			return uUpd, id, path, r, true
		}
	}
	if u, hasU := err.(interface{ Unwrap() []error }); hasU {
		for _, sub := range u.Unwrap() {
			if uUpd, id, path, r, found := findCheckedOutBranchErr(sub); found {
				return uUpd, id, path, r, true
			}
		}
	}
	if m, isCO := err.(interface{ IsCheckedOutBranch() bool }); isCO && m.IsCheckedOutBranch() {
		return reference.Update{}, "", "", err.Error(), true
	}
	return reference.Update{}, "", "", "", false
}

func (st *importEngine) bindMark(cmd string, offset int64, markNum uint64, id object.ID) error {
	if markNum == 0 {
		return nil
	}
	if _, exists := st.marks[markNum]; !exists {
		if int64(len(st.marks)+1) > st.opts.Bounds.MaxMarks {
			return &InvalidImportStreamError{
				Command:    cmd,
				Offset:     offset,
				Mark:       markNum,
				Bound:      "MaxMarks",
				Limit:      st.opts.Bounds.MaxMarks,
				Observed:   int64(len(st.marks) + 1),
				Reason:     "mark count exceeds MaxMarks",
				Completed:  st.checkpointsDone,
				ObjectIDs:  slices.Clone(st.allObjectIDs),
				MarksCount: len(st.marks),
			}
		}
	}
	st.marks[markNum] = id
	return nil
}

func (st *importEngine) initExplicitMarksAndRewrites(ctx context.Context) error {
	for k, id := range st.opts.ImportedMarks {
		if err := st.bindMark("import-marks", 0, k, id); err != nil {
			return err
		}
	}
	for _, pair := range st.opts.SubmoduleRewrites {
		if pair.From != nil {
			m := st.subFromByLabel[pair.Name]
			if m == nil {
				m = make(map[uint64]object.ID, len(pair.From))
				st.subFromByLabel[pair.Name] = m
			}
			maps.Copy(m, pair.From)
		}
		if pair.To != nil {
			m := st.subToByLabel[pair.Name]
			if m == nil {
				m = make(map[uint64]object.ID, len(pair.To))
				st.subToByLabel[pair.Name] = m
			}
			maps.Copy(m, pair.To)
		}
	}
	emptyT, err := object.NewTree(ctx, st.format, nil)
	if err != nil {
		return err
	}
	st.emptyTree = emptyT
	return nil
}

func (st *importEngine) finalizeSubmoduleRewrites(ctx context.Context, offset int64) error {
	if st.submoduleMapBuilt {
		return nil
	}
	st.submoduleMapBuilt = true
	for label := range st.subFromByLabel {
		if _, ok := st.subToByLabel[label]; !ok {
			return st.invalidStream("feature", offset, "rewrite-submodules", fmt.Sprintf("missing rewrite-submodules-to for submodule %q", label))
		}
	}
	for label := range st.subToByLabel {
		if _, ok := st.subFromByLabel[label]; !ok {
			return st.invalidStream("feature", offset, "rewrite-submodules", fmt.Sprintf("missing rewrite-submodules-from for submodule %q", label))
		}
	}
	for label, fromMap := range st.subFromByLabel {
		toMap := st.subToByLabel[label]
		for mark, fromID := range fromMap {
			toID, ok := toMap[mark]
			if !ok {
				return st.invalidStream("feature", offset, "rewrite-submodules", fmt.Sprintf("submodule %q source mark :%d has no matching destination mark", label, mark))
			}
			if _, seen := st.submoduleOIDMap[fromID.String()]; !seen {
				st.submoduleOIDMap[fromID.String()] = toID
			}
		}
	}
	return nil
}

func (st *importEngine) mapGitlinkOrHexOID(ctx context.Context, cmd string, offset int64, rawHex string, isGitlink bool) (object.ID, error) {
	if err := st.finalizeSubmoduleRewrites(ctx, offset); err != nil {
		return object.ID{}, err
	}
	if isGitlink {
		if mapped, ok := st.submoduleOIDMap[strings.ToLower(rawHex)]; ok {
			return mapped, nil
		}
	}
	if len(rawHex) == st.format.HexSize() {
		id, err := object.ParseID(st.format, rawHex)
		if err == nil {
			if isGitlink {
				if mapped, ok := st.submoduleOIDMap[id.String()]; ok {
					return mapped, nil
				}
			}
			return id, nil
		}
	}
	// Check if rawHex is a valid hex ID of another hash format (unmapped cross-format gitlink -> invalid import stream).
	for _, other := range []object.Format{object.SHA1, object.SHA256} {
		if other != st.format && len(rawHex) == other.HexSize() {
			if otherID, err := object.ParseID(other, rawHex); err == nil {
				if isGitlink {
					if mapped, ok := st.submoduleOIDMap[otherID.String()]; ok {
						return mapped, nil
					}
				}
				return object.ID{}, st.invalidStream(cmd, offset, "dataref", fmt.Sprintf("unmapped cross-format object ID %q", rawHex))
			}
		}
	}
	return object.ID{}, st.invalidStream(cmd, offset, "dataref", fmt.Sprintf("invalid object ID %q", rawHex))
}

func (st *importEngine) openInterval() error {
	st.discardActiveInterval()
	stage := newMemStagingStore(st.format)
	ov, err := multi.NewStagingOverlay(st.baseStore, stage)
	if err != nil {
		return err
	}
	st.stageStore = stage
	st.overlay = ov
	st.intervalStaged = nil
	st.intervalStagedSet = make(map[object.ID]object.Kind)
	return nil
}

func (st *importEngine) discardActiveInterval() {
	if st.overlay != nil {
		st.overlay.Discard()
		st.overlay = nil
	}
	st.stageStore = nil
	st.intervalStaged = nil
	st.intervalStagedSet = nil
}

func (st *importEngine) activeView() object.Reader {
	if st.overlay != nil {
		return st.overlay.View()
	}
	return st.baseStore
}

func (st *importEngine) stageObject(ctx context.Context, cmd string, offset int64, obj object.Object) error {
	id := obj.ID()
	st.knownKinds[id] = obj.Kind()
	if _, already := st.intervalStagedSet[id]; !already {
		isNewInRun := !st.seenObjectIDs[id]
		if isNewInRun && int64(len(st.allObjectIDs)+1) > st.opts.Bounds.MaxObjects {
			return &InvalidImportStreamError{
				Command:    cmd,
				Offset:     offset,
				ObjectID:   id,
				Bound:      "MaxObjects",
				Limit:      st.opts.Bounds.MaxObjects,
				Observed:   int64(len(st.allObjectIDs) + 1),
				Reason:     "object count exceeds MaxObjects",
				Completed:  st.checkpointsDone,
				ObjectIDs:  slices.Clone(st.allObjectIDs),
				MarksCount: len(st.marks),
			}
		}
		if err := st.stageStore.Persist(ctx, obj); err != nil {
			return st.wrapDepError("stage", cmd, offset, err)
		}
		st.intervalStaged = append(st.intervalStaged, obj)
		st.intervalStagedSet[id] = obj.Kind()
		if isNewInRun {
			st.seenObjectIDs[id] = true
			st.allObjectIDs = append(st.allObjectIDs, id)
		}
	}
	return nil
}

func (st *importEngine) dispatchTopLevel(ctx context.Context, line StreamLine) (done bool, err error) {
	txt := line.Text
	switch {
	case txt == "done":
		if err := st.sr.CountCommand("done", line.Offset); err != nil {
			return false, err
		}
		return true, nil

	case strings.HasPrefix(txt, "feature "):
		if err := st.sr.CountCommand("feature", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleFeature(ctx, line.Offset, txt[len("feature "):])

	case strings.HasPrefix(txt, "option "):
		if err := st.sr.CountCommand("option", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleOption(line.Offset, txt[len("option "):])

	case txt == "blob":
		st.seenDataCommand = true
		if err := st.finalizeSubmoduleRewrites(ctx, line.Offset); err != nil {
			return false, err
		}
		if err := st.sr.CountCommand("blob", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleBlob(ctx, line.Offset)

	case strings.HasPrefix(txt, "commit "):
		st.seenDataCommand = true
		if err := st.finalizeSubmoduleRewrites(ctx, line.Offset); err != nil {
			return false, err
		}
		if err := st.sr.CountCommand("commit", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleCommit(ctx, line.Offset, txt[len("commit "):])

	case strings.HasPrefix(txt, "tag "):
		st.seenDataCommand = true
		if err := st.finalizeSubmoduleRewrites(ctx, line.Offset); err != nil {
			return false, err
		}
		if err := st.sr.CountCommand("tag", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleTag(ctx, line.Offset, txt[len("tag "):])

	case strings.HasPrefix(txt, "reset "):
		st.seenDataCommand = true
		if err := st.finalizeSubmoduleRewrites(ctx, line.Offset); err != nil {
			return false, err
		}
		if err := st.sr.CountCommand("reset", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleReset(ctx, line.Offset, txt[len("reset "):])

	case txt == "alias":
		st.seenDataCommand = true
		if err := st.finalizeSubmoduleRewrites(ctx, line.Offset); err != nil {
			return false, err
		}
		if err := st.sr.CountCommand("alias", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleAlias(ctx, line.Offset)

	case txt == "checkpoint":
		st.seenDataCommand = true
		if err := st.sr.CountCommand("checkpoint", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleCheckpoint(ctx, line.Offset)

	case strings.HasPrefix(txt, "progress "):
		if err := st.sr.CountCommand("progress", line.Offset); err != nil {
			return false, err
		}
		st.emitEvent(Event{Kind: EventProgress, Message: txt})
		if err := st.sr.SkipOptionalLF("progress"); err != nil {
			return false, st.wrapStreamError("progress", line.Offset, err)
		}
		return false, nil

	case strings.HasPrefix(txt, "get-mark "):
		if err := st.sr.CountCommand("get-mark", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleGetMark(line.Offset, txt[len("get-mark "):])

	case strings.HasPrefix(txt, "cat-blob "):
		if err := st.sr.CountCommand("cat-blob", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleCatBlob(ctx, line.Offset, txt[len("cat-blob "):])

	case strings.HasPrefix(txt, "ls "):
		if err := st.sr.CountCommand("ls", line.Offset); err != nil {
			return false, err
		}
		return false, st.handleLS(ctx, line.Offset, txt[len("ls "):], nil)

	default:
		return false, st.invalidStream("", line.Offset, "command", fmt.Sprintf("unknown or misplaced command %q", txt))
	}
}

func (st *importEngine) handleFeature(ctx context.Context, offset int64, spec string) error {
	if st.seenDataCommand {
		return st.invalidStream("feature", offset, spec, "feature command after data command")
	}
	st.features = append(st.features, spec)
	switch {
	case spec == "done":
		st.requireDone = true
	case spec == "get-mark" || spec == "cat-blob" || spec == "ls" || spec == "notes" || spec == "alias":
		// Supported built-in features.
	case spec == "force":
		st.force = true
	case spec == "relative-marks":
		if !st.opts.RelativeMarks.IsSet() {
			st.relativeMarks = true
		}
	case spec == "no-relative-marks":
		if !st.opts.RelativeMarks.IsSet() {
			st.relativeMarks = false
		}
	case strings.HasPrefix(spec, "date-format="):
		m, err := ParseDateMode(spec[len("date-format="):])
		if err != nil {
			return st.wrapStreamError("feature", offset, err)
		}
		if st.opts.DateMode == DateModeUnset {
			st.dateMode = m
		}
	case strings.HasPrefix(spec, "import-marks=") || strings.HasPrefix(spec, "import-marks-if-exists="):
		if st.seenStreamMarksIn {
			return st.invalidStream("feature", offset, "import-marks", "at most one stream import-marks or import-marks-if-exists feature is allowed")
		}
		st.seenStreamMarksIn = true
		if st.opts.ImportedMarks != nil {
			// Explicit marks input overrides stream import-marks feature.
			return nil
		}
		ignoreMissing := strings.HasPrefix(spec, "import-marks-if-exists=")
		var pathArg string
		if ignoreMissing {
			pathArg = spec[len("import-marks-if-exists="):]
		} else {
			pathArg = spec[len("import-marks="):]
		}
		if pathArg == "" {
			return st.invalidStream("feature", offset, "import-marks", "empty marks path")
		}
		if st.opts.MarksAuthority == nil {
			return st.invalidStream("feature", offset, "import-marks", "stream import-marks requires caller MarksAuthority")
		}
		data, exists, err := st.opts.MarksAuthority.ReadMarks(ctx, pathArg, st.relativeMarks, ignoreMissing)
		if err != nil {
			return st.wrapDepError("marks", "feature", offset, err)
		}
		if exists {
			parsed, pErr := ParseMarks(st.format, data)
			if pErr != nil {
				if errors.Is(pErr, object.ErrFormatMismatch) {
					return pErr
				}
				return st.wrapStreamError("feature", offset, pErr)
			}
			for k, id := range parsed {
				if bErr := st.bindMark("feature", offset, k, id); bErr != nil {
					return bErr
				}
			}
		}
	case strings.HasPrefix(spec, "export-marks="):
		pathArg := spec[len("export-marks="):]
		if pathArg == "" {
			return st.invalidStream("feature", offset, "export-marks", "empty export-marks path")
		}
		if st.opts.MarksAuthority == nil {
			return st.invalidStream("feature", offset, "export-marks", "stream export-marks requires caller MarksAuthority")
		}
		if st.opts.ExportMarksPath == "" {
			st.exportMarksPath = pathArg
		}
	case strings.HasPrefix(spec, "rewrite-submodules-from=") || strings.HasPrefix(spec, "rewrite-submodules-to="):
		isFrom := strings.HasPrefix(spec, "rewrite-submodules-from=")
		var arg string
		if isFrom {
			arg = spec[len("rewrite-submodules-from="):]
		} else {
			arg = spec[len("rewrite-submodules-to="):]
		}
		colon := strings.IndexByte(arg, ':')
		if colon <= 0 || colon == len(arg)-1 {
			return st.invalidStream("feature", offset, "rewrite-submodules", "expected <name>:<file> in rewrite-submodules feature")
		}
		label := arg[:colon]
		fileArg := arg[colon+1:]
		if st.opts.MarksAuthority == nil {
			return st.invalidStream("feature", offset, "rewrite-submodules", "stream rewrite-submodules requires caller MarksAuthority")
		}
		data, exists, err := st.opts.MarksAuthority.ReadMarks(ctx, fileArg, st.relativeMarks, false)
		if err != nil {
			return st.wrapDepError("marks", "feature", offset, err)
		}
		if !exists {
			return st.invalidStream("feature", offset, "rewrite-submodules", fmt.Sprintf("missing marks file for submodule %q", label))
		}
		var parsed map[uint64]object.ID
		if isFrom {
			// Source submodule marks may be in either SHA-1 or SHA-256!
			p1, err1 := ParseMarks(st.format, data)
			if err1 == nil {
				parsed = p1
			} else {
				otherFmt := object.SHA1
				if st.format == object.SHA1 {
					otherFmt = object.SHA256
				}
				p2, err2 := ParseMarks(otherFmt, data)
				if err2 != nil {
					return st.wrapStreamError("feature", offset, err1)
				}
				parsed = p2
			}
			m := st.subFromByLabel[label]
			if m == nil {
				m = make(map[uint64]object.ID, len(parsed))
				st.subFromByLabel[label] = m
			}
			maps.Copy(m, parsed)
		} else {
			p, pErr := ParseMarks(st.format, data)
			if pErr != nil {
				if errors.Is(pErr, object.ErrFormatMismatch) {
					return pErr
				}
				return st.wrapStreamError("feature", offset, pErr)
			}
			m := st.subToByLabel[label]
			if m == nil {
				m = make(map[uint64]object.ID, len(p))
				st.subToByLabel[label] = m
			}
			maps.Copy(m, p)
		}
	default:
		return st.invalidStream("feature", offset, spec, fmt.Sprintf("unsupported feature %q", spec))
	}
	return nil
}

func (st *importEngine) handleOption(offset int64, rest string) error {
	if st.seenDataCommand {
		return st.invalidStream("option", offset, rest, "option command after data command")
	}
	if !strings.HasPrefix(rest, "git ") {
		// Non-git options (`option <vcs>...`) are ignored
		return nil
	}
	opt := rest[len("git "):]
	switch {
	case strings.HasPrefix(opt, "signed-commits="):
		val := opt[len("signed-commits="):]
		mode, keyID, err := ParseSigningMode(val)
		if err != nil {
			return st.wrapStreamError("option", offset, err)
		}
		if st.opts.SignedCommits == SignUnset {
			st.signedCommits = mode
			if keyID != "" {
				st.signedCommitsKeyID = keyID
			}
		}
		st.emitEvent(Event{Kind: EventOption, Option: "signed-commits", Value: val})
	case strings.HasPrefix(opt, "signed-tags="):
		val := opt[len("signed-tags="):]
		mode, keyID, err := ParseSigningMode(val)
		if err != nil {
			return st.wrapStreamError("option", offset, err)
		}
		if st.opts.SignedTags == SignUnset {
			st.signedTags = mode
			if keyID != "" {
				st.signedTagsKeyID = keyID
			}
		}
		st.emitEvent(Event{Kind: EventOption, Option: "signed-tags", Value: val})
	case strings.HasPrefix(opt, "depth="):
		val := opt[len("depth="):]
		n, err := parseNonNegativeUint(val)
		if err != nil || n > 4095 {
			return st.invalidStream("option", offset, "depth", fmt.Sprintf("invalid depth %q", val))
		}
		if !st.opts.Tuning.IsSet() {
			st.tuning.Depth = int(n)
		}
		st.emitEvent(Event{Kind: EventOption, Option: "depth", Value: val})
	case strings.HasPrefix(opt, "active-branches="):
		val := opt[len("active-branches="):]
		n, err := parseNonNegativeUint(val)
		if err != nil {
			return st.invalidStream("option", offset, "active-branches", fmt.Sprintf("invalid active-branches %q", val))
		}
		if !st.opts.Tuning.IsSet() {
			st.tuning.ActiveBranches = int(n)
		}
		st.emitEvent(Event{Kind: EventOption, Option: "active-branches", Value: val})
	case strings.HasPrefix(opt, "big-file-threshold="):
		val := opt[len("big-file-threshold="):]
		n, err := parseScaledNonNegativeInt64(val)
		if err != nil {
			return st.invalidStream("option", offset, "big-file-threshold", fmt.Sprintf("invalid big-file-threshold %q", val))
		}
		if !st.opts.Tuning.IsSet() {
			st.tuning.BigFileThreshold = n
		}
		st.emitEvent(Event{Kind: EventOption, Option: "big-file-threshold", Value: val})
	case strings.HasPrefix(opt, "max-pack-size="):
		val := opt[len("max-pack-size="):]
		n, err := parseScaledNonNegativeInt64(val)
		if err != nil {
			return st.invalidStream("option", offset, "max-pack-size", fmt.Sprintf("invalid max-pack-size %q", val))
		}
		if !st.opts.Tuning.IsSet() {
			st.tuning.MaxPackSize = n
		}
		st.emitEvent(Event{Kind: EventOption, Option: "max-pack-size", Value: val})
	case strings.HasPrefix(opt, "export-pack-edges="):
		// Stream options must NEVER grant an arbitrary filesystem output path.
		return st.invalidStream("option", offset, "export-pack-edges", "export-pack-edges output path is forbidden in stream options")
	case opt == "quiet":
		if !st.opts.Tuning.IsSet() {
			st.tuning.Quiet = true
			st.tuning.Stats = false
		}
		st.emitEvent(Event{Kind: EventOption, Option: "quiet"})
	case opt == "stats":
		if !st.opts.Tuning.IsSet() {
			st.tuning.Stats = true
		}
		st.emitEvent(Event{Kind: EventOption, Option: "stats"})
	default:
		return st.invalidStream("option", offset, opt, fmt.Sprintf("unsupported git option %q", opt))
	}
	return nil
}

func parseNonNegativeUint(s string) (uint64, error) {
	if s == "" || strings.IndexByte(s, '-') >= 0 {
		return 0, errors.New("negative or empty")
	}
	return strconv.ParseUint(s, 0, 64)
}

func parseScaledNonNegativeInt64(s string) (int64, error) {
	if s == "" || strings.IndexByte(s, '-') >= 0 {
		return 0, errors.New("negative or empty")
	}
	mult := int64(1)
	last := s[len(s)-1]
	switch last {
	case 'k', 'K':
		mult = 1024
		s = s[:len(s)-1]
	case 'm', 'M':
		mult = 1024 * 1024
		s = s[:len(s)-1]
	case 'g', 'G':
		mult = 1024 * 1024 * 1024
		s = s[:len(s)-1]
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("invalid scaled integer")
	}
	if mult > 1 && v > (1<<62)/mult {
		return 0, errors.New("scaled integer overflow")
	}
	return v * mult, nil
}

func (st *importEngine) readOptionalMark(ctx context.Context, cmd string) (uint64, StreamLine, bool, error) {
	line, eof, err := st.sr.ReadLine(ctx, cmd)
	if err != nil || eof {
		return 0, line, eof, st.wrapStreamError(cmd, st.sr.Offset(), err)
	}
	if after, ok := strings.CutPrefix(line.Text, "mark "); ok {
		m, mErr := ParseMarkNumber(after)
		if mErr != nil {
			return 0, StreamLine{}, false, st.wrapStreamError(cmd, line.Offset, mErr)
		}
		next, nextEOF, nErr := st.sr.ReadLine(ctx, cmd)
		if nErr != nil {
			return 0, StreamLine{}, false, st.wrapStreamError(cmd, st.sr.Offset(), nErr)
		}
		return m, next, nextEOF, nil
	}
	return 0, line, false, nil
}

func (st *importEngine) readOptionalOriginalOID(ctx context.Context, cmd string, cur StreamLine, curEOF bool) (string, StreamLine, bool, error) {
	if curEOF {
		return "", cur, true, nil
	}
	if after, ok := strings.CutPrefix(cur.Text, "original-oid "); ok {
		if after == "" || strings.IndexByte(after, ' ') >= 0 {
			return "", StreamLine{}, false, st.invalidStream(cmd, cur.Offset, "original-oid", "invalid original-oid value")
		}
		next, nextEOF, err := st.sr.ReadLine(ctx, cmd)
		if err != nil {
			return "", StreamLine{}, false, st.wrapStreamError(cmd, st.sr.Offset(), err)
		}
		return after, next, nextEOF, nil
	}
	return "", cur, false, nil
}

func (st *importEngine) handleBlob(ctx context.Context, offset int64) error {
	mark, cur, eof, err := st.readOptionalMark(ctx, "blob")
	if err != nil {
		return err
	}
	origOID, cur, eof, err := st.readOptionalOriginalOID(ctx, "blob", cur, eof)
	if err != nil {
		return err
	}
	if eof {
		return st.invalidStream("blob", offset, "data", "unexpected EOF in blob command")
	}
	payload, err := st.sr.ReadDataFromHeader(ctx, cur)
	if err != nil {
		return st.wrapStreamError("blob", cur.Offset, err)
	}
	blobObj, err := object.NewBlob(ctx, st.format, object.NewBytesContent(payload))
	if err != nil {
		return st.wrapDepError("builder", "blob", offset, err)
	}
	if err := st.stageObject(ctx, "blob", offset, blobObj); err != nil {
		return err
	}
	if origOID != "" {
		st.originalOIDs[blobObj.ID()] = origOID
	}
	return st.bindMark("blob", offset, mark, blobObj.ID())
}

func (st *importEngine) getOrInitBranch(ctx context.Context, refRaw string, offset int64) (*importBranchState, error) {
	if refRaw == "" || strings.ContainsAny(refRaw, " \x00\n") {
		return nil, st.invalidStream("branch", offset, "ref", fmt.Sprintf("invalid reference name %q", refRaw))
	}
	refName, err := reference.NewName(refRaw)
	if err != nil {
		return nil, st.invalidStream("branch", offset, "ref", err.Error())
	}
	if b, ok := st.branches[refRaw]; ok {
		return b, nil
	}
	b := &importBranchState{
		name: refRaw,
		tree: newEmptyImportTreeNode(),
	}
	_, _, obsExp, err := st.observeReference(ctx, refName)
	if err != nil {
		return nil, st.wrapDepError("reference", "branch", offset, err)
	}
	b.observed = obsExp
	b.hasObs = true
	st.branches[refRaw] = b
	st.branchOrder = append(st.branchOrder, refRaw)
	return b, nil
}

func (st *importEngine) observeReference(ctx context.Context, name reference.Name) (object.ID, bool, reference.Expectation, error) {
	if exp, ok := st.opts.ReferenceExpectations[name]; ok {
		if exp.Kind() == reference.ExpectDirect && !exp.ID().IsAbsent() {
			return exp.ID(), true, exp, nil
		}
		return object.ID{}, false, exp, nil
	}
	refs := st.effectiveRefs()
	if refs == nil {
		return object.ID{}, false, reference.ExpectNoRef(), nil
	}
	val, err := refs.Lookup(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return object.ID{}, false, reference.ExpectNoRef(), nil
		}
		return object.ID{}, false, reference.Expectation{}, err
	}
	if val.IsSymbolic() {
		resolved, rErr := reference.ResolveWithOptions(ctx, refs, name, reference.ResolveOptions{MaxSymrefDepth: 64})
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) || errors.Is(rErr, reference.ErrUnresolvable) {
				return object.ID{}, false, reference.ExpectTarget(val.Target()), nil
			}
			return object.ID{}, false, reference.Expectation{}, rErr
		}
		if resolved.Unborn || resolved.ID.IsAbsent() {
			return object.ID{}, false, reference.ExpectTarget(val.Target()), nil
		}
		return resolved.ID, true, reference.ExpectTarget(val.Target()), nil
	}
	return val.TargetID(), true, reference.ExpectID(val.TargetID()), nil
}

func (st *importEngine) loadTreeIntoBranch(ctx context.Context, b *importBranchState, targetID object.ID, offset int64) error {
	if targetID.IsAbsent() {
		b.tree = newEmptyImportTreeNode()
		b.treeDirty = false
		return nil
	}
	treeObj, err := st.peelToTree(ctx, "commit", offset, targetID)
	if err != nil {
		return err
	}
	b.tree = newBackedImportTreeNode(treeObj)
	b.treeDirty = false
	return nil
}

func (st *importEngine) resolveObjectish(ctx context.Context, cmd string, offset int64, spec string, allowNull bool) (object.ID, object.Kind, error) {
	if spec == "" {
		return object.ID{}, object.KindInvalid, st.invalidStream(cmd, offset, "commitish", "empty objectish")
	}
	if spec[0] == ':' {
		m, err := ParseMarkNumber(spec)
		if err != nil {
			return object.ID{}, object.KindInvalid, st.wrapStreamError(cmd, offset, err)
		}
		id, ok := st.marks[m]
		if !ok {
			return object.ID{}, object.KindInvalid, &InvalidImportStreamError{
				Command:    cmd,
				Offset:     offset,
				Field:      "mark",
				Mark:       m,
				Reason:     fmt.Sprintf("unresolved mark :%d", m),
				Completed:  st.checkpointsDone,
				ObjectIDs:  slices.Clone(st.allObjectIDs),
				MarksCount: len(st.marks),
			}
		}
		kind, err := st.lookupObjectKind(ctx, cmd, offset, id)
		if err != nil {
			return object.ID{}, object.KindInvalid, err
		}
		return id, kind, nil
	}
	if b, ok := st.branches[spec]; ok {
		if !b.hasOID || b.oid.IsAbsent() {
			if allowNull && b.deleteRef {
				return reference.NullID(st.format), object.KindInvalid, nil
			}
			return object.ID{}, object.KindInvalid, st.invalidStream(cmd, offset, "branch", fmt.Sprintf("branch %q is unborn in stream", spec))
		}
		kind, err := st.lookupObjectKind(ctx, cmd, offset, b.oid)
		if err != nil {
			return object.ID{}, object.KindInvalid, err
		}
		return b.oid, kind, nil
	}
	if len(spec) == st.format.HexSize() {
		if id, err := object.ParseID(st.format, spec); err == nil {
			if id.IsNull() {
				if allowNull {
					return id, object.KindInvalid, nil
				}
				return object.ID{}, object.KindInvalid, st.invalidStream(cmd, offset, "oid", "null object ID not permitted here")
			}
			kind, kErr := st.lookupObjectKind(ctx, cmd, offset, id)
			if kErr != nil {
				return object.ID{}, object.KindInvalid, kErr
			}
			return id, kind, nil
		}
	}
	for _, other := range []object.Format{object.SHA1, object.SHA256} {
		if other != st.format && len(spec) == other.HexSize() {
			if _, err := object.ParseID(other, spec); err == nil {
				return object.ID{}, object.KindInvalid, st.invalidStream(cmd, offset, "oid", fmt.Sprintf("cross-format object ID %q", spec))
			}
		}
	}
	// Check stored or checkpoint-updated reference name.
	refs := st.effectiveRefs()
	if refName, rErr := reference.NewName(spec); rErr == nil {
		if refs != nil {
			if resolved, lErr := reference.ResolveWithOptions(ctx, refs, refName, reference.ResolveOptions{MaxSymrefDepth: 64}); lErr == nil && !resolved.Unborn && !resolved.ID.IsAbsent() {
				kind, kErr := st.lookupObjectKind(ctx, cmd, offset, resolved.ID)
				if kErr != nil {
					return object.ID{}, object.KindInvalid, kErr
				}
				return resolved.ID, kind, nil
			}
		}
	}
	if st.opts.RevisionResolver != nil {
		id, err := st.opts.RevisionResolver.ResolveRevision(ctx, spec, st.activeView(), refs)
		if err != nil {
			return object.ID{}, object.KindInvalid, st.wrapDepError("expression", cmd, offset, err)
		}
		if id.IsNull() && allowNull {
			return id, object.KindInvalid, nil
		}
		kind, kErr := st.lookupObjectKind(ctx, cmd, offset, id)
		if kErr != nil {
			return object.ID{}, object.KindInvalid, kErr
		}
		return id, kind, nil
	}
	return object.ID{}, object.KindInvalid, st.invalidStream(cmd, offset, "commitish", fmt.Sprintf("unresolved reference or expression %q", spec))
}

func (st *importEngine) resolveCommitish(ctx context.Context, cmd string, offset int64, spec string, allowNull bool) (object.ID, error) {
	id, kind, err := st.resolveObjectish(ctx, cmd, offset, spec, allowNull)
	if err != nil {
		return object.ID{}, err
	}
	if id.IsNull() {
		return id, nil
	}
	if kind == object.KindCommit {
		return id, nil
	}
	if kind == object.KindTag {
		obj, oErr := st.activeView().Object(ctx, id)
		if oErr != nil {
			return object.ID{}, st.wrapDepError("source", cmd, offset, oErr)
		}
		peeled, pErr := peelObject(ctx, st.activeView(), obj)
		if pErr != nil {
			return object.ID{}, st.wrapDepError("source", cmd, offset, pErr)
		}
		if peeled.Kind() == object.KindCommit {
			st.knownKinds[peeled.ID()] = object.KindCommit
			return peeled.ID(), nil
		}
	}
	return object.ID{}, st.invalidStream(cmd, offset, "commitish", fmt.Sprintf("object %s is a %s, expected commit", id, kind))
}

func (st *importEngine) lookupObjectKind(ctx context.Context, cmd string, offset int64, id object.ID) (object.Kind, error) {
	if k, ok := st.knownKinds[id]; ok {
		return k, nil
	}
	obj, err := st.activeView().Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return object.KindInvalid, st.invalidStream(cmd, offset, "oid", fmt.Sprintf("unknown object %s", id))
		}
		return object.KindInvalid, st.wrapDepError("source", cmd, offset, err)
	}
	st.knownKinds[id] = obj.Kind()
	return obj.Kind(), nil
}

func peelObject(ctx context.Context, r object.Reader, obj object.Object) (object.Object, error) {
	cur := obj
	for depth := 0; depth < 64 && cur.Kind() == object.KindTag; depth++ {
		tagObj, ok := cur.(object.Tag)
		if !ok {
			loaded, err := r.Object(ctx, cur.ID())
			if err != nil {
				return nil, err
			}
			tagObj = loaded.(object.Tag)
		}
		target, err := tagObj.Target(ctx)
		if err != nil {
			return nil, err
		}
		loaded, err := r.Object(ctx, target.ID())
		if err != nil {
			return nil, err
		}
		cur = loaded
	}
	return cur, nil
}

func (st *importEngine) peelToTree(ctx context.Context, cmd string, offset int64, id object.ID) (object.Tree, error) {
	obj, err := st.activeView().Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return nil, st.invalidStream(cmd, offset, "tree-ish", fmt.Sprintf("missing object %s", id))
		}
		return nil, st.wrapDepError("source", cmd, offset, err)
	}
	cur, err := peelObject(ctx, st.activeView(), obj)
	if err != nil {
		return nil, st.wrapDepError("source", cmd, offset, err)
	}
	switch cur.Kind() {
	case object.KindTree:
		return object.BindReader(cur, st.activeView()).(object.Tree), nil
	case object.KindCommit:
		t, tErr := object.BindReader(cur, st.activeView()).(object.Commit).Tree(ctx)
		if tErr != nil {
			return nil, st.wrapDepError("source", cmd, offset, tErr)
		}
		loadedT, lErr := st.activeView().Object(ctx, t.ID())
		if lErr != nil {
			return nil, st.wrapDepError("source", cmd, offset, lErr)
		}
		return object.BindReader(loadedT, st.activeView()).(object.Tree), nil
	default:
		return nil, st.invalidStream(cmd, offset, "tree-ish", fmt.Sprintf("object %s is a %s, expected tree-ish", id, cur.Kind()))
	}
}

type parsedCommitSig struct {
	algo   string
	format string
	armor  []byte
}

func (st *importEngine) handleCommit(ctx context.Context, offset int64, refArg string) error {
	b, err := st.getOrInitBranch(ctx, refArg, offset)
	if err != nil {
		return err
	}
	mark, cur, eof, err := st.readOptionalMark(ctx, "commit")
	if err != nil {
		return err
	}
	origOID, cur, eof, err := st.readOptionalOriginalOID(ctx, "commit", cur, eof)
	if err != nil {
		return err
	}
	if eof {
		return st.invalidStream("commit", offset, "committer", "unexpected EOF in commit header")
	}

	var author object.Identity
	hasAuthor := false
	if after, ok := strings.CutPrefix(cur.Text, "author "); ok {
		id, pErr := ParseIdentity(after, st.dateMode, st.opts.Clock, st.opts.DateParser)
		if pErr != nil {
			return st.wrapStreamError("commit", cur.Offset, pErr)
		}
		author = id
		hasAuthor = true
		cur, eof, err = st.sr.ReadLine(ctx, "commit")
		if err != nil || eof {
			return st.invalidStream("commit", offset, "committer", "unexpected EOF after author")
		}
	}

	committerAfter, ok := strings.CutPrefix(cur.Text, "committer ")
	if !ok {
		return st.invalidStream("commit", cur.Offset, "committer", fmt.Sprintf("expected 'committer', got %q", cur.Text))
	}
	committer, err := ParseIdentity(committerAfter, st.dateMode, st.opts.Clock, st.opts.DateParser)
	if err != nil {
		return st.wrapStreamError("commit", cur.Offset, err)
	}
	if !hasAuthor {
		author = committer
	}

	cur, eof, err = st.sr.ReadLine(ctx, "commit")
	if err != nil || eof {
		return st.invalidStream("commit", offset, "data", "unexpected EOF after committer")
	}

	var sigSHA1 *parsedCommitSig
	var sigSHA256 *parsedCommitSig
	for strings.HasPrefix(cur.Text, "gpgsig ") {
		sigSpec := cur.Text[len("gpgsig "):]
		parts := strings.Split(sigSpec, " ")
		if len(parts) != 2 {
			return st.invalidStream("commit", cur.Offset, "gpgsig", fmt.Sprintf("invalid gpgsig header %q", cur.Text))
		}
		algo, sigFmt := parts[0], parts[1]
		if algo != "sha1" && algo != "sha256" {
			return st.invalidStream("commit", cur.Offset, "gpgsig", fmt.Sprintf("unsupported gpgsig algorithm %q", algo))
		}
		switch sigFmt {
		case "openpgp", "x509", "ssh", "unknown":
		default:
			return st.invalidStream("commit", cur.Offset, "gpgsig", fmt.Sprintf("unsupported gpgsig format %q", sigFmt))
		}
		dataHdr, dEOF, dErr := st.sr.ReadLine(ctx, "commit")
		if dErr != nil || dEOF {
			return st.invalidStream("commit", cur.Offset, "gpgsig", "missing data record for gpgsig")
		}
		armorBytes, aErr := st.sr.ReadDataFromHeader(ctx, dataHdr)
		if aErr != nil {
			return st.wrapStreamError("commit", dataHdr.Offset, aErr)
		}
		// Blank lines are NOT admitted inside a commit header after gpgsig data.
		st.sr.AllowBlankLines(false)
		switch st.signedCommits {
		case SignAbort:
			return st.invalidStream("commit", cur.Offset, "gpgsig", "signed commit refused under signed-commits=abort")
		case SignWarnStrip:
			st.emitEvent(Event{Kind: EventWarning, Message: "stripping a commit signature"})
		case SignStrip:
			// Discard silently.
		default:
			if st.signedCommits == SignWarnVerbatim {
				st.emitEvent(Event{Kind: EventWarning, Message: "importing a commit signature verbatim"})
			}
			ps := &parsedCommitSig{algo: algo, format: sigFmt, armor: armorBytes}
			if algo == "sha1" {
				if sigSHA1 != nil {
					return st.invalidStream("commit", cur.Offset, "gpgsig", "duplicate sha1 gpgsig record")
				}
				sigSHA1 = ps
			} else {
				if sigSHA256 != nil {
					return st.invalidStream("commit", cur.Offset, "gpgsig", "duplicate sha256 gpgsig record")
				}
				sigSHA256 = ps
			}
		}
		cur, eof, err = st.sr.ReadLine(ctx, "commit")
		if err != nil || eof {
			return st.invalidStream("commit", offset, "data", "unexpected EOF after gpgsig")
		}
	}

	var encodingVal *string
	if encAfter, hasEnc := strings.CutPrefix(cur.Text, "encoding "); hasEnc {
		if encAfter == "" || strings.ContainsAny(encAfter, "\x00\n") {
			return st.invalidStream("commit", cur.Offset, "encoding", "invalid encoding value")
		}
		encCopy := encAfter
		encodingVal = &encCopy
		cur, eof, err = st.sr.ReadLine(ctx, "commit")
		if err != nil || eof {
			return st.invalidStream("commit", offset, "data", "unexpected EOF after encoding")
		}
	}

	msgBytes, err := st.sr.ReadDataFromHeader(ctx, cur)
	if err != nil {
		return st.wrapStreamError("commit", cur.Offset, err)
	}

	var parentIDs []object.ID
	var isBlank bool
	cur, isBlank, eof, err = st.sr.ReadLineOrBlank(ctx, "commit")
	if err != nil {
		return st.wrapStreamError("commit", st.sr.Offset(), err)
	}

	if !eof && !isBlank && strings.HasPrefix(cur.Text, "from ") {
		fromSpec := cur.Text[len("from "):]
		if fromSpec == b.name {
			return st.invalidStream("commit", cur.Offset, "from", fmt.Sprintf("cannot initialize branch %q from itself", b.name))
		}
		fromID, fErr := st.resolveCommitish(ctx, "commit", cur.Offset, fromSpec, true)
		if fErr != nil {
			return fErr
		}
		if fromID.IsNull() {
			b.oid = object.ID{}
			b.hasOID = false
			b.tree = newEmptyImportTreeNode()
			b.treeDirty = false
		} else {
			if !b.hasOID || b.oid != fromID {
				b.oid = fromID
				b.hasOID = true
				if lErr := st.loadTreeIntoBranch(ctx, b, fromID, cur.Offset); lErr != nil {
					return lErr
				}
			}
			parentIDs = append(parentIDs, fromID)
		}
		cur, isBlank, eof, err = st.sr.ReadLineOrBlank(ctx, "commit")
		if err != nil {
			return st.wrapStreamError("commit", st.sr.Offset(), err)
		}
	} else if b.hasOID && !b.oid.IsAbsent() {
		parentIDs = append(parentIDs, b.oid)
	}

	for !eof && !isBlank && strings.HasPrefix(cur.Text, "merge ") {
		mergeSpec := cur.Text[len("merge "):]
		mID, mErr := st.resolveCommitish(ctx, "commit", cur.Offset, mergeSpec, false)
		if mErr != nil {
			return mErr
		}
		parentIDs = append(parentIDs, mID)
		cur, isBlank, eof, err = st.sr.ReadLineOrBlank(ctx, "commit")
		if err != nil {
			return st.wrapStreamError("commit", st.sr.Offset(), err)
		}
	}

	// File modification and intra-commit query loop.
	for !eof && !isBlank {
		switch {
		case strings.HasPrefix(cur.Text, "M "):
			if mErr := st.handleFileModify(ctx, b, cur.Offset, cur.Text[2:]); mErr != nil {
				return mErr
			}
		case strings.HasPrefix(cur.Text, "D "):
			if dErr := st.handleFileDelete(ctx, b, cur.Offset, cur.Text[2:]); dErr != nil {
				return dErr
			}
		case strings.HasPrefix(cur.Text, "C "):
			if cErr := st.handleFileCopyRename(ctx, b, cur.Offset, cur.Text[2:], false); cErr != nil {
				return cErr
			}
		case strings.HasPrefix(cur.Text, "R "):
			if rErr := st.handleFileCopyRename(ctx, b, cur.Offset, cur.Text[2:], true); rErr != nil {
				return rErr
			}
		case strings.HasPrefix(cur.Text, "N "):
			if nErr := st.handleNoteModify(ctx, b, cur.Offset, cur.Text[2:]); nErr != nil {
				return nErr
			}
		case cur.Text == "deleteall":
			b.tree = newEmptyImportTreeNode()
			b.treeDirty = true
		case strings.HasPrefix(cur.Text, "ls "):
			if lErr := st.handleLS(ctx, cur.Offset, cur.Text[3:], b); lErr != nil {
				return lErr
			}
		case strings.HasPrefix(cur.Text, "cat-blob "):
			if cbErr := st.handleCatBlob(ctx, cur.Offset, cur.Text[len("cat-blob "):]); cbErr != nil {
				return cbErr
			}
		default:
			st.sr.UnreadLine(cur)
			eof = true
			continue
		}
		cur, isBlank, eof, err = st.sr.ReadLineOrBlank(ctx, "commit")
		if err != nil {
			return st.wrapStreamError("commit", st.sr.Offset(), err)
		}
	}

	rootTree, err := st.materializeTree(ctx, "commit", offset, b.tree)
	if err != nil {
		return err
	}
	b.tree = newBackedImportTreeNode(rootTree)
	b.treeDirty = false

	parents := make([]object.Commit, 0, len(parentIDs))
	for _, pid := range parentIDs {
		pObj, pErr := st.activeView().Object(ctx, pid)
		if pErr != nil {
			return st.wrapDepError("source", "commit", offset, pErr)
		}
		parents = append(parents, object.BindReader(pObj, st.activeView()).(object.Commit))
	}

	commitObj, err := st.buildAndSignCommit(ctx, offset, rootTree, parents, author, committer, encodingVal, msgBytes, sigSHA1, sigSHA256)
	if err != nil {
		return err
	}
	if err := st.stageObject(ctx, "commit", offset, commitObj); err != nil {
		return err
	}
	if origOID != "" {
		st.originalOIDs[commitObj.ID()] = origOID
	}
	if err := st.bindMark("commit", offset, mark, commitObj.ID()); err != nil {
		return err
	}
	b.oid = commitObj.ID()
	b.hasOID = true
	b.deleteRef = false
	b.modified = true
	if tagShort, ok := strings.CutPrefix(b.name, "refs/tags/"); ok {
		st.pendingTags = slices.DeleteFunc(st.pendingTags, func(t pendingTagState) bool {
			return t.name == tagShort
		})
	}
	return nil
}

func foldArmorHeaderValue(armor []byte) string {
	s := strings.TrimSuffix(string(armor), "\n")
	return strings.ReplaceAll(s, "\n", "\n ")
}

func buildCommitHeaders(sigSHA1, sigSHA256 *parsedCommitSig) []object.Header {
	var hdrs []object.Header
	if sigSHA1 != nil {
		hdrs = append(hdrs, object.Header{Name: "gpgsig", Value: foldArmorHeaderValue(sigSHA1.armor)})
	}
	if sigSHA256 != nil {
		hdrs = append(hdrs, object.Header{Name: "gpgsig-sha256", Value: foldArmorHeaderValue(sigSHA256.armor)})
	}
	return hdrs
}

func (st *importEngine) buildAndSignCommit(
	ctx context.Context,
	offset int64,
	tree object.Tree,
	parents []object.Commit,
	author, committer object.Identity,
	encodingVal *string,
	msgBytes []byte,
	sigSHA1, sigSHA256 *parsedCommitSig,
) (object.Commit, error) {
	var encOpt opt.Val[string]
	if encodingVal != nil {
		encOpt = opt.Of(*encodingVal)
	}
	baseSpec := object.CommitSpec{
		Tree:         tree,
		Parents:      parents,
		Author:       author,
		Committer:    committer,
		Encoding:     encOpt,
		ExtraHeaders: buildCommitHeaders(sigSHA1, sigSHA256),
		Message:      object.NewBytesContent(msgBytes),
	}
	commitWithSig, err := object.NewCommit(ctx, st.format, baseSpec)
	if err != nil {
		return nil, st.wrapDepError("builder", "commit", offset, err)
	}
	if (sigSHA1 == nil && sigSHA256 == nil) ||
		(st.signedCommits != SignStripIfInvalid && st.signedCommits != SignSignIfInvalid && st.signedCommits != SignAbortIfInvalid) {
		return commitWithSig, nil
	}

	// Conditional verification modes (`strip-if-invalid`, `sign-if-invalid`, `abort-if-invalid`).
	if st.opts.Verifier == nil {
		if st.signedCommits == SignAbortIfInvalid {
			return nil, st.invalidStream("commit", offset, "gpgsig", "cannot verify commit signature: no Verifier supplied")
		}
	}
	allValid := false
	if st.opts.Verifier != nil {
		verdict, vErr := signature.Verify(ctx, commitWithSig, st.opts.Verifier, st.opts.SignatureFormats...)
		if vErr == nil && verdict.Signed && verdict.Valid {
			allValid = true
		}
	}
	if allValid {
		return commitWithSig, nil
	}
	if st.signedCommits == SignAbortIfInvalid {
		return nil, st.invalidStream("commit", offset, "gpgsig", "aborting due to invalid commit signature")
	}

	unsignedSpec := baseSpec
	unsignedSpec.ExtraHeaders = nil
	unsignedCommit, err := object.NewCommit(ctx, st.format, unsignedSpec)
	if err != nil {
		return nil, st.wrapDepError("builder", "commit", offset, err)
	}
	if st.signedCommits == SignStripIfInvalid {
		st.emitEvent(Event{Kind: EventWarning, Message: "stripping invalid commit signature"})
		return unsignedCommit, nil
	}

	// SignSignIfInvalid: replace invalid signature using supplied signer / keyed signer.
	st.emitEvent(Event{Kind: EventWarning, Message: "replacing invalid commit signature"})
	signer, err := st.resolveSigner(ctx, offset, st.signedCommitsKeyID)
	if err != nil {
		return nil, err
	}
	unsignedBytes, _, err := signature.PrepareUnsignedCommitForSigning(ctx, unsignedCommit)
	if err != nil {
		return nil, st.wrapDepError("signature", "commit", offset, err)
	}
	armorStr, err := signature.InvokeSigner(ctx, signer, unsignedBytes, st.opts.SignatureFormats...)
	if err != nil {
		return nil, st.wrapDepError("signature", "commit", offset, err)
	}
	hdrName := "gpgsig"
	if st.format == object.SHA256 {
		hdrName = "gpgsig-sha256"
	}
	resignedSpec := unsignedSpec
	resignedSpec.ExtraHeaders = []object.Header{{Name: hdrName, Value: foldArmorHeaderValue([]byte(armorStr))}}
	resigned, err := object.NewCommit(ctx, st.format, resignedSpec)
	if err != nil {
		return nil, st.wrapDepError("builder", "commit", offset, err)
	}
	return resigned, nil
}

func (st *importEngine) resolveSigner(ctx context.Context, offset int64, keyID string) (signature.Signer, error) {
	if keyID != "" && st.opts.KeyedSigners != nil {
		s, err := st.opts.KeyedSigners.SignerForKey(ctx, keyID)
		if err != nil {
			return nil, st.wrapDepError("signature", "sign", offset, err)
		}
		if s != nil {
			return s, nil
		}
	}
	if st.opts.Signer == nil {
		return nil, st.wrapDepError("signature", "sign", offset, &object.CapabilityUnavailableError{
			Capability: "Signer",
			Subject:    keyID,
		})
	}
	return st.opts.Signer, nil
}

func parseFastImportMode(raw string) (object.Mode, bool) {
	switch raw {
	case "100644", "644":
		return object.ModeRegular, true
	case "100755", "755":
		return object.ModeExecutable, true
	case "120000":
		return object.ModeSymlink, true
	case "160000":
		return object.ModeGitlink, true
	case "040000", "40000":
		return object.ModeDir, true
	default:
		return 0, false
	}
}

func (st *importEngine) readInlineDataWithOptionalCatBlob(ctx context.Context, cmd string, offset int64) ([]byte, error) {
	for {
		line, eof, err := st.sr.ReadLine(ctx, cmd)
		if err != nil || eof {
			return nil, st.invalidStream(cmd, offset, "data", "unexpected EOF waiting for inline data")
		}
		if after, ok := strings.CutPrefix(line.Text, "cat-blob "); ok {
			if err := st.sr.CountCommand("cat-blob", line.Offset); err != nil {
				return nil, err
			}
			if err := st.handleCatBlob(ctx, line.Offset, after); err != nil {
				return nil, err
			}
			continue
		}
		payload, dErr := st.sr.ReadDataFromHeader(ctx, line)
		if dErr != nil {
			return nil, st.wrapStreamError(cmd, line.Offset, dErr)
		}
		return payload, nil
	}
}

func (st *importEngine) handleFileModify(ctx context.Context, b *importBranchState, offset int64, rest string) error {
	sp1 := strings.IndexByte(rest, ' ')
	if sp1 <= 0 {
		return st.invalidStream("M", offset, "mode", "missing mode in M command")
	}
	mode, ok := parseFastImportMode(rest[:sp1])
	if !ok {
		return st.invalidStream("M", offset, "mode", fmt.Sprintf("unsupported file mode %q", rest[:sp1]))
	}
	afterMode := rest[sp1+1:]
	sp2 := strings.IndexByte(afterMode, ' ')
	if sp2 <= 0 {
		return st.invalidStream("M", offset, "dataref", "missing dataref or path in M command")
	}
	dataref := afterMode[:sp2]
	rawPath := afterMode[sp2+1:]
	allowRoot := mode == object.ModeDir
	path, pErr := ParseEOLPath(rawPath, allowRoot)
	if pErr != nil {
		return st.wrapStreamError("M", offset, pErr)
	}

	var targetID object.ID
	if dataref == "inline" {
		if mode == object.ModeDir || mode == object.ModeGitlink {
			return st.invalidStream("M", offset, "dataref", fmt.Sprintf("inline data not allowed for mode %06o", uint32(mode)))
		}
		payload, dErr := st.readInlineDataWithOptionalCatBlob(ctx, "M", offset)
		if dErr != nil {
			return dErr
		}
		blobObj, bErr := object.NewBlob(ctx, st.format, object.NewBytesContent(payload))
		if bErr != nil {
			return st.wrapDepError("builder", "M", offset, bErr)
		}
		if sErr := st.stageObject(ctx, "M", offset, blobObj); sErr != nil {
			return sErr
		}
		targetID = blobObj.ID()
	} else if strings.HasPrefix(dataref, ":") {
		mNum, mErr := ParseMarkNumber(dataref)
		if mErr != nil {
			return st.wrapStreamError("M", offset, mErr)
		}
		boundID, exists := st.marks[mNum]
		if !exists {
			return &InvalidImportStreamError{
				Command:    "M",
				Offset:     offset,
				Field:      "dataref",
				Mark:       mNum,
				Reason:     fmt.Sprintf("unbound mark :%d", mNum),
				Completed:  st.checkpointsDone,
				ObjectIDs:  slices.Clone(st.allObjectIDs),
				MarksCount: len(st.marks),
			}
		}
		targetID = boundID
	} else {
		mappedID, mErr := st.mapGitlinkOrHexOID(ctx, "M", offset, dataref, mode == object.ModeGitlink)
		if mErr != nil {
			return mErr
		}
		if mappedID.IsNull() {
			return st.invalidStream("M", offset, "dataref", "null object ID not allowed in M command")
		}
		targetID = mappedID
	}

	switch mode {
	case object.ModeGitlink:
		// Check commit type only if the object is already known.
		if k, known := st.knownKinds[targetID]; known && k != object.KindCommit {
			return st.invalidStream("M", offset, "dataref", fmt.Sprintf("gitlink target %s is a %s, expected commit", targetID, k))
		}
		if err := b.tree.setLeaf(ctx, st.activeView(), path, mode, targetID); err != nil {
			return st.wrapDepError("tree", "M", offset, err)
		}
	case object.ModeDir:
		kind, kErr := st.lookupObjectKind(ctx, "M", offset, targetID)
		if kErr != nil {
			return kErr
		}
		if kind != object.KindTree {
			return st.invalidStream("M", offset, "dataref", fmt.Sprintf("mode 040000 target %s is a %s, expected tree", targetID, kind))
		}
		if path == "" {
			if targetID == st.emptyTree.ID() {
				b.tree = newEmptyImportTreeNode()
			} else {
				tObj, tErr := st.activeView().Object(ctx, targetID)
				if tErr != nil {
					return st.wrapDepError("source", "M", offset, tErr)
				}
				b.tree = newBackedImportTreeNode(object.BindReader(tObj, st.activeView()).(object.Tree))
			}
		} else if targetID == st.emptyTree.ID() {
			// Empty tree at a non-root path removes that path instead of preserving an
			// empty directory.
			if err := b.tree.deletePath(ctx, st.activeView(), path); err != nil {
				return st.wrapDepError("tree", "M", offset, err)
			}
		} else {
			tObj, tErr := st.activeView().Object(ctx, targetID)
			if tErr != nil {
				return st.wrapDepError("source", "M", offset, tErr)
			}
			subNode := newBackedImportTreeNode(object.BindReader(tObj, st.activeView()).(object.Tree))
			if err := b.tree.setNode(ctx, st.activeView(), path, subNode); err != nil {
				return st.wrapDepError("tree", "M", offset, err)
			}
		}
	default:
		kind, kErr := st.lookupObjectKind(ctx, "M", offset, targetID)
		if kErr != nil {
			return kErr
		}
		if kind != object.KindBlob {
			return st.invalidStream("M", offset, "dataref", fmt.Sprintf("file target %s is a %s, expected blob", targetID, kind))
		}
		if err := b.tree.setLeaf(ctx, st.activeView(), path, mode, targetID); err != nil {
			return st.wrapDepError("tree", "M", offset, err)
		}
	}
	b.treeDirty = true
	return nil
}

func (st *importEngine) handleFileDelete(ctx context.Context, b *importBranchState, offset int64, rawPath string) error {
	path, err := ParseEOLPath(rawPath, false)
	if err != nil {
		return st.wrapStreamError("D", offset, err)
	}
	if err := b.tree.deletePath(ctx, st.activeView(), path); err != nil {
		return st.wrapDepError("tree", "D", offset, err)
	}
	b.treeDirty = true
	return nil
}

func (st *importEngine) handleFileCopyRename(ctx context.Context, b *importBranchState, offset int64, rest string, isRename bool) error {
	cmd := "C"
	if isRename {
		cmd = "R"
	}
	src, rem, err := ParseSpacePath(rest)
	if err != nil {
		return st.wrapStreamError(cmd, offset, err)
	}
	dst, err := ParseEOLPath(rem, true)
	if err != nil {
		return st.wrapStreamError(cmd, offset, err)
	}
	entry, found, err := b.tree.lookupEntry(ctx, st.activeView(), src)
	if err != nil {
		return st.wrapDepError("tree", cmd, offset, err)
	}
	if !found {
		return st.invalidStream(cmd, offset, "source", fmt.Sprintf("source path %q not found", src))
	}
	cloned := entry.clone()
	if isRename {
		if err := b.tree.deletePath(ctx, st.activeView(), src); err != nil {
			return st.wrapDepError("tree", cmd, offset, err)
		}
	}
	if dst == "" {
		if cloned.mode != object.ModeDir {
			return st.invalidStream(cmd, offset, "dest", "cannot copy/rename non-directory to root path")
		}
		b.tree = cloned.dir
	} else {
		if err := b.tree.installEntry(ctx, st.activeView(), dst, cloned); err != nil {
			return st.wrapDepError("tree", cmd, offset, err)
		}
	}
	b.treeDirty = true
	return nil
}

func (st *importEngine) handleNoteModify(ctx context.Context, b *importBranchState, offset int64, rest string) error {
	var isInline bool
	var noteID object.ID
	var commitSpec string

	if afterInline, ok := strings.CutPrefix(rest, "inline "); ok {
		isInline = true
		commitSpec = afterInline
	} else {
		sp := strings.IndexByte(rest, ' ')
		if sp <= 0 {
			return st.invalidStream("N", offset, "dataref", "missing space before commit-ish in N command")
		}
		dataref := rest[:sp]
		commitSpec = rest[sp+1:]
		if strings.HasPrefix(dataref, ":") {
			mNum, mErr := ParseMarkNumber(dataref)
			if mErr != nil {
				return st.wrapStreamError("N", offset, mErr)
			}
			boundID, exists := st.marks[mNum]
			if !exists {
				return st.invalidStream("N", offset, "dataref", fmt.Sprintf("unbound mark :%d", mNum))
			}
			noteID = boundID
		} else {
			parsedID, pErr := st.mapGitlinkOrHexOID(ctx, "N", offset, dataref, false)
			if pErr != nil {
				return pErr
			}
			noteID = parsedID
		}
	}

	annotatedID, err := st.resolveCommitish(ctx, "N", offset, commitSpec, false)
	if err != nil {
		return err
	}

	if isInline {
		payload, dErr := st.readInlineDataWithOptionalCatBlob(ctx, "N", offset)
		if dErr != nil {
			return dErr
		}
		blobObj, bErr := object.NewBlob(ctx, st.format, object.NewBytesContent(payload))
		if bErr != nil {
			return st.wrapDepError("builder", "N", offset, bErr)
		}
		if sErr := st.stageObject(ctx, "N", offset, blobObj); sErr != nil {
			return sErr
		}
		noteID = blobObj.ID()
	} else if !noteID.IsNull() {
		kind, kErr := st.lookupObjectKind(ctx, "N", offset, noteID)
		if kErr != nil {
			return kErr
		}
		if kind != object.KindBlob {
			return st.invalidStream("N", offset, "dataref", fmt.Sprintf("note dataref %s is a %s, expected blob", noteID, kind))
		}
	}

	curTree, err := st.materializeTree(ctx, "N", offset, b.tree)
	if err != nil {
		return err
	}
	var nt *notes.Tree
	if curTree.ID() == st.emptyTree.ID() {
		nt, err = notes.New(st.format)
	} else {
		nt, err = notes.Open(ctx, st.format, object.BindReader(curTree, st.activeView()).(object.Tree))
	}
	if err != nil {
		return st.wrapDepError("notes", "N", offset, err)
	}

	if noteID.IsNull() {
		if err := nt.Set(ctx, annotatedID, nil, nil); err != nil {
			return st.wrapDepError("notes", "N", offset, err)
		}
	} else {
		noteObj, oErr := st.activeView().Object(ctx, noteID)
		if oErr != nil {
			return st.wrapDepError("source", "N", offset, oErr)
		}
		if err := nt.Set(ctx, annotatedID, noteObj.(object.Blob), nil); err != nil {
			return st.wrapDepError("notes", "N", offset, err)
		}
	}

	built, err := nt.Build(ctx)
	if err != nil {
		return st.wrapDepError("notes", "N", offset, err)
	}
	for _, newObj := range built.NewObjects {
		if sErr := st.stageObject(ctx, "N", offset, newObj); sErr != nil {
			return sErr
		}
	}
	if built.Empty || built.Root == nil {
		b.tree = newEmptyImportTreeNode()
	} else {
		if sErr := st.stageObject(ctx, "N", offset, built.Root); sErr != nil {
			return sErr
		}
		b.tree = newBackedImportTreeNode(object.BindReader(built.Root, st.activeView()).(object.Tree))
	}
	b.treeDirty = true
	return nil
}

func (st *importEngine) handleTag(ctx context.Context, offset int64, nameArg string) error {
	if nameArg == "" || strings.ContainsAny(nameArg, " \x00\n") {
		return st.invalidStream("tag", offset, "name", fmt.Sprintf("invalid tag name %q", nameArg))
	}
	fullRefRaw := "refs/tags/" + nameArg
	fullRef, err := reference.NewName(fullRefRaw)
	if err != nil {
		return st.invalidStream("tag", offset, "name", err.Error())
	}

	mark, cur, eof, err := st.readOptionalMark(ctx, "tag")
	if err != nil {
		return err
	}
	if eof {
		return st.invalidStream("tag", offset, "from", "unexpected EOF in tag command")
	}
	fromSpec, ok := strings.CutPrefix(cur.Text, "from ")
	if !ok {
		return st.invalidStream("tag", cur.Offset, "from", fmt.Sprintf("expected 'from <target>', got %q", cur.Text))
	}
	targetID, targetKind, err := st.resolveObjectish(ctx, "tag", cur.Offset, fromSpec, false)
	if err != nil {
		return err
	}
	targetObj, err := st.activeView().Object(ctx, targetID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return st.invalidStream("tag", cur.Offset, "from", fmt.Sprintf("missing tag target %s", targetID))
		}
		return st.wrapDepError("source", "tag", cur.Offset, err)
	}
	if targetObj.Kind() != targetKind {
		targetKind = targetObj.Kind()
	}

	cur, eof, err = st.sr.ReadLine(ctx, "tag")
	if err != nil || eof {
		return st.invalidStream("tag", offset, "data", "unexpected EOF after tag from")
	}
	origOID, cur, eof, err := st.readOptionalOriginalOID(ctx, "tag", cur, eof)
	if err != nil {
		return err
	}
	if eof {
		return st.invalidStream("tag", offset, "data", "unexpected EOF before tag data")
	}

	var tagger *object.Identity
	if taggerAfter, hasTagger := strings.CutPrefix(cur.Text, "tagger "); hasTagger {
		id, pErr := ParseIdentity(taggerAfter, st.dateMode, st.opts.Clock, st.opts.DateParser)
		if pErr != nil {
			return st.wrapStreamError("tag", cur.Offset, pErr)
		}
		tagger = &id
		cur, eof, err = st.sr.ReadLine(ctx, "tag")
		if err != nil || eof {
			return st.invalidStream("tag", offset, "data", "unexpected EOF after tagger")
		}
	}

	msgBytes, err := st.sr.ReadDataFromHeader(ctx, cur)
	if err != nil {
		return st.wrapStreamError("tag", cur.Offset, err)
	}

	tagObj, err := st.buildAndSignTag(ctx, offset, nameArg, targetObj, tagger, msgBytes)
	if err != nil {
		return err
	}
	if err := st.stageObject(ctx, "tag", offset, tagObj); err != nil {
		return err
	}
	if origOID != "" {
		st.originalOIDs[tagObj.ID()] = origOID
	}
	if err := st.bindMark("tag", offset, mark, tagObj.ID()); err != nil {
		return err
	}

	_, _, obsExp, err := st.observeReference(ctx, fullRef)
	if err != nil {
		return st.wrapDepError("reference", "tag", offset, err)
	}
	// Replace any earlier pending tag with the same name.
	replaced := false
	for i := range st.pendingTags {
		if st.pendingTags[i].name == nameArg {
			st.pendingTags[i].oid = tagObj.ID()
			replaced = true
			break
		}
	}
	if !replaced {
		st.pendingTags = append(st.pendingTags, pendingTagState{
			name:     nameArg,
			fullName: fullRef,
			oid:      tagObj.ID(),
			observed: obsExp,
		})
	}
	return nil
}

func (st *importEngine) buildAndSignTag(
	ctx context.Context,
	offset int64,
	name string,
	target object.Object,
	tagger *object.Identity,
	msgBytes []byte,
) (object.Tag, error) {
	var taggerOpt opt.Val[object.Identity]
	if tagger != nil {
		taggerOpt = opt.Of(*tagger)
	}
	spec := object.TagSpec{
		Target:  target,
		Name:    name,
		Tagger:  taggerOpt,
		Message: object.NewBytesContent(msgBytes),
	}
	initialTag, err := object.NewTag(ctx, st.format, spec)
	if err != nil {
		return nil, st.wrapDepError("builder", "tag", offset, err)
	}

	splitRes, sErr := signature.SplitObject(ctx, initialTag, st.opts.SignatureFormats...)
	if sErr != nil || !splitRes.Signed {
		return initialTag, nil
	}

	switch st.signedTags {
	case SignVerbatim:
		return initialTag, nil
	case SignWarnVerbatim:
		st.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("importing a tag signature verbatim for tag %q", name)})
		return initialTag, nil
	case SignAbort:
		return nil, st.invalidStream("tag", offset, "signature", "signed tag refused under signed-tags=abort")
	case SignWarnStrip, SignStrip:
		if st.signedTags == SignWarnStrip {
			st.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("stripping a tag signature for tag %q", name)})
		}
		strippedMsg := stripTagSignatureFromMessage(msgBytes, splitRes.Signature)
		spec.Message = object.NewBytesContent(strippedMsg)
		strippedTag, bErr := object.NewTag(ctx, st.format, spec)
		if bErr != nil {
			return nil, st.wrapDepError("builder", "tag", offset, bErr)
		}
		return strippedTag, nil
	default:
		// Conditional verification modes (`strip-if-invalid`, `sign-if-invalid`, `abort-if-invalid`).
		valid := false
		if st.opts.Verifier != nil {
			verdict, vErr := signature.VerifySplit(ctx, splitRes, st.opts.Verifier)
			if vErr == nil && verdict.Signed && verdict.Valid {
				valid = true
			}
		}
		if valid {
			return initialTag, nil
		}
		if st.signedTags == SignAbortIfInvalid {
			return nil, st.invalidStream("tag", offset, "signature", "aborting due to invalid tag signature")
		}
		strippedMsg := stripTagSignatureFromMessage(msgBytes, splitRes.Signature)
		spec.Message = object.NewBytesContent(strippedMsg)
		unsignedTag, bErr := object.NewTag(ctx, st.format, spec)
		if bErr != nil {
			return nil, st.wrapDepError("builder", "tag", offset, bErr)
		}
		if st.signedTags == SignStripIfInvalid {
			st.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("stripping invalid tag signature for tag %q", name)})
			return unsignedTag, nil
		}
		st.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("replacing invalid tag signature for tag %q", name)})
		signer, rErr := st.resolveSigner(ctx, offset, st.signedTagsKeyID)
		if rErr != nil {
			return nil, rErr
		}
		unsignedBytes, _, pErr := signature.PrepareUnsignedTagForSigning(ctx, unsignedTag, st.opts.SignatureFormats...)
		if pErr != nil {
			return nil, st.wrapDepError("signature", "tag", offset, pErr)
		}
		armorStr, iErr := signature.InvokeSigner(ctx, signer, unsignedBytes, st.opts.SignatureFormats...)
		if iErr != nil {
			return nil, st.wrapDepError("signature", "tag", offset, iErr)
		}
		var newMsg bytes.Buffer
		newMsg.Write(strippedMsg)
		newMsg.WriteString(armorStr)
		spec.Message = object.NewBytesContent(newMsg.Bytes())
		resignedTag, tErr := object.NewTag(ctx, st.format, spec)
		if tErr != nil {
			return nil, st.wrapDepError("builder", "tag", offset, tErr)
		}
		return resignedTag, nil
	}
}

func stripTagSignatureFromMessage(msgBytes, sigBytes []byte) []byte {
	if len(sigBytes) > 0 && bytes.HasSuffix(msgBytes, sigBytes) {
		return bytes.Clone(msgBytes[:len(msgBytes)-len(sigBytes)])
	}
	return bytes.Clone(msgBytes)
}

func (st *importEngine) handleReset(ctx context.Context, offset int64, refArg string) error {
	b, err := st.getOrInitBranch(ctx, refArg, offset)
	if err != nil {
		return err
	}
	cur, isBlank, eof, err := st.sr.ReadLineOrBlank(ctx, "reset")
	if err != nil {
		return st.wrapStreamError("reset", st.sr.Offset(), err)
	}
	if eof || isBlank || !strings.HasPrefix(cur.Text, "from ") {
		if !eof && !isBlank {
			st.sr.UnreadLine(cur)
		}
		// Absent `from` clears ONLY the in-stream branch state without changing the
		// stored reference.
		b.oid = object.ID{}
		b.hasOID = false
		b.deleteRef = false
		b.modified = false
		b.tree = newEmptyImportTreeNode()
		b.treeDirty = false
		return nil
	}

	fromSpec := cur.Text[len("from "):]
	if fromSpec == b.name {
		return st.invalidStream("reset", cur.Offset, "from", fmt.Sprintf("cannot initialize branch %q from itself", b.name))
	}
	targetID, _, err := st.resolveObjectish(ctx, "reset", cur.Offset, fromSpec, true)
	if err != nil {
		return err
	}
	if targetID.IsNull() {
		b.oid = object.ID{}
		b.hasOID = false
		b.deleteRef = true
		b.modified = true
		b.tree = newEmptyImportTreeNode()
		b.treeDirty = false
	} else {
		b.oid = targetID
		b.hasOID = true
		b.deleteRef = false
		b.modified = true
		// Load tree if target peels to a commit or tree; lightweight tags of blobs keep an empty tree.
		if tObj, tErr := st.peelToTree(ctx, "reset", cur.Offset, targetID); tErr == nil {
			b.tree = newBackedImportTreeNode(tObj)
			b.treeDirty = false
		} else {
			b.tree = newEmptyImportTreeNode()
			b.treeDirty = false
		}
	}
	if tagShort, ok := strings.CutPrefix(refArg, "refs/tags/"); ok {
		st.pendingTags = slices.DeleteFunc(st.pendingTags, func(t pendingTagState) bool {
			return t.name == tagShort
		})
	}
	next, nextBlank, nextEOF, nErr := st.sr.ReadLineOrBlank(ctx, "reset")
	if nErr != nil {
		return st.wrapStreamError("reset", st.sr.Offset(), nErr)
	}
	if !nextEOF && !nextBlank {
		st.sr.UnreadLine(next)
	}
	return nil
}

func (st *importEngine) handleAlias(ctx context.Context, offset int64) error {
	markLine, eof, err := st.sr.ReadLine(ctx, "alias")
	if err != nil || eof {
		return st.invalidStream("alias", offset, "mark", "expected 'mark' in alias command")
	}
	markAfter, ok := strings.CutPrefix(markLine.Text, "mark ")
	if !ok {
		return st.invalidStream("alias", markLine.Offset, "mark", fmt.Sprintf("expected 'mark :<num>', got %q", markLine.Text))
	}
	markNum, err := ParseMarkNumber(markAfter)
	if err != nil {
		return st.wrapStreamError("alias", markLine.Offset, err)
	}
	toLine, eof, err := st.sr.ReadLine(ctx, "alias")
	if err != nil || eof {
		return st.invalidStream("alias", offset, "to", "expected 'to <commitish>' in alias command")
	}
	toSpec, ok := strings.CutPrefix(toLine.Text, "to ")
	if !ok {
		return st.invalidStream("alias", toLine.Offset, "to", fmt.Sprintf("expected 'to <commitish>', got %q", toLine.Text))
	}
	targetID, _, err := st.resolveObjectish(ctx, "alias", toLine.Offset, toSpec, false)
	if err != nil {
		return err
	}
	if err := st.bindMark("alias", offset, markNum, targetID); err != nil {
		return err
	}
	if err := st.sr.SkipOptionalLF("alias"); err != nil {
		return st.wrapStreamError("alias", toLine.Offset, err)
	}
	return nil
}

func (st *importEngine) handleGetMark(offset int64, arg string) error {
	markNum, err := ParseMarkNumber(arg)
	if err != nil {
		return st.wrapStreamError("get-mark", offset, err)
	}
	id, ok := st.marks[markNum]
	if !ok {
		return &InvalidImportStreamError{
			Command:    "get-mark",
			Offset:     offset,
			Field:      "mark",
			Mark:       markNum,
			Reason:     fmt.Sprintf("unbound mark :%d", markNum),
			Completed:  st.checkpointsDone,
			ObjectIDs:  slices.Clone(st.allObjectIDs),
			MarksCount: len(st.marks),
		}
	}
	if st.opts.ReplyWriter == nil {
		return st.invalidStream("get-mark", offset, "ReplyWriter", "get-mark requires a non-nil ReplyWriter")
	}
	if _, wErr := fmt.Fprintf(st.opts.ReplyWriter, "%s\n", id.String()); wErr != nil {
		return st.wrapDepError("reply", "get-mark", offset, wErr)
	}
	return nil
}

func (st *importEngine) handleCatBlob(ctx context.Context, offset int64, arg string) error {
	if st.opts.ReplyWriter == nil {
		return st.invalidStream("cat-blob", offset, "ReplyWriter", "cat-blob requires a non-nil ReplyWriter")
	}
	var targetID object.ID
	if strings.HasPrefix(arg, ":") {
		mNum, mErr := ParseMarkNumber(arg)
		if mErr != nil {
			return st.wrapStreamError("cat-blob", offset, mErr)
		}
		id, ok := st.marks[mNum]
		if !ok {
			return st.invalidStream("cat-blob", offset, "dataref", fmt.Sprintf("unbound mark :%d", mNum))
		}
		targetID = id
	} else {
		id, pErr := st.mapGitlinkOrHexOID(ctx, "cat-blob", offset, arg, false)
		if pErr != nil {
			return pErr
		}
		targetID = id
	}

	obj, err := st.activeView().Object(ctx, targetID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			if _, wErr := fmt.Fprintf(st.opts.ReplyWriter, "%s missing\n", targetID.String()); wErr != nil {
				return st.wrapDepError("reply", "cat-blob", offset, wErr)
			}
			return nil
		}
		return st.wrapDepError("source", "cat-blob", offset, err)
	}
	if obj.Kind() != object.KindBlob {
		return st.invalidStream("cat-blob", offset, "dataref", fmt.Sprintf("object %s is a %s, expected blob", targetID, obj.Kind()))
	}
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return st.wrapDepError("source", "cat-blob", offset, err)
	}
	var hdr bytes.Buffer
	fmt.Fprintf(&hdr, "%s blob %d\n", targetID.String(), len(data))
	if _, wErr := st.opts.ReplyWriter.Write(hdr.Bytes()); wErr != nil {
		return st.wrapDepError("reply", "cat-blob", offset, wErr)
	}
	if len(data) > 0 {
		if _, wErr := st.opts.ReplyWriter.Write(data); wErr != nil {
			return st.wrapDepError("reply", "cat-blob", offset, wErr)
		}
	}
	if _, wErr := st.opts.ReplyWriter.Write([]byte("\n")); wErr != nil {
		return st.wrapDepError("reply", "cat-blob", offset, wErr)
	}
	return nil
}

func (st *importEngine) handleLS(ctx context.Context, offset int64, rest string, activeBranch *importBranchState) error {
	if st.opts.ReplyWriter == nil {
		return st.invalidStream("ls", offset, "ReplyWriter", "ls requires a non-nil ReplyWriter")
	}
	var rootNode *importTreeNode
	var rawPath string
	if strings.HasPrefix(rest, `"`) {
		if activeBranch == nil {
			return st.invalidStream("ls", offset, "path", "ls without dataref is only valid inside a commit")
		}
		rootNode = activeBranch.tree
		rawPath = rest
	} else {
		sp := strings.IndexByte(rest, ' ')
		if sp <= 0 {
			return st.invalidStream("ls", offset, "dataref", "missing space between dataref and path in ls")
		}
		dataref := rest[:sp]
		rawPath = rest[sp+1:]
		var treeID object.ID
		if strings.HasPrefix(dataref, ":") {
			mNum, mErr := ParseMarkNumber(dataref)
			if mErr != nil {
				return st.wrapStreamError("ls", offset, mErr)
			}
			id, ok := st.marks[mNum]
			if !ok {
				return st.invalidStream("ls", offset, "dataref", fmt.Sprintf("unbound mark :%d", mNum))
			}
			treeID = id
		} else {
			id, pErr := st.mapGitlinkOrHexOID(ctx, "ls", offset, dataref, false)
			if pErr != nil {
				return pErr
			}
			treeID = id
		}
		tObj, tErr := st.peelToTree(ctx, "ls", offset, treeID)
		if tErr != nil {
			return tErr
		}
		rootNode = newBackedImportTreeNode(tObj)
	}

	path, pErr := ParseEOLPath(rawPath, true)
	if pErr != nil {
		return st.wrapStreamError("ls", offset, pErr)
	}

	quoted := FormatLSPath(path)
	if path == "" {
		tObj, mErr := st.materializeTree(ctx, "ls", offset, rootNode)
		if mErr != nil {
			return mErr
		}
		if _, wErr := fmt.Fprintf(st.opts.ReplyWriter, "%06o tree %s\t%s\n", uint32(object.ModeDir), tObj.ID().String(), quoted); wErr != nil {
			return st.wrapDepError("reply", "ls", offset, wErr)
		}
		return nil
	}

	entry, found, err := rootNode.lookupEntry(ctx, st.activeView(), path)
	if err != nil {
		return st.wrapDepError("tree", "ls", offset, err)
	}
	if !found {
		if _, wErr := fmt.Fprintf(st.opts.ReplyWriter, "missing %s\n", quoted); wErr != nil {
			return st.wrapDepError("reply", "ls", offset, wErr)
		}
		return nil
	}

	var mode uint32
	var kindStr string
	var oid object.ID
	if entry.mode == object.ModeDir {
		tObj, mErr := st.materializeTree(ctx, "ls", offset, entry.dir)
		if mErr != nil {
			return mErr
		}
		mode = uint32(object.ModeDir)
		kindStr = "tree"
		oid = tObj.ID()
	} else {
		mode = uint32(entry.mode)
		oid = entry.leafID
		if entry.mode == object.ModeGitlink {
			kindStr = "commit"
		} else {
			kindStr = "blob"
		}
	}
	if _, wErr := fmt.Fprintf(st.opts.ReplyWriter, "%06o %s %s\t%s\n", mode, kindStr, oid.String(), quoted); wErr != nil {
		return st.wrapDepError("reply", "ls", offset, wErr)
	}
	return nil
}

func (st *importEngine) handleCheckpoint(ctx context.Context, offset int64) error {
	st.streamCheckpoints++
	if err := st.sr.SkipOptionalLF("checkpoint"); err != nil {
		return st.wrapStreamError("checkpoint", offset, err)
	}
	if st.opts.UnpromotedDelivery {
		st.emitEvent(Event{Kind: EventCheckpoint, Message: "checkpoint"})
		return nil
	}
	if err := st.publishInterval(ctx, true, offset); err != nil {
		return err
	}
	st.checkpointsDone++
	st.emitEvent(Event{Kind: EventCheckpoint, Message: "checkpoint"})
	return st.openInterval()
}

func (st *importEngine) materializeTree(ctx context.Context, cmd string, offset int64, node *importTreeNode) (object.Tree, error) {
	if node == nil {
		return st.emptyTree, nil
	}
	tObj, newTrees, err := node.build(ctx, st.format, st.activeView(), st.emptyTree)
	if err != nil {
		return nil, st.wrapDepError("builder", cmd, offset, err)
	}
	for _, nt := range newTrees {
		if sErr := st.stageObject(ctx, cmd, offset, nt); sErr != nil {
			return nil, sErr
		}
	}
	return tObj, nil
}

func (st *importEngine) collectPendingUpdates(ctx context.Context, offset int64) ([]PendingRefChange, error) {
	byName := make(map[reference.Name]PendingRefChange)
	var order []reference.Name

	for _, rawName := range st.branchOrder {
		b := st.branches[rawName]
		if !b.modified {
			continue
		}
		refName, _ := reference.NewName(b.name)
		var ns reference.NewState
		if b.deleteRef {
			ns = reference.Delete()
		} else {
			ns = reference.SetDirect(b.oid)
		}
		byName[refName] = PendingRefChange{
			Name:     refName,
			Expected: b.observed,
			NewState: ns,
		}
		order = append(order, refName)
	}

	for _, pt := range st.pendingTags {
		if _, exists := byName[pt.fullName]; !exists {
			order = append(order, pt.fullName)
		}
		byName[pt.fullName] = PendingRefChange{
			Name:     pt.fullName,
			Expected: pt.observed,
			NewState: reference.SetDirect(pt.oid),
			IsTag:    true,
		}
	}

	out := make([]PendingRefChange, 0, len(order))
	for _, n := range order {
		ch := byName[n]
		if err := st.validatePendingRefChange(ctx, offset, ch); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, nil
}

func (st *importEngine) validatePendingRefChange(ctx context.Context, offset int64, ch PendingRefChange) error {
	if st.opts.RefValidator != nil {
		if err := st.opts.RefValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: ch.Name,
			TargetName:   ch.Name,
			Old:          ch.Expected,
			New:          ch.NewState,
		}); err != nil {
			return st.wrapDepError("reference", "update", offset, err)
		}
	}
	// Checked-out branch protection when Worktrees is supplied explicitly.
	if st.opts.Worktrees != nil && !st.opts.AllowCheckedOut && !reference.AllowCheckedOutRef(ctx, ch.Name) {
		slot := st.resolveRefSlotIdentity(ch.Name)
		if slot.FullName == "" || !reference.AllowCheckedOutRef(ctx, reference.RawName(slot.FullName)) {
			checkedOutID, checkedOutPath, found, cErr := isCheckedOutInSource(ctx, st.opts.Worktrees, slot)
			if cErr != nil {
				return st.wrapDepError("reference", "update", offset, cErr)
			}
			if found {
				return &CheckedOutBranchError{
					Update:       reference.Update{Name: ch.Name, Old: ch.Expected, New: ch.NewState},
					WorktreeID:   checkedOutID,
					WorktreePath: checkedOutPath,
					Reason:       "branch is checked out in worktree",
				}
			}
		}
	}
	if ch.NewState.Kind() == reference.UpdateDelete {
		return nil
	}
	newID := ch.NewState.Value().TargetID()
	// Branch target typing (`refs/heads/*` must point to a commit) and fast-forward check.
	if strings.HasPrefix(ch.Name.String(), "refs/heads/") {
		kind, err := st.lookupObjectKind(ctx, "update", offset, newID)
		if err != nil {
			return err
		}
		if kind != object.KindCommit {
			return st.invalidStream("update", offset, ch.Name.String(), fmt.Sprintf("branch %s target %s is a %s, expected commit", ch.Name, newID, kind))
		}
		if !st.force && ch.Expected.Kind() == reference.ExpectDirect && !ch.Expected.ID().IsAbsent() && ch.Expected.ID() != newID {
			oldObj, oErr := st.activeView().Object(ctx, ch.Expected.ID())
			if oErr != nil {
				return st.wrapDepError("source", "update", offset, oErr)
			}
			newObj, nErr := st.activeView().Object(ctx, newID)
			if nErr != nil {
				return st.wrapDepError("source", "update", offset, nErr)
			}
			oldCommit, ok1 := oldObj.(object.Commit)
			newCommit, ok2 := newObj.(object.Commit)
			if !ok1 || !ok2 {
				return st.invalidStream("update", offset, ch.Name.String(), "branch fast-forward check requires commit endpoints")
			}
			ancRes, aErr := revision.IsAncestor(ctx, object.BindReader(oldCommit, st.activeView()).(object.Commit), object.BindReader(newCommit, st.activeView()).(object.Commit))
			if aErr != nil {
				return st.wrapDepError("walk", "update", offset, aErr)
			}
			if !ancRes.IsAncestor {
				return st.invalidStream("update", offset, ch.Name.String(), fmt.Sprintf("non-fast-forward update of %s (%s -> %s) without force", ch.Name, ch.Expected.ID(), newID))
			}
		}
	}
	return nil
}

func (st *importEngine) resolveRefSlotIdentity(target reference.Name) reference.SlotIdentity {
	raw := target.String()
	if st.opts.Updater != nil {
		if sc, ok := st.opts.Updater.(reference.Scanner); ok {
			if slot := reference.ResolveSlotIdentity(sc, raw); slot.FullName != "" {
				return slot
			}
		} else if sr, ok := reference.UnwrapAs[reference.SlotIdentityResolver](st.opts.Updater); ok {
			if slot := sr.ResolveSlotIdentity(raw); slot.FullName != "" {
				return slot
			}
		} else if sc, ok := reference.UnwrapAs[reference.Scanner](st.opts.Updater); ok {
			if slot := reference.ResolveSlotIdentity(sc, raw); slot.FullName != "" {
				return slot
			}
		}
	}
	if st.opts.Refs != nil {
		if sc, ok := st.opts.Refs.(reference.Scanner); ok {
			if slot := reference.ResolveSlotIdentity(sc, raw); slot.FullName != "" {
				return slot
			}
		} else if sr, ok := reference.UnwrapAs[reference.SlotIdentityResolver](st.opts.Refs); ok {
			if slot := sr.ResolveSlotIdentity(raw); slot.FullName != "" {
				return slot
			}
		} else if sc, ok := reference.UnwrapAs[reference.Scanner](st.opts.Refs); ok {
			if slot := reference.ResolveSlotIdentity(sc, raw); slot.FullName != "" {
				return slot
			}
		}
	}
	return reference.SlotIdentity{FullName: raw}
}

func isCheckedOutInSource(ctx context.Context, src reference.CheckedOutWorktreeSource, slot reference.SlotIdentity) (string, string, bool, error) {
	targets, err := reference.CollectCheckedOutTargets(ctx, src)
	if err != nil {
		return "", "", false, err
	}
	for _, t := range targets {
		if slot.Store.IsSet() && t.Slot.Store.IsSet() {
			if t.Slot == slot {
				return t.WorktreeID, t.WorktreePath, true, nil
			}
			continue
		}
		if t.Slot.FullName == slot.FullName {
			return t.WorktreeID, t.WorktreePath, true, nil
		}
	}
	return "", "", false, nil
}

func (st *importEngine) verifyStagedObjectLinksAndIdentity(ctx context.Context, offset int64) error {
	view := st.activeView()
	for _, obj := range st.intervalStaged {
		// Equal-ID byte collision check against base store when held, streaming without
		// holding duplicate whole-object buffers when not held.
		if st.opts.Objects != nil {
			held, hErr := st.baseStore.Has(ctx, obj.ID())
			if hErr != nil {
				return st.wrapDepError("source", "promote", offset, hErr)
			}
			if held {
				existingObj, oErr := st.opts.Objects.Object(ctx, obj.ID())
				if oErr != nil {
					return st.wrapDepError("source", "promote", offset, oErr)
				}
				if cErr := object.CompareObjects(ctx, st.format, obj, existingObj, true); cErr != nil {
					var colErr *object.IDCollisionError
					if errors.As(cErr, &colErr) {
						return &object.CorruptError{ID: obj.ID(), Detail: "equal-ID byte mismatch with held object"}
					}
					if errors.Is(cErr, object.ErrCorrupt) {
						return cErr
					}
					return st.wrapDepError("source", "promote", offset, cErr)
				}
			} else if _, szErr := obj.Size(ctx); szErr != nil {
				return st.wrapDepError("verify", "promote", offset, szErr)
			}
		} else if _, szErr := obj.Size(ctx); szErr != nil {
			return st.wrapDepError("verify", "promote", offset, szErr)
		}
		// Verify direct object links (tree entries, commit tree/parents, tag target).
		switch obj.Kind() {
		case object.KindTree:
			entries, eErr := object.BindReader(obj, view).(object.Tree).Entries(ctx)
			if eErr != nil {
				return st.wrapDepError("verify", "promote", offset, eErr)
			}
			for _, e := range entries {
				if e.Mode() == object.ModeGitlink {
					continue
				}
				k, kErr := st.lookupObjectKind(ctx, "promote", offset, e.TargetID())
				if kErr != nil {
					return kErr
				}
				if e.Mode() == object.ModeDir && k != object.KindTree {
					return st.invalidStream("promote", offset, e.Name(), "directory entry does not point to tree")
				}
				if e.Mode() != object.ModeDir && k != object.KindBlob {
					return st.invalidStream("promote", offset, e.Name(), "file entry does not point to blob")
				}
			}
		case object.KindCommit:
			cm := object.BindReader(obj, view).(object.Commit)
			t, tErr := cm.Tree(ctx)
			if tErr != nil {
				return st.wrapDepError("verify", "promote", offset, tErr)
			}
			tk, tkErr := st.lookupObjectKind(ctx, "promote", offset, t.ID())
			if tkErr != nil || tk != object.KindTree {
				return st.invalidStream("promote", offset, "tree", "commit tree missing or wrong kind")
			}
			parents, pErr := cm.Parents(ctx)
			if pErr != nil {
				return st.wrapDepError("verify", "promote", offset, pErr)
			}
			for _, p := range parents {
				pk, pkErr := st.lookupObjectKind(ctx, "promote", offset, p.ID())
				if pkErr != nil || pk != object.KindCommit {
					return st.invalidStream("promote", offset, "parent", "commit parent missing or wrong kind")
				}
			}
		case object.KindTag:
			tg := object.BindReader(obj, view).(object.Tag)
			tgt, tErr := tg.Target(ctx)
			if tErr != nil {
				return st.wrapDepError("verify", "promote", offset, tErr)
			}
			tk, tkErr := st.lookupObjectKind(ctx, "promote", offset, tgt.ID())
			if tkErr != nil || tk != tgt.Kind() {
				return st.invalidStream("promote", offset, "target", "tag target missing or wrong kind")
			}
		}
	}
	return nil
}

func (st *importEngine) publishInterval(ctx context.Context, isCheckpoint bool, offset int64) error {
	pending, err := st.collectPendingUpdates(ctx, offset)
	if err != nil {
		return err
	}
	if err := st.verifyStagedObjectLinksAndIdentity(ctx, offset); err != nil {
		return err
	}
	if len(st.intervalStaged) > 0 {
		if err := promoteObjects(ctx, st.format, st.intervalStaged, st.opts.Persister, st.opts.PackPublisher, st.opts.PackTemp, st.opts.UnpackLimit, st.tuning.MaxPackSize); err != nil {
			return st.wrapDepError("promote", "publish", offset, err)
		}
	}
	// Objects are now durable; discard active staging overlay before applying reference batch so a batch failure still reports promoted objects.
	st.discardActiveInterval()

	if len(pending) > 0 {
		if st.opts.Updater != nil {
			updates := make([]reference.Update, 0, len(pending))
			for _, ch := range pending {
				updates = append(updates, reference.Update{
					Name: ch.Name,
					Old:  ch.Expected,
					New:  ch.NewState,
				})
			}
			batchCtx := ctx
			if st.opts.AllowCheckedOut {
				batchCtx = reference.WithAllowCheckedOut(batchCtx)
			}
			if _, uErr := st.opts.Updater.Update(batchCtx, reference.Batch{Updates: updates}); uErr != nil {
				return st.wrapDepError("reference-batch", "publish", offset, uErr)
			}
		}
		for _, ch := range pending {
			var oldID object.ID
			if ch.Expected.Kind() == reference.ExpectDirect {
				oldID = ch.Expected.ID()
			}
			if ch.NewState.Kind() == reference.UpdateDelete {
				if st.checkpointRefs != nil {
					delete(st.checkpointRefs.updated, ch.Name)
					st.checkpointRefs.deleted[ch.Name] = true
				}
				st.refOutcomes = append(st.refOutcomes, ReferenceImportOutcome{
					Name:    ch.Name,
					OldID:   oldID,
					Deleted: true,
					Applied: true,
				})
			} else {
				newID := ch.NewState.Value().TargetID()
				if st.checkpointRefs != nil {
					delete(st.checkpointRefs.deleted, ch.Name)
					st.checkpointRefs.updated[ch.Name] = ch.NewState.Value()
				}
				st.refOutcomes = append(st.refOutcomes, ReferenceImportOutcome{
					Name:    ch.Name,
					OldID:   oldID,
					NewID:   newID,
					Applied: true,
				})
			}
			if b, ok := st.branches[ch.Name.String()]; ok {
				b.modified = false
				if ch.NewState.Kind() == reference.UpdateDelete {
					b.observed = reference.ExpectNoRef()
				} else {
					b.observed = reference.ExpectID(ch.NewState.Value().TargetID())
				}
			}
		}
		st.pendingTags = nil
	}

	if st.exportMarksPath != "" && st.opts.MarksAuthority != nil {
		marksBytes := FormatMarks(st.marks)
		if err := st.opts.MarksAuthority.WriteMarks(ctx, st.exportMarksPath, st.relativeMarks, marksBytes); err != nil {
			return st.wrapDepError("marks", "publish", offset, err)
		}
	}
	_ = isCheckpoint
	return nil
}

func (st *importEngine) buildUnpromoted(ctx context.Context) (*UnpromotedImport, error) {
	pending, err := st.collectPendingUpdates(ctx, st.sr.Offset())
	if err != nil {
		return nil, err
	}
	if err := st.verifyStagedObjectLinksAndIdentity(ctx, st.sr.Offset()); err != nil {
		return nil, err
	}
	u := &UnpromotedImport{
		format:      st.format,
		overlay:     st.overlay,
		staged:      slices.Clone(st.intervalStaged),
		marks:       maps.Clone(st.marks),
		pendingRefs: pending,
		maxPackSize: st.tuning.MaxPackSize,
		packTemp:    st.opts.PackTemp,
	}
	// Ownership of st.overlay is transferred to u.
	st.overlay = nil
	st.stageStore = nil
	st.intervalStaged = nil
	return u, nil
}

type stagedSliceReader struct {
	format object.Format
	byID   map[object.ID]object.Object
}

func (r stagedSliceReader) Format() object.Format { return r.format }

func (r stagedSliceReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	obj, ok := r.byID[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

type packTempOffsetSink struct {
	ra   pack.RandomAccessStorage
	base int64
	cur  int64
	end  int64
}

func (s *packTempOffsetSink) Write(p []byte) (int, error) {
	n, err := s.ra.WriteAt(p, s.base+s.cur)
	s.cur += int64(n)
	if s.base+s.cur > s.end {
		s.end = s.base + s.cur
	}
	return n, err
}

func (s *packTempOffsetSink) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("fastimport: negative WriteAt offset")
	}
	n, err := s.ra.WriteAt(p, s.base+off)
	if s.base+off+int64(n) > s.end {
		s.end = s.base + off + int64(n)
	}
	return n, err
}

func (s *packTempOffsetSink) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("fastimport: negative ReadAt offset")
	}
	return s.ra.ReadAt(p, s.base+off)
}

func (s *packTempOffsetSink) Close() error { return nil }

func writtenEntriesToIndex(entries []pack.WrittenEntry) []pack.IndexEntry {
	idxEntries := make([]pack.IndexEntry, len(entries))
	for i, we := range entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       we.ID,
			Offset:   we.Offset,
			CRC32:    we.CRC32,
			HasCRC32: true,
		}
	}
	return idxEntries
}

func promoteObjects(
	ctx context.Context,
	format object.Format,
	objs []object.Object,
	persister object.Persister,
	explicitPub pack.IndexedPackPublisher,
	packTemp pack.RandomAccessStorage,
	unpackLimit int,
	maxPackSize int64,
) error {
	if len(objs) == 0 {
		return nil
	}
	var streamPub pack.PackStreamPublisher
	if explicitPub != nil {
		if sp, ok := object.UnwrapAs[pack.PackStreamPublisher](explicitPub); ok {
			streamPub = sp
		}
	} else if persister != nil {
		if sp, ok := object.UnwrapAs[pack.PackStreamPublisher](persister); ok {
			streamPub = sp
		}
	}
	pub := explicitPub
	if pub == nil && persister != nil {
		if unwrapped, ok := object.UnwrapAs[pack.IndexedPackPublisher](persister); ok {
			pub = unwrapped
		}
	}
	if (streamPub != nil || pub != nil) && len(objs) > unpackLimit {
		byID := make(map[object.ID]object.Object, len(objs))
		ids := make([]object.ID, len(objs))
		for i, o := range objs {
			id := o.ID()
			byID[id] = o
			ids[i] = id
		}
		src := stagedSliceReader{format: format, byID: byID}
		wOpts := pack.DefaultWriteOptions()
		pubOpts := pack.DefaultPublishOptions()

		if maxPackSize > 0 {
			wOpts.MaxPackSize = maxPackSize
			if packTemp != nil {
				if tErr := packTemp.Truncate(0); tErr != nil {
					return tErr
				}
				defer func() { _ = packTemp.Truncate(0) }()
				var sinks []*packTempOffsetSink
				splitRes, sErr := pack.WriteSplitTo(ctx, func(_ int) (io.WriteCloser, error) {
					var base int64
					if len(sinks) > 0 {
						base = sinks[len(sinks)-1].end
					}
					s := &packTempOffsetSink{ra: packTemp, base: base, end: base}
					sinks = append(sinks, s)
					return s, nil
				}, src, ids, wOpts)
				if sErr != nil {
					return sErr
				}
				for i, sr := range splitRes {
					if sr.ByteCount > uint64(math.MaxInt64) {
						return &object.StorageFailureError{Cause: errors.New("split pack size overflows int64")}
					}
					idxEntries := writtenEntriesToIndex(sr.Entries)
					secR := io.NewSectionReader(packTemp, sinks[i].base, int64(sr.ByteCount))
					var pubErr error
					if streamPub != nil {
						_, pubErr = streamPub.PublishPackStream(ctx, secR, idxEntries, sr.PackChecksum, pubOpts)
					} else {
						rawPack, rErr := io.ReadAll(secR)
						if rErr != nil {
							return rErr
						}
						_, pubErr = pub.PublishPack(ctx, rawPack, idxEntries, sr.PackChecksum, pubOpts)
					}
					if pubErr != nil {
						if i == 0 && persister != nil && errors.Is(pubErr, object.ErrCapabilityUnavailable) {
							return persister.Persist(ctx, objs...)
						}
						return pubErr
					}
				}
				return nil
			}
			var bufs []*bytes.Buffer
			splitRes, sErr := pack.WriteSplitTo(ctx, func(_ int) (io.WriteCloser, error) {
				b := &bytes.Buffer{}
				bufs = append(bufs, b)
				return nopWriteCloser{Writer: b}, nil
			}, src, ids, wOpts)
			if sErr != nil {
				return sErr
			}
			for i, sr := range splitRes {
				idxEntries := writtenEntriesToIndex(sr.Entries)
				var pubErr error
				if streamPub != nil {
					_, pubErr = streamPub.PublishPackStream(ctx, bytes.NewReader(bufs[i].Bytes()), idxEntries, sr.PackChecksum, pubOpts)
				} else {
					_, pubErr = pub.PublishPack(ctx, bufs[i].Bytes(), idxEntries, sr.PackChecksum, pubOpts)
				}
				if pubErr != nil {
					if i == 0 && persister != nil && errors.Is(pubErr, object.ErrCapabilityUnavailable) {
						return persister.Persist(ctx, objs...)
					}
					return pubErr
				}
			}
			return nil
		}
		if packTemp != nil && streamPub != nil {
			if tErr := packTemp.Truncate(0); tErr != nil {
				return tErr
			}
			defer func() { _ = packTemp.Truncate(0) }()
			ws, wErr := pack.OpenWriter(ctx, src, ids, wOpts)
			if wErr != nil {
				return wErr
			}
			var off int64
			var buf [32 * 1024]byte
			var copyErr error
			for {
				n, rErr := ws.Read(buf[:])
				if n > 0 {
					if _, we := packTemp.WriteAt(buf[:n], off); we != nil {
						copyErr = we
						break
					}
					off += int64(n)
				}
				if rErr == io.EOF {
					break
				}
				if rErr != nil {
					copyErr = rErr
					break
				}
			}
			closeErr := ws.Close()
			if err := cmp.Or(copyErr, closeErr); err != nil {
				return err
			}
			idxEntries := writtenEntriesToIndex(ws.WrittenEntries())
			_, pErr := streamPub.PublishPackStream(ctx, io.NewSectionReader(packTemp, 0, off), idxEntries, ws.PackChecksum(), pubOpts)
			if pErr == nil {
				return nil
			}
			if persister == nil || !errors.Is(pErr, object.ErrCapabilityUnavailable) {
				return pErr
			}
		} else {
			wRes, wErr := pack.Write(ctx, src, ids, wOpts)
			if wErr != nil {
				return wErr
			}
			idxEntries := writtenEntriesToIndex(wRes.Entries)
			var pErr error
			if streamPub != nil {
				_, pErr = streamPub.PublishPackStream(ctx, bytes.NewReader(wRes.PackBytes), idxEntries, wRes.PackChecksum, pubOpts)
			} else {
				_, pErr = pub.PublishPack(ctx, wRes.PackBytes, idxEntries, wRes.PackChecksum, pubOpts)
			}
			if pErr == nil {
				return nil
			}
			if persister == nil || !errors.Is(pErr, object.ErrCapabilityUnavailable) {
				return pErr
			}
		}
	}
	if persister == nil {
		return &object.CapabilityUnavailableError{Capability: "Persister", Subject: "promoteObjects"}
	}
	return persister.Persist(ctx, objs...)
}

type importStagingBase struct {
	format    object.Format
	reader    object.Reader
	persister object.Persister
}

func (b *importStagingBase) Format() object.Format { return b.format }

func (b *importStagingBase) Has(ctx context.Context, id object.ID) (bool, error) {
	if b.reader == nil {
		return false, ctx.Err()
	}
	if c, ok := object.UnwrapAs[object.Checker](b.reader); ok {
		return c.Has(ctx, id)
	}
	_, err := b.reader.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (b *importStagingBase) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if b.reader == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &object.MissingObjectError{ID: id}
	}
	return b.reader.Object(ctx, id)
}

func (b *importStagingBase) Persist(ctx context.Context, objs ...object.Object) error {
	if b.persister == nil {
		return &object.CapabilityUnavailableError{Capability: "Persister", Subject: "importStagingBase"}
	}
	return b.persister.Persist(ctx, objs...)
}

type memStagingStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newMemStagingStore(format object.Format) *memStagingStore {
	return &memStagingStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memStagingStore) Format() object.Format { return s.format }

func (s *memStagingStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *memStagingStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *memStagingStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

func (s *memStagingStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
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

func (s *memStagingStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		s.objs[o.ID()] = o
	}
	return nil
}

// importTreeEntry represents either a leaf entry (`ModeRegular`, `ModeExecutable`,
// `ModeSymlink`, `ModeGitlink`) or a directory (`ModeDir` with `dir != nil`).
type importTreeEntry struct {
	mode   object.Mode
	leafID object.ID
	dir    *importTreeNode
}

func (e importTreeEntry) clone() importTreeEntry {
	if e.mode == object.ModeDir && e.dir != nil {
		return importTreeEntry{mode: object.ModeDir, dir: e.dir.clone()}
	}
	return e
}

type importTreeNode struct {
	backed   object.Tree
	loaded   bool
	dirty    bool
	children map[string]importTreeEntry
}

func newEmptyImportTreeNode() *importTreeNode {
	return &importTreeNode{
		loaded:   true,
		children: make(map[string]importTreeEntry),
	}
}

func newBackedImportTreeNode(t object.Tree) *importTreeNode {
	return &importTreeNode{
		backed: t,
	}
}

func (n *importTreeNode) clone() *importTreeNode {
	if n == nil {
		return newEmptyImportTreeNode()
	}
	if !n.loaded {
		return &importTreeNode{backed: n.backed}
	}
	cp := make(map[string]importTreeEntry, len(n.children))
	for k, v := range n.children {
		cp[k] = v.clone()
	}
	return &importTreeNode{
		backed:   n.backed,
		loaded:   true,
		dirty:    n.dirty,
		children: cp,
	}
}

func (n *importTreeNode) ensureLoaded(ctx context.Context, r object.Reader) error {
	if n.loaded {
		return nil
	}
	n.children = make(map[string]importTreeEntry)
	if n.backed != nil {
		bound := object.BindReader(n.backed, r).(object.Tree)
		entries, err := bound.Entries(ctx)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Mode() == object.ModeDir {
				var subTree object.Tree
				if obj, ok := e.Object(); ok && obj != nil {
					subTree = object.BindReader(obj, r).(object.Tree)
				} else {
					loadedObj, lErr := r.Object(ctx, e.TargetID())
					if lErr != nil {
						return lErr
					}
					subTree = object.BindReader(loadedObj, r).(object.Tree)
				}
				n.children[e.Name()] = importTreeEntry{
					mode: object.ModeDir,
					dir:  newBackedImportTreeNode(subTree),
				}
			} else {
				n.children[e.Name()] = importTreeEntry{
					mode:   e.Mode(),
					leafID: e.TargetID(),
				}
			}
		}
	}
	n.loaded = true
	return nil
}

func (n *importTreeNode) isEmpty(ctx context.Context, r object.Reader) (bool, error) {
	if err := n.ensureLoaded(ctx, r); err != nil {
		return false, err
	}
	return len(n.children) == 0, nil
}

func (n *importTreeNode) setLeaf(ctx context.Context, r object.Reader, path string, mode object.Mode, id object.ID) error {
	return n.installEntry(ctx, r, path, importTreeEntry{mode: mode, leafID: id})
}

func (n *importTreeNode) setNode(ctx context.Context, r object.Reader, path string, sub *importTreeNode) error {
	empty, err := sub.isEmpty(ctx, r)
	if err != nil {
		return err
	}
	if empty {
		return n.deletePath(ctx, r, path)
	}
	return n.installEntry(ctx, r, path, importTreeEntry{mode: object.ModeDir, dir: sub})
}

func (n *importTreeNode) installEntry(ctx context.Context, r object.Reader, path string, entry importTreeEntry) error {
	if err := n.ensureLoaded(ctx, r); err != nil {
		return err
	}
	n.dirty = true
	slash := strings.IndexByte(path, '/')
	if slash < 0 {
		if entry.mode == object.ModeDir {
			empty, err := entry.dir.isEmpty(ctx, r)
			if err != nil {
				return err
			}
			if empty {
				delete(n.children, path)
				return nil
			}
		}
		n.children[path] = entry
		return nil
	}
	head, tail := path[:slash], path[slash+1:]
	cur, ok := n.children[head]
	var sub *importTreeNode
	if ok && cur.mode == object.ModeDir && cur.dir != nil {
		sub = cur.dir.clone()
	} else {
		sub = newEmptyImportTreeNode()
	}
	if err := sub.installEntry(ctx, r, tail, entry); err != nil {
		return err
	}
	empty, err := sub.isEmpty(ctx, r)
	if err != nil {
		return err
	}
	if empty {
		delete(n.children, head)
	} else {
		n.children[head] = importTreeEntry{mode: object.ModeDir, dir: sub}
	}
	return nil
}

func (n *importTreeNode) deletePath(ctx context.Context, r object.Reader, path string) error {
	if err := n.ensureLoaded(ctx, r); err != nil {
		return err
	}
	slash := strings.IndexByte(path, '/')
	if slash < 0 {
		if _, ok := n.children[path]; ok {
			delete(n.children, path)
			n.dirty = true
		}
		return nil
	}
	head, tail := path[:slash], path[slash+1:]
	cur, ok := n.children[head]
	if !ok || cur.mode != object.ModeDir || cur.dir == nil {
		return nil
	}
	sub := cur.dir.clone()
	if err := sub.deletePath(ctx, r, tail); err != nil {
		return err
	}
	empty, err := sub.isEmpty(ctx, r)
	if err != nil {
		return err
	}
	n.dirty = true
	if empty {
		delete(n.children, head)
	} else {
		n.children[head] = importTreeEntry{mode: object.ModeDir, dir: sub}
	}
	return nil
}

func (n *importTreeNode) lookupEntry(ctx context.Context, r object.Reader, path string) (importTreeEntry, bool, error) {
	if err := n.ensureLoaded(ctx, r); err != nil {
		return importTreeEntry{}, false, err
	}
	slash := strings.IndexByte(path, '/')
	if slash < 0 {
		e, ok := n.children[path]
		return e, ok, nil
	}
	head, tail := path[:slash], path[slash+1:]
	cur, ok := n.children[head]
	if !ok || cur.mode != object.ModeDir || cur.dir == nil {
		return importTreeEntry{}, false, nil
	}
	return cur.dir.lookupEntry(ctx, r, tail)
}

func (n *importTreeNode) build(ctx context.Context, format object.Format, r object.Reader, emptyTree object.Tree) (object.Tree, []object.Tree, error) {
	if !n.loaded && !n.dirty && n.backed != nil {
		return n.backed, nil, nil
	}
	if err := n.ensureLoaded(ctx, r); err != nil {
		return nil, nil, err
	}
	if len(n.children) == 0 {
		return emptyTree, []object.Tree{emptyTree}, nil
	}
	var newTrees []object.Tree
	entries := make([]object.Entry, 0, len(n.children))
	for name, ch := range n.children {
		switch ch.mode {
		case object.ModeDir:
			subT, subNew, err := ch.dir.build(ctx, format, r, emptyTree)
			if err != nil {
				return nil, nil, err
			}
			newTrees = append(newTrees, subNew...)
			if subT.ID() == emptyTree.ID() {
				continue
			}
			e, err := object.NewEntry(name, object.ModeDir, subT)
			if err != nil {
				return nil, nil, err
			}
			entries = append(entries, e)
		case object.ModeGitlink:
			e, err := object.NewGitlink(format, name, ch.leafID)
			if err != nil {
				return nil, nil, err
			}
			entries = append(entries, e)
		default:
			lazyObj, err := object.NewLazyObject(ch.leafID, object.KindBlob, nil, r)
			if err != nil {
				return nil, nil, err
			}
			e, err := object.NewEntry(name, ch.mode, lazyObj)
			if err != nil {
				return nil, nil, err
			}
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return emptyTree, []object.Tree{emptyTree}, nil
	}
	tObj, err := object.NewTree(ctx, format, entries)
	if err != nil {
		return nil, nil, err
	}
	newTrees = append(newTrees, tObj)
	n.backed = tObj
	n.dirty = false
	return tObj, newTrees, nil
}
