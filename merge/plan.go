package merge

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

// DefaultMaxLabelLength is the default maximum byte length (`234`) of a
// generated `rebase-merges` label name (`255 - len(".lock") - 16`).
const DefaultMaxLabelLength = 234

// OmissionReason classifies why a commit in the planned walk range was omitted
// from the emitted sequence instructions.
type OmissionReason string

const (
	// OmitAlreadyUpstream indicates that the commit's stable patch ID matched an
	// upstream-only commit on `upstream...branch` (or `onto...branch` under `--root`).
	OmitAlreadyUpstream OmissionReason = "already_upstream"
	// OmitInitiallyEmpty indicates an originally empty commit omitted because
	// KeepInitialEmpty was false.
	OmitInitiallyEmpty OmissionReason = "initially_empty"
)

// OmittedCommit records a commit excluded during sequence planning along with
// its omission reason and any matching upstream commit ID.
type OmittedCommit struct {
	ID         object.ID
	Reason     OmissionReason
	MatchingID object.ID
}

// BranchDecoration binds a local branch reference name (such as
// `refs/heads/topic`) to its current commit tip for `rebase-merges` label
// naming and `--update-refs` placeholder insertion.
type BranchDecoration struct {
	Ref    reference.Name
	Target object.ID
}

// PlanSequenceRequest configures pure in-memory rebase sequence planning
// ([PlanSequence]) with zero storage writes or `git config` key lookups.
type PlanSequenceRequest struct {
	Branch             object.Commit
	BranchRef          reference.Name
	Upstream           object.Commit
	Onto               object.Commit
	Root               bool
	KeepBase           bool
	ForkPoint          bool
	UpstreamHistory    []reflog.Entry
	RebaseMerges       bool
	RebaseCousins      bool
	Autosquash         bool
	Reapply            bool
	KeepInitialEmpty   bool
	UpdateRefs         bool
	ExecCommands       [][]byte
	AbbreviateCommands bool
	AbbrevLen          int
	Abbreviator        object.IDAbbreviator
	MaxLabelLength     int
	CommentPrefix      string
	LocalBranches      []BranchDecoration
	CheckedOutRefs     []reference.Name
	CommitResolver     CommitResolver
	// Identity, clock, and encoding inputs used only when Root && Onto == nil
	// builds a synthetic squash-onto commit.
	Author           *Actor
	Committer        *Actor
	IdentityResolver IdentityResolver
	Clock            object.Clock
	Encoding         string
	RepairUTF8       bool
	Strategy         Strategy
}

// DefaultPlanSequenceRequest returns standard [PlanSequenceRequest] defaults
// (`KeepInitialEmpty: true`, `MaxLabelLength: 234`, `CommentPrefix: "#"`).
func DefaultPlanSequenceRequest() PlanSequenceRequest {
	return PlanSequenceRequest{
		KeepInitialEmpty: true,
		MaxLabelLength:   DefaultMaxLabelLength,
		CommentPrefix:    "#",
		Strategy:         OrtStrategy(StrategyNameOrt),
	}
}

// DefaultKeepBasePlanRequest returns [DefaultPlanSequenceRequest] configured
// for `--keep-base` (`KeepBase: true`, `Reapply: true`, `ForkPoint: false`).
func DefaultKeepBasePlanRequest() PlanSequenceRequest {
	req := DefaultPlanSequenceRequest()
	req.KeepBase = true
	req.Reapply = true
	req.ForkPoint = false
	return req
}

// SequencePlanResult holds the completed output of [PlanSequence].
type SequencePlanResult struct {
	Todo                TodoSheet
	CanonicalTodoBytes  []byte
	Instructions        []Instruction
	OriginalIDs         []object.ID
	BranchExpectation   *reference.Expectation
	UpdateRefTargets    map[reference.Name]object.ID
	Onto                object.Commit
	ForkPointCommit     object.Commit
	SyntheticOntoCommit object.Commit
	SyntheticOntoTree   object.Tree
	EncodingRepaired    bool
	Omitted             []OmittedCommit
	Strategy            Strategy
	Shallow             bool
	PromisedCuts        []revision.PromisedCut
}

// PlanSequence computes a rebase sequence plan and canonical todo sheet over
// narrow read-only capabilities without mutating object or reference storage.
func PlanSequence(
	ctx context.Context,
	objs object.Reader,
	req PlanSequenceRequest,
) (SequencePlanResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PlanSequence is misuse")
	}
	// 1. Upfront option validation BEFORE context cancellation or reads.
	if objs == nil {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Objects",
			Reason:   "object.Reader must not be nil",
		}
	}
	var format object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
		format = f.Format()
	}
	if req.Branch == nil {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Branch",
			Reason:   "branch commit must not be nil",
		}
	}
	if err := admitCommitArg(objs, req.Branch, &format, "Branch"); err != nil {
		return SequencePlanResult{}, err
	}
	if !req.Root && req.Upstream == nil {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Upstream",
			Reason:   "upstream commit is required when Root is false",
		}
	}
	if req.Upstream != nil {
		if err := admitCommitArg(objs, req.Upstream, &format, "Upstream"); err != nil {
			return SequencePlanResult{}, err
		}
	}
	if req.Onto != nil {
		if err := admitCommitArg(objs, req.Onto, &format, "Onto"); err != nil {
			return SequencePlanResult{}, err
		}
	}
	if req.Root && req.ForkPoint {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "ForkPoint",
			Reason:   "cannot combine Root and ForkPoint",
		}
	}
	if req.KeepBase && (req.Onto != nil || req.Root) {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "KeepBase",
			Reason:   "cannot combine KeepBase with explicit Onto or Root",
		}
	}
	if req.RebaseCousins && !req.RebaseMerges {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "RebaseCousins",
			Reason:   "RebaseCousins requires RebaseMerges",
		}
	}
	if req.MaxLabelLength < 0 {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "MaxLabelLength",
			Reason:   fmt.Sprintf("MaxLabelLength must be nonnegative, got %d", req.MaxLabelLength),
		}
	}
	if req.AbbrevLen != 0 && (req.AbbrevLen < 4 || req.AbbrevLen > format.HexSize()) {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "AbbrevLen",
			Reason:   fmt.Sprintf("AbbrevLen must be 0 or in [4, %d]", format.HexSize()),
		}
	}
	commentPrefix := req.CommentPrefix
	if commentPrefix == "" {
		commentPrefix = "#"
	}
	if err := ValidateCommentPrefix(commentPrefix); err != nil {
		return SequencePlanResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "CommentPrefix",
			Reason:   err.Error(),
			Cause:    err,
		}
	}
	for i, cmd := range req.ExecCommands {
		if len(bytes.TrimSpace(cmd)) == 0 || bytes.ContainsRune(cmd, '\n') {
			return SequencePlanResult{}, &InvalidSequenceError{
				Position: i,
				Input:    "ExecCommands",
				Reason:   "exec command must be non-empty and must not contain LF",
			}
		}
	}
	resolvedStrategy := req.Strategy
	if resolvedStrategy != nil {
		if resolvedStrategy.Name() == "" {
			return SequencePlanResult{}, &InvalidMergeOptionsError{
				Option: "Strategy",
				Reason: "strategy name must not be empty",
			}
		}
		if ns, ok := resolvedStrategy.(namedStrategyFunc); ok && ns.fn == nil {
			return SequencePlanResult{}, &InvalidMergeOptionsError{
				Option: "Strategy",
				Value:  ns.name,
				Reason: fmt.Sprintf("strategy %q has nil implementation", ns.name),
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return SequencePlanResult{}, err
	}

	branch := bindRealCommitIfUnbound(req.Branch, objs)
	var upstream object.Commit
	if req.Upstream != nil {
		upstream = bindRealCommitIfUnbound(req.Upstream, objs)
	}
	var explicitOnto object.Commit
	if req.Onto != nil {
		explicitOnto = bindRealCommitIfUnbound(req.Onto, objs)
	}

	var res SequencePlanResult
	res.Strategy = resolvedStrategy
	if !req.BranchRef.IsZero() {
		exp := reference.ExpectID(branch.ID())
		res.BranchExpectation = &exp
	}

	// 2. Resolve KeepBase, Synthetic SquashOnto, and ForkPoint boundaries.
	onto := explicitOnto
	if req.KeepBase {
		mb, mbErr := revision.MergeBases(ctx, upstream, branch)
		if mbErr != nil {
			return SequencePlanResult{}, mbErr
		}
		res.Shallow = res.Shallow || mb.Shallow
		res.PromisedCuts = append(res.PromisedCuts, mb.PromisedCuts...)
		if len(mb.Bases) != 1 {
			return SequencePlanResult{}, &InvalidSequenceError{
				Position: -1,
				Input:    "KeepBase",
				Reason:   fmt.Sprintf("keep-base requires a unique merge base between upstream and branch, got %d", len(mb.Bases)),
			}
		}
		onto = bindRealCommitIfUnbound(mb.Bases[0], objs)
	} else if req.Root {
		if explicitOnto == nil {
			synthCommit, synthTree, repaired, sErr := buildSyntheticSquashOnto(ctx, format, req)
			if sErr != nil {
				return SequencePlanResult{}, sErr
			}
			res.SyntheticOntoCommit = synthCommit
			res.SyntheticOntoTree = synthTree
			res.EncodingRepaired = repaired
			onto = synthCommit
		}
	} else if onto == nil {
		onto = upstream
	}
	res.Onto = onto

	var excludes []object.Commit
	var leftBoundary object.Commit
	if req.Root {
		if explicitOnto != nil {
			excludes = append(excludes, explicitOnto)
			leftBoundary = explicitOnto
		}
	} else {
		excludes = append(excludes, upstream)
		leftBoundary = upstream
		if req.ForkPoint {
			fp, shallowFP, cutsFP, fpErr := discoverForkPoint(ctx, objs, branch, upstream, req.UpstreamHistory)
			if fpErr != nil {
				return SequencePlanResult{}, fpErr
			}
			res.Shallow = res.Shallow || shallowFP
			res.PromisedCuts = append(res.PromisedCuts, cutsFP...)
			if fp != nil {
				res.ForkPointCommit = fp
				if fp.ID() != upstream.ID() {
					excludes = append(excludes, fp)
				}
			}
		}
	}

	// 3. Walk selected commits in reversed topological order.
	walkOpts := revision.DefaultWalkOptions()
	walkOpts.Order = revision.OrderTopological
	walkOpts.Reverse = true
	if !req.RebaseMerges {
		walkOpts.MaxParents = opt.Of(1)
	}

	var selected []object.Commit
	wRep, err := revision.Walk(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{branch},
		Excludes: excludes,
		Options:  walkOpts,
	}, func(ent revision.WalkEntry) error {
		selected = append(selected, bindRealCommitIfUnbound(ent.Commit, objs))
		return nil
	})
	if err != nil {
		return SequencePlanResult{}, err
	}
	res.Shallow = res.Shallow || wRep.Shallow
	res.PromisedCuts = append(res.PromisedCuts, wRep.PromisedCuts...)

	// 4. Compute stable patch-ID omission against left-only side of
	// leftBoundary...branch unless Reapply.
	upstreamPatchMap := make(map[object.ID]object.ID) // patchID -> upstream commit ID
	if !req.Reapply && leftBoundary != nil && len(selected) > 0 {
		leftOpts := revision.DefaultWalkOptions()
		leftOpts.Order = revision.OrderTopological
		leftOpts.MaxParents = opt.Of(1)
		leftRep, lErr := revision.Walk(ctx, revision.WalkDefinition{
			Starts:   []object.Commit{leftBoundary},
			Excludes: []object.Commit{branch},
			Options:  leftOpts,
		}, func(ent revision.WalkEntry) error {
			c := bindRealCommitIfUnbound(ent.Commit, objs)
			pid, defined, pErr := patch.ComputeCommitPatchID(ctx, c, nil)
			if pErr != nil {
				return pErr
			}
			if defined && !pid.IsNull() {
				if _, exists := upstreamPatchMap[pid]; !exists {
					upstreamPatchMap[pid] = c.ID()
				}
			}
			return nil
		})
		if lErr != nil {
			return SequencePlanResult{}, lErr
		}
		res.Shallow = res.Shallow || leftRep.Shallow
		res.PromisedCuts = append(res.PromisedCuts, leftRep.PromisedCuts...)
	}

	emptyTreeObj, err := object.NewTree(ctx, format, nil)
	if err != nil {
		return SequencePlanResult{}, err
	}
	emptyTreeID := emptyTreeObj.ID()

	metas := make([]planCommitMeta, len(selected))
	metaByID := make(map[object.ID]*planCommitMeta, len(selected))

	for i, c := range selected {
		parents, pErr := c.Parents(ctx)
		if pErr != nil {
			return SequencePlanResult{}, object.AttachSourceErrorID(c.ID(), pErr)
		}
		boundParents := make([]object.Commit, len(parents))
		for j, par := range parents {
			boundParents[j] = bindRealCommitIfUnbound(par, objs)
		}
		subj, mErr := readNormalizedCommitSubject(ctx, c)
		if mErr != nil {
			return SequencePlanResult{}, mErr
		}

		origEmpty := false
		if len(boundParents) <= 1 {
			cTree, tErr := c.Tree(ctx)
			if tErr != nil {
				return SequencePlanResult{}, object.AttachSourceErrorID(c.ID(), tErr)
			}
			parTreeID := emptyTreeID
			if len(boundParents) == 1 {
				pTree, ptErr := boundParents[0].Tree(ctx)
				if ptErr != nil {
					return SequencePlanResult{}, object.AttachSourceErrorID(boundParents[0].ID(), ptErr)
				}
				parTreeID = pTree.ID()
			}
			origEmpty = cTree.ID() == parTreeID
		}

		omitted := false
		if !origEmpty && len(boundParents) <= 1 && len(upstreamPatchMap) > 0 {
			pid, defined, pidErr := patch.ComputeCommitPatchID(ctx, c, nil)
			if pidErr != nil {
				return SequencePlanResult{}, pidErr
			}
			if defined && !pid.IsNull() {
				if matchID, hit := upstreamPatchMap[pid]; hit {
					omitted = true
					res.Omitted = append(res.Omitted, OmittedCommit{
						ID:         c.ID(),
						Reason:     OmitAlreadyUpstream,
						MatchingID: matchID,
					})
				}
			}
		}
		if !omitted && origEmpty && !req.KeepInitialEmpty {
			omitted = true
			res.Omitted = append(res.Omitted, OmittedCommit{
				ID:     c.ID(),
				Reason: OmitInitiallyEmpty,
			})
		}

		metas[i] = planCommitMeta{
			commit:          c,
			parents:         boundParents,
			subject:         subj,
			originallyEmpty: origEmpty,
			omitted:         omitted,
		}
		metaByID[c.ID()] = &metas[i]
	}

	abbrevMap := make(map[object.ID]string)
	abbrevID := func(id object.ID) (string, error) {
		if s, ok := abbrevMap[id]; ok {
			return s, nil
		}
		if req.Abbreviator != nil {
			s, aErr := req.Abbreviator.AbbreviateID(ctx, id)
			if aErr != nil {
				return "", aErr
			}
			abbrevMap[id] = s
			return s, nil
		}
		hex := strings.ToLower(id.String())
		if req.AbbrevLen >= 4 && req.AbbrevLen < len(hex) {
			s := hex[:req.AbbrevLen]
			abbrevMap[id] = s
			return s, nil
		}
		abbrevMap[id] = hex
		return hex, nil
	}

	// Build eligible update-refs map per commit ID.
	checkedOutSet := make(map[reference.Name]bool, len(req.CheckedOutRefs)+1)
	if !req.BranchRef.IsZero() {
		checkedOutSet[req.BranchRef] = true
	}
	for _, co := range req.CheckedOutRefs {
		checkedOutSet[co] = true
	}
	updateRefsByTarget := make(map[object.ID][]reference.Name)
	eligibleUpdateRefs := make(map[reference.Name]object.ID)
	res.UpdateRefTargets = make(map[reference.Name]object.ID)
	if req.UpdateRefs {
		for _, dec := range req.LocalBranches {
			if dec.Ref.IsZero() || checkedOutSet[dec.Ref] {
				continue
			}
			if !strings.HasPrefix(dec.Ref.String(), "refs/heads/") {
				continue
			}
			if m, ok := metaByID[dec.Target]; ok && m != nil {
				updateRefsByTarget[dec.Target] = append(updateRefsByTarget[dec.Target], dec.Ref)
				eligibleUpdateRefs[dec.Ref] = dec.Target
			}
		}
	}

	var sheet TodoSheet
	var extAbbrevs map[object.ID]string
	if req.RebaseMerges && len(metas) > 0 {
		sheet, extAbbrevs, err = buildRebaseMergesSheet(ctx, objs, format, metas, onto, req, commentPrefix, abbrevID, updateRefsByTarget)
		if err != nil {
			return SequencePlanResult{}, err
		}
		for id, s := range extAbbrevs {
			abbrevMap[id] = s
		}
	} else {
		sheet = buildLinearRebaseSheet(metas, updateRefsByTarget, res.SyntheticOntoCommit != nil)
	}

	// Transform order: 1. update-ref already inserted above before autosquash; 2.
	// autosquash; 3. exec insertion after autosquash!
	if req.Autosquash {
		sheet, err = applyAutosquashSheetTransform(ctx, sheet, req.CommitResolver)
		if err != nil {
			return SequencePlanResult{}, err
		}
	}
	if len(req.ExecCommands) > 0 {
		sheet = insertExecSheetTransform(sheet, req.ExecCommands)
	}

	for _, ins := range sheet.Instructions {
		if ins.Kind == InstUpdateRef {
			if targetID, ok := eligibleUpdateRefs[ins.Ref]; ok {
				res.UpdateRefTargets[ins.Ref] = targetID
			}
		}
		if ins.Commit != nil {
			if _, aErr := abbrevID(ins.Commit.ID()); aErr != nil {
				return SequencePlanResult{}, aErr
			}
			switch ins.Kind {
			case InstPick, InstReword, InstEdit, InstSquash, InstFixup, InstMerge:
				res.OriginalIDs = append(res.OriginalIDs, ins.Commit.ID())
			}
		}
		for _, mt := range ins.MergeTargets {
			if mt.Commit != nil {
				if _, aErr := abbrevID(mt.Commit.ID()); aErr != nil {
					return SequencePlanResult{}, aErr
				}
			}
		}
	}

	fmtOpts := FormatTodoOptions{
		Kind:               SequenceRebase,
		AbbreviateCommands: req.AbbreviateCommands,
		AbbrevLen:          req.AbbrevLen,
		AbbrevByID:         abbrevMap,
		CommentPrefix:      commentPrefix,
		PreserveRaw:        len(sheet.Lines) > 0,
	}
	res.CanonicalTodoBytes = FormatTodo(sheet, fmtOpts)
	res.Todo = sheet
	res.Instructions = slices.Clone(sheet.Instructions)
	return res, nil
}

func buildSyntheticSquashOnto(
	ctx context.Context,
	format object.Format,
	req PlanSequenceRequest,
) (object.Commit, object.Tree, bool, error) {
	emptyTree, err := object.NewTree(ctx, format, nil)
	if err != nil {
		return nil, nil, false, err
	}
	author, err := resolveActorIdentity(ctx, req.Author, IdentityAuthor, req.IdentityResolver, req.Clock)
	if err != nil {
		return nil, nil, false, err
	}
	committer, err := resolveActorIdentity(ctx, req.Committer, IdentityCommitter, req.IdentityResolver, req.Clock)
	if err != nil {
		return nil, nil, false, err
	}
	repaired := false
	if req.RepairUTF8 && IsUTF8CommitEncoding(req.Encoding) {
		nameBytes, c1 := RepairUTF8Bytes([]byte(author.Name))
		emailBytes, c2 := RepairUTF8Bytes([]byte(author.Email))
		cNameBytes, c3 := RepairUTF8Bytes([]byte(committer.Name))
		cEmailBytes, c4 := RepairUTF8Bytes([]byte(committer.Email))
		author.Name = string(nameBytes)
		author.Email = string(emailBytes)
		committer.Name = string(cNameBytes)
		committer.Email = string(cEmailBytes)
		repaired = c1 || c2 || c3 || c4
	}
	spec := object.CommitSpec{
		Tree:      emptyTree,
		Author:    author,
		Committer: committer,
		Message:   object.NewBytesContent(nil),
	}
	if !IsUTF8CommitEncoding(req.Encoding) {
		spec.Encoding = opt.Of(req.Encoding)
	}
	c, err := object.NewCommit(ctx, format, spec)
	if err != nil {
		return nil, nil, false, err
	}
	return c, emptyTree, repaired, nil
}

func discoverForkPoint(
	ctx context.Context,
	objs object.Reader,
	branch object.Commit,
	upstream object.Commit,
	history []reflog.Entry,
) (object.Commit, bool, []revision.PromisedCut, error) {
	var candidateIDs []object.ID
	seen := make(map[object.ID]bool)
	addID := func(id object.ID) {
		if id.IsSet() && !id.IsNull() && !seen[id] {
			seen[id] = true
			candidateIDs = append(candidateIDs, id)
		}
	}
	// History from reflog.Reader is newest-first; collect oldest old value and all new values!
	for i := len(history) - 1; i >= 0; i-- {
		if i == len(history)-1 {
			addID(history[i].OldID)
		}
		addID(history[i].NewID)
	}

	var candidates []object.Commit
	for _, id := range candidateIDs {
		obj, err := objs.Object(ctx, id)
		if err != nil {
			continue
		}
		if c, ok := obj.(object.Commit); ok {
			candidates = append(candidates, bindRealCommitIfUnbound(c, objs))
		}
	}
	// Fall back to current upstream tip as sole candidate.
	if len(candidates) == 0 {
		candidates = []object.Commit{upstream}
	}

	mb, err := revision.MergeBasesMany(ctx, branch, candidates...)
	if err != nil {
		return nil, false, nil, err
	}
	if len(mb.Bases) == 1 {
		soleID := mb.Bases[0].ID()
		for _, cand := range candidates {
			if cand.ID() == soleID {
				return bindRealCommitIfUnbound(mb.Bases[0], objs), mb.Shallow, mb.PromisedCuts, nil
			}
		}
	}
	return nil, mb.Shallow, mb.PromisedCuts, nil
}

type planCommitMeta struct {
	commit          object.Commit
	parents         []object.Commit
	subject         string
	originallyEmpty bool
	omitted         bool
}

func buildLinearRebaseSheet(
	metas []planCommitMeta,
	updateRefsByTarget map[object.ID][]reference.Name,
	tipUnborn bool,
) TodoSheet {
	var sheet TodoSheet
	sheet.Kind = SequenceRebase
	addInst := func(ins Instruction) {
		idx := len(sheet.Instructions)
		sheet.Instructions = append(sheet.Instructions, ins)
		sheet.Lines = append(sheet.Lines, TodoLine{
			HasInstruction: true,
			InstructionIdx: idx,
		})
	}
	for _, m := range metas {
		if !m.omitted {
			addInst(Instruction{
				Kind:            InstPick,
				Commit:          m.commit,
				Subject:         m.subject,
				OriginallyEmpty: m.originallyEmpty,
			})
			tipUnborn = false
		}
		if !tipUnborn {
			for _, uRef := range updateRefsByTarget[m.commit.ID()] {
				addInst(Instruction{
					Kind: InstUpdateRef,
					Ref:  uRef,
				})
				sheet.Lines = append(sheet.Lines, TodoLine{Raw: []byte("\n")})
			}
		}
	}
	return sheet
}

type labelAllocator struct {
	format         object.Format
	maxLabelLen    int
	commit2label   map[object.ID]string
	extAbbrevs     map[object.ID]string
	usedLowerNames map[string]bool
	abbrevFn       func(object.ID) (string, error)
}

func newLabelAllocator(format object.Format, maxLen int, abbrevFn func(object.ID) (string, error)) *labelAllocator {
	if maxLen <= 0 {
		maxLen = DefaultMaxLabelLength
	}
	return &labelAllocator{
		format:         format,
		maxLabelLen:    maxLen,
		commit2label:   make(map[object.ID]string),
		extAbbrevs:     make(map[object.ID]string),
		usedLowerNames: make(map[string]bool),
		abbrevFn:       abbrevFn,
	}
}

func (la *labelAllocator) bindExact(id object.ID, name string) {
	la.commit2label[id] = name
	la.usedLowerNames[strings.ToLower(name)] = true
}

func isFullHexOID(s string, hexLen int) bool {
	if len(s) != hexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// sanitizeLabel converts rawLabel into a valid UTF-8 single-component reference
// label bounded to maxBytes bytes at rune boundaries: Unicode letters and
// digits are preserved, runs of non-alphanumeric runes or invalid UTF-8 bytes
// collapse to a single '-', and leading/trailing '-' are omitted.
func sanitizeLabel(rawLabel string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(rawLabel), maxBytes))
	needDash := false
	for i := 0; i < len(rawLabel); {
		r, w := utf8.DecodeRuneInString(rawLabel[i:])
		i += w
		if r == utf8.RuneError && w == 1 {
			if b.Len() > 0 {
				needDash = true
			}
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			extra := w
			if needDash {
				extra++
			}
			if b.Len()+extra > maxBytes {
				break
			}
			if needDash {
				b.WriteByte('-')
				needDash = false
			}
			b.WriteRune(r)
		} else if b.Len() > 0 {
			needDash = true
		}
	}
	return b.String()
}

// allocateExternal computes and records a collision-free object-ID abbreviation
// for an out-of-range commit without registering a synthetic label in
// commit2label.
func (la *labelAllocator) allocateExternal(id object.ID) (string, error) {
	if existing, ok := la.extAbbrevs[id]; ok {
		return existing, nil
	}
	short, err := la.abbrevFn(id)
	if err != nil {
		return "", err
	}
	full := strings.ToLower(id.String())
	cand := short
	for n := len(short) + 1; la.usedLowerNames[strings.ToLower(cand)] && n <= len(full); n++ {
		cand = full[:n]
	}
	la.extAbbrevs[id] = cand
	la.usedLowerNames[strings.ToLower(cand)] = true
	return cand, nil
}

// allocateLabel assigns a unique sanitized label for an in-range commit.
func (la *labelAllocator) allocateLabel(id object.ID, rawLabel string) (string, error) {
	if existing, ok := la.commit2label[id]; ok {
		return existing, nil
	}
	base := sanitizeLabel(rawLabel, la.maxLabelLen)
	if base == "" {
		short, err := la.abbrevFn(id)
		if err != nil {
			return "", err
		}
		base = "rev-" + short
	}
	finalLabel := base
	if isFullHexOID(base, la.format.HexSize()) || la.usedLowerNames[strings.ToLower(base)] {
		for k := 2; ; k++ {
			cand := fmt.Sprintf("%s-%d", base, k)
			if !la.usedLowerNames[strings.ToLower(cand)] {
				finalLabel = cand
				break
			}
		}
	}
	la.bindExact(id, finalLabel)
	return finalLabel, nil
}

func extractMergeSubjectName(subject string) string {
	if after, ok := strings.CutPrefix(subject, "Merge "); ok {
		if q1 := strings.IndexByte(after, '\''); q1 >= 0 {
			if q2 := strings.IndexByte(after[q1+1:], '\''); q2 >= 0 {
				return after[q1+1 : q1+1+q2]
			}
		}
	}
	return subject
}

type mergePlanBuilder struct {
	objs               object.Reader
	metas              []planCommitMeta
	req                PlanSequenceRequest
	commentPrefix      string
	labels             *labelAllocator
	decorations        map[object.ID]string
	metaIndex          map[object.ID]int
	instByCommit       map[object.ID]Instruction
	updateRefsByTarget map[object.ID][]reference.Name
	branchTips         []object.Commit
	emitted            map[object.ID]bool
	sheet              TodoSheet
}

func (b *mergePlanBuilder) appendInst(ins Instruction) {
	ins.RawLine = nil
	idx := len(b.sheet.Instructions)
	b.sheet.Instructions = append(b.sheet.Instructions, ins)
	b.sheet.Lines = append(b.sheet.Lines, TodoLine{
		HasInstruction: true,
		InstructionIdx: idx,
	})
}

func (b *mergePlanBuilder) appendRawLine(s string) {
	b.sheet.Lines = append(b.sheet.Lines, TodoLine{Raw: []byte(s)})
}

func (b *mergePlanBuilder) isUnbornInRange(id object.ID) bool {
	if (b.req.Root && b.req.Onto != nil) || (!b.req.Root && b.req.RebaseCousins) {
		return false
	}
	if _, ok := b.metaIndex[id]; !ok {
		return false
	}
	cur := id
	for {
		idx, inRange := b.metaIndex[cur]
		if !inRange {
			return b.req.Root && b.req.Onto == nil && b.req.RebaseCousins
		}
		if !b.metas[idx].omitted {
			return false
		}
		if len(b.metas[idx].parents) == 0 {
			return true
		}
		cur = b.metas[idx].parents[0].ID()
	}
}

func (b *mergePlanBuilder) planCommitInstructions() error {
	for i := range b.metas {
		m := &b.metas[i]
		if m.omitted {
			continue
		}
		if len(m.parents) <= 1 {
			b.instByCommit[m.commit.ID()] = Instruction{
				Kind:            InstPick,
				Commit:          m.commit,
				Subject:         m.subject,
				OriginallyEmpty: m.originallyEmpty,
			}
			continue
		}

		fallbackName := extractMergeSubjectName(m.subject)
		targets := make([]Target, 0, len(m.parents)-1)
		for _, secParent := range m.parents[1:] {
			pid := secParent.ID()
			if _, inRange := b.metaIndex[pid]; !inRange || b.isUnbornInRange(pid) {
				if _, err := b.labels.allocateExternal(pid); err != nil {
					return err
				}
				targets = append(targets, Target{Commit: secParent})
				continue
			}
			seed := fallbackName
			if decName, hasDec := b.decorations[pid]; hasDec {
				seed = decName
			}
			b.branchTips = append(b.branchTips, secParent)
			lbl, err := b.labels.allocateLabel(pid, seed)
			if err != nil {
				return err
			}
			targets = append(targets, Target{Label: lbl})
		}
		b.instByCommit[m.commit.ID()] = Instruction{
			Kind:         InstMerge,
			MergeFlag:    FlagReuseCommit,
			Commit:       m.commit,
			MergeTargets: targets,
			Subject:      m.subject,
		}
	}
	return nil
}

func (b *mergePlanBuilder) markSharedAncestors() error {
	parentRefCount := make(map[object.ID]int, len(b.metas))
	for i := range b.metas {
		for _, par := range b.metas[i].parents {
			pid := par.ID()
			if _, inRange := b.metaIndex[pid]; !inRange {
				continue
			}
			parentRefCount[pid]++
			if parentRefCount[pid] == 2 && !b.isUnbornInRange(pid) {
				if _, err := b.labels.allocateLabel(pid, "branch-point"); err != nil {
					return err
				}
			}
		}
	}
	if len(b.metas) > 0 {
		b.branchTips = append(b.branchTips, b.metas[len(b.metas)-1].commit)
	}
	return nil
}

func (b *mergePlanBuilder) emitResetForBoundary(ctx context.Context, boundary object.Commit) (tipUnborn bool, err error) {
	ontoIsUnborn := b.req.Root && b.req.Onto == nil
	rootWithOnto := b.req.Root && b.req.Onto != nil
	if boundary == nil || b.isUnbornInRange(boundary.ID()) {
		if b.req.RebaseCousins || rootWithOnto {
			b.appendInst(Instruction{Kind: InstReset, Label: "onto"})
			return ontoIsUnborn, nil
		}
		b.appendInst(Instruction{Kind: InstReset, NewRoot: true})
		return true, nil
	}

	if lbl, hasLabel := b.labels.commit2label[boundary.ID()]; hasLabel {
		if lbl == "onto" {
			b.appendInst(Instruction{Kind: InstReset, Label: "onto"})
			return false, nil
		}
		var subj string
		if idx, inRange := b.metaIndex[boundary.ID()]; inRange {
			subj = b.metas[idx].subject
		} else {
			bc := bindRealCommitIfUnbound(boundary, b.objs)
			subj, err = readNormalizedCommitSubject(ctx, bc)
			if err != nil {
				return false, err
			}
		}
		b.appendInst(Instruction{Kind: InstReset, Label: lbl, Subject: subj})
		return false, nil
	}

	if b.req.RebaseCousins {
		b.appendInst(Instruction{Kind: InstReset, Label: "onto"})
		return ontoIsUnborn, nil
	}
	if _, err := b.labels.allocateExternal(boundary.ID()); err != nil {
		return false, err
	}
	extCommit := bindRealCommitIfUnbound(boundary, b.objs)
	subj, err := readNormalizedCommitSubject(ctx, extCommit)
	if err != nil {
		return false, err
	}
	b.appendInst(Instruction{Kind: InstReset, Commit: extCommit, Subject: subj})
	return false, nil
}

func (b *mergePlanBuilder) emitBranchChain(ctx context.Context, tip object.Commit) error {
	if b.emitted[tip.ID()] {
		return nil
	}
	b.appendRawLine("\n")
	if lbl, ok := b.labels.commit2label[tip.ID()]; ok {
		b.appendRawLine(fmt.Sprintf("%s Branch %s\n", b.commentPrefix, lbl))
	}

	var chain []object.Commit
	var boundary object.Commit
	cur := tip
	for {
		idx, inRange := b.metaIndex[cur.ID()]
		if !inRange || b.emitted[cur.ID()] {
			boundary = cur
			break
		}
		chain = append(chain, cur)
		if len(b.metas[idx].parents) == 0 {
			boundary = nil
			break
		}
		cur = b.metas[idx].parents[0]
	}
	slices.Reverse(chain)

	tipUnborn, err := b.emitResetForBoundary(ctx, boundary)
	if err != nil {
		return err
	}
	for _, c := range chain {
		cid := c.ID()
		if ins, ok := b.instByCommit[cid]; ok {
			b.appendInst(CloneInstruction(ins))
			tipUnborn = false
		}
		if !tipUnborn {
			for _, uRef := range b.updateRefsByTarget[cid] {
				b.appendInst(Instruction{Kind: InstUpdateRef, Ref: uRef})
				b.appendRawLine("\n")
			}
			if lbl, ok := b.labels.commit2label[cid]; ok {
				b.appendInst(Instruction{Kind: InstLabel, Label: lbl})
			}
		}
		b.emitted[cid] = true
	}
	return nil
}

func buildRebaseMergesSheet(
	ctx context.Context,
	objs object.Reader,
	format object.Format,
	metas []planCommitMeta,
	onto object.Commit,
	req PlanSequenceRequest,
	commentPrefix string,
	abbrevFn func(object.ID) (string, error),
	updateRefsByTarget map[object.ID][]reference.Name,
) (TodoSheet, map[object.ID]string, error) {
	labels := newLabelAllocator(format, req.MaxLabelLength, abbrevFn)
	// Always reserve "onto" because buildRebaseMergesSheet emits `label onto` unconditionally.
	labels.usedLowerNames["onto"] = true
	leftBoundary := req.Upstream
	if req.Root {
		leftBoundary = onto
	}
	if leftBoundary != nil && (!req.Root || req.Onto != nil) {
		mbs, err := revision.MergeBases(ctx, bindRealCommitIfUnbound(leftBoundary, objs), bindRealCommitIfUnbound(req.Branch, objs))
		if err != nil {
			return TodoSheet{}, nil, err
		}
		if len(mbs.Bases) > 0 {
			labels.bindExact(mbs.Bases[0].ID(), "onto")
		}
	}
	if onto != nil && (!req.Root || req.Onto != nil) {
		labels.bindExact(onto.ID(), "onto")
	}

	decorations := make(map[object.ID]string, len(req.LocalBranches))
	for _, dec := range req.LocalBranches {
		if _, exists := decorations[dec.Target]; !exists {
			decorations[dec.Target] = strings.TrimPrefix(dec.Ref.String(), "refs/heads/")
		}
	}

	metaIndex := make(map[object.ID]int, len(metas))
	for i := range metas {
		metaIndex[metas[i].commit.ID()] = i
	}

	b := &mergePlanBuilder{
		objs:               objs,
		metas:              metas,
		req:                req,
		commentPrefix:      commentPrefix,
		labels:             labels,
		decorations:        decorations,
		metaIndex:          metaIndex,
		instByCommit:       make(map[object.ID]Instruction, len(metas)),
		updateRefsByTarget: updateRefsByTarget,
		emitted:            make(map[object.ID]bool, len(metas)),
		sheet:              TodoSheet{Kind: SequenceRebase},
	}

	if err := b.planCommitInstructions(); err != nil {
		return TodoSheet{}, nil, err
	}
	if err := b.markSharedAncestors(); err != nil {
		return TodoSheet{}, nil, err
	}

	b.appendInst(Instruction{Kind: InstLabel, Label: "onto"})
	for _, tip := range b.branchTips {
		if err := b.emitBranchChain(ctx, tip); err != nil {
			return TodoSheet{}, nil, err
		}
	}

	return b.sheet, labels.extAbbrevs, nil
}

func parseAutosquashPrefixes(subject string) (cmd InstructionKind, flag FixupFlag, target string, matched bool) {
	s := subject
	firstKind := InstructionKind("")
	var firstFlag FixupFlag
	for {
		switch {
		case strings.HasPrefix(s, "fixup! "):
			if firstKind == "" {
				firstKind = InstFixup
				firstFlag = FixupPlain
			}
			s = strings.TrimLeft(s[len("fixup! "):], " \t")
		case strings.HasPrefix(s, "squash! "):
			if firstKind == "" {
				firstKind = InstSquash
			}
			s = strings.TrimLeft(s[len("squash! "):], " \t")
		case strings.HasPrefix(s, "amend! "):
			if firstKind == "" {
				firstKind = InstFixup
				firstFlag = FixupReplaceMessage
			}
			s = strings.TrimLeft(s[len("amend! "):], " \t")
		default:
			if firstKind == "" || s == "" {
				return "", 0, "", false
			}
			return firstKind, firstFlag, s, true
		}
	}
}

type sheetItem struct {
	raw     []byte
	isNoop  bool
	hasInst bool
	inst    Instruction
}

func unpackSheetItems(sheet TodoSheet) []sheetItem {
	if len(sheet.Lines) == 0 {
		items := make([]sheetItem, len(sheet.Instructions))
		for i, ins := range sheet.Instructions {
			cp := CloneInstruction(ins)
			cp.RawLine = nil
			items[i] = sheetItem{hasInst: true, inst: cp}
		}
		return items
	}
	items := make([]sheetItem, len(sheet.Lines))
	for i, ln := range sheet.Lines {
		if ln.HasInstruction && ln.InstructionIdx >= 0 && ln.InstructionIdx < len(sheet.Instructions) {
			cp := CloneInstruction(sheet.Instructions[ln.InstructionIdx])
			cp.RawLine = nil
			items[i] = sheetItem{hasInst: true, inst: cp}
		} else {
			items[i] = sheetItem{raw: bytes.Clone(ln.Raw), isNoop: ln.IsNoop}
		}
	}
	return items
}

func packSheetItems(kind SequenceKind, items []sheetItem) TodoSheet {
	var out TodoSheet
	out.Kind = kind
	out.Lines = make([]TodoLine, 0, len(items))
	for _, it := range items {
		if it.hasInst {
			idx := len(out.Instructions)
			out.Instructions = append(out.Instructions, it.inst)
			out.Lines = append(out.Lines, TodoLine{
				HasInstruction: true,
				InstructionIdx: idx,
			})
		} else {
			out.Lines = append(out.Lines, TodoLine{
				Raw:    it.raw,
				IsNoop: it.isNoop,
			})
		}
	}
	return out
}

// applyAutosquashSheetTransform rearranges `fixup!`, `squash!`, and `amend!`
// picks after their target commit's existing chain while preserving comment and
// blank lines in place.
func applyAutosquashSheetTransform(
	ctx context.Context,
	sheet TodoSheet,
	resolver CommitResolver,
) (TodoSheet, error) {
	items := unpackSheetItems(sheet)
	instPos := 0
	for _, it := range items {
		if !it.hasInst {
			continue
		}
		if it.inst.Kind == InstSquash || it.inst.Kind == InstFixup {
			return TodoSheet{}, &InvalidSequenceError{
				Position: instPos,
				Input:    it.inst.Kind.String(),
				Reason:   "cannot apply autosquash to an already-rearranged fixup/squash instruction list",
			}
		}
		instPos++
	}

	n := len(items)
	attached := make([][]int, n)
	moved := make([]bool, n)
	subjects := make([]string, n)
	hasSubj := make([]bool, n)
	firstBySubject := make(map[string]int)
	byCommitID := make(map[object.ID]int)

	rearranged := false
	for i := 0; i < n; i++ {
		if !items[i].hasInst || items[i].inst.Commit == nil || items[i].inst.Kind == InstDrop || items[i].inst.Kind == InstReset {
			continue
		}
		subj, err := readNormalizedCommitSubject(ctx, items[i].inst.Commit)
		if err != nil {
			return TodoSheet{}, err
		}
		if items[i].inst.Subject == "" {
			items[i].inst.Subject = subj
		}
		subjects[i] = subj
		hasSubj[i] = true

		if items[i].inst.Kind != InstMerge {
			if newKind, newFlag, targetSpec, ok := parseAutosquashPrefixes(subj); ok {
				targetIdx := findAutosquashTarget(ctx, i, targetSpec, items, subjects, hasSubj, firstBySubject, byCommitID, resolver)
				if targetIdx >= 0 {
					rearranged = true
					items[i].inst.Kind = newKind
					items[i].inst.FixupFlag = newFlag
					attached[targetIdx] = append(attached[targetIdx], i)
					moved[i] = true
				} else if _, exists := firstBySubject[subj]; !exists {
					firstBySubject[subj] = i
				}
				byCommitID[items[i].inst.Commit.ID()] = i
				continue
			}
		}
		if _, exists := firstBySubject[subj]; !exists {
			firstBySubject[subj] = i
		}
		byCommitID[items[i].inst.Commit.ID()] = i
	}

	if !rearranged {
		return packSheetItems(sheet.Kind, items), nil
	}

	out := make([]sheetItem, 0, n)
	var emit func(idx int)
	emit = func(idx int) {
		out = append(out, items[idx])
		for _, child := range attached[idx] {
			emit(child)
		}
	}
	for i := 0; i < n; i++ {
		if !moved[i] {
			emit(i)
		}
	}
	return packSheetItems(sheet.Kind, out), nil
}

func findAutosquashTarget(
	ctx context.Context,
	curIdx int,
	targetSpec string,
	items []sheetItem,
	subjects []string,
	hasSubj []bool,
	firstBySubject map[string]int,
	byCommitID map[object.ID]int,
	resolver CommitResolver,
) int {
	// 1. Exact earlier subject match.
	if idx, found := firstBySubject[targetSpec]; found {
		return idx
	}
	// 2. Earlier resolved commit name or hex OID prefix (single token).
	if !strings.ContainsRune(targetSpec, ' ') {
		var resolvedID object.ID
		if resolver != nil {
			if rc, err := resolver.ResolveTodoCommit(ctx, targetSpec); err == nil && rc != nil {
				resolvedID = rc.ID()
			}
		}
		if resolvedID.IsSet() {
			if idx, found := byCommitID[resolvedID]; found {
				return idx
			}
		} else if len(targetSpec) >= 4 {
			for j := curIdx - 1; j >= 0; j-- {
				if hasSubj[j] && items[j].inst.Commit != nil && isHexPrefixMatch(items[j].inst.Commit.ID().String(), targetSpec) {
					return j
				}
			}
		}
	}
	// 3. First earlier subject prefix match.
	for j := 0; j < curIdx; j++ {
		if hasSubj[j] && strings.HasPrefix(subjects[j], targetSpec) {
			return j
		}
	}
	return -1
}

func isHexPrefixMatch(fullHex, candidate string) bool {
	if len(candidate) > len(fullHex) {
		return false
	}
	for i := 0; i < len(candidate); i++ {
		c := candidate[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return strings.HasPrefix(strings.ToLower(fullHex), strings.ToLower(candidate))
}

// insertExecSheetTransform inserts each command in execCmds after every pick or
// merge and its following fixup/squash chain, before the next non-fixup item
// (including before an immediately following update-ref or comment).
func insertExecSheetTransform(sheet TodoSheet, execCmds [][]byte) TodoSheet {
	if len(execCmds) == 0 {
		return sheet
	}
	items := unpackSheetItems(sheet)
	makeExecItems := func() []sheetItem {
		res := make([]sheetItem, len(execCmds))
		for i, cmd := range execCmds {
			res[i] = sheetItem{
				hasInst: true,
				inst: Instruction{
					Kind:    InstExec,
					Command: bytes.Clone(cmd),
				},
			}
		}
		return res
	}

	var out []sheetItem
	pendingInsert := false
	for _, it := range items {
		isFixupLike := it.hasInst && (it.inst.Kind == InstSquash || it.inst.Kind == InstFixup)
		if pendingInsert && !isFixupLike {
			out = append(out, makeExecItems()...)
			pendingInsert = false
		}
		out = append(out, it)
		if it.hasInst && (it.inst.Kind == InstPick || it.inst.Kind == InstMerge) {
			pendingInsert = true
		}
	}
	if pendingInsert {
		out = append(out, makeExecItems()...)
	}
	return packSheetItems(sheet.Kind, out)
}
