package stash

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

const (
	exportRootName      = "git stash"
	exportRootEmail     = "git@stash"
	exportRootTimestamp = int64(1000684800)
	exportMessagePrefix = "git stash: "
)

func readRawCommitMessage(ctx context.Context, c object.Commit) ([]byte, error) {
	cnt, err := c.Message(ctx)
	if err != nil {
		return nil, err
	}
	rc, err := cnt.Open(ctx)
	if err != nil {
		return nil, err
	}
	raw, rErr := io.ReadAll(rc)
	cErr := rc.Close()
	if rErr != nil {
		return nil, rErr
	}
	if cErr != nil {
		return nil, cErr
	}
	return raw, nil
}

// ExportOptions configures [Export].
type ExportOptions struct {
	Operands         []Selector
	TargetRef        reference.Name
	Encoding         string
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	DateParser       revparse.DateParser
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultExportOptions returns default [ExportOptions].
func DefaultExportOptions() ExportOptions {
	return ExportOptions{}
}

// ExportResult reports the exported chain tip, root, per-stash link commits,
// and optional target reference update of [Export].
type ExportResult struct {
	RootCommitID  object.ID
	TipCommitID   object.ID
	ExportedIDs   []object.ID
	LinkCommitIDs []object.ID
	PublishedIDs  []object.ID
	TargetRef     reference.Name
	RefUpdated    bool
	Notices       []string
	Steps         []StepRecord
}

// Export builds the canonical stash export chain without mutating `refs/stash`.
func Export(ctx context.Context, target Target, opts ExportOptions) (ExportResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Export is misuse")
	}
	if err := target.requireStores("Export"); err != nil {
		return ExportResult{}, err
	}
	persister, err := target.requirePersister("Export")
	if err != nil {
		return ExportResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return ExportResult{}, &InvalidOptionsError{
			Operation: "Export",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateStashIdentityHooks("Export", opts.IdentityResolver, opts.Clock); err != nil {
		return ExportResult{}, err
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return ExportResult{}, &InvalidOptionsError{
			Operation: "Export",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	var toRefName reference.Name
	if !opts.TargetRef.IsZero() {
		raw := opts.TargetRef.String()
		if raw == "HEAD" || !strings.HasPrefix(raw, "refs/") {
			return ExportResult{}, &InvalidOptionsError{
				Operation: "Export",
				Option:    "TargetRef",
				Value:     raw,
				Reason:    "TargetRef must be a valid full refs/* reference name",
			}
		}
		if opts.TargetRef == stashRefName {
			return ExportResult{}, &InvalidOptionsError{
				Operation: "Export",
				Option:    "TargetRef",
				Value:     raw,
				Reason:    "TargetRef must not overwrite refs/stash",
			}
		}
		toRefName = opts.TargetRef
	}
	var refStore reference.Store
	if !toRefName.IsZero() {
		var rErr error
		refStore, rErr = target.requireRefStore("Export")
		if rErr != nil {
			return ExportResult{}, rErr
		}
	}
	for _, opSel := range opts.Operands {
		if err := validateSelector("Export", target.format, opSel); err != nil {
			return ExportResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}
	var reflogIdent object.Identity
	if !toRefName.IsZero() {
		reflogIdent, err = resolveStashReflogIdentity(ctx, "Export", opts.Committer, opts.IdentityResolver, opts.Clock)
		if err != nil {
			return ExportResult{}, err
		}
	}

	// 1. Resolve stash selection list newest-first (or in caller operand order),
	//    then validate strict 2/3-parent topology (`I` parent == `H`, `U` parentless)
	//    on EVERY selected stash BEFORE building or persisting anything.
	var newestFirst []inspectedStash
	if len(opts.Operands) == 0 {
		_, _, entries, _, sErr := readStashStackSnapshot(ctx, target)
		if sErr != nil {
			return ExportResult{}, sErr
		}
		for _, e := range entries {
			sc, iErr := inspectStashCommits(ctx, "Export", target.objs, target.format, e.NewID, true)
			if iErr != nil {
				return ExportResult{}, iErr
			}
			newestFirst = append(newestFirst, sc)
		}
	} else {
		for _, opSel := range opts.Operands {
			sel, rErr := resolveSelection(ctx, target, "Export", opSel, opts.DateParser)
			if rErr != nil {
				return ExportResult{}, rErr
			}
			sc, iErr := inspectStashCommits(ctx, "Export", target.objs, target.format, sel.CommitID, true)
			if iErr != nil {
				return ExportResult{}, iErr
			}
			newestFirst = append(newestFirst, sc)
		}
	}

	// 2. Construct fixed root commit (`git stash <git@stash> 1000684800 +0000`,
	//    empty tree, no parents, empty message, selected encoding, no signature)!
	emptyTree, err := object.NewTree(ctx, target.format, nil)
	if err != nil {
		return ExportResult{}, err
	}
	var toPersist []object.Object
	toPersist = append(toPersist, emptyTree)

	rootActor := merge.ActorFromIdentity(object.Identity{
		Name:  exportRootName,
		Email: exportRootEmail,
		When:  object.RecordedTime{Seconds: exportRootTimestamp, OffsetMinutes: 0},
	})
	rootPrep, err := merge.PrepareCommit(ctx, target.objs, merge.PrepareCommitRequest{
		Format:            target.format,
		Tree:              emptyTree,
		Parents:           nil,
		Author:            rootActor,
		Committer:         rootActor,
		Message:           nil,
		CleanupMode:       merge.CleanupVerbatim,
		Encoding:          opts.Encoding,
		AllowEmpty:        true,
		AllowEmptyMessage: true,
	})
	if err != nil {
		return ExportResult{}, err
	}
	toPersist = append(toPersist, rootPrep.Commit)

	prevCommit := rootPrep.Commit
	var exportedIDs []object.ID
	var linkIDs []object.ID

	// 3. Reverse newest-first list to build oldest-first chain links!
	for i := len(newestFirst) - 1; i >= 0; i-- {
		sc := newestFirst[i]
		wAuthor, err := sc.wCommit.Author(ctx)
		if err != nil {
			return ExportResult{}, err
		}
		wCommitter, err := sc.wCommit.Committer(ctx)
		if err != nil {
			return ExportResult{}, err
		}
		rawWMsg, err := readRawCommitMessage(ctx, sc.wCommit)
		if err != nil {
			return ExportResult{}, err
		}
		// `"git stash: "` + complete stash message with LF appended ONLY when it lacks
		// a trailing LF!
		var linkMsg bytes.Buffer
		linkMsg.WriteString(exportMessagePrefix)
		linkMsg.Write(rawWMsg)
		if !bytes.HasSuffix(rawWMsg, []byte("\n")) {
			linkMsg.WriteByte('\n')
		}

		linkPrep, err := merge.PrepareCommit(ctx, target.objs, merge.PrepareCommitRequest{
			Format:            target.format,
			Tree:              emptyTree,
			Parents:           []object.Commit{prevCommit, sc.wCommit},
			Author:            merge.ActorFromIdentity(wAuthor),
			Committer:         merge.ActorFromIdentity(wCommitter),
			Message:           linkMsg.Bytes(),
			CleanupMode:       merge.CleanupVerbatim,
			Encoding:          opts.Encoding,
			AllowEmpty:        true,
			AllowEmptyMessage: true,
		})
		if err != nil {
			return ExportResult{}, err
		}
		toPersist = append(toPersist, linkPrep.Commit)
		prevCommit = linkPrep.Commit
		exportedIDs = append(exportedIDs, sc.wCommit.ID())
		linkIDs = append(linkIDs, linkPrep.Commit.ID())
	}

	// 4. Persist all constructed objects BEFORE optional reference update.
	if err := persister.Persist(ctx, toPersist...); err != nil {
		return ExportResult{}, err
	}
	publishedIDs := make([]object.ID, len(toPersist))
	for i, o := range toPersist {
		publishedIDs[i] = o.ID()
	}

	out := ExportResult{
		RootCommitID:  rootPrep.Commit.ID(),
		TipCommitID:   prevCommit.ID(),
		ExportedIDs:   exportedIDs,
		LinkCommitIDs: linkIDs,
		PublishedIDs:  publishedIDs,
		TargetRef:     toRefName,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "Export", "publish-export-chain", out.TipCommitID.String())

	if !toRefName.IsZero() {
		var lockTimeout opt.Val[time.Duration]
		if opts.LockWaitBound > 0 {
			lockTimeout = opt.Of(opts.LockWaitBound)
		}
		updCtx := reflog.WithLogMetadata(ctx, reflogIdent, "")
		if target.wt != nil {
			updCtx = worktree.WithOwnUpdate(updCtx, target.wt)
		}
		res, uErr := refStore.Update(updCtx, reference.Batch{
			Updates: []reference.Update{{
				Name:    toRefName,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(out.TipCommitID),
				NoDeref: true,
			}},
			LockTimeout: lockTimeout,
		})
		if uErr != nil {
			return out, &PhaseFailureError{
				Operation:    "Export",
				Phase:        "update-target-ref",
				PublishedIDs: slices.Clone(out.PublishedIDs),
				Steps:        slices.Clone(out.Steps),
				Cause:        uErr,
			}
		}
		out.RefUpdated = len(res.Outcomes) > 0 && res.Outcomes[0].Applied
		recordCompletedStep(ctx, opts.Events, &out.Steps, "Export", "update-target-ref", toRefName.String())
	}

	return out, nil
}

// ImportEntryRecord reports the per-entry outcome of [Import].
type ImportEntryRecord struct {
	LinkCommitID  object.ID
	StashCommitID object.ID
	Message       string
	Stored        bool
	Coalesced     bool
}

// ImportOptions configures [Import].
type ImportOptions struct {
	Revision         string
	TipRef           reference.Name
	CommitID         object.ID
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	DateParser       revparse.DateParser
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultImportOptions returns default [ImportOptions].
func DefaultImportOptions() ImportOptions {
	return ImportOptions{}
}

// ImportResult reports the validated and stored entries of [Import].
type ImportResult struct {
	RootCommitID    object.ID
	TipCommitID     object.ID
	Unchanged       bool
	ImportedEntries []ImportEntryRecord
	UnattemptedIDs  []object.ID
	Notices         []string
	Steps           []StepRecord
}

// Import validates an entire exported stash commit chain from tip to the fixed
// export root BEFORE modifying `refs/stash`, then reverses the validated list
// and stores each stash oldest-first using each stash's own commit message.
func Import(ctx context.Context, target Target, opts ImportOptions) (ImportResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Import is misuse")
	}
	if err := target.requireStores("Import"); err != nil {
		return ImportResult{}, err
	}
	if err := target.requireReflogBatchUpdater("Import"); err != nil {
		return ImportResult{}, err
	}
	tipSources := 0
	if opts.Revision != "" {
		tipSources++
	}
	if !opts.TipRef.IsZero() {
		tipSources++
	}
	if opts.CommitID.IsSet() {
		tipSources++
	}
	if tipSources > 1 {
		return ImportResult{}, &InvalidOptionsError{
			Operation: "Import",
			Option:    "TipRef",
			Reason:    "at most one of Revision, TipRef, or CommitID may be set",
		}
	}
	if tipSources == 0 {
		return ImportResult{}, &InvalidOptionsError{
			Operation: "Import",
			Option:    "Revision",
			Reason:    "Revision, TipRef, or CommitID is required",
		}
	}
	if err := validateStashIdentityHooks("Import", opts.IdentityResolver, opts.Clock); err != nil {
		return ImportResult{}, err
	}
	if opts.Committer != nil && opts.Committer.When != nil && opts.Committer.When.Seconds < 1 {
		return ImportResult{}, &InvalidOptionsError{
			Operation: "Import",
			Option:    "Committer.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.LockWaitBound < 0 {
		return ImportResult{}, &InvalidOptionsError{
			Operation: "Import",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if opts.CommitID.IsSet() {
		if opts.CommitID.IsNull() {
			return ImportResult{}, &InvalidOptionsError{
				Operation: "Import",
				Option:    "CommitID",
				Value:     opts.CommitID.String(),
				Reason:    "CommitID must not be null",
			}
		}
		if opts.CommitID.Format() != target.format {
			return ImportResult{}, &object.FormatMismatchError{
				Expected: target.format,
				Actual:   opts.CommitID.Format(),
			}
		}
	}
	if !opts.TipRef.IsZero() {
		if _, rErr := reference.NewName(opts.TipRef.String()); rErr != nil {
			return ImportResult{}, &InvalidOptionsError{
				Operation: "Import",
				Option:    "TipRef",
				Value:     opts.TipRef.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return ImportResult{}, err
	}

	var tipID object.ID
	headName := target.HeadRef()
	switch {
	case opts.CommitID.IsSet():
		tipID = opts.CommitID
	case !opts.TipRef.IsZero():
		res, rErr := reference.Resolve(ctx, target.refs, opts.TipRef)
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return ImportResult{}, &PreconditionFailedError{
				Operation: "Import",
				Check:     "resolve-import-tip",
				Subject:   opts.TipRef.String(),
				Reason:    fmt.Sprintf("tip reference %q does not resolve to a commit", opts.TipRef),
				Cause:     rErr,
			}
		}
		tipID = res.ID
	case opts.Revision == headName.String():
		res, rErr := reference.Resolve(ctx, target.refs, headName)
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return ImportResult{}, &PreconditionFailedError{
				Operation: "Import",
				Check:     "resolve-import-tip",
				Subject:   opts.Revision,
				Reason:    fmt.Sprintf("revision %q does not resolve to a commit", opts.Revision),
				Cause:     rErr,
			}
		}
		tipID = res.ID
	default:
		rOpts := revparse.DefaultResolveOptions()
		rOpts.Disambiguate = revision.HintCommittish
		rOpts.History = target.historySource()
		rOpts.Tracking = target.tracking
		rOpts.DateParser = opts.DateParser
		res, rErr := revparse.Resolve(ctx, target.objs, target.aliasedRefs(), target.format, opts.Revision, rOpts)
		if rErr != nil {
			return ImportResult{}, &PreconditionFailedError{
				Operation: "Import",
				Check:     "resolve-import-tip",
				Subject:   opts.Revision,
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.IsRange {
			return ImportResult{}, &InvalidOptionsError{
				Operation: "Import",
				Option:    "Revision",
				Value:     opts.Revision,
				Reason:    "Revision must resolve to a single commit, not a range",
			}
		}
		tipID = res.Object.ID
	}

	rawTip, err := target.objs.Object(ctx, tipID)
	if err != nil {
		return ImportResult{}, err
	}
	peeledTip, err := revision.PeelNonTag(ctx, object.BindReader(rawTip, target.objs))
	if err != nil {
		return ImportResult{}, err
	}
	tipCommit, ok := peeledTip.(object.Commit)
	if !ok {
		return ImportResult{}, &InvalidStashError{
			Operation: "Import",
			ID:        tipID,
			Check:     "tip-kind",
			Reason:    fmt.Sprintf("expected commit, got %s", peeledTip.Kind()),
		}
	}
	tipCommit = object.BindReader(tipCommit, target.objs).(object.Commit)

	emptyTree, err := object.NewTree(ctx, target.format, nil)
	if err != nil {
		return ImportResult{}, err
	}
	emptyTreeID := emptyTree.ID()

	type validatedLink struct {
		linkID  object.ID
		stash   inspectedStash
		message string
	}
	var newestFirstLinks []validatedLink
	seenLinks := make(map[object.ID]bool)
	cur := tipCommit
	var rootID object.ID

	// Phase 1: Validate ENTIRE first-parent chain up to export root BEFORE any
	// stack write!
	for {
		if err := ctx.Err(); err != nil {
			return ImportResult{}, err
		}
		if seenLinks[cur.ID()] {
			return ImportResult{}, &InvalidStashError{
				Operation: "Import",
				ID:        cur.ID(),
				Check:     "cycle",
				Reason:    "cycle in export chain",
			}
		}
		seenLinks[cur.ID()] = true

		tr, tErr := cur.Tree(ctx)
		if tErr != nil {
			return ImportResult{}, tErr
		}
		if tr.ID() != emptyTreeID {
			return ImportResult{}, &InvalidStashError{
				Operation: "Import",
				ID:        cur.ID(),
				Check:     "empty-tree",
				Reason:    fmt.Sprintf("export commit %s must have the empty tree, got %s", cur.ID(), tr.ID()),
			}
		}

		parents, pErr := cur.Parents(ctx)
		if pErr != nil {
			return ImportResult{}, pErr
		}
		if len(parents) == 0 {
			// Root check: parentless, empty tree (checked above), author & committer both
			// `git stash <git@stash> 1000684800 +0000`, independent of root message or
			// extra headers!
			auth, aErr := cur.Author(ctx)
			if aErr != nil {
				return ImportResult{}, aErr
			}
			comm, cErr := cur.Committer(ctx)
			if cErr != nil {
				return ImportResult{}, cErr
			}
			if !matchesExportRootIdentity(auth) || !matchesExportRootIdentity(comm) {
				return ImportResult{}, &InvalidStashError{
					Operation: "Import",
					ID:        cur.ID(),
					Check:     "root-identity",
					Reason:    "root commit does not match fixed git stash export root identity/timestamp",
				}
			}
			rootID = cur.ID()
			break
		}
		if len(parents) != 2 {
			return ImportResult{}, &InvalidStashError{
				Operation: "Import",
				ID:        cur.ID(),
				Check:     "link-parents",
				Reason:    fmt.Sprintf("nonroot export commit must have 2 parents, got %d", len(parents)),
			}
		}

		rawLinkMsg, mErr := readRawCommitMessage(ctx, cur)
		if mErr != nil {
			return ImportResult{}, mErr
		}
		if !bytes.HasPrefix(rawLinkMsg, []byte(exportMessagePrefix)) {
			return ImportResult{}, &InvalidStashError{
				Operation: "Import",
				ID:        cur.ID(),
				Check:     "link-message-prefix",
				Reason:    fmt.Sprintf("nonroot export commit %s lacks %q message prefix", cur.ID(), exportMessagePrefix),
			}
		}

		stashCandID := parents[1].ID()
		sc, sErr := inspectStashCommits(ctx, "Import", target.objs, target.format, stashCandID, true)
		if sErr != nil {
			return ImportResult{}, sErr
		}
		rawStashMsg, smErr := readRawCommitMessage(ctx, sc.wCommit)
		if smErr != nil {
			return ImportResult{}, smErr
		}
		newestFirstLinks = append(newestFirstLinks, validatedLink{
			linkID:  cur.ID(),
			stash:   sc,
			message: string(rawStashMsg),
		})

		cur = object.BindReader(parents[0], target.objs).(object.Commit)
	}

	out := ImportResult{
		RootCommitID: rootID,
		TipCommitID:  tipCommit.ID(),
	}
	if len(newestFirstLinks) == 0 {
		out.Unchanged = true
		return out, nil
	}

	// Phase 2: Store validated stashes oldest-first!
	committer, err := resolveStashReflogIdentity(ctx, "Import", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return ImportResult{}, err
	}
	for i := len(newestFirstLinks) - 1; i >= 0; i-- {
		vl := newestFirstLinks[i]
		if err := ctx.Err(); err != nil {
			for j := i; j >= 0; j-- {
				out.UnattemptedIDs = append(out.UnattemptedIDs, newestFirstLinks[j].stash.wCommit.ID())
			}
			return out, &PhaseFailureError{
				Operation:   "Import",
				Phase:       "store-imported-stash",
				StackStored: len(out.ImportedEntries) > 0,
				Steps:       slices.Clone(out.Steps),
				Cause:       err,
			}
		}

		changed, _, sErr := storeStashOnStack(
			ctx,
			target,
			vl.stash.wCommit.ID(),
			committer,
			vl.message,
			false,
			opts.LockWaitBound,
			opts.Events,
			"Import",
			&out.Steps,
		)
		if sErr != nil {
			for j := i - 1; j >= 0; j-- {
				out.UnattemptedIDs = append(out.UnattemptedIDs, newestFirstLinks[j].stash.wCommit.ID())
			}
			return out, &PhaseFailureError{
				Operation:     "Import",
				Phase:         "store-imported-stash",
				StashCommitID: vl.stash.wCommit.ID(),
				StackStored:   len(out.ImportedEntries) > 0,
				Steps:         slices.Clone(out.Steps),
				Cause:         sErr,
			}
		}
		out.ImportedEntries = append(out.ImportedEntries, ImportEntryRecord{
			LinkCommitID:  vl.linkID,
			StashCommitID: vl.stash.wCommit.ID(),
			Message:       vl.message,
			Stored:        changed,
			Coalesced:     !changed,
		})
	}

	anyStored := false
	for _, rec := range out.ImportedEntries {
		if rec.Stored {
			anyStored = true
			break
		}
	}
	out.Unchanged = !anyStored
	return out, nil
}

func matchesExportRootIdentity(id object.Identity) bool {
	return id.Name == exportRootName &&
		id.Email == exportRootEmail &&
		id.When.Seconds == exportRootTimestamp &&
		id.When.OffsetMinutes == 0
}
