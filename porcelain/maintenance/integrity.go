package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/worktree"
)

// LostFoundOptions configures explicit [WriteLostFound] execution.
type LostFoundOptions struct {
	Check fsck.Options
}

// DefaultLostFoundOptions returns standard [LostFoundOptions] running a full
// integrity check with history roots disabled.
func DefaultLostFoundOptions() LostFoundOptions {
	chk := fsck.DefaultOptions()
	chk.HistoryRoots = false
	return LostFoundOptions{
		Check: chk,
	}
}

// LostFoundFile describes one verified dangling object exported into
// `lost-found/commit/<id>` or `lost-found/other/<id>`.
type LostFoundFile struct {
	ID    object.ID
	Kind  object.Kind
	Path  string
	Bytes int
}

// LostFoundResult holds the completed [fsck.Report] and per-file publication
// outcomes of [WriteLostFound].
type LostFoundResult struct {
	Report      fsck.Report
	Written     []LostFoundFile
	Completed   []string
	Uncertain   []string
	Unattempted []string
}

// WriteLostFound runs a full object and connectivity integrity check with
// history roots disabled and, only after that examination completes, atomically
// publishes every verified dangling object into
// `<commonDir>/lost-found/commit/<id>` or `<commonDir>/lost-found/other/<id>`
// in unsigned ID order.
func WriteLostFound(ctx context.Context, target Target, opts LostFoundOptions) (LostFoundResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in WriteLostFound is misuse")
	}
	effFmt, err := target.validateNotEmpty("WriteLostFound")
	if err != nil {
		return LostFoundResult{}, err
	}

	if opts.Check.ConnectivityOnly {
		return LostFoundResult{}, &InvalidOptionsError{
			Operation: "WriteLostFound",
			Option:    "Check.ConnectivityOnly",
			Reason:    "lost-found export requires full object and connectivity checking",
		}
	}
	if vErr := fsck.ValidateOptions(opts.Check); vErr != nil {
		return LostFoundResult{}, &InvalidOptionsError{
			Operation: "WriteLostFound",
			Option:    "Check",
			Reason:    vErr.Error(),
			Cause:     vErr,
		}
	}
	chkOpts := opts.Check
	// Lost-found export requires full object and connectivity checking with
	// history roots disabled and dangling evaluation enabled independently of
	// diagnostic presentation toggles (`ReportDangling` / `ReportUnreachable`).
	chkOpts.CheckObjectIdentity = true
	chkOpts.CheckObjectContent = true
	chkOpts.CheckConnectivity = true
	chkOpts.HistoryRoots = false
	chkOpts.EvaluateDangling = true

	if !target.hasCommonTree() {
		return LostFoundResult{}, &InvalidOptionsError{
			Operation: "WriteLostFound",
			Option:    "CommonTree",
			Reason:    "lost-found export requires Target.WithCommonTree or a Repository with a common directory",
		}
	}
	if err := ctx.Err(); err != nil {
		return LostFoundResult{}, err
	}

	commonTree, closeTree, oErr := target.openCommonTree()
	if oErr != nil {
		return LostFoundResult{}, oErr
	}
	if closeTree {
		defer func() { _ = commonTree.Close() }()
	}

	var rep fsck.Report
	var checkErr error
	if target.repo != nil {
		rep, checkErr = fsck.CheckRepository(ctx, target.repo, chkOpts)
	} else {
		parts, pErr := buildFsckParts(ctx, effFmt, target)
		if pErr != nil {
			return LostFoundResult{}, pErr
		}
		rep, checkErr = fsck.Check(ctx, parts, chkOpts)
	}
	if checkErr != nil {
		res := LostFoundResult{Report: rep}
		if partial, _, ok := fsck.PartialReportFromError(checkErr); ok {
			res.Report = partial
		}
		return res, &LostFoundError{Result: res, Cause: checkErr}
	}

	res := LostFoundResult{Report: rep}
	for _, ph := range rep.Phases {
		switch ph.Phase {
		case fsck.PhaseObjectEnumeration, fsck.PhaseObjectIdentity, fsck.PhaseObjectContent, fsck.PhaseConnectivity:
			if ph.Status == fsck.PhaseBlocked || ph.Status == fsck.PhaseInterrupted {
				return res, &LostFoundError{
					Result: res,
					Cause: &object.CorruptError{
						Detail: fmt.Sprintf("integrity phase %s %s: %s", ph.Phase, ph.Status, ph.Detail),
					},
				}
			}
		}
	}

	dangling := slices.Clone(rep.VerifiedDangling)
	slices.SortFunc(dangling, func(a, b fsck.DanglingObject) int {
		return object.CompareID(a.ID, b.ID)
	})
	if len(dangling) == 0 {
		return res, nil
	}

	plannedPaths := make([]string, len(dangling))
	for i, d := range dangling {
		plannedPaths[i] = lostFoundRelPath(d.Kind, d.ID)
	}

	rawObjs := target.RawObjects()
	if rawObjs == nil {
		res.Unattempted = slices.Clone(plannedPaths)
		capErr := &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "WriteLostFound",
		}
		return res, &LostFoundError{Result: res, Cause: capErr}
	}

	for i, d := range dangling {
		relPath := plannedPaths[i]
		// Check cancellation before reading or publishing the next file.
		if err := ctx.Err(); err != nil {
			res.Unattempted = slices.Clone(plannedPaths[i:])
			return res, &LostFoundError{
				Path:   relPath,
				Result: res,
				Cause:  err,
			}
		}

		var payload []byte
		if d.Kind == object.KindBlob {
			obj, oErr := rawObjs.Object(ctx, d.ID)
			if oErr != nil {
				res.Unattempted = slices.Clone(plannedPaths[i:])
				return res, &LostFoundError{Path: relPath, Result: res, Cause: oErr}
			}
			rawBytes, rErr := object.ReadAll(ctx, obj)
			if rErr != nil {
				res.Unattempted = slices.Clone(plannedPaths[i:])
				return res, &LostFoundError{Path: relPath, Result: res, Cause: rErr}
			}
			payload = rawBytes
		} else {
			payload = []byte(d.ID.String() + "\n")
		}

		if err := ctx.Err(); err != nil {
			res.Unattempted = slices.Clone(plannedPaths[i:])
			return res, &LostFoundError{
				Path:   relPath,
				Result: res,
				Cause:  err,
			}
		}

		if pubErr := commonTree.PublishFile(ctx, relPath, payload, filetree.WriteOptions{CreateParents: true}); pubErr != nil {
			if errors.Is(pubErr, filetree.ErrOutcomeUnknown) {
				res.Uncertain = []string{relPath}
				if i+1 < len(plannedPaths) {
					res.Unattempted = slices.Clone(plannedPaths[i+1:])
				}
			} else {
				res.Unattempted = slices.Clone(plannedPaths[i:])
			}
			return res, &LostFoundError{
				Path:   relPath,
				Result: res,
				Cause:  pubErr,
			}
		}

		res.Written = append(res.Written, LostFoundFile{
			ID:    d.ID,
			Kind:  d.Kind,
			Path:  relPath,
			Bytes: len(payload),
		})
		res.Completed = append(res.Completed, relPath)
	}

	return res, nil
}

func lostFoundRelPath(kind object.Kind, id object.ID) string {
	if kind == object.KindCommit {
		return path.Join("lost-found", "commit", id.String())
	}
	return path.Join("lost-found", "other", id.String())
}

func buildFsckParts(ctx context.Context, effFmt object.Format, target Target) (fsck.Parts, error) {
	rawObjs := target.RawObjects()
	localReader := object.Reader(rawObjs)
	var altReaders []object.Reader
	if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](rawObjs); ok && spp != nil {
		altReaders = spp.AlternateObjectSources()
		if loc := spp.LocalObjectSource(); loc != nil {
			localReader = loc
		}
	}
	var promActive bool
	var promSrc promisor.Source
	if rawObjs != nil {
		if pcr, ok := object.UnwrapAs[promisor.ConfiguredReporter](rawObjs); ok && pcr != nil {
			promActive = pcr.PromisorConfigured()
		}
		if ps, ok := object.UnwrapAs[promisor.Source](rawObjs); ok && ps != nil {
			promSrc = ps
		}
	}
	var shallowSrc shallow.Source
	if rawObjs != nil {
		if ss, ok := object.UnwrapAs[shallow.Source](rawObjs); ok && ss != nil {
			shallowSrc = ss
		}
	}
	var refSrc reference.Source
	if rawRefs := target.RawReferences(); rawRefs != nil {
		var rErr error
		refSrc, rErr = resolveReferenceSource(effFmt, rawRefs, false, "WriteLostFound")
		if rErr != nil {
			return fsck.Parts{}, rErr
		}
	}
	var wtTargets []fsck.WorktreeTarget
	var seenWTs []*worktree.Worktree
	addWTTarget := func(wt *worktree.Worktree, isMain bool) {
		if wt == nil || slices.Contains(seenWTs, wt) {
			return
		}
		seenWTs = append(seenWTs, wt)
		var rawWTRefs reference.Source
		if wtRefs := wt.References(); wtRefs != nil {
			rawWTRefs = reference.RawView(wtRefs)
		}
		wtTargets = append(wtTargets, fsck.WorktreeTarget{
			ID:         wt.ID(),
			IsMain:     isMain,
			HeadRef:    wt.HeadRef(),
			References: rawWTRefs,
			Index:      wt.IndexStore(),
		})
	}
	if target.worktrees != nil {
		mainWT, mErr := target.mainWorktree(ctx)
		if mErr != nil {
			return fsck.Parts{}, mErr
		}
		addWTTarget(mainWT, true)
		linked, lErr := target.linkedWorktrees(ctx)
		if lErr != nil {
			return fsck.Parts{}, lErr
		}
		for _, lw := range linked {
			addWTTarget(lw, false)
		}
	}
	if target.wt != nil {
		addWTTarget(target.wt, len(wtTargets) == 0)
	}
	return fsck.Parts{
		Format:           effFmt,
		LocalObjects:     localReader,
		AlternateObjects: altReaders,
		References:       refSrc,
		Worktrees:        wtTargets,
		Shallow:          shallowSrc,
		Promisor:         promSrc,
		PromisorActive:   promActive,
	}, nil
}

// RepairOptions configures explicit derived-structure [Repair].
//
// Zero-value scalar fields carry literal false/0 semantics; at least one of
// `RebuildPackIndexes`, `RebuildMIDX`, `RebuildCommitGraph`, or
// `RebuildBitmaps` must be selected. Call [DefaultRepairOptions] for standard
// writer options.
type RepairOptions struct {
	RebuildPackIndexes bool
	PackStems          []string
	WriteReverseIndex  bool
	ObjectPolicy       object.Validator

	RebuildMIDX bool
	MIDX        midx.CandidateWriteOptions

	RebuildCommitGraph bool
	CommitGraph        CommitGraphWriteOptions

	RebuildBitmaps    bool
	BitmapPackStem    string
	PreferMIDXBitmap  bool
	Bitmap            bitmap.WriteOptions
	ScanTargetCommits bool
	ReadReverseIndex  bool
	IgnoreCorruptRev  bool

	HoldBound time.Duration
}

// DefaultRepairOptions returns standard [RepairOptions] with all four derived
// structures enabled, `.rev` generation enabled, non-split reachable
// commit-graph rebuild, and MIDX-preferred bitmap rebuild.
func DefaultRepairOptions() RepairOptions {
	cg := DefaultCommitGraphWriteOptions()
	cg.Selection = commitgraph.SelectReachable
	cg.Split = commitgraph.SplitNone
	return RepairOptions{
		RebuildPackIndexes: true,
		WriteReverseIndex:  true,
		RebuildMIDX:        true,
		MIDX: midx.CandidateWriteOptions{
			WriteReverseIndex:    true,
			GeometricSplitFactor: 2,
			NewLayerThreshold:    8,
		},
		RebuildCommitGraph: true,
		CommitGraph:        cg,
		RebuildBitmaps:     true,
		PreferMIDXBitmap:   true,
		Bitmap:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits:  true,
		ReadReverseIndex:   true,
		IgnoreCorruptRev:   true,
	}
}

// RepairResult summarizes the derived structures rebuilt, covered authoritative
// objects, file publications/retirements, and constituent writer summaries from
// [Repair].
type RepairResult struct {
	RebuiltPackIndexes []PackIndexRebuildResult
	MIDX               *midx.CandidateWriteResult
	CommitGraph        *CommitGraphWriteResult
	MIDXBitmap         *MIDXBitmapWriteResult
	PackBitmap         *PackBitmapWriteResult

	CoveredObjects  []object.ID
	WrittenFiles    []string
	RewrittenFiles  []string
	SupersededFiles []string
	RemovedFiles    []string
	RetainedFiles   []string
}

// Repair rebuilds selected derived structures (`.idx`/`.rev`, directory MIDX,
// commit-graph, and `.bitmap`) from authoritative kept objects under a single
// exclusive [gc.MaintenanceHold] from before the first authoritative read
// through the last durable publication.
func Repair(ctx context.Context, target Target, opts RepairOptions) (RepairResult, error) {
	if ctx == nil {
		panic("maintenance: nil context.Context in Repair is misuse")
	}
	effFmt, err := target.validateNotEmpty("Repair")
	if err != nil {
		return RepairResult{}, err
	}
	if !opts.RebuildPackIndexes && !opts.RebuildMIDX && !opts.RebuildCommitGraph && !opts.RebuildBitmaps {
		return RepairResult{}, &InvalidOptionsError{
			Operation: "Repair",
			Option:    "Scope",
			Reason:    "at least one derived structure must be selected for repair",
		}
	}
	if opts.HoldBound < 0 {
		return RepairResult{}, &InvalidOptionsError{
			Operation: "Repair",
			Option:    "HoldBound",
			Reason:    "hold bound must be non-negative",
		}
	}

	var cleanedStems []string
	if opts.RebuildPackIndexes && len(opts.PackStems) > 0 {
		stemSet := make(map[string]bool, len(opts.PackStems))
		for _, raw := range opts.PackStems {
			clean, sErr := validatePackStemOption("Repair", "PackStems", raw)
			if sErr != nil {
				return RepairResult{}, sErr
			}
			stemSet[clean] = true
		}
		cleanedStems = slices.Collect(maps.Keys(stemSet))
		slices.Sort(cleanedStems)
	}
	if opts.RebuildMIDX {
		mOpts := opts.MIDX
		mOpts.GeometricSplitFactor = cmp.Or(mOpts.GeometricSplitFactor, 2)
		mOpts.NewLayerThreshold = cmp.Or(mOpts.NewLayerThreshold, 8)
		if _, _, mErr := midx.ValidateCandidateWriteOptions(mOpts, "Repair.MIDX"); mErr != nil {
			return RepairResult{}, mErr
		}
	}
	if opts.RebuildCommitGraph {
		if cgErr := opts.CommitGraph.Validate(); cgErr != nil {
			return RepairResult{}, cgErr
		}
	}
	if opts.RebuildBitmaps {
		if opts.BitmapPackStem != "" {
			if _, sErr := validatePackStemOption("Repair", "BitmapPackStem", opts.BitmapPackStem); sErr != nil {
				return RepairResult{}, sErr
			}
		}
		if bErr := bitmap.ValidateWriteOptions(opts.Bitmap); bErr != nil {
			return RepairResult{}, bErr
		}
	}

	if err := ctx.Err(); err != nil {
		return RepairResult{}, err
	}

	locker, err := unwrapObjectCap[Locker](target, "maintenance.Locker", "Repair")
	if err != nil {
		return RepairResult{}, err
	}
	var idxRebuilder PackIndexRebuilder
	if opts.RebuildPackIndexes {
		idxRebuilder, err = unwrapObjectCap[PackIndexRebuilder](target, "maintenance.PackIndexRebuilder", "Repair")
		if err != nil {
			return RepairResult{}, err
		}
	}
	var midxHost MIDXHost
	if opts.RebuildMIDX {
		midxHost, err = unwrapObjectCap[MIDXHost](target, "maintenance.MIDXHost", "Repair")
		if err != nil {
			return RepairResult{}, err
		}
	}
	var cgWriter CommitGraphWriter
	if opts.RebuildCommitGraph {
		cgWriter, err = unwrapObjectCap[CommitGraphWriter](target, "maintenance.CommitGraphWriter", "Repair")
		if err != nil {
			return RepairResult{}, err
		}
	}
	var bmWriter BitmapWriter
	if opts.RebuildBitmaps {
		bmWriter, err = unwrapObjectCap[BitmapWriter](target, "maintenance.BitmapWriter", "Repair")
		if err != nil {
			return RepairResult{}, err
		}
	}

	var out RepairResult
	err = locker.HoldMaintenance(ctx, gc.LockExclusive, opts.HoldBound, func(heldCtx context.Context, hold gc.MaintenanceHold) error {
		// Phase 1: Pack-index (`.idx` / `.rev`) rebuild from authoritative `.pack` files.
		if opts.RebuildPackIndexes {
			stems := cleanedStems
			if len(stems) == 0 {
				var lErr error
				stems, lErr = idxRebuilder.ListPackFileStems(heldCtx)
				if lErr != nil {
					return lErr
				}
			}
			for _, stem := range stems {
				if cErr := heldCtx.Err(); cErr != nil {
					return cErr
				}
				reb, rErr := idxRebuilder.RebuildPackIndexHeld(heldCtx, stem, opts.WriteReverseIndex, opts.ObjectPolicy, hold)
				if rErr != nil {
					return rErr
				}
				out.RebuiltPackIndexes = append(out.RebuiltPackIndexes, reb)
				out.WrittenFiles = append(out.WrittenFiles, reb.WrittenPaths...)
				out.RewrittenFiles = append(out.RewrittenFiles, reb.RewrittenPaths...)
			}
		}

		// Phase 2: Directory MIDX rebuild.
		if opts.RebuildMIDX {
			if cErr := heldCtx.Err(); cErr != nil {
				return cErr
			}
			mOpts := opts.MIDX
			mOpts.GeometricSplitFactor = cmp.Or(mOpts.GeometricSplitFactor, 2)
			mOpts.NewLayerThreshold = cmp.Or(mOpts.NewLayerThreshold, 8)
			mRes, mErr := midxHost.WriteMIDXHeld(heldCtx, mOpts, hold)
			if mErr == nil {
				out.MIDX = &mRes
				out.WrittenFiles = append(out.WrittenFiles, mRes.WrittenPaths...)
				out.RemovedFiles = append(out.RemovedFiles, mRes.RemovedPaths...)
				out.RetainedFiles = append(out.RetainedFiles, mRes.RetainedPaths...)
			} else {
				var invMIDX *midx.InvalidOptionsError
				if errors.As(mErr, &invMIDX) && invMIDX.Field == "Packs" && len(mOpts.PackSubset) == 0 {
					retired, rErr := midxHost.RetireMIDXHeld(heldCtx, opts.HoldBound, hold)
					if rErr != nil {
						return rErr
					}
					out.RemovedFiles = append(out.RemovedFiles, retired...)
				} else {
					return mErr
				}
			}
		}

		// Phase 3: Commit-graph rebuild from authoritative objects.
		if opts.RebuildCommitGraph {
			if cErr := heldCtx.Err(); cErr != nil {
				return cErr
			}
			cgOpts := opts.CommitGraph
			cgOpts.IgnoreExisting = true
			if cgOpts.Selection == commitgraph.SelectReachable && len(cgOpts.Commits) == 0 && len(cgOpts.PackIndexes) == 0 {
				boundary, bErr := shallow.ResolveBoundary(heldCtx, effFmt, nil, target.RawObjects())
				if bErr != nil {
					return bErr
				}
				if len(boundary) == 0 && target.RawReferences() != nil {
					refScanner, ok := reference.UnwrapAs[reference.Scanner](target.RawReferences())
					if !ok || refScanner == nil {
						return &reference.CapabilityUnavailableError{
							Capability: "reference.Scanner",
							Subject:    "Repair.CommitGraph",
						}
					}
					tips, tErr := commitgraph.CollectReachableTips(heldCtx, refScanner, target.RawObjects())
					if tErr != nil {
						return tErr
					}
					cgOpts.Commits = tips
				}
			}
			cgRes, cgErr := cgWriter.WriteCommitGraphHeld(heldCtx, cgOpts, hold)
			if cgErr != nil {
				return cgErr
			}
			out.CommitGraph = &cgRes
			out.WrittenFiles = append(out.WrittenFiles, cgRes.Summary.Written...)
			out.SupersededFiles = append(out.SupersededFiles, cgRes.Summary.LeftForExpiry...)
			out.RemovedFiles = append(out.RemovedFiles, cgRes.Summary.Removed...)
		}

		// Phase 4: Bitmap rebuild.
		if opts.RebuildBitmaps {
			if cErr := heldCtx.Err(); cErr != nil {
				return cErr
			}
			boundary, bErr := shallow.ResolveBoundary(heldCtx, effFmt, nil, target.RawObjects())
			if bErr != nil {
				return bErr
			}
			if len(boundary) > 0 {
				if opts.BitmapPackStem != "" {
					return &bitmap.WritingRefusedError{
						Target: opts.BitmapPackStem,
						Reason: "shallow repository cannot build full-DAG reachability bitmaps",
					}
				}
				retiredBM, rErr := bmWriter.RetireBitmapsHeld(heldCtx, nil, false, hold)
				if rErr != nil {
					return rErr
				}
				out.RemovedFiles = append(out.RemovedFiles, retiredBM...)
			} else {
				buildOpts := opts.Bitmap
				if len(buildOpts.PseudoMergeGroups) > 0 && len(buildOpts.References) == 0 && target.RawReferences() != nil {
					refScanner, ok := reference.UnwrapAs[reference.Scanner](target.RawReferences())
					if !ok || refScanner == nil {
						return &reference.CapabilityUnavailableError{
							Capability: "reference.Scanner",
							Subject:    "Repair.Bitmaps",
						}
					}
					var refTips []bitmap.ReferenceTip
					if rErr := refScanner.Each(heldCtx, "", func(r reference.Ref) error {
						if !r.Broken && r.Value.IsDirect() && !r.Value.TargetID().IsNull() {
							refTips = append(refTips, bitmap.ReferenceTip{Name: r.Name, TargetID: r.Value.TargetID()})
						}
						return nil
					}); rErr != nil {
						return rErr
					}
					buildOpts.References = refTips
				}

				if opts.BitmapPackStem != "" {
					pRes, pErr := bmWriter.WritePackBitmapHeld(heldCtx, opts.BitmapPackStem, PackBitmapWriteOptions{
						Build:             buildOpts,
						ScanTargetCommits: opts.ScanTargetCommits,
						ReadReverseIndex:  opts.ReadReverseIndex,
						IgnoreCorruptRev:  opts.IgnoreCorruptRev,
					}, hold)
					if pErr != nil {
						return pErr
					}
					out.PackBitmap = &pRes
					out.WrittenFiles = append(out.WrittenFiles, pRes.Summary.Written...)
					out.RewrittenFiles = append(out.RewrittenFiles, pRes.Summary.Rewritten...)
					out.SupersededFiles = append(out.SupersededFiles, pRes.Summary.Superseded...)
				} else {
					wroteBM := false
					var keepBMPaths []string
					var keepActiveMIDXLayers bool
					if opts.PreferMIDXBitmap {
						mRes, mErr := bmWriter.WriteMIDXBitmapHeld(heldCtx, MIDXBitmapWriteOptions{
							Build:             buildOpts,
							ScanTargetCommits: opts.ScanTargetCommits,
						}, hold)
						if mErr == nil {
							out.MIDXBitmap = &mRes
							out.WrittenFiles = append(out.WrittenFiles, mRes.Summary.Written...)
							out.RewrittenFiles = append(out.RewrittenFiles, mRes.Summary.Rewritten...)
							out.SupersededFiles = append(out.SupersededFiles, mRes.Summary.Superseded...)
							keepBMPaths = []string{mRes.Path}
							keepActiveMIDXLayers = mRes.Incremental
							wroteBM = true
						} else {
							var wrRefused *bitmap.WritingRefusedError
							if !errors.As(mErr, &wrRefused) || wrRefused.Reason != "no active multi-pack-index present" {
								return mErr
							}
						}
					}

					if !wroteBM {
						stems, lErr := bmWriter.ListPackFileStems(heldCtx)
						if lErr != nil {
							return lErr
						}
						if len(stems) == 0 {
							// Valid loose-only (0-pack) repository: no pack or MIDX exists to bitmap.
						} else if len(stems) == 1 {
							pRes, pErr := bmWriter.WritePackBitmapHeld(heldCtx, stems[0], PackBitmapWriteOptions{
								Build:             buildOpts,
								ScanTargetCommits: opts.ScanTargetCommits,
								ReadReverseIndex:  opts.ReadReverseIndex,
								IgnoreCorruptRev:  opts.IgnoreCorruptRev,
							}, hold)
							if pErr != nil {
								return pErr
							}
							out.PackBitmap = &pRes
							out.WrittenFiles = append(out.WrittenFiles, pRes.Summary.Written...)
							out.RewrittenFiles = append(out.RewrittenFiles, pRes.Summary.Rewritten...)
							out.SupersededFiles = append(out.SupersededFiles, pRes.Summary.Superseded...)
							keepBMPaths = []string{pRes.Path}
							wroteBM = true
						} else {
							return &bitmap.WritingRefusedError{
								Target: "objects/pack",
								Reason: fmt.Sprintf("single-pack bitmap repair requires active MIDX or at most 1 local pack (found %d)", len(stems)),
							}
						}
					}

					retiredBM, rErr := bmWriter.RetireBitmapsHeld(heldCtx, keepBMPaths, keepActiveMIDXLayers, hold)
					if rErr != nil {
						return rErr
					}
					if len(retiredBM) > 0 {
						retiredSet := make(map[string]bool, len(retiredBM))
						for _, p := range retiredBM {
							retiredSet[p] = true
						}
						out.SupersededFiles = slices.DeleteFunc(out.SupersededFiles, func(p string) bool {
							return retiredSet[p]
						})
					}
					out.RemovedFiles = append(out.RemovedFiles, retiredBM...)
				}
			}
		}

		// Record authoritative covered local objects.
		covered, cErr := collectLocalCoveredObjects(heldCtx, target)
		if cErr != nil {
			return cErr
		}
		out.CoveredObjects = covered
		return nil
	})
	return out, err
}

func collectLocalCoveredObjects(ctx context.Context, target Target) ([]object.ID, error) {
	rawObjs := target.RawObjects()
	if rawObjs == nil {
		return nil, nil
	}
	scanReader := object.Reader(rawObjs)
	if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](rawObjs); ok && spp != nil {
		if loc := spp.LocalObjectSource(); loc != nil {
			scanReader = loc
		}
	}
	sc, ok := object.UnwrapAs[object.Scanner](scanReader)
	if !ok || sc == nil {
		return nil, nil
	}
	var ids []object.ID
	if err := sc.Each(ctx, func(id object.ID) error {
		ids = append(ids, id)
		return nil
	}); err != nil {
		return nil, err
	}
	return object.NormalizeIDSet(ids), nil
}
