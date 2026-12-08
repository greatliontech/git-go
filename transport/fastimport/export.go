package fastimport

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
	"unicode/utf8"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// ReencodeMode selects how fast-export handles commits carrying an explicit
// non-UTF-8 `encoding` header.
type ReencodeMode uint8

const (
	// ReencodeAbort aborts export when a commit declares a non-UTF-8 encoding.
	ReencodeAbort ReencodeMode = 0
	// ReencodeYes re-encodes non-UTF-8 commit messages to UTF-8 and strips the encoding header.
	ReencodeYes ReencodeMode = 1
	// ReencodeNo preserves raw commit message bytes and the explicit encoding header.
	ReencodeNo ReencodeMode = 2
)

// Valid reports whether m is a defined [ReencodeMode] constant.
func (m ReencodeMode) Valid() bool {
	return m <= ReencodeNo
}

// String returns "abort", "yes", or "no".
func (m ReencodeMode) String() string {
	switch m {
	case ReencodeAbort:
		return "abort"
	case ReencodeYes:
		return "yes"
	case ReencodeNo:
		return "no"
	default:
		return fmt.Sprintf("ReencodeMode(%d)", m)
	}
}

// FilteredTagMode selects how fast-export handles annotated tags whose targets
// were excluded or filtered out of the exported stream.
type FilteredTagMode uint8

const (
	// FilteredTagAbort aborts export when an annotated tag targets an excluded object.
	FilteredTagAbort FilteredTagMode = 0
	// FilteredTagDrop omits annotated tags whose targets were excluded from export.
	FilteredTagDrop FilteredTagMode = 1
	// FilteredTagRewrite rewrites annotated tags whose commit targets were filtered to an ancestor.
	FilteredTagRewrite FilteredTagMode = 2
)

// Valid reports whether m is a defined [FilteredTagMode] constant.
func (m FilteredTagMode) Valid() bool {
	return m <= FilteredTagRewrite
}

// String returns "abort", "drop", or "rewrite".
func (m FilteredTagMode) String() string {
	switch m {
	case FilteredTagAbort:
		return "abort"
	case FilteredTagDrop:
		return "drop"
	case FilteredTagRewrite:
		return "rewrite"
	default:
		return fmt.Sprintf("FilteredTagMode(%d)", m)
	}
}

// ExportRefMapper maps source reference names to exported destination reference
// names (or omits unmapped references when returning `ok == false`).
type ExportRefMapper interface {
	MapExportRef(name reference.Name) (mapped reference.Name, ok bool, err error)
}

// ExportRefMapperFunc adapts a plain function to [ExportRefMapper].
type ExportRefMapperFunc func(name reference.Name) (reference.Name, bool, error)

// MapExportRef invokes f(name), failing when f is nil.
func (f ExportRefMapperFunc) MapExportRef(name reference.Name) (reference.Name, bool, error) {
	if f == nil {
		return reference.Name{}, false, &InvalidExportRequestError{Field: "RefMapper", Reason: "nil ExportRefMapperFunc"}
	}
	return f(name)
}

// ExportRefSelection names one selected reference tip (or deletion when `ID` is
// the format's null ID) to export.
type ExportRefSelection struct {
	Name reference.Name
	ID   object.ID
}

// ExportOptions configures [Export] using plain scalar fields and narrow
// object, diff-detection, encoding, and marks capabilities.
//
// Zero bounds in `Bounds` mean literal 0; use [DefaultExportOptions] for
// standard defaults (`SignedTags: SignAbort`, `SignedCommits: SignStrip`,
// `Reencode: ReencodeAbort`, `FilteredTags: FilteredTagAbort`, and
// [DefaultStreamBounds]).
type ExportOptions struct {
	Format                   object.Format
	Objects                  object.Reader
	Selected                 []ExportRefSelection
	Excluded                 []object.ID
	RefMapper                ExportRefMapper
	PathSelector             diff.Selector
	ImportedMarks            map[uint64]object.ID
	ImportMarksPath          string
	ImportMarksIfExistsPath  string
	ExportMarksPath          string
	RelativeMarks            bool
	MarksAuthority           MarksAuthority
	MarkTags                 bool
	SignedTags               SigningMode
	SignedCommits            SigningMode
	SignatureFormats         []signature.Format
	Reencode                 ReencodeMode
	EncodingConverter        revision.EncodingConverter
	FilteredTags             FilteredTagMode
	FullTree                 bool
	ShowOriginalIDs          bool
	NoData                   bool
	FakeMissingTagger        bool
	ReferenceExcludedParents bool
	UseDoneFeature           bool
	Anonymizer               Anonymizer
	Detection                diff.GitDetectionOptions
	ProgressInterval         int
	Output                   io.Writer
	CloseOutput              bool
	Bounds                   StreamBounds
	Events                   EventSink
}

// DefaultExportOptions returns [ExportOptions] with native Git's default
// fast-export policy choices (`SignedTags: SignAbort`, `SignedCommits: SignStrip`,
// `Reencode: ReencodeAbort`, `FilteredTags: FilteredTagAbort`,
// [diff.DefaultGitDetectionOptions], and [DefaultStreamBounds]).
func DefaultExportOptions() ExportOptions {
	return ExportOptions{
		SignedTags:    SignAbort,
		SignedCommits: SignStrip,
		Reencode:      ReencodeAbort,
		FilteredTags:  FilteredTagAbort,
		Detection:     diff.DefaultGitDetectionOptions(),
		Bounds:        DefaultStreamBounds(),
	}
}

// ExportResult reports the stream byte/record counts and revision marks
// produced by [Export].
type ExportResult struct {
	BytesWritten       int64
	CommandsWritten    int64
	ExportedObjects    int
	Marks              map[uint64]object.ID
	ExportedMarksBytes []byte
	MarksChanged       bool
}

// Export walks the selected history minus exclusions and writes a fast-export
// stream to `opts.Output`.
func Export(ctx context.Context, opts ExportOptions) (res ExportResult, retErr error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in Export is misuse")
	}
	if opts.CloseOutput && opts.Output != nil {
		if c, ok := opts.Output.(io.Closer); ok {
			defer func() {
				if cErr := c.Close(); cErr != nil && retErr == nil {
					retErr = cErr
				}
			}()
		}
	}

	// 1. Local preflight: format mismatch first, then invalid options, then
	// cancellation.
	if opts.SignedTags == SignUnset {
		opts.SignedTags = SignAbort
	}
	if opts.SignedCommits == SignUnset {
		opts.SignedCommits = SignStrip
	}
	format, err := resolveExportFormat(opts)
	if err != nil {
		return ExportResult{}, err
	}
	if err := validateExportOptions(format, opts); err != nil {
		return ExportResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}

	sw, err := NewStreamWriter(opts.Output, opts.Bounds)
	if err != nil {
		return ExportResult{}, err
	}

	ex := newExportEngine(format, opts, sw)
	if err := ex.loadImportedMarks(ctx); err != nil {
		return ExportResult{}, err
	}
	if err := ex.run(ctx); err != nil {
		return ExportResult{
			BytesWritten:    sw.BytesWritten(),
			CommandsWritten: sw.CommandsWritten(),
			ExportedObjects: ex.progressCounter,
		}, err
	}

	marksOut := maps.Clone(ex.revisionMarks)
	var marksBytes []byte
	if ex.marksChanged {
		marksBytes = FormatMarks(marksOut)
		if opts.ExportMarksPath != "" {
			if opts.MarksAuthority == nil {
				return ExportResult{}, &InvalidExportRequestError{
					Field:  "MarksAuthority",
					Reason: "ExportMarksPath requires a non-nil MarksAuthority",
				}
			}
			if wErr := opts.MarksAuthority.WriteMarks(ctx, opts.ExportMarksPath, opts.RelativeMarks, marksBytes); wErr != nil {
				return ExportResult{}, wErr
			}
		}
	} else {
		marksBytes = FormatMarks(marksOut)
	}

	return ExportResult{
		BytesWritten:       sw.BytesWritten(),
		CommandsWritten:    sw.CommandsWritten(),
		ExportedObjects:    ex.progressCounter,
		Marks:              marksOut,
		ExportedMarksBytes: marksBytes,
		MarksChanged:       ex.marksChanged,
	}, nil
}

func resolveExportFormat(opts ExportOptions) (object.Format, error) {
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
	for _, sel := range opts.Selected {
		if sel.ID.IsSet() {
			if err := checkFmt(sel.ID.Format()); err != nil {
				return object.FormatUnset, err
			}
		}
	}
	for _, ex := range opts.Excluded {
		if ex.IsSet() {
			if err := checkFmt(ex.Format()); err != nil {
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
	if !format.Valid() {
		return object.FormatUnset, &object.InvalidIDError{Format: opts.Format}
	}
	return format, nil
}

func validateExportOptions(_ object.Format, opts ExportOptions) error {
	if opts.Objects == nil {
		return &InvalidExportRequestError{Field: "Objects", Reason: "nil Objects reader"}
	}
	if opts.Output == nil {
		return &InvalidExportRequestError{Field: "Output", Reason: "nil Output writer"}
	}
	if !opts.SignedTags.ValidForExport() {
		return &InvalidExportRequestError{Field: "SignedTags", Value: opts.SignedTags.String(), Reason: "unsupported SignedTags export mode"}
	}
	if !opts.SignedCommits.ValidForExport() {
		return &InvalidExportRequestError{Field: "SignedCommits", Value: opts.SignedCommits.String(), Reason: "unsupported SignedCommits export mode"}
	}
	if !opts.Reencode.Valid() {
		return &InvalidExportRequestError{Field: "Reencode", Reason: "invalid ReencodeMode"}
	}
	if !opts.FilteredTags.Valid() {
		return &InvalidExportRequestError{Field: "FilteredTags", Reason: "invalid FilteredTagMode"}
	}
	if opts.ProgressInterval < 0 {
		return &InvalidExportRequestError{Field: "ProgressInterval", Reason: "negative ProgressInterval"}
	}
	if opts.ImportMarksPath != "" && opts.ImportMarksIfExistsPath != "" {
		// Reject combining import-marks with import-marks-if-exists before output.
		return &InvalidExportRequestError{
			Field:  "ImportMarksIfExistsPath",
			Reason: "cannot combine ImportMarksPath and ImportMarksIfExistsPath",
		}
	}
	if err := validateExportBounds(opts.Bounds); err != nil {
		return err
	}
	for k, id := range opts.ImportedMarks {
		if k == 0 || id.IsAbsent() {
			return &InvalidExportRequestError{Field: "ImportedMarks", Reason: "mark number must be > 0 and bound to a non-zero ID"}
		}
	}
	for _, sel := range opts.Selected {
		if sel.Name.IsZero() {
			return &InvalidExportRequestError{Field: "Selected", Reason: "empty reference name in Selected"}
		}
	}
	return nil
}

type exportEngine struct {
	format          object.Format
	opts            ExportOptions
	sw              *StreamWriter
	emptyTree       object.Tree
	lastMark        uint64
	importedIDs     map[object.ID]uint64
	objectMarks     map[object.ID]uint64
	revisionMarks   map[uint64]object.ID
	shownBlobs      map[object.ID]bool
	excludedSet     map[object.ID]bool
	marksChanged    bool
	progressCounter int
	exportedObjects int64
	anon            Anonymizer
}

func newExportEngine(format object.Format, opts ExportOptions, sw *StreamWriter) *exportEngine {
	return &exportEngine{
		format:        format,
		opts:          opts,
		sw:            sw,
		importedIDs:   make(map[object.ID]uint64),
		objectMarks:   make(map[object.ID]uint64),
		revisionMarks: make(map[uint64]object.ID),
		shownBlobs:    make(map[object.ID]bool),
		excludedSet:   make(map[object.ID]bool),
		anon:          opts.Anonymizer,
	}
}

func (ex *exportEngine) emitEvent(ev Event) {
	if ex.opts.Events != nil {
		ex.opts.Events.OnEvent(ev)
	}
}

func (ex *exportEngine) nextMarkForObject(id object.ID, isRevision bool) (uint64, error) {
	if int64(len(ex.objectMarks)+1) > ex.opts.Bounds.MaxMarks {
		return 0, &InvalidExportRequestError{
			Field:  "Bounds.MaxMarks",
			Reason: fmt.Sprintf("mark count exceeds MaxMarks (%d)", ex.opts.Bounds.MaxMarks),
		}
	}
	ex.lastMark++
	m := ex.lastMark
	ex.objectMarks[id] = m
	if isRevision {
		ex.revisionMarks[m] = id
		ex.marksChanged = true
	}
	return m, nil
}

func (ex *exportEngine) countExportedObject() error {
	if ex.exportedObjects+1 > ex.opts.Bounds.MaxObjects {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxObjects",
			Reason: fmt.Sprintf("exported object count exceeds MaxObjects (%d)", ex.opts.Bounds.MaxObjects),
		}
	}
	ex.exportedObjects++
	return nil
}

func (ex *exportEngine) maybeWriteProgress() error {
	if ex.opts.ProgressInterval <= 0 {
		return nil
	}
	ex.progressCounter++
	if ex.progressCounter%ex.opts.ProgressInterval == 0 {
		return ex.sw.WriteProgress(fmt.Sprintf("%d objects", ex.progressCounter))
	}
	return nil
}

func (ex *exportEngine) loadImportedMarks(ctx context.Context) error {
	register := func(k uint64, id object.ID) {
		if k > ex.lastMark {
			ex.lastMark = k
		}
		ex.importedIDs[id] = k
		ex.objectMarks[id] = k
		ex.revisionMarks[k] = id
	}
	for k, id := range ex.opts.ImportedMarks {
		register(k, id)
	}
	if ex.opts.ImportMarksPath != "" || ex.opts.ImportMarksIfExistsPath != "" {
		if ex.opts.MarksAuthority == nil {
			return &InvalidExportRequestError{
				Field:  "MarksAuthority",
				Reason: "ImportMarksPath requires a non-nil MarksAuthority",
			}
		}
		ignoreMissing := ex.opts.ImportMarksIfExistsPath != ""
		path := ex.opts.ImportMarksPath
		if ignoreMissing {
			path = ex.opts.ImportMarksIfExistsPath
		}
		data, exists, err := ex.opts.MarksAuthority.ReadMarks(ctx, path, ex.opts.RelativeMarks, ignoreMissing)
		if err != nil {
			return err
		}
		if !exists && !ignoreMissing {
			return &InvalidExportRequestError{
				Field:  "ImportMarksPath",
				Reason: "required import-marks file does not exist",
			}
		}
		if exists {
			parsed, pErr := ParseMarks(ex.format, data)
			if pErr != nil {
				if errors.Is(pErr, object.ErrFormatMismatch) {
					return pErr
				}
				return &InvalidExportRequestError{
					Field:  "ImportMarksPath",
					Reason: pErr.Error(),
					Cause:  pErr,
				}
			}
			keys := make([]uint64, 0, len(parsed))
			for k := range parsed {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				register(k, parsed[k])
			}
		}
	}
	return nil
}

type mappedExportSelection struct {
	name   reference.Name
	id     object.ID
	obj    object.Object
	peeled object.Object
}

func (ex *exportEngine) run(ctx context.Context) error {
	emptyT, err := object.NewTree(ctx, ex.format, nil)
	if err != nil {
		return err
	}
	ex.emptyTree = emptyT

	if ex.opts.UseDoneFeature {
		if err := ex.sw.WriteFeature("done"); err != nil {
			return err
		}
	}

	// Build excluded commit closure (including objects already represented by
	// imported revision marks).
	var excludeSeeds []object.ID
	excludeSeeds = append(excludeSeeds, ex.opts.Excluded...)
	for id := range ex.importedIDs {
		excludeSeeds = append(excludeSeeds, id)
	}
	if err := ex.markExcludedClosure(ctx, excludeSeeds); err != nil {
		return err
	}

	// Map selected references and partition into commit tips, annotated tags, and reference-only resets/deletions.
	var selections []mappedExportSelection
	for _, sel := range ex.opts.Selected {
		dstName := sel.Name
		if ex.opts.RefMapper != nil {
			mapped, ok, mErr := ex.opts.RefMapper.MapExportRef(sel.Name)
			if mErr != nil {
				return mErr
			}
			if !ok {
				continue
			}
			dstName = mapped
		}
		if sel.ID.IsNull() || sel.ID.IsAbsent() {
			selections = append(selections, mappedExportSelection{
				name: dstName,
				id:   reference.NullID(ex.format),
			})
			continue
		}
		obj, oErr := ex.opts.Objects.Object(ctx, sel.ID)
		if oErr != nil {
			return oErr
		}
		peeled, pErr := peelObject(ctx, ex.opts.Objects, obj)
		if pErr != nil {
			return pErr
		}
		selections = append(selections, mappedExportSelection{
			name:   dstName,
			id:     sel.ID,
			obj:    obj,
			peeled: peeled,
		})
	}

	// Collect topological parent-before-child commit order and assign each commit its primary source reference name.
	orderedCommits, commitSourceRef, filteredParentRewrite, err := ex.planCommits(ctx, selections)
	if err != nil {
		return err
	}

	emittedTipForRef := make(map[string]object.ID)
	for _, cm := range orderedCommits {
		refName := commitSourceRef[cm.ID()]
		if err := ex.emitCommit(ctx, cm, refName, filteredParentRewrite); err != nil {
			return err
		}
		emittedTipForRef[refName] = cm.ID()
	}

	// Emit reference-only resets (deletions, branches pointing to already-marked commits, or multiple refs sharing one tip) and annotated tags.
	var tagSelections []mappedExportSelection
	for _, sel := range selections {
		if sel.id.IsNull() {
			refStr := sel.name.String()
			if ex.anon != nil {
				var aErr error
				refStr, aErr = anonymizeRefWith(ex.anon, refStr)
				if aErr != nil {
					return aErr
				}
			}
			if err := ex.sw.WriteReset(refStr, sel.id.String(), true); err != nil {
				return err
			}
			continue
		}
		if sel.obj.Kind() == object.KindTag {
			tagSelections = append(tagSelections, sel)
			continue
		}
		if sel.peeled != nil && sel.peeled.Kind() == object.KindCommit {
			commitID := sel.peeled.ID()
			if rwID, rewritten := filteredParentRewrite[commitID]; rewritten {
				commitID = rwID
			}
			if emittedTipForRef[sel.name.String()] == commitID && !commitID.IsAbsent() {
				// Already advanced by the last `commit <ref>` emitted on this ref.
				continue
			}
			refStr := sel.name.String()
			if ex.anon != nil {
				var aErr error
				refStr, aErr = anonymizeRefWith(ex.anon, refStr)
				if aErr != nil {
					return aErr
				}
			}
			if commitID.IsAbsent() {
				if err := ex.sw.WriteReset(refStr, reference.NullID(ex.format).String(), true); err != nil {
					return err
				}
				continue
			}
			var fromTarget string
			if m, ok := ex.objectMarks[commitID]; ok && m > 0 {
				fromTarget = fmt.Sprintf(":%d", m)
			} else if ex.excludedSet[commitID] {
				if ex.opts.ReferenceExcludedParents {
					if ex.anon != nil {
						var aErr error
						fromTarget, aErr = anonymizeOIDWith(ex.anon, ex.format, commitID)
						if aErr != nil {
							return aErr
						}
					} else {
						fromTarget = commitID.String()
					}
				} else {
					fromTarget = reference.NullID(ex.format).String()
				}
			} else {
				continue
			}
			if err := ex.sw.WriteReset(refStr, fromTarget, true); err != nil {
				return err
			}
		}
	}

	for _, tsel := range tagSelections {
		if err := ex.emitAnnotatedTagChain(ctx, tsel.name.String(), tsel.obj.(object.Tag), filteredParentRewrite); err != nil {
			return err
		}
	}

	if ex.opts.UseDoneFeature {
		if err := ex.sw.WriteDone(); err != nil {
			return err
		}
	}
	return nil
}

func (ex *exportEngine) markExcludedClosure(ctx context.Context, seeds []object.ID) error {
	var queue []object.ID
	for _, s := range seeds {
		if s.IsAbsent() || s.IsNull() || ex.excludedSet[s] {
			continue
		}
		obj, err := ex.opts.Objects.Object(ctx, s)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				continue
			}
			return err
		}
		ex.excludedSet[obj.ID()] = true
		peeled, pErr := peelObject(ctx, ex.opts.Objects, obj)
		if pErr != nil {
			return pErr
		}
		if peeled.Kind() == object.KindCommit && !ex.excludedSet[peeled.ID()] {
			ex.excludedSet[peeled.ID()] = true
		}
		if peeled.Kind() == object.KindCommit {
			queue = append(queue, peeled.ID())
		}
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		curID := queue[0]
		queue = queue[1:]
		obj, err := ex.opts.Objects.Object(ctx, curID)
		if err != nil {
			return err
		}
		cm, ok := obj.(object.Commit)
		if !ok {
			continue
		}
		parents, pErr := object.BindReader(cm, ex.opts.Objects).(object.Commit).Parents(ctx)
		if pErr != nil {
			return pErr
		}
		for _, p := range parents {
			if !ex.excludedSet[p.ID()] {
				ex.excludedSet[p.ID()] = true
				queue = append(queue, p.ID())
			}
		}
	}
	return nil
}

func (ex *exportEngine) planCommits(
	ctx context.Context,
	selections []mappedExportSelection,
) ([]object.Commit, map[object.ID]string, map[object.ID]object.ID, error) {
	commitSourceRef := make(map[object.ID]string)
	visited := make(map[object.ID]bool)
	var postOrder []object.Commit

	type dfsFrame struct {
		bound   object.Commit
		parents []object.Commit
		nextIdx int
	}

	walkFrom := func(root object.Commit, sourceRef string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rootID := root.ID()
		if ex.excludedSet[rootID] {
			return nil
		}
		if _, hasRef := commitSourceRef[rootID]; !hasRef {
			commitSourceRef[rootID] = sourceRef
		}
		if visited[rootID] {
			return nil
		}
		visited[rootID] = true
		rootBound := object.BindReader(root, ex.opts.Objects).(object.Commit)
		rootParents, err := rootBound.Parents(ctx)
		if err != nil {
			return err
		}
		stack := []dfsFrame{{bound: rootBound, parents: rootParents}}
		for len(stack) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			top := &stack[len(stack)-1]
			if top.nextIdx >= len(top.parents) {
				postOrder = append(postOrder, top.bound)
				stack = stack[:len(stack)-1]
				continue
			}
			p := top.parents[top.nextIdx]
			top.nextIdx++
			pid := p.ID()
			if ex.excludedSet[pid] {
				continue
			}
			if _, hasRef := commitSourceRef[pid]; !hasRef {
				commitSourceRef[pid] = sourceRef
			}
			if visited[pid] {
				continue
			}
			pObj, pErr := ex.opts.Objects.Object(ctx, pid)
			if pErr != nil {
				return pErr
			}
			if pObj.Kind() != object.KindCommit {
				return &object.UnexpectedObjectTypeError{ID: pid, Expected: object.KindCommit, Actual: pObj.Kind()}
			}
			visited[pid] = true
			pBound := object.BindReader(pObj, ex.opts.Objects).(object.Commit)
			pParents, err := pBound.Parents(ctx)
			if err != nil {
				return err
			}
			stack = append(stack, dfsFrame{bound: pBound, parents: pParents})
		}
		return nil
	}

	for _, sel := range selections {
		if sel.peeled == nil || sel.peeled.Kind() != object.KindCommit {
			continue
		}
		refForCommits := sel.name.String()
		if err := walkFrom(sel.peeled.(object.Commit), refForCommits); err != nil {
			return nil, nil, nil, err
		}
	}

	// If PathSelector is nil, all commits in postOrder are emitted directly!
	filteredRewrite := make(map[object.ID]object.ID)
	if ex.opts.PathSelector == nil {
		return postOrder, commitSourceRef, filteredRewrite, nil
	}

	// Path-filtered history simplification: omit single-parent TREESAME commits under PathSelector
	// and record their surviving ancestor in filteredRewrite for FilteredTagRewrite!
	var kept []object.Commit
	for _, cm := range postOrder {
		parents, err := cm.Parents(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		var newTree object.Tree
		tRef, tErr := cm.Tree(ctx)
		if tErr != nil {
			return nil, nil, nil, tErr
		}
		tObj, lErr := ex.opts.Objects.Object(ctx, tRef.ID())
		if lErr != nil {
			return nil, nil, nil, lErr
		}
		newTree = object.BindReader(tObj, ex.opts.Objects).(object.Tree)

		if len(parents) <= 1 {
			oldTree := ex.emptyTree
			var survParentID object.ID
			if len(parents) == 1 {
				pid := parents[0].ID()
				if rw, ok := filteredRewrite[pid]; ok {
					survParentID = rw
				} else {
					survParentID = pid
				}
				if !survParentID.IsAbsent() {
					pObj, pErr := ex.opts.Objects.Object(ctx, survParentID)
					if pErr != nil {
						return nil, nil, nil, pErr
					}
					ptRef, ptErr := object.BindReader(pObj, ex.opts.Objects).(object.Commit).Tree(ctx)
					if ptErr != nil {
						return nil, nil, nil, ptErr
					}
					ptObj, plErr := ex.opts.Objects.Object(ctx, ptRef.ID())
					if plErr != nil {
						return nil, nil, nil, plErr
					}
					oldTree = object.BindReader(ptObj, ex.opts.Objects).(object.Tree)
				}
			}
			diffs, dErr := diff.Trees(ctx, oldTree, newTree, diff.TreeWalkOptions{Selector: ex.opts.PathSelector})
			if dErr != nil {
				return nil, nil, nil, dErr
			}
			if len(diffs) == 0 {
				filteredRewrite[cm.ID()] = survParentID
				continue
			}
		}
		kept = append(kept, cm)
	}
	return kept, commitSourceRef, filteredRewrite, nil
}

func (ex *exportEngine) resolveRepresentedParent(pid object.ID, rewrite map[object.ID]object.ID) (object.ID, bool) {
	cur := pid
	for range 1024 {
		rw, ok := rewrite[cur]
		if !ok {
			break
		}
		cur = rw
		if cur.IsAbsent() {
			return object.ID{}, false
		}
	}
	if ex.objectMarks[cur] != 0 {
		return cur, true
	}
	if ex.opts.ReferenceExcludedParents && ex.excludedSet[cur] {
		return cur, true
	}
	return object.ID{}, false
}

func (ex *exportEngine) emitBlob(ctx context.Context, id object.ID) error {
	if ex.opts.NoData || id.IsAbsent() || id.IsNull() {
		return nil
	}
	if ex.shownBlobs[id] {
		return nil
	}
	obj, err := ex.opts.Objects.Object(ctx, id)
	if err != nil {
		return err
	}
	if obj.Kind() != object.KindBlob {
		return &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: obj.Kind()}
	}
	var origOID string
	if ex.opts.ShowOriginalIDs {
		origOID = id.String()
	}
	if ex.anon != nil {
		payload := ex.anon.AnonymizeBlob(id)
		if err := ex.countExportedObject(); err != nil {
			return err
		}
		mark, err := ex.nextMarkForObject(id, false)
		if err != nil {
			return err
		}
		if err := ex.sw.WriteBlob(mark, origOID, payload); err != nil {
			return err
		}
		ex.shownBlobs[id] = true
		return ex.maybeWriteProgress()
	}

	sz, err := obj.Size(ctx)
	if err != nil {
		return err
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	if err := ex.countExportedObject(); err != nil {
		return err
	}
	mark, err := ex.nextMarkForObject(id, false)
	if err != nil {
		return err
	}
	if err := ex.sw.WriteBlobStream(mark, origOID, sz, rc); err != nil {
		return err
	}
	if cErr := rc.Close(); cErr != nil {
		return cErr
	}
	ex.shownBlobs[id] = true
	return ex.maybeWriteProgress()
}

func (ex *exportEngine) emitCommit(ctx context.Context, cm object.Commit, refName string, rewrite map[object.ID]object.ID) error {
	rawCommitBytes, err := object.ReadAll(ctx, cm)
	if err != nil {
		return err
	}
	hdrInfo, err := parseRawCommitWire(rawCommitBytes)
	if err != nil {
		return err
	}

	parents, err := cm.Parents(ctx)
	if err != nil {
		return err
	}
	var repParents []object.ID
	for _, p := range parents {
		if rp, ok := ex.resolveRepresentedParent(p.ID(), rewrite); ok {
			repParents = append(repParents, rp)
		}
	}

	tRef, err := cm.Tree(ctx)
	if err != nil {
		return err
	}
	tObj, err := ex.opts.Objects.Object(ctx, tRef.ID())
	if err != nil {
		return err
	}
	newTree := object.BindReader(tObj, ex.opts.Objects).(object.Tree)

	oldTree := ex.emptyTree
	if len(repParents) > 0 && !ex.opts.FullTree {
		pObj, pErr := ex.opts.Objects.Object(ctx, repParents[0])
		if pErr != nil {
			return pErr
		}
		ptRef, ptErr := object.BindReader(pObj, ex.opts.Objects).(object.Commit).Tree(ctx)
		if ptErr != nil {
			return ptErr
		}
		ptObj, plErr := ex.opts.Objects.Object(ctx, ptRef.ID())
		if plErr != nil {
			return plErr
		}
		oldTree = object.BindReader(ptObj, ex.opts.Objects).(object.Tree)
	}

	diffs, err := ex.diffCommitTrees(ctx, oldTree, newTree)
	if err != nil {
		return err
	}

	// Emit blobs before their file references.
	for _, d := range diffs {
		if d.New.Present && d.New.Mode != object.ModeGitlink && d.New.Mode != object.ModeDir {
			if bErr := ex.emitBlob(ctx, d.New.ID); bErr != nil {
				return bErr
			}
		}
	}

	outRef := refName
	authorLine := hdrInfo.authorLine
	committerLine := hdrInfo.committerLine
	if ex.anon != nil {
		var aErr error
		if outRef, aErr = anonymizeRefWith(ex.anon, outRef); aErr != nil {
			return aErr
		}
		if authorLine != "" {
			if authorLine, aErr = anonymizeIdentLineWith(ex.anon, authorLine); aErr != nil {
				return aErr
			}
		}
		if committerLine == "" {
			committerLine = "committer " + fallbackMalformedIdentity
		} else if committerLine, aErr = anonymizeIdentLineWith(ex.anon, committerLine); aErr != nil {
			return aErr
		}
	}

	// Handle commit signatures under SignedCommits policy.
	var outSigs []ExportSignatureRecord
	if len(hdrInfo.signatures) > 0 {
		switch ex.opts.SignedCommits {
		case SignAbort:
			return &InvalidExportRequestError{
				Field:    "SignedCommits",
				ObjectID: cm.ID(),
				Reason:   fmt.Sprintf("encountered signed commit %s under signed-commits=abort", cm.ID()),
			}
		case SignWarnVerbatim:
			ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("exporting %d signature(s) for commit %s", len(hdrInfo.signatures), cm.ID())})
			outSigs = hdrInfo.signatures
		case SignVerbatim:
			outSigs = hdrInfo.signatures
		case SignWarnStrip:
			ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("stripping signature(s) from commit %s", cm.ID())})
		case SignStrip:
			// Strip silently.
		}
	}

	// Handle commit message encoding / reencode / anonymization.
	var outEncoding string
	var outMsg []byte
	if ex.anon != nil {
		outMsg = ex.anon.AnonymizeCommitMessage(hdrInfo.message)
	} else if hdrInfo.encoding != "" {
		switch ex.opts.Reencode {
		case ReencodeAbort:
			return &InvalidExportRequestError{
				Field:    "Reencode",
				Value:    hdrInfo.encoding,
				ObjectID: cm.ID(),
				Reason:   fmt.Sprintf("encountered commit encoding %q on commit %s under reencode=abort", hdrInfo.encoding, cm.ID()),
			}
		case ReencodeNo:
			outEncoding = hdrInfo.encoding
			outMsg = hdrInfo.message
		case ReencodeYes:
			reenc, rErr := reencodeToUTF8(ctx, hdrInfo.encoding, hdrInfo.message, ex.opts.EncodingConverter)
			if rErr != nil {
				return rErr
			}
			outMsg = reenc
		}
	} else {
		outMsg = hdrInfo.message
	}

	if err := ex.countExportedObject(); err != nil {
		return err
	}
	commitMark, err := ex.nextMarkForObject(cm.ID(), true)
	if err != nil {
		return err
	}

	var fromField string
	var mergeFields []string
	for i, rp := range repParents {
		var refTok string
		if m := ex.objectMarks[rp]; m != 0 {
			refTok = fmt.Sprintf(":%d", m)
		} else if ex.anon != nil {
			var aErr error
			refTok, aErr = anonymizeOIDWith(ex.anon, ex.format, rp)
			if aErr != nil {
				return aErr
			}
		} else {
			refTok = rp.String()
		}
		if i == 0 {
			fromField = refTok
		} else {
			mergeFields = append(mergeFields, refTok)
		}
	}

	fileChanges, err := ex.buildFileChanges(diffs)
	if err != nil {
		return err
	}
	var origOID string
	if ex.opts.ShowOriginalIDs {
		origOID = cm.ID().String()
	}

	rec := ExportCommitRecord{
		Ref:             outRef,
		EmitResetBefore: len(parents) == 0 || len(repParents) == 0,
		Mark:            commitMark,
		OriginalOID:     origOID,
		AuthorLine:      authorLine,
		CommitterLine:   committerLine,
		Signatures:      outSigs,
		Encoding:        outEncoding,
		Message:         outMsg,
		From:            fromField,
		Merges:          mergeFields,
		Changes:         fileChanges,
	}
	if err := ex.sw.WriteCommit(rec); err != nil {
		return err
	}
	return ex.maybeWriteProgress()
}

func (ex *exportEngine) diffCommitTrees(ctx context.Context, oldTree, newTree object.Tree) ([]diff.TreeDifference, error) {
	treeOpts := diff.DefaultTreeWalkOptions()
	treeOpts.Selector = ex.opts.PathSelector
	diffs, err := diff.Trees(ctx, oldTree, newTree, treeOpts)
	if err != nil {
		return nil, err
	}
	if ex.opts.Detection.Mode == diff.DetectNone {
		return diffs, nil
	}
	var copySources []diff.Side
	if ex.opts.Detection.Mode == diff.DetectCopies && ex.opts.Detection.FindCopiesHarder {
		cs, cErr := diff.CollectCopySources(ctx, oldTree, treeOpts)
		if cErr != nil {
			return nil, cErr
		}
		copySources = cs
	}
	rep, err := diff.Detect(ctx, diffs, diff.DetectionOptions{
		Policy:      diff.GitDetectionPolicy(ex.opts.Detection),
		Content:     diff.ReaderContentSource(ex.opts.Objects),
		CopySources: copySources,
		Bounds:      diff.DefaultDetectionBounds(),
	})
	if err != nil {
		return nil, err
	}
	return rep.Differences, nil
}

func diffSortPath(d diff.TreeDifference) string {
	if d.Old.Present {
		return d.Old.Path
	}
	return d.New.Path
}

func diffStatusForExport(d diff.TreeDifference) diff.Status {
	if d.Status != 0 {
		return d.Status
	}
	return diff.ComputeStructuralStatus(d)
}

func compareExportDiffDepthFirst(a, b diff.TreeDifference) int {
	na, nb := diffSortPath(a), diffSortPath(b)
	minLen := min(len(na), len(nb))
	if c := strings.Compare(na[:minLen], nb[:minLen]); c != 0 {
		return c
	}
	if len(nb) != len(na) {
		// Longer path (`d/e`) sorts BEFORE shorter prefix (`d`)!
		return cmp.Compare(len(nb), len(na))
	}
	sa := diffStatusForExport(a) == diff.StatusRenamed
	sb := diffStatusForExport(b) == diff.StatusRenamed
	if sa != sb {
		if sa {
			return 1
		}
		return -1
	}
	return strings.Compare(diff.EffectivePath(a), diff.EffectivePath(b))
}

func (ex *exportEngine) buildFileChanges(diffs []diff.TreeDifference) ([]ExportFileChange, error) {
	var out []ExportFileChange
	if ex.opts.FullTree {
		out = append(out, ExportFileChange{Kind: 'X'})
	}
	sorted := slices.Clone(diffs)
	slices.SortStableFunc(sorted, compareExportDiffDepthFirst)

	changedPaths := make(map[string]bool)
	mapPath := func(p string) (string, error) {
		if ex.anon != nil {
			return anonymizePathWith(ex.anon, p)
		}
		return p, nil
	}
	dataRefFor := func(side diff.Side) (string, error) {
		if ex.opts.NoData || side.Mode == object.ModeGitlink {
			if ex.anon != nil {
				return anonymizeOIDWith(ex.anon, ex.format, side.ID)
			}
			return side.ID.String(), nil
		}
		return fmt.Sprintf(":%d", ex.objectMarks[side.ID]), nil
	}

	for _, d := range sorted {
		st := diffStatusForExport(d)
		switch st {
		case diff.StatusDeleted:
			p, err := mapPath(d.Old.Path)
			if err != nil {
				return nil, err
			}
			out = append(out, ExportFileChange{Kind: 'D', Path: p})
			changedPaths[d.Old.Path] = true

		case diff.StatusCopied, diff.StatusRenamed:
			if !changedPaths[d.Old.Path] {
				kindByte := byte('C')
				if st == diff.StatusRenamed {
					kindByte = 'R'
				}
				oldP, err := mapPath(d.Old.Path)
				if err != nil {
					return nil, err
				}
				newP, err := mapPath(d.New.Path)
				if err != nil {
					return nil, err
				}
				out = append(out, ExportFileChange{
					Kind:   kindByte,
					Source: oldP,
					Path:   newP,
				})
				changedPaths[d.New.Path] = true
				if st == diff.StatusRenamed {
					changedPaths[d.Old.Path] = true
				}
				if d.Old.ID == d.New.ID && d.Old.Mode == d.New.Mode {
					continue
				}
			}
			// Source was already modified earlier OR content/mode also changed: emit M!
			dataRef, err := dataRefFor(d.New)
			if err != nil {
				return nil, err
			}
			newP, err := mapPath(d.New.Path)
			if err != nil {
				return nil, err
			}
			out = append(out, ExportFileChange{
				Kind:    'M',
				Mode:    d.New.Mode,
				DataRef: dataRef,
				Path:    newP,
			})
			changedPaths[d.New.Path] = true

		default:
			if d.New.Present {
				dataRef, err := dataRefFor(d.New)
				if err != nil {
					return nil, err
				}
				newP, err := mapPath(d.New.Path)
				if err != nil {
					return nil, err
				}
				out = append(out, ExportFileChange{
					Kind:    'M',
					Mode:    d.New.Mode,
					DataRef: dataRef,
					Path:    newP,
				})
				changedPaths[d.New.Path] = true
			}
		}
	}
	return out, nil
}

func (ex *exportEngine) emitAnnotatedTagChain(ctx context.Context, refName string, outerTag object.Tag, rewrite map[object.ID]object.ID) error {
	boundOuter := object.BindReader(outerTag, ex.opts.Objects).(object.Tag)
	peeled, err := peelObject(ctx, ex.opts.Objects, boundOuter)
	if err != nil {
		return err
	}
	if peeled.Kind() == object.KindTree {
		ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("omitting tag %s of tree", outerTag.ID())})
		return nil
	}

	var chain []object.Tag
	cur := boundOuter
	for depth := 0; depth < 64; depth++ {
		chain = append(chain, cur)
		tgt, tErr := cur.Target(ctx)
		if tErr != nil {
			return tErr
		}
		if tgt.Kind() != object.KindTag {
			break
		}
		if ex.objectMarks[tgt.ID()] != 0 {
			break
		}
		loaded, lErr := ex.opts.Objects.Object(ctx, tgt.ID())
		if lErr != nil {
			return lErr
		}
		cur = object.BindReader(loaded, ex.opts.Objects).(object.Tag)
	}
	if len(chain) > 1 && !ex.opts.MarkTags {
		switch ex.opts.FilteredTags {
		case FilteredTagDrop:
			return nil
		case FilteredTagRewrite:
			return &InvalidExportRequestError{
				Field:    "MarkTags",
				ObjectID: outerTag.ID(),
				Reason:   "nested tag rewrite requires MarkTags to be enabled",
			}
		default:
			return &InvalidExportRequestError{
				Field:    "FilteredTags",
				ObjectID: outerTag.ID(),
				Reason:   fmt.Sprintf("nested tag %s targets unexported inner tag without MarkTags", outerTag.ID()),
			}
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if err := ex.emitAnnotatedTag(ctx, refName, chain[i], rewrite); err != nil {
			return err
		}
	}
	return nil
}

func (ex *exportEngine) emitAnnotatedTag(ctx context.Context, refName string, tagObj object.Tag, rewrite map[object.ID]object.ID) error {
	bound := object.BindReader(tagObj, ex.opts.Objects).(object.Tag)
	peeled, err := peelObject(ctx, ex.opts.Objects, bound)
	if err != nil {
		return err
	}
	if peeled.Kind() == object.KindTree {
		// Native fast-export omits tags of trees with a warning.
		ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("omitting tag %s of tree", tagObj.ID())})
		return nil
	}

	rawTag, err := object.ReadAll(ctx, bound)
	if err != nil {
		return err
	}
	tagHdr, err := parseRawTagWire(rawTag)
	if err != nil {
		return err
	}

	outRef := refName
	if ex.anon != nil {
		var aErr error
		if outRef, aErr = anonymizeRefWith(ex.anon, outRef); aErr != nil {
			return aErr
		}
	}

	taggerLine := tagHdr.taggerLine
	if taggerLine == "" {
		if ex.opts.FakeMissingTagger {
			taggerLine = "tagger Unspecified Tagger <unspecified-tagger> 0 +0000"
		}
	} else if ex.anon != nil {
		var aErr error
		if taggerLine, aErr = anonymizeIdentLineWith(ex.anon, taggerLine); aErr != nil {
			return aErr
		}
	}

	msgBytes := tagHdr.message
	if ex.anon != nil {
		msgBytes = ex.anon.AnonymizeTagMessage(msgBytes)
	}

	// Check tag signature policy.
	splitRes, sErr := signature.SplitObject(ctx, bound, ex.opts.SignatureFormats...)
	if sErr == nil && splitRes.Signed && ex.anon == nil {
		switch ex.opts.SignedTags {
		case SignAbort:
			return &InvalidExportRequestError{
				Field:    "SignedTags",
				ObjectID: tagObj.ID(),
				Reason:   fmt.Sprintf("encountered signed tag %s under signed-tags=abort", tagObj.ID()),
			}
		case SignWarnVerbatim:
			ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("exporting signed tag %s", tagObj.ID())})
		case SignVerbatim:
			// Keep verbatim.
		case SignWarnStrip:
			ex.emitEvent(Event{Kind: EventWarning, Message: fmt.Sprintf("stripping signature from tag %s", tagObj.ID())})
			msgBytes = stripTagSignatureFromMessage(msgBytes, splitRes.Signature)
		case SignStrip:
			msgBytes = stripTagSignatureFromMessage(msgBytes, splitRes.Signature)
		}
	}

	directTarget, err := bound.Target(ctx)
	if err != nil {
		return err
	}
	if directTarget.Kind() == object.KindBlob && !ex.opts.NoData {
		if !ex.excludedSet[directTarget.ID()] {
			if bErr := ex.emitBlob(ctx, directTarget.ID()); bErr != nil {
				return bErr
			}
		}
	}

	targetMark := ex.objectMarks[directTarget.ID()]
	var fromStr string
	if targetMark != 0 {
		fromStr = fmt.Sprintf(":%d", targetMark)
	} else {
		switch ex.opts.FilteredTags {
		case FilteredTagAbort:
			return &InvalidExportRequestError{
				Field:    "FilteredTags",
				ObjectID: tagObj.ID(),
				Reason:   fmt.Sprintf("tag %s targets unexported object %s", tagObj.ID(), directTarget.ID()),
			}
		case FilteredTagDrop:
			return nil
		case FilteredTagRewrite:
			if directTarget.Kind() == object.KindTag && !ex.opts.MarkTags {
				return &InvalidExportRequestError{
					Field:    "MarkTags",
					ObjectID: tagObj.ID(),
					Reason:   "nested tag rewrite requires MarkTags to be enabled",
				}
			}
			if directTarget.Kind() == object.KindCommit {
				survID, ok := ex.resolveRepresentedParent(directTarget.ID(), rewrite)
				if !ok || survID.IsAbsent() {
					return ex.sw.WriteReset(outRef, reference.NullID(ex.format).String(), true)
				}
				if m := ex.objectMarks[survID]; m != 0 {
					fromStr = fmt.Sprintf(":%d", m)
				} else if ex.anon != nil {
					var aErr error
					fromStr, aErr = anonymizeOIDWith(ex.anon, ex.format, survID)
					if aErr != nil {
						return aErr
					}
				} else {
					fromStr = survID.String()
				}
			} else {
				return nil
			}
		}
	}

	if directTarget.Kind() == object.KindTag {
		if err := ex.sw.WriteReset(outRef, reference.NullID(ex.format).String(), true); err != nil {
			return err
		}
	}

	shortTagName := strings.TrimPrefix(outRef, "refs/tags/")
	var tagMark uint64
	if ex.opts.MarkTags {
		m, mErr := ex.nextMarkForObject(tagObj.ID(), true)
		if mErr != nil {
			return mErr
		}
		tagMark = m
	}
	if err := ex.countExportedObject(); err != nil {
		return err
	}
	var origOID string
	if ex.opts.ShowOriginalIDs {
		origOID = tagObj.ID().String()
	}
	if err := ex.sw.WriteTag(ExportTagRecord{
		Name:        shortTagName,
		Mark:        tagMark,
		From:        fromStr,
		OriginalOID: origOID,
		TaggerLine:  taggerLine,
		Message:     msgBytes,
	}); err != nil {
		return err
	}
	return ex.maybeWriteProgress()
}

type rawCommitHeaderInfo struct {
	authorLine    string
	committerLine string
	encoding      string
	signatures    []ExportSignatureRecord
	message       []byte
}

func parseRawCommitWire(raw []byte) (rawCommitHeaderInfo, error) {
	hdrBytes, bodyBytes, hasSep := bytes.Cut(raw, []byte("\n\n"))
	var info rawCommitHeaderInfo
	if hasSep {
		info.message = bytes.Clone(bodyBytes)
	}
	lines := strings.Split(string(hdrBytes), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "author "):
			info.authorLine = line
		case strings.HasPrefix(line, "committer "):
			info.committerLine = line
		case strings.HasPrefix(line, "encoding "):
			info.encoding = line[len("encoding "):]
		case strings.HasPrefix(line, "gpgsig ") || strings.HasPrefix(line, "gpgsig-sha256 "):
			algo := "sha1"
			val := line[len("gpgsig "):]
			if strings.HasPrefix(line, "gpgsig-sha256 ") {
				algo = "sha256"
				val = line[len("gpgsig-sha256 "):]
			}
			var unfolded strings.Builder
			unfolded.WriteString(val)
			for i+1 < len(lines) && strings.HasPrefix(lines[i+1], " ") {
				i++
				unfolded.WriteByte('\n')
				unfolded.WriteString(lines[i][1:])
			}
			armorStr := unfolded.String()
			if !strings.HasSuffix(armorStr, "\n") {
				armorStr += "\n"
			}
			info.signatures = append(info.signatures, ExportSignatureRecord{
				Algorithm: algo,
				Format:    detectSignatureArmorFormat(armorStr),
				Armor:     []byte(armorStr),
			})
		}
	}
	return info, nil
}

func detectSignatureArmorFormat(armor string) string {
	switch {
	case strings.HasPrefix(armor, "-----BEGIN PGP SIGNATURE-----"),
		strings.HasPrefix(armor, "-----BEGIN PGP MESSAGE-----"):
		return "openpgp"
	case strings.HasPrefix(armor, "-----BEGIN SIGNED MESSAGE-----"):
		return "x509"
	case strings.HasPrefix(armor, "-----BEGIN SSH SIGNATURE-----"):
		return "ssh"
	default:
		return "unknown"
	}
}

type rawTagHeaderInfo struct {
	taggerLine string
	message    []byte
}

func parseRawTagWire(raw []byte) (rawTagHeaderInfo, error) {
	hdrBytes, bodyBytes, hasSep := bytes.Cut(raw, []byte("\n\n"))
	var info rawTagHeaderInfo
	if hasSep {
		info.message = bytes.Clone(bodyBytes)
	}
	for _, line := range strings.Split(string(hdrBytes), "\n") {
		if strings.HasPrefix(line, "tagger ") {
			info.taggerLine = line
		}
	}
	return info, nil
}

func isUTF8EncodingName(enc string) bool {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(enc), "-", ""))
	return norm == "UTF8"
}

func isLatin1EncodingName(enc string) bool {
	norm := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(enc), "-", ""), "_", ""))
	return norm == "ISO88591" || norm == "LATIN1" || norm == "L1"
}

func reencodeToUTF8(ctx context.Context, srcEnc string, msg []byte, conv revision.EncodingConverter) ([]byte, error) {
	if isUTF8EncodingName(srcEnc) {
		if !utf8.Valid(msg) {
			return nil, &InvalidExportRequestError{
				Field:  "Reencode",
				Value:  srcEnc,
				Reason: "commit message declared UTF-8 contains invalid UTF-8 sequences",
			}
		}
		return bytes.Clone(msg), nil
	}
	if conv != nil {
		if fn, ok := conv.(revision.EncodingConverterFunc); !ok || fn != nil {
			out, err := conv.ConvertEncoding(ctx, srcEnc, "UTF-8", msg)
			if err != nil {
				return nil, &InvalidExportRequestError{
					Field:  "Reencode",
					Value:  srcEnc,
					Reason: fmt.Sprintf("failed to reencode from %q to UTF-8: %v", srcEnc, err),
					Cause:  err,
				}
			}
			return out, nil
		}
	}
	if isLatin1EncodingName(srcEnc) {
		var buf bytes.Buffer
		buf.Grow(len(msg) * 2)
		for _, b := range msg {
			buf.WriteRune(rune(b))
		}
		return buf.Bytes(), nil
	}
	return nil, &InvalidExportRequestError{
		Field:  "Reencode",
		Value:  srcEnc,
		Reason: fmt.Sprintf("unsupported commit encoding %q without EncodingConverter", srcEnc),
	}
}
