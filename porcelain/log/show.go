package log

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// TreeEntryRecord represents one structured entry inside an inspected tree
// object in [Show].
type TreeEntryRecord struct {
	Name string
	Mode object.Mode
	Kind object.Kind
	ID   object.ID
}

// TagRecord holds structured metadata for an inspected annotated tag object
// followed recursively by its target [ShowRecord].
type TagRecord struct {
	Tag        object.Tag
	ID         object.ID
	Name       string
	TargetID   object.ID
	TargetKind object.Kind
	Tagger     object.Identity
	HasTagger  bool
	Message    []byte
	Signature  *SignatureRecord
	Target     *ShowRecord
}

// BlobRecord holds structured data for an inspected blob object.
type BlobRecord struct {
	Blob  object.Blob
	ID    object.ID
	Size  uint64
	Bytes []byte
}

// ShowRecord represents one inspected object from [Show], retaining its exact
// [object.Kind] without forcing non-commits through a commit walk.
type ShowRecord struct {
	Operand     string
	ID          object.ID
	Kind        object.Kind
	Commit      *CommitRecord
	Tag         *TagRecord
	TreeEntries []TreeEntryRecord
	Blob        *BlobRecord
}

// ShowOptions configures [Show]. Zero-value scalar and nested struct fields
// carry literal zero/off semantics; use [DefaultShowOptions] for standard
// defaults (`IncludePatch: true`, `ShowRoot: true`, `ReadBlobBytes: true`).
type ShowOptions struct {
	Operands       []string
	IDs            []object.ID
	IgnoreMissing  bool
	Disambiguate   revision.DisambiguationHint
	DateParser     revparse.DateParser
	Tracking       revision.TrackingSource
	OperationNames revparse.OperationNameSource
	RegexCompiler  regex.Compiler
	RegexLocale    regex.Locale
	GlobCompiler   pattern.GlobCompiler

	CommandPrefix        string
	Pathspecs            []string
	Selector             diff.Selector
	Attrs                attr.Reader
	IncludeTreeDiff      bool
	IncludeStat          bool
	IncludePatch         bool
	ShowRoot             bool
	DiffMerges           DiffMergesMode
	ConfiguredDiffMerges DiffMergesMode
	Pipeline             content.PipelineOptions
	Content              content.Options
	PatchRender          patch.RenderOptions
	Drivers              map[string]driver.Driver

	Decorate            DecorationMode
	IncludeDefaultNotes bool
	NotesRefs           []reference.Name
	VerifySignatures    bool
	SignatureVerifier   signature.Verifier
	SignatureFormats    []signature.Format
	ReadBlobBytes       bool

	Events EventSink
}

// DefaultShowOptions returns [ShowOptions] initialized with standard `git show`
// defaults (`IncludePatch: true`, `ShowRoot: true`, `ReadBlobBytes: true`).
func DefaultShowOptions() ShowOptions {
	defLog := DefaultOptions()
	return ShowOptions{
		IncludePatch:  true,
		ShowRoot:      true,
		ReadBlobBytes: true,
		Pipeline:      defLog.Pipeline,
		Content:       defLog.Content,
		PatchRender:   defLog.PatchRender,
	}
}

// ShowResult holds the ordered [ShowRecord] list and notices produced by
// [Show].
type ShowResult struct {
	Records []ShowRecord
	Notices []string
}

// Show resolves each operand (defaulting when empty to `"HEAD"`) and returns
// structured commit, tag, tree, or blob inspection records while preserving
// each operand's [object.Kind].
func Show(ctx context.Context, target Target, opts ShowOptions) (ShowResult, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in Show is misuse")
	}
	if err := target.validate("Show"); err != nil {
		return ShowResult{}, err
	}
	sel := normalizeDiffSelector(opts.Selector)
	if !opts.Decorate.Valid() {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "Decorate", Value: opts.Decorate.String(), Reason: "unknown decoration mode"}
	}
	if !opts.DiffMerges.Valid() {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "DiffMerges", Value: opts.DiffMerges.String(), Reason: "unknown merge comparison mode"}
	}
	if !opts.ConfiguredDiffMerges.Valid() || opts.ConfiguredDiffMerges == DiffMergesOn {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "ConfiguredDiffMerges", Value: opts.ConfiguredDiffMerges.String(), Reason: "invalid configured merge comparison mode"}
	}
	if len(opts.Pathspecs) > 0 && sel != nil {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "Selector", Reason: "Pathspecs and Selector cannot both be set"}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "GlobCompiler", Reason: "typed-nil GlobCompilerFunc"}
	}
	if opts.VerifySignatures && opts.SignatureVerifier == nil {
		return ShowResult{}, &InvalidOptionsError{Operation: "Show", Option: "SignatureVerifier", Reason: "VerifySignatures requires a non-nil SignatureVerifier"}
	}
	if err := lines.ValidateOptions(opts.Content.Lines); err != nil {
		return ShowResult{}, &InvalidOptionsError{
			Operation: "Show",
			Option:    "Content.Lines",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	checkPipe := opts.Pipeline
	if checkPipe.Detection.CopySources == nil {
		checkPipe.Detection.CopySources = []diff.Side{}
	}
	if err := content.ValidatePipelineOptions(checkPipe); err != nil {
		return ShowResult{}, &InvalidOptionsError{
			Operation: "Show",
			Option:    "Pipeline",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	for _, id := range opts.IDs {
		if !id.IsSet() || id.IsNull() {
			return ShowResult{}, &InvalidOptionsError{
				Operation: "Show",
				Option:    "IDs",
				Reason:    "object ID operand must be non-zero",
			}
		}
		if id.Format() != target.format {
			return ShowResult{}, &object.FormatMismatchError{Expected: target.format, Actual: id.Format()}
		}
	}

	diffSel, _, err := buildPathspecSelector("Show", opts.CommandPrefix, opts.Pathspecs, sel, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return ShowResult{}, err
	}
	headRef := target.HeadRef()
	headStr := headRef.String()
	if len(opts.IDs) == 0 && len(opts.Operands) == 0 && target.refs == nil {
		return ShowResult{}, &InvalidOptionsError{
			Operation: "Show",
			Option:    "Operands",
			Reason:    fmt.Sprintf("default %s resolution requires a non-nil reference.Reader on Target", headStr),
		}
	}
	rawOps := slices.Clone(opts.Operands)
	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = opts.DateParser
	var parsedOps []revparse.Expression
	if len(opts.IDs) == 0 && len(rawOps) == 0 {
		headExpr, hErr := revparse.NewReference(headRef)
		if hErr != nil {
			return ShowResult{}, hErr
		}
		rawOps = []string{headStr}
		parsedOps = []revparse.Expression{headExpr}
	} else {
		parsedOps = make([]revparse.Expression, len(rawOps))
		for i, opStr := range rawOps {
			parsed, pErr := revparse.ParseWithOptions(target.format, opStr, pOpts)
			if pErr != nil {
				return ShowResult{}, pErr
			}
			parsedOps[i] = parsed
		}
	}
	logEquiv := DefaultOptions()
	logEquiv.IncludeDefaultNotes = opts.IncludeDefaultNotes
	logEquiv.NotesRefs = opts.NotesRefs
	logEquiv.Decorate = opts.Decorate
	logEquiv.VerifySignatures = opts.VerifySignatures
	logEquiv.SignatureVerifier = opts.SignatureVerifier
	logEquiv.SignatureFormats = opts.SignatureFormats
	logEquiv.IncludeTreeDiff = opts.IncludeTreeDiff
	logEquiv.IncludeStat = opts.IncludeStat
	logEquiv.IncludePatch = opts.IncludePatch
	logEquiv.ShowRoot = opts.ShowRoot
	logEquiv.DiffMerges = opts.DiffMerges
	logEquiv.ConfiguredDiffMerges = opts.ConfiguredDiffMerges
	logEquiv.Pipeline = opts.Pipeline
	logEquiv.Content = opts.Content
	logEquiv.PatchRender = opts.PatchRender
	logEquiv.Drivers = opts.Drivers
	logEquiv.Attrs = opts.Attrs
	logEquiv.RegexCompiler = opts.RegexCompiler
	logEquiv.RegexLocale = opts.RegexLocale
	logEquiv.GlobCompiler = opts.GlobCompiler

	prepDiff, err := buildPreparedCommitDiff(ctx, target, logEquiv)
	if err != nil {
		return ShowResult{}, err
	}
	if cErr := ctx.Err(); cErr != nil {
		return ShowResult{}, cErr
	}

	decorations, err := loadCommitDecorations(ctx, target, opts.Decorate)
	if err != nil {
		return ShowResult{}, err
	}
	notesList, err := loadNotesTrees(ctx, target, logEquiv)
	if err != nil {
		return ShowResult{}, err
	}
	emptyTree, err := object.NewTree(ctx, target.format, nil)
	if err != nil {
		return ShowResult{}, err
	}

	var inspectObject func(spelling string, id object.ID, depth int) (ShowRecord, bool, error)
	inspectObject = func(spelling string, id object.ID, depth int) (ShowRecord, bool, error) {
		if depth > 64 {
			return ShowRecord{}, false, &PreconditionFailedError{
				Operation: "Show",
				Check:     "tag-cycle",
				Subject:   id.String(),
				Reason:    "tag dereference depth exceeded 64",
			}
		}
		obj, oErr := target.objs.Object(ctx, id)
		if oErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(oErr) {
				return ShowRecord{}, false, nil
			}
			return ShowRecord{}, false, oErr
		}
		switch obj.Kind() {
		case object.KindCommit:
			cm := obj.(object.Commit)
			cmRec, keep, cErr := buildShowCommitRecord(ctx, target, cm, diffSel, decorations, notesList, emptyTree, prepDiff, logEquiv)
			if cErr != nil {
				return ShowRecord{}, false, cErr
			}
			if !keep {
				return ShowRecord{}, false, nil
			}
			return ShowRecord{
				Operand: spelling,
				ID:      cm.ID(),
				Kind:    object.KindCommit,
				Commit:  &cmRec,
			}, true, nil

		case object.KindTag:
			tg := obj.(object.Tag)
			name, nErr := tg.Name(ctx)
			if nErr != nil {
				return ShowRecord{}, false, nErr
			}
			tgtObj, tiErr := tg.Target(ctx)
			if tiErr != nil {
				return ShowRecord{}, false, tiErr
			}
			tID := tgtObj.ID()
			tKind := tgtObj.Kind()
			tagger, hasTagger, tgErr := tg.Tagger(ctx)
			if tgErr != nil {
				return ShowRecord{}, false, tgErr
			}
			msgCnt, mErr := tg.Message(ctx)
			if mErr != nil {
				return ShowRecord{}, false, mErr
			}
			msgBytes, rErr := readContentBytes(ctx, msgCnt)
			if rErr != nil {
				return ShowRecord{}, false, rErr
			}

			tRec := TagRecord{
				Tag:        tg,
				ID:         tg.ID(),
				Name:       name,
				TargetID:   tID,
				TargetKind: tKind,
				Tagger:     tagger,
				HasTagger:  hasTagger,
				Message:    msgBytes,
			}
			if opts.VerifySignatures {
				v, vErr := signature.Verify(ctx, tg, opts.SignatureVerifier, opts.SignatureFormats...)
				if vErr != nil {
					return ShowRecord{}, false, vErr
				}
				sr := verdictToRecord(v)
				tRec.Signature = &sr
			}
			childRec, childOK, cErr := inspectObject(tID.String(), tID, depth+1)
			if cErr != nil {
				return ShowRecord{}, false, cErr
			}
			if childOK {
				tRec.Target = &childRec
			}
			return ShowRecord{
				Operand: spelling,
				ID:      tg.ID(),
				Kind:    object.KindTag,
				Tag:     &tRec,
			}, true, nil

		case object.KindTree:
			tr := obj.(object.Tree)
			ents, eErr := tr.Entries(ctx)
			if eErr != nil {
				return ShowRecord{}, false, eErr
			}
			treeRecs := make([]TreeEntryRecord, len(ents))
			for i, e := range ents {
				var ek object.Kind
				switch e.Mode() {
				case object.ModeDir:
					ek = object.KindTree
				case object.ModeGitlink:
					ek = object.KindCommit
				default:
					ek = object.KindBlob
				}
				treeRecs[i] = TreeEntryRecord{
					Name: e.Name(),
					Mode: e.Mode(),
					Kind: ek,
					ID:   e.TargetID(),
				}
			}
			return ShowRecord{
				Operand:     spelling,
				ID:          tr.ID(),
				Kind:        object.KindTree,
				TreeEntries: treeRecs,
			}, true, nil

		case object.KindBlob:
			bl := obj.(object.Blob)
			sz, sErr := bl.Size(ctx)
			if sErr != nil {
				return ShowRecord{}, false, sErr
			}
			bRec := BlobRecord{
				Blob: bl,
				ID:   bl.ID(),
				Size: sz,
			}
			if opts.ReadBlobBytes {
				raw, rErr := object.ReadAll(ctx, bl)
				if rErr != nil {
					return ShowRecord{}, false, rErr
				}
				bRec.Bytes = raw
			}
			return ShowRecord{
				Operand: spelling,
				ID:      bl.ID(),
				Kind:    object.KindBlob,
				Blob:    &bRec,
			}, true, nil

		default:
			return ShowRecord{}, false, &object.UnexpectedObjectTypeError{ID: id, Actual: obj.Kind()}
		}
	}

	var out ShowResult
	for _, id := range opts.IDs {
		if cErr := ctx.Err(); cErr != nil {
			return out, cErr
		}
		rec, ok, iErr := inspectObject(id.String(), id, 0)
		if iErr != nil {
			return out, iErr
		}
		if ok {
			out.Records = append(out.Records, rec)
		}
	}

	ro := revparse.DefaultResolveOptions()
	ro.Disambiguate = opts.Disambiguate
	ro.DateParser = opts.DateParser
	ro.Tracking = opts.Tracking
	ro.OperationNames = opts.OperationNames
	ro.RegexCompiler = opts.RegexCompiler
	ro.RegexLocale = opts.RegexLocale
	ro.CommandPrefix = opts.CommandPrefix
	ro.History = target.historySource()
	if target.idx != nil {
		ro.Index = target.idx
	}

	aliasedRefs := target.aliasedRefs()
	for i, opStr := range rawOps {
		if cErr := ctx.Err(); cErr != nil {
			return out, cErr
		}
		parsed := parsedOps[i]
		ev, eErr := revparse.Eval(ctx, target.objs, aliasedRefs, parsed, ro)
		if eErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(eErr) {
				continue
			}
			return out, eErr
		}
		if ev.IsRange {
			rangeLogOpts := logEquiv
			rangeLogOpts.Operands = []string{opStr}
			rangeLogOpts.Pathspecs = slices.Clone(opts.Pathspecs)
			rangeLogOpts.Selector = sel
			rangeLogOpts.CommandPrefix = opts.CommandPrefix
			rangeLogOpts.IgnoreMissing = opts.IgnoreMissing
			rangeLogOpts.Disambiguate = opts.Disambiguate
			rangeLogOpts.DateParser = opts.DateParser
			rangeLogOpts.Tracking = opts.Tracking
			rangeLogOpts.OperationNames = opts.OperationNames
			rangeLogOpts.Events = opts.Events
			lRes, lErr := Log(ctx, target, rangeLogOpts)
			out.Notices = append(out.Notices, lRes.Notices...)
			if lErr != nil {
				return out, lErr
			}
			for i := range lRes.Commits {
				cmRec := lRes.Commits[i]
				out.Records = append(out.Records, ShowRecord{
					Operand: opStr,
					ID:      cmRec.ID,
					Kind:    object.KindCommit,
					Commit:  &cmRec,
				})
			}
			continue
		}
		rec, ok, iErr := inspectObject(cmp.Or(opStr, ev.Object.ID.String()), ev.Object.ID, 0)
		if iErr != nil {
			return out, iErr
		}
		if ok {
			out.Records = append(out.Records, rec)
		}
	}

	return out, nil
}

func buildShowCommitRecord(
	ctx context.Context,
	target Target,
	cm object.Commit,
	diffSel diff.Selector,
	decorations map[object.ID][]Decoration,
	notesList []loadedNotesRef,
	emptyTree object.Tree,
	prepDiff preparedCommitDiff,
	opts Options,
) (CommitRecord, bool, error) {
	parents, err := cm.Parents(ctx)
	if err != nil {
		return CommitRecord{}, false, err
	}
	pIDs := make([]object.ID, len(parents))
	for i, p := range parents {
		pIDs[i] = p.ID()
	}

	rec, err := populateCommitRecordMetadata(
		ctx,
		"Show",
		cm,
		pIDs,
		slices.Clone(pIDs),
		parents,
		nil,
		decorations,
		notesList,
		opts,
	)
	if err != nil {
		return CommitRecord{}, false, err
	}

	effDiffMerges, _ := resolveEffectiveDiffMerges(opts)
	diffSelActive := hasDiffSelection(opts.Pipeline)
	wantOutputDiff := opts.IncludeTreeDiff || opts.IncludeStat || opts.IncludePatch
	mergesNeedDiff := opts.DiffMerges == DiffMergesSeparate || opts.DiffMerges == DiffMergesFirstParent
	wantPatchAll := opts.IncludePatch
	wantPatchMerges := opts.IncludePatch || (mergesNeedDiff && !opts.IncludeTreeDiff && !opts.IncludeStat)
	isMerge := len(parents) > 1

	var comps []ParentComparison
	if (!isMerge && (wantOutputDiff || diffSelActive)) || (isMerge && (wantOutputDiff || mergesNeedDiff || diffSelActive) && effDiffMerges != DiffMergesOff) {
		tr, tErr := cm.Tree(ctx)
		if tErr != nil {
			return CommitRecord{}, false, tErr
		}
		switch len(parents) {
		case 0:
			if opts.ShowRoot {
				comp, cErr := compareTreesForCommit(ctx, target, emptyTree, tr, object.ID{}, true, diffSel, prepDiff, opts, opts.IncludeStat, wantPatchAll)
				if cErr != nil {
					return CommitRecord{}, false, cErr
				}
				comps = append(comps, comp)
			}
		case 1:
			pTree, ptErr := parents[0].Tree(ctx)
			if ptErr != nil {
				return CommitRecord{}, false, ptErr
			}
			comp, cErr := compareTreesForCommit(ctx, target, pTree, tr, parents[0].ID(), false, diffSel, prepDiff, opts, opts.IncludeStat, wantPatchAll)
			if cErr != nil {
				return CommitRecord{}, false, cErr
			}
			comps = append(comps, comp)
		default:
			var selParents []object.Commit
			switch effDiffMerges {
			case DiffMergesFirstParent:
				selParents = parents[:1]
			case DiffMergesSeparate:
				selParents = parents
			}
			for _, p := range selParents {
				pTree, ptErr := p.Tree(ctx)
				if ptErr != nil {
					return CommitRecord{}, false, ptErr
				}
				comp, cErr := compareTreesForCommit(ctx, target, pTree, tr, p.ID(), false, diffSel, prepDiff, opts, opts.IncludeStat, wantPatchMerges)
				if cErr != nil {
					return CommitRecord{}, false, cErr
				}
				comps = append(comps, comp)
			}
		}
	}

	if diffSelActive && !anyNonEmptyComparison(comps) {
		return CommitRecord{}, false, nil
	}
	if wantOutputDiff || (isMerge && mergesNeedDiff && effDiffMerges != DiffMergesOff) {
		rec.Comparisons = comps
	}

	return rec, true, nil
}
