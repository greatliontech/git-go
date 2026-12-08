package merge

import (
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/object"
)

type overlayPersister struct {
	ov *memOverlayReader
}

func (p overlayPersister) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		if o == nil {
			continue
		}
		p.ov.put(o)
		_ = object.WalkUnpersisted(ctx, p.ov, func(u object.Object) error {
			p.ov.put(u)
			return nil
		}, o)
	}
	return nil
}

// AMPatchTreeResult holds the outcome of applying a parsed [patch.Patch] to an
// [object.Tree] in memory with optional reconstructed-base three-way tree-merge
// fallback.
type AMPatchTreeResult struct {
	Clean          bool
	AlreadyApplied bool
	ThreeWayUsed   bool
	Tree           object.Tree
	BaseTree       object.Tree
	Report         *patch.ApplicationReport
	MergeResult    *TreeResult
	Reader         object.Reader
}

// DefaultAMTreeOptions returns standard [TreeOptions] for `am -3` reconstructed
// ancestor merges (`DetectRenames: true`, `DirectoryRenamesFalse`, and
// [DefaultTreeContentOptions]).
func DefaultAMTreeOptions() TreeOptions {
	opts := DefaultTreeOptions()
	opts.DirectoryRenames = DirectoryRenamesFalse
	return opts
}

// ApplyAMPatchToTree applies parsed to ourTree (or the empty tree when ourTree
// is nil) purely in memory, falling back to a reconstructed fake-ancestor
// three-way tree merge via [Trees] when direct application fails and
// `applyOpts.ThreeWay.Policy != patch.ThreeWayNone`.
func ApplyAMPatchToTree(
	ctx context.Context,
	objs object.Reader,
	format object.Format,
	ourTree object.Tree,
	parsed patch.Patch,
	applyOpts patch.ApplyOptions,
	mergeOpts TreeOptions,
	theirsLabel string,
) (AMPatchTreeResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ApplyAMPatchToTree is misuse")
	}
	if objs == nil {
		return AMPatchTreeResult{}, &InvalidMergeOptionsError{
			Option: "Objects",
			Reason: "object.Reader must not be nil",
		}
	}
	if !format.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			format = f.Format()
		} else if ourTree != nil && ourTree.Format().Valid() {
			format = ourTree.Format()
		}
	}
	if !format.Valid() {
		return AMPatchTreeResult{}, &InvalidMergeOptionsError{
			Option: "Format",
			Reason: "valid object hash format is required",
		}
	}

	ov := newMemOverlayReader(format, objs)
	pers := overlayPersister{ov: ov}

	if ourTree == nil {
		emptyTree, err := object.NewTree(ctx, format, nil)
		if err != nil {
			return AMPatchTreeResult{}, err
		}
		ourTree = ov.put(emptyTree).(object.Tree)
	} else {
		ourTree = object.BindReader(ourTree, ov).(object.Tree)
	}

	directOpts := applyOpts
	directOpts.Format = format
	directOpts.TargetProfile = patch.TargetCached
	directOpts.CheckOnly = false
	directOpts.ThreeWay.Policy = patch.ThreeWayNone

	rep, directErr := patch.Apply(ctx, patch.TreeTargetSource(ourTree, ov), ov, parsed, directOpts)
	if directErr == nil && rep.Clean() {
		inst, iErr := patch.InstallTree(ctx, format, ourTree, ov, pers, rep)
		if iErr != nil {
			return AMPatchTreeResult{}, iErr
		}
		bound := object.BindReader(inst.Tree, ov).(object.Tree)
		return AMPatchTreeResult{
			Clean:  true,
			Tree:   bound,
			Report: &rep,
			Reader: ov,
		}, nil
	}

	if directErr != nil && !errors.Is(directErr, patch.ErrPatchNotApplicable) {
		return AMPatchTreeResult{}, directErr
	}
	if directErr == nil {
		directErr = &patch.NotApplicableError{
			Condition: patch.ConditionHunkMismatch,
			Report:    &rep,
			Reason:    "patch contains rejected hunks",
		}
	}
	if applyOpts.ThreeWay.Policy == patch.ThreeWayNone {
		return AMPatchTreeResult{}, directErr
	}

	baseTree, bErr := buildFakeAncestorTree(ctx, ov, pers, format, ourTree, parsed, applyOpts)
	if bErr != nil {
		if errors.Is(bErr, context.Canceled) || errors.Is(bErr, context.DeadlineExceeded) {
			return AMPatchTreeResult{}, bErr
		}
		return AMPatchTreeResult{}, directErr
	}

	baseRep, baseApplyErr := patch.Apply(ctx, patch.TreeTargetSource(baseTree, ov), ov, parsed, directOpts)
	if baseApplyErr != nil || !baseRep.Clean() {
		if errors.Is(baseApplyErr, context.Canceled) || errors.Is(baseApplyErr, context.DeadlineExceeded) {
			return AMPatchTreeResult{}, baseApplyErr
		}
		return AMPatchTreeResult{}, directErr
	}
	theirInst, tErr := patch.InstallTree(ctx, format, baseTree, ov, pers, baseRep)
	if tErr != nil {
		return AMPatchTreeResult{}, tErr
	}

	effMerge := mergeOpts
	defContent := DefaultTreeContentOptions()
	if effMerge.Content.Algorithm == nil {
		effMerge.Content.Algorithm = defContent.Algorithm
	}
	if effMerge.Content.MarkerSize == 0 {
		effMerge.Content.MarkerSize = defContent.MarkerSize
	}
	if effMerge.OursLabel == "" {
		effMerge.OursLabel = "HEAD"
	}
	if effMerge.TheirsLabel == "" {
		if theirsLabel != "" {
			effMerge.TheirsLabel = theirsLabel
		} else {
			effMerge.TheirsLabel = "patch"
		}
	}
	if effMerge.BaseLabel == "" {
		effMerge.BaseLabel = "constructed fake ancestor"
	}

	mRes, mErr := Trees(ctx, ov, baseTree, ourTree, object.BindReader(theirInst.Tree, ov).(object.Tree), effMerge)
	if mErr != nil {
		return AMPatchTreeResult{}, mErr
	}
	if mRes.Tree != nil {
		_ = pers.Persist(ctx, mRes.Tree)
		mRes.Tree = object.BindReader(mRes.Tree, ov).(object.Tree)
	}
	alreadyApplied := mRes.Clean() && mRes.Tree != nil && mRes.Tree.ID() == ourTree.ID()
	return AMPatchTreeResult{
		Clean:          mRes.Clean(),
		AlreadyApplied: alreadyApplied,
		ThreeWayUsed:   true,
		Tree:           mRes.Tree,
		BaseTree:       object.BindReader(baseTree, ov).(object.Tree),
		Report:         &baseRep,
		MergeResult:    &mRes,
		Reader:         ov,
	}, nil
}

func buildFakeAncestorTree(
	ctx context.Context,
	ov *memOverlayReader,
	pers overlayPersister,
	format object.Format,
	ourTree object.Tree,
	parsed patch.Patch,
	applyOpts patch.ApplyOptions,
) (object.Tree, error) {
	var expanded []patch.FilePatch
	for _, fp := range parsed.Files {
		if fp.TypeChangeSplit && len(fp.SplitHalves) > 0 {
			expanded = append(expanded, fp.SplitHalves...)
		} else {
			expanded = append(expanded, fp)
		}
	}
	if applyOpts.Reverse {
		rev := make([]patch.FilePatch, len(expanded))
		for i := range expanded {
			cur := expanded[len(expanded)-1-i]
			cur.Diff.Old, cur.Diff.New = cur.Diff.New, cur.Diff.Old
			cur.OldAbbrev, cur.NewAbbrev = cur.NewAbbrev, cur.OldAbbrev
			cur.OldAbbrevLen, cur.NewAbbrevLen = cur.NewAbbrevLen, cur.OldAbbrevLen
			rev[i] = cur
		}
		expanded = rev
	}

	dirPrefix := cleanRelPrefix(applyOpts.Directory)
	pathPrefix := cleanRelPrefix(applyOpts.PathPrefix)

	seenPath := make(map[string]bool, len(expanded))
	var edits []object.TreeEdit
	for _, fp := range expanded {
		oldPath := joinRelPrefix(dirPrefix, fp.Diff.Old.Path)
		newPath := joinRelPrefix(dirPrefix, fp.Diff.New.Path)
		selPath := newPath
		if !fp.Diff.New.Present {
			selPath = oldPath
		}
		selected, selErr := patch.MatchSelectedPath(selPath, pathPrefix, applyOpts.Selection, applyOpts.GlobCompiler)
		if selErr != nil {
			return nil, selErr
		}
		if !selected {
			continue
		}

		if !fp.Diff.Old.Present || fp.Diff.Status == diff.StatusAdded {
			if newPath != "" {
				seenPath[newPath] = true
			}
			continue
		}
		if oldPath == "" || seenPath[oldPath] {
			continue
		}
		seenPath[oldPath] = true

		mode := fp.Diff.Old.Mode
		if mode == 0 {
			mode = fp.Diff.New.Mode
		}
		expectedKind := object.KindBlob
		if mode == object.ModeGitlink {
			expectedKind = object.KindCommit
		}

		id, resolvedMode, err := resolveFakeAncestorEntry(ctx, ov, format, ourTree, oldPath, mode, fp.Diff.Old.ID, fp.OldAbbrev, expectedKind)
		if err != nil {
			return nil, err
		}
		if resolvedMode == object.ModeGitlink {
			glEdit, gErr := object.NewGitlinkTreeEdit(format, oldPath, id)
			if gErr != nil {
				return nil, gErr
			}
			edits = append(edits, glEdit)
			continue
		}
		blobObj, oErr := ov.Object(ctx, id)
		if oErr != nil {
			return nil, oErr
		}
		if blobObj.Kind() != object.KindBlob {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindBlob,
				Actual:   blobObj.Kind(),
			}
		}
		blobEdit, eErr := object.NewTreeEdit(oldPath, resolvedMode, blobObj)
		if eErr != nil {
			return nil, eErr
		}
		edits = append(edits, blobEdit)
	}

	baseTree, err := object.ModifyTree(ctx, format, nil, edits...)
	if err != nil {
		return nil, err
	}
	if err := pers.Persist(ctx, baseTree); err != nil {
		return nil, err
	}
	return object.BindReader(baseTree, ov).(object.Tree), nil
}

func resolveFakeAncestorEntry(
	ctx context.Context,
	ov *memOverlayReader,
	format object.Format,
	ourTree object.Tree,
	oldPath string,
	mode object.Mode,
	explicitID object.ID,
	hexPrefix string,
	expectedKind object.Kind,
) (object.ID, object.Mode, error) {
	effMode := mode
	if effMode == 0 {
		if ourTree != nil {
			if ent, err := ourTree.Entry(ctx, oldPath); err == nil && ent.Mode() != object.ModeDir {
				effMode = ent.Mode()
			}
		}
		if effMode == 0 {
			effMode = object.ModeRegular
		}
	}

	if explicitID.IsSet() && !explicitID.IsNull() {
		return explicitID, effMode, nil
	}

	normPrefix := strings.ToLower(strings.TrimSpace(hexPrefix))
	if normPrefix != "" && strings.Trim(normPrefix, "0") != "" {
		id, err := resolvePrefixInOverlay(ctx, ov, format, normPrefix, expectedKind)
		if err != nil {
			return object.ID{}, 0, err
		}
		return id, effMode, nil
	}

	// Mode-only or pure rename patch lacking an `index` line: fall back to ourTree.
	if ourTree != nil {
		ent, err := ourTree.Entry(ctx, oldPath)
		if err == nil && ent.Mode() != object.ModeDir {
			if mode == 0 {
				effMode = ent.Mode()
			}
			return ent.TargetID(), effMode, nil
		}
	}
	return object.ID{}, 0, &object.MissingObjectError{}
}

func resolvePrefixInOverlay(
	ctx context.Context,
	ov *memOverlayReader,
	format object.Format,
	normPrefix string,
	expectedKind object.Kind,
) (object.ID, error) {
	if len(normPrefix) == format.HexSize() {
		id, err := object.ParseID(format, normPrefix)
		if err != nil {
			return object.ID{}, err
		}
		if expectedKind == object.KindCommit {
			return id, nil
		}
		if _, oErr := ov.Object(ctx, id); oErr != nil {
			return object.ID{}, oErr
		}
		return id, nil
	}

	var match object.ID
	matched := false
	for id, o := range ov.inMem {
		if o == nil || (expectedKind != object.KindInvalid && o.Kind() != expectedKind) {
			continue
		}
		if strings.HasPrefix(strings.ToLower(id.String()), normPrefix) {
			if matched && match != id {
				return object.ID{}, &object.AmbiguousPrefixError{Prefix: normPrefix}
			}
			match = id
			matched = true
		}
	}
	if ov.base != nil {
		baseID, bErr := object.ResolvePrefixKind(ctx, ov.base, normPrefix, expectedKind)
		if bErr == nil {
			if matched && match != baseID {
				return object.ID{}, &object.AmbiguousPrefixError{Prefix: normPrefix}
			}
			match = baseID
			matched = true
		} else if !errors.Is(bErr, object.ErrNotFound) {
			return object.ID{}, bErr
		}
	}
	if !matched {
		return object.ID{}, &object.MissingObjectError{}
	}
	return match, nil
}

func cleanRelPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return ""
	}
	var parts []string
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/")
}

func joinRelPrefix(prefix, rel string) string {
	if prefix == "" || rel == "" {
		return rel
	}
	return prefix + "/" + rel
}
