package submodule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/describe"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

// ListOptions configures [List].
type ListOptions struct {
	Declarations DeclarationSource
}

// DefaultListOptions returns standard [ListOptions] (`Declarations: SourceAuto`).
func DefaultListOptions() ListOptions {
	return ListOptions{
		Declarations: SourceAuto,
	}
}

// Entry describes one submodule pointer discovered by [List].
type Entry struct {
	Path         string
	RecordedID   object.ID
	Conflicted   bool
	Stages       []index.Entry
	Declared     bool
	Declaration  rulesub.Declaration
	Safe         bool
	UnsafeCauses []rulesub.UnsafeCause
	Choice       rulesub.Choice
	Populated    bool
	ActualHeadID object.ID
	HasHeadID    bool
	Relation     CommitRelation
	Changes      ChangeFlags
}

// Undeclared reports whether the submodule pointer has no matching `.gitmodules`
// declaration (`!e.Declared`).
func (e Entry) Undeclared() bool {
	return !e.Declared
}

func callCloser(fn func() error) {
	if fn != nil {
		_ = fn()
	}
}

func collectTreeGitlinks(ctx context.Context, objs object.Reader, tr object.Tree, prefix string, out *[]indexGitlink) error {
	if tr == nil {
		return nil
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		rel := ent.Name()
		if prefix != "" {
			rel = prefix + "/" + rel
		}
		switch ent.Mode() {
		case object.ModeGitlink:
			*out = append(*out, indexGitlink{
				Path:       rel,
				RecordedID: ent.TargetID(),
			})
		case object.ModeDir:
			var subTree object.Tree
			if subObj, ok := ent.Object(); ok {
				subTree, _ = subObj.(object.Tree)
			}
			if subTree == nil && objs != nil {
				subObj, oErr := objs.Object(ctx, ent.TargetID())
				if oErr != nil {
					return oErr
				}
				subTree, _ = subObj.(object.Tree)
			}
			if subTree != nil {
				if err := collectTreeGitlinks(ctx, objs, subTree, rel, out); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func inspectSingleGitlink(
	ctx context.Context,
	t Target,
	declSet *rulesub.DeclarationSet,
	gl indexGitlink,
	subPathCfg bool,
	allMappings map[string]string,
	caseFold bool,
) (Entry, ChildHandle, error) {
	out := Entry{
		Path:       gl.Path,
		RecordedID: gl.RecordedID,
		Conflicted: gl.Conflicted,
		Stages:     slices.Clone(gl.Stages),
	}

	if d, ok := declSet.ByPath(gl.Path); ok {
		out.Declared = true
		out.Declaration = d
		out.Safe = d.Safe()
		if d.Unsafe != nil && d.Unsafe.Cause.Valid() {
			out.UnsafeCauses = []rulesub.UnsafeCause{d.Unsafe.Cause}
		}
	}

	if out.Declared {
		if symErr := t.checkWorkspaceSymlinkSafety(out.Declaration.Name, gl.Path); symErr != nil {
			var uErr *rulesub.UnsafeDeclarationError
			if errors.As(symErr, &uErr) {
				out.Safe = false
				if uErr.Cause.Valid() && !slices.Contains(out.UnsafeCauses, uErr.Cause) {
					out.UnsafeCauses = append(out.UnsafeCauses, uErr.Cause)
				}
			}
		}
	}

	if out.Declared && out.Safe {
		ch, cErr := t.resolveChoice(ctx, out.Declaration, gl.Path)
		if cErr != nil {
			return Entry{}, nil, cErr
		}
		out.Choice = ch
	}

	if gl.Conflicted {
		out.Relation = RelationConflicted
		return out, nil, nil
	}
	if !out.Declared || !out.Safe || !out.Choice.Active || t.resolver == nil {
		out.Relation = RelationUninitialized
		return out, nil, nil
	}

	req := ResolveRequest{
		Name:                out.Declaration.Name,
		HasDeclaration:      true,
		Path:                gl.Path,
		ForWrite:            false,
		SubmodulePathConfig: subPathCfg,
		AllMappings:         allMappings,
		CaseFold:            caseFold,
	}
	if subPathCfg {
		var hasMap bool
		if t.cfg != nil && out.Declaration.Name != "" {
			m, orig, ok, mErr := t.lookupConfiguredGitDir(ctx, out.Declaration.Name, subPathCfg, allMappings, false)
			if mErr != nil {
				return Entry{}, nil, mErr
			}
			if ok {
				hasMap = true
				req.ConfiguredMapping = opt.Of(m)
				req.MappingOrigin = orig
			}
		}
		if !hasMap {
			// Under `extensions.submodulePathConfig`, an uninitialized submodule has no
			// configured `submodule.<name>.gitdir` mapping yet; probe only populated
			// `<subPath>/.git` without demanding a write-side mapping.
			req.Name = ""
			req.HasDeclaration = false
			req.SubmodulePathConfig = false
		}
	}

	handle, rErr := t.resolver.ResolveSubmodule(ctx, req)
	if rErr != nil {
		var unsafeErr *rulesub.UnsafeDeclarationError
		if errors.As(rErr, &unsafeErr) {
			out.Safe = false
			if unsafeErr.Cause.Valid() && !slices.Contains(out.UnsafeCauses, unsafeErr.Cause) {
				out.UnsafeCauses = append(out.UnsafeCauses, unsafeErr.Cause)
			}
			out.Relation = RelationUninitialized
			return out, nil, nil
		}
		return Entry{}, nil, rErr
	}
	if handle == nil || !handle.Populated() {
		out.Relation = RelationUninitialized
		return out, handle, nil
	}

	childRepo, childWT, closeFn, oErr := handle.Open(ctx)
	if oErr != nil {
		if errors.Is(oErr, repository.ErrNoRepository) {
			out.Relation = RelationUninitialized
			return out, handle, nil
		}
		return Entry{}, nil, oErr
	}
	defer callCloser(closeFn)

	out.Populated = true
	headRef := effectiveChildHeadRef(childRepo, childWT)
	res, hErr := reference.Resolve(ctx, childRepo.References(), headRef)
	if hErr != nil && !errors.Is(hErr, reference.ErrNotExist) {
		return Entry{}, nil, hErr
	}
	if hErr == nil && !res.Unborn && !res.ID.IsAbsent() {
		out.ActualHeadID = res.ID
		out.HasHeadID = true
	}

	if out.HasHeadID && out.ActualHeadID == gl.RecordedID {
		out.Relation = RelationRecordedMatch
	} else {
		out.Relation = RelationCheckoutMismatch
	}

	effIgnore := out.Choice.Ignore
	if !effIgnore.Valid() {
		effIgnore = rulesub.IgnoreNone
	}
	if childWT != nil && childWT.Workspace() != nil && effIgnore != rulesub.IgnoreDirty && effIgnore != rulesub.IgnoreAll {
		stOpts := worktree.StatusOptions{
			Untracked:          worktree.UntrackedNormal,
			NestedRepoDetector: worktree.DotGitNestedRepoDetector(),
		}
		if effIgnore == rulesub.IgnoreUntracked {
			stOpts.Untracked = worktree.UntrackedNo
		}
		stRep, stErr := childWT.Status(ctx, stOpts)
		if stErr != nil {
			return Entry{}, nil, stErr
		}
		hasModified := len(stRep.Staged) > 0 || len(stRep.Unstaged) > 0 || len(stRep.Conflicts) > 0
		hasUntracked := len(stRep.Untracked) > 0
		out.Changes = ChangeFlags{
			ModifiedContent:  hasModified,
			UntrackedContent: hasUntracked && effIgnore != rulesub.IgnoreUntracked,
		}
	}
	return out, handle, nil
}

// List enumerates every submodule pointer in the parent index or tree target,
// reporting its declaration, safety, local choice, commit relation, and change
// flags without modifying storage.
func List(ctx context.Context, t Target, opts ListOptions) ([]Entry, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in List is misuse")
	}
	if !opts.Declarations.Valid() {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := t.checkValid("List", false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	gitlinks, declSrc, err := t.collectGitlinks(ctx, opts.Declarations)
	if err != nil {
		return nil, err
	}

	declSet, err := t.readDeclarations(ctx, declSrc)
	if err != nil {
		return nil, err
	}

	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return nil, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase

	out := make([]Entry, 0, len(gitlinks))
	for _, gl := range gitlinks {
		if cErr := ctx.Err(); cErr != nil {
			return nil, cErr
		}
		ent, _, err := inspectSingleGitlink(ctx, t, declSet, gl, subPathCfg, allMappings, caseFold)
		if err != nil {
			return nil, err
		}
		out = append(out, ent)
	}
	return out, nil
}

// StatusOptions configures [Status].
type StatusOptions struct {
	Paths        []string
	Selector     diff.Selector
	Cached       bool
	Recursive    bool
	Describe     bool
	Declarations DeclarationSource
}

// DefaultStatusOptions returns standard [StatusOptions] (`Describe: true`).
func DefaultStatusOptions() StatusOptions {
	return StatusOptions{
		Describe:     true,
		Declarations: SourceAuto,
	}
}

// StatusRecord holds the structured status of one submodule returned by
// [Status].
type StatusRecord struct {
	Entry
	DisplayPath       string
	ParentPath        string
	ReportedCommitID  object.ID
	HasReportedCommit bool
	Description       string
}

func describeSubmoduleCommit(ctx context.Context, childRepo *repository.Repository, commitID object.ID) string {
	if childRepo == nil || commitID.IsAbsent() {
		return ""
	}
	obj, err := childRepo.Objects().Object(ctx, commitID)
	if err != nil {
		return ""
	}
	commit, ok := obj.(object.Commit)
	if !ok {
		return ""
	}
	for _, attempt := range []struct {
		scope    describe.NameScope
		fallback bool
	}{
		{describe.ScopeAnnotatedTags, false},
		{describe.ScopeAllTags, false},
		{describe.ScopeAllRefs, true},
	} {
		dOpts := describe.DefaultOptions()
		dOpts.Scope = attempt.scope
		dOpts.Fallback = attempt.fallback
		res, dErr := describe.Describe(ctx, childRepo.Objects(), childRepo.References(), commit, dOpts)
		if dErr == nil && res.Identifier != "" {
			return res.Identifier
		}
	}
	return ""
}

// Status returns structured submodule status records for selected parent index
// gitlinks, optionally recursing into populated active descendants in
// parent-before-child order without modifying storage.
func Status(ctx context.Context, t Target, opts StatusOptions) ([]StatusRecord, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Status is misuse")
	}
	if !opts.Declarations.Valid() {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return nil, err
	}
	if err := t.checkValid("Status", false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return statusInternal(ctx, t, opts, "")
}

func statusInternal(ctx context.Context, t Target, opts StatusOptions, superPrefix string) ([]StatusRecord, error) {
	idx, err := t.readIndex(ctx)
	if err != nil {
		return nil, err
	}
	allGitlinks := collectIndexGitlinks(idx)
	selected, err := selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
	if err != nil {
		return nil, err
	}
	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return nil, err
	}

	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return nil, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase

	var out []StatusRecord
	for _, gl := range selected {
		if cErr := ctx.Err(); cErr != nil {
			return nil, cErr
		}
		ent, handle, iErr := inspectSingleGitlink(ctx, t, declSet, gl, subPathCfg, allMappings, caseFold)
		if iErr != nil {
			return nil, iErr
		}
		displayPath := ent.Path
		if superPrefix != "" {
			displayPath = superPrefix + ent.Path
		}
		rec := StatusRecord{
			Entry:       ent,
			DisplayPath: displayPath,
			ParentPath:  strings.TrimSuffix(superPrefix, "/"),
		}
		switch {
		case ent.Relation == RelationConflicted:
			rec.HasReportedCommit = false
		case ent.Relation == RelationUninitialized || opts.Cached:
			rec.ReportedCommitID = ent.RecordedID
			rec.HasReportedCommit = !ent.RecordedID.IsAbsent()
		default:
			rec.ReportedCommitID = ent.ActualHeadID
			rec.HasReportedCommit = ent.HasHeadID
		}

		var (
			childRepo *repository.Repository
			childWT   *worktree.Worktree
			closeFn   func() error
		)
		needChildOpen := ent.Populated && ent.Relation != RelationConflicted && handle != nil &&
			((opts.Describe && rec.HasReportedCommit) || opts.Recursive)
		if needChildOpen {
			cRepo, cWT, cClose, oErr := handle.Open(ctx)
			if oErr != nil {
				return nil, oErr
			}
			childRepo = cRepo
			childWT = cWT
			closeFn = cClose
		}

		if opts.Describe && childRepo != nil && rec.HasReportedCommit {
			rec.Description = describeSubmoduleCommit(ctx, childRepo, rec.ReportedCommitID)
		}
		out = append(out, rec)

		if opts.Recursive && childRepo != nil && childWT != nil && ent.Choice.Active &&
			ent.Relation != RelationConflicted && ent.Relation != RelationUninitialized {
			childTarget, tErr := handle.ChildTarget(ctx, childRepo, childWT, t)
			if tErr != nil {
				callCloser(closeFn)
				return nil, tErr
			}
			childOpts := opts
			childOpts.Paths = nil
			childOpts.Selector = nil
			descRecs, rErr := statusInternal(ctx, childTarget, childOpts, displayPath+"/")
			callCloser(closeFn)
			if rErr != nil {
				return nil, rErr
			}
			out = append(out, descRecs...)
			continue
		}
		callCloser(closeFn)
	}
	return out, nil
}

// NewWorktreeStatusHandler constructs a [worktree.SubmoduleStatusHandler]
// integrating submodule commit relation, change flags, and `ignore` suppression
// directly into [worktree.Worktree.Status].
func NewWorktreeStatusHandler(t Target, opts ListOptions) worktree.SubmoduleStatusHandler {
	return worktree.SubmoduleStatusHandlerFunc(func(ctx context.Context, subPath string, recordedCommitID object.ID) (worktree.SubmoduleStatus, error) {
		if err := t.checkValid("InspectSubmodule", false); err != nil {
			return worktree.SubmoduleStatus{}, err
		}
		declSet, err := t.readDeclarations(ctx, opts.Declarations)
		if err != nil {
			return worktree.SubmoduleStatus{}, err
		}
		var (
			subPathCfg  bool
			ignoreCase  bool
			allMappings map[string]string
		)
		if t.cfg != nil {
			flags, fErr := t.cfg.ReadLayoutFlags(ctx)
			if fErr != nil {
				return worktree.SubmoduleStatus{}, fErr
			}
			subPathCfg = flags.SubmodulePathConfig
			ignoreCase = flags.IgnoreCase
			if subPathCfg {
				allMappings, err = t.cfg.ListGitDirs(ctx)
				if err != nil {
					return worktree.SubmoduleStatus{}, err
				}
			}
		}
		ent, _, err := inspectSingleGitlink(ctx, t, declSet, indexGitlink{
			Path:       subPath,
			RecordedID: recordedCommitID,
		}, subPathCfg, allMappings, t.caseFold || ignoreCase)
		if err != nil {
			return worktree.SubmoduleStatus{}, err
		}
		effIgnore := ent.Choice.Ignore
		if effIgnore == rulesub.IgnoreAll {
			return worktree.SubmoduleStatus{
				ActualCommitID: recordedCommitID,
				IgnoreAll:      true,
			}, nil
		}
		if !ent.Populated {
			return worktree.SubmoduleStatus{
				ActualCommitID:  recordedCommitID,
				IgnoreUntracked: effIgnore == rulesub.IgnoreUntracked,
			}, nil
		}
		newCommits := !ent.HasHeadID || ent.ActualHeadID != recordedCommitID
		if effIgnore == rulesub.IgnoreDirty {
			return worktree.SubmoduleStatus{
				ActualCommitID:  ent.ActualHeadID,
				NewCommits:      newCommits,
				IgnoreUntracked: true,
			}, nil
		}
		return worktree.SubmoduleStatus{
			ActualCommitID:   ent.ActualHeadID,
			NewCommits:       newCommits,
			ModifiedContent:  ent.Changes.ModifiedContent,
			UntrackedContent: ent.Changes.UntrackedContent,
			IgnoreUntracked:  effIgnore == rulesub.IgnoreUntracked,
		}, nil
	})
}

// SummaryStatus classifies a submodule difference reported by [Summary].
type SummaryStatus uint8

const (
	// SummaryAdded indicates a submodule gitlink was added.
	SummaryAdded SummaryStatus = iota + 1
	// SummaryDeleted indicates a submodule gitlink was deleted.
	SummaryDeleted
	// SummaryModified indicates a submodule gitlink changed its recorded commit ID.
	SummaryModified
	// SummaryTypeChanged indicates a path changed between a submodule gitlink and a non-gitlink entry.
	SummaryTypeChanged
	// SummaryConflicted indicates the submodule path has unresolved index stages.
	SummaryConflicted
)

// Valid reports whether s is a defined non-zero [SummaryStatus].
func (s SummaryStatus) Valid() bool {
	return s >= SummaryAdded && s <= SummaryConflicted
}

// String returns `"added"`, `"deleted"`, `"modified"`, `"typechanged"`, or `"conflicted"`.
func (s SummaryStatus) String() string {
	switch s {
	case SummaryAdded:
		return "added"
	case SummaryDeleted:
		return "deleted"
	case SummaryModified:
		return "modified"
	case SummaryTypeChanged:
		return "typechanged"
	case SummaryConflicted:
		return "conflicted"
	default:
		return fmt.Sprintf("summary-status(%d)", uint8(s))
	}
}

// SummaryDirection classifies whether a commit in [SummaryCommit] belongs to
// the source-only (`<`) or destination-only (`>`) side of a first-parent
// symmetric comparison.
type SummaryDirection uint8

const (
	// DirectionSourceOnly indicates a commit reachable only from the source commit (`<`).
	DirectionSourceOnly SummaryDirection = iota + 1
	// DirectionDestinationOnly indicates a commit reachable only from the destination commit (`>`).
	DirectionDestinationOnly
)

// Valid reports whether d is a defined non-zero [SummaryDirection].
func (d SummaryDirection) Valid() bool {
	return d == DirectionSourceOnly || d == DirectionDestinationOnly
}

// String returns `"source-only"` or `"destination-only"`.
func (d SummaryDirection) String() string {
	switch d {
	case DirectionSourceOnly:
		return "source-only"
	case DirectionDestinationOnly:
		return "destination-only"
	default:
		return fmt.Sprintf("summary-direction(%d)", uint8(d))
	}
}

// SummaryCommit holds one directional commit entry in [SummaryRecord].
type SummaryCommit struct {
	ID        object.ID
	Direction SummaryDirection
	Subject   string
}

// SummaryMissingWarning reports unavailable source and/or destination gitlink
// commits in a child submodule repository as structured data.
type SummaryMissingWarning struct {
	Path               string
	MissingSource      bool
	SourceID           object.ID
	MissingDestination bool
	DestinationID      object.ID
}

// SummaryRecord holds the comparison data for one submodule path returned by
// [Summary] (`submodule summary record` term).
type SummaryRecord struct {
	Path          string
	Status        SummaryStatus
	SourceMode    object.Mode
	SourceID      object.ID
	DestMode      object.Mode
	DestID        object.ID
	Stages        []index.Entry
	TotalCommits  int
	HasTotalCount bool
	Commits       []SummaryCommit
	Warning       *SummaryMissingWarning
}

// SummaryOptions configures [Summary].
//
// Zero-value scalar fields mean literal `false`/`0` (`Limit == 0` returns zero
// records; `Limit < 0` is unlimited; `Limit > 0` caps modified-child commits at
// `Limit`). Call [DefaultSummaryOptions] for standard defaults (`Limit: -1`).
type SummaryOptions struct {
	Commit       object.Commit
	Cached       bool
	Files        bool
	ForStatus    bool
	Limit        int
	Paths        []string
	Selector     diff.Selector
	Declarations DeclarationSource
}

// DefaultSummaryOptions returns standard [SummaryOptions] (`Limit: -1`).
func DefaultSummaryOptions() SummaryOptions {
	return SummaryOptions{
		Limit:        -1,
		Declarations: SourceAuto,
	}
}

type flatTreeEntry struct {
	mode object.Mode
	id   object.ID
}

func flattenTreeEntries(ctx context.Context, objs object.Reader, tr object.Tree, prefix string, dst map[string]flatTreeEntry) error {
	if tr == nil {
		return nil
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		rel := ent.Name()
		if prefix != "" {
			rel = prefix + "/" + rel
		}
		if ent.Mode() == object.ModeDir {
			var subTree object.Tree
			if subObj, ok := ent.Object(); ok {
				subTree, _ = subObj.(object.Tree)
			}
			if subTree == nil && objs != nil {
				subObj, oErr := objs.Object(ctx, ent.TargetID())
				if oErr != nil {
					return oErr
				}
				subTree, _ = subObj.(object.Tree)
			}
			if subTree != nil {
				if err := flattenTreeEntries(ctx, objs, subTree, rel, dst); err != nil {
					return err
				}
			}
			continue
		}
		dst[rel] = flatTreeEntry{mode: ent.Mode(), id: ent.TargetID()}
	}
	return nil
}

func readCommitSubject(ctx context.Context, c object.Commit) (string, error) {
	msgContent, err := c.Message(ctx)
	if err != nil {
		return "", err
	}
	rc, err := msgContent.Open(ctx)
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return "", err
	}
	return firstLineSubject(string(raw)), nil
}

func firstLineSubject(msg string) string {
	msg = strings.TrimLeft(msg, "\r\n")
	if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
		msg = msg[:nl]
	}
	return strings.TrimSuffix(msg, "\r")
}

// Summary computes structured submodule summary records comparing the selected
// parent commit/HEAD tree (or index in `Files` mode) against child worktrees
// (or index gitlinks in `Cached` mode) without modifying storage.
func Summary(ctx context.Context, t Target, opts SummaryOptions) ([]SummaryRecord, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Summary is misuse")
	}
	if !opts.Declarations.Valid() {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return nil, err
	}
	if opts.Files && opts.Cached {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "summary-options",
			Detail: "Files and Cached modes cannot be combined",
		}
	}
	if opts.Files && opts.Commit != nil {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "summary-options",
			Detail: "Files mode cannot be combined with an explicit parent Commit",
		}
	}
	if err := t.checkValid("Summary", false); err != nil {
		return nil, err
	}
	if opts.Commit != nil && opts.Commit.Format() != t.format() {
		return nil, &object.FormatMismatchError{Expected: t.format(), Actual: opts.Commit.Format()}
	}

	// Safety-first check on acted-on submodule declarations/paths BEFORE
	// cancellation.
	if opts.Limit != 0 || len(opts.Paths) > 0 || hasPathSelector(opts.Selector) {
		bg := context.Background()
		if dsPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
			var preFilter *pathspec.Pathspec
			if len(opts.Paths) > 0 {
				if ps, pErr := pathspec.Parse(bg, "", pathspec.ScopeWholeTree, opts.Paths...); pErr == nil {
					preFilter = &ps
				}
			}
			type preIdxEntry struct {
				conflicted bool
				mode       object.Mode
				id         object.ID
				hasGitlink bool
			}
			preIdx := make(map[string]*preIdxEntry)
			preSubPaths := make(map[string]bool)
			if idxPre, iErr := t.readIndex(bg); iErr == nil {
				for _, ent := range idxPre.Entries() {
					pe := preIdx[ent.Path]
					if pe == nil {
						pe = &preIdxEntry{}
						preIdx[ent.Path] = pe
					}
					if ent.Stage != index.StageMerged {
						pe.conflicted = true
					} else {
						pe.mode = ent.Mode
						pe.id = ent.ID
					}
					if ent.Mode == object.ModeGitlink {
						pe.hasGitlink = true
						preSubPaths[ent.Path] = true
					}
				}
			}
			var (
				preMap   map[string]flatTreeEntry
				preMapOK bool
			)
			if !opts.Files {
				var preTree object.Tree
				switch {
				case opts.Commit != nil:
					preTree, _ = opts.Commit.Tree(bg)
				case t.mode == targetTree:
					preTree = t.tree
				default:
					_, preTree, _, _ = t.headCommitAndTree(bg)
				}
				preMap = make(map[string]flatTreeEntry)
				if preTree == nil {
					preMapOK = true
				} else if flattenTreeEntries(bg, t.objs, preTree, "", preMap) == nil {
					preMapOK = true
					for p, fe := range preMap {
						if fe.mode == object.ModeGitlink {
							preSubPaths[p] = true
						}
					}
				}
			}
			sortedPre := make([]string, 0, len(preSubPaths))
			for p := range preSubPaths {
				sortedPre = append(sortedPre, p)
			}
			slices.Sort(sortedPre)
			for _, p := range sortedPre {
				if preFilter != nil {
					if dec, mErr := preFilter.Match(bg, p, diff.SubjectSubmodule, t.attrs); mErr == nil && !dec.Matched() {
						continue
					}
				} else if hasPathSelector(opts.Selector) {
					if dec, sErr := diff.ApplySelector(bg, opts.Selector, diff.SelectInput{Path: p, Kind: diff.SubjectSubmodule}); sErr == nil && !dec.Select {
						continue
					}
				}
				if opts.Cached && preMapOK {
					pe := preIdx[p]
					se, hasSrc := preMap[p]
					hasDst := pe != nil && pe.mode != 0
					if (pe == nil || !pe.conflicted) && hasSrc == hasDst && (!hasSrc || (se.mode == pe.mode && se.id == pe.id)) {
						continue
					}
				}
				if d, ok := dsPre.ByPath(p); ok {
					if !d.Safe() {
						return nil, checkDeclarationSafety(d)
					}
					if sErr := t.checkWorkspaceSymlinkSafety(d.Name, p); sErr != nil {
						return nil, sErr
					}
				} else if sErr := t.checkWorkspaceSymlinkSafety("", p); sErr != nil {
					return nil, sErr
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit == 0 {
		return nil, nil
	}

	var pathFilter *pathspec.Pathspec
	if len(opts.Paths) > 0 {
		ps, pErr := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, opts.Paths...)
		if pErr != nil {
			return nil, pErr
		}
		pathFilter = &ps
	}

	idx, err := t.readIndex(ctx)
	if err != nil {
		return nil, err
	}

	type idxItem struct {
		conflicted bool
		mode       object.Mode
		id         object.ID
		stages     []index.Entry
	}
	idxByPath := make(map[string]*idxItem)
	for _, ent := range idx.Entries() {
		it := idxByPath[ent.Path]
		if it == nil {
			it = &idxItem{}
			idxByPath[ent.Path] = it
		}
		it.stages = append(it.stages, ent)
		if ent.Stage != index.StageMerged {
			it.conflicted = true
		} else {
			it.mode = ent.Mode
			it.id = ent.ID
		}
	}

	srcTreeMap := make(map[string]flatTreeEntry)
	if !opts.Files {
		var baseTree object.Tree
		switch {
		case opts.Commit != nil:
			tr, tErr := opts.Commit.Tree(ctx)
			if tErr != nil {
				return nil, tErr
			}
			baseTree = tr
		case t.mode == targetTree && t.tree != nil:
			baseTree = t.tree
		default:
			_, headTr, ok, hErr := t.headCommitAndTree(ctx)
			if hErr != nil {
				return nil, hErr
			}
			if ok {
				baseTree = headTr
			}
		}
		if baseTree != nil {
			if err := flattenTreeEntries(ctx, t.objs, baseTree, "", srcTreeMap); err != nil {
				return nil, err
			}
		}
	}

	candPathSet := make(map[string]struct{})
	for p := range srcTreeMap {
		candPathSet[p] = struct{}{}
	}
	for p := range idxByPath {
		candPathSet[p] = struct{}{}
	}
	candPaths := make([]string, 0, len(candPathSet))
	for p := range candPathSet {
		candPaths = append(candPaths, p)
	}
	slices.Sort(candPaths)

	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return nil, err
	}
	var (
		subPathCfg  bool
		ignoreCase  bool
		allMappings map[string]string
	)
	if t.cfg != nil {
		flags, fErr := t.cfg.ReadLayoutFlags(ctx)
		if fErr != nil {
			return nil, fErr
		}
		subPathCfg = flags.SubmodulePathConfig
		ignoreCase = flags.IgnoreCase
		if subPathCfg {
			allMappings, err = t.cfg.ListGitDirs(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	caseFold := t.caseFold || ignoreCase

	var out []SummaryRecord
	for _, p := range candPaths {
		if cErr := ctx.Err(); cErr != nil {
			return out, cErr
		}
		if pathFilter != nil {
			dec, mErr := pathFilter.Match(ctx, p, diff.SubjectSubmodule, t.attrs)
			if mErr != nil {
				return out, mErr
			}
			if !dec.Matched() {
				continue
			}
		} else if hasPathSelector(opts.Selector) {
			dec, sErr := diff.ApplySelector(ctx, opts.Selector, diff.SelectInput{
				Path: p,
				Kind: diff.SubjectSubmodule,
			})
			if sErr != nil {
				return out, sErr
			}
			if !dec.Select {
				continue
			}
		}

		idxIt := idxByPath[p]
		if idxIt != nil && idxIt.conflicted {
			hasGitlinkStage := false
			for _, st := range idxIt.stages {
				if st.Mode == object.ModeGitlink {
					hasGitlinkStage = true
					break
				}
			}
			srcEnt, hasSrc := srcTreeMap[p]
			if !hasGitlinkStage && (!hasSrc || srcEnt.mode != object.ModeGitlink) {
				continue
			}
			if d, ok := declSet.ByPath(p); ok {
				if !d.Safe() {
					return out, checkDeclarationSafety(d)
				}
				if sErr := t.checkWorkspaceSymlinkSafety(d.Name, p); sErr != nil {
					return out, sErr
				}
			} else if sErr := t.checkWorkspaceSymlinkSafety("", p); sErr != nil {
				return out, sErr
			}
			rec := SummaryRecord{
				Path:   p,
				Status: SummaryConflicted,
				Stages: slices.Clone(idxIt.stages),
			}
			if hasSrc {
				rec.SourceMode = srcEnt.mode
				rec.SourceID = srcEnt.id
			}
			out = append(out, rec)
			continue
		}

		var (
			srcMode object.Mode
			srcID   object.ID
			hasSrc  bool
			dstMode object.Mode
			dstID   object.ID
			hasDst  bool
		)
		if opts.Files {
			if idxIt != nil && idxIt.mode != 0 {
				srcMode = idxIt.mode
				srcID = idxIt.id
				hasSrc = true
			}
		} else {
			if se, ok := srcTreeMap[p]; ok {
				srcMode = se.mode
				srcID = se.id
				hasSrc = true
			}
		}

		if opts.Cached {
			if idxIt != nil && idxIt.mode != 0 {
				dstMode = idxIt.mode
				dstID = idxIt.id
				hasDst = true
			}
		} else {
			if idxIt != nil && idxIt.mode != 0 {
				dstMode = idxIt.mode
				dstID = idxIt.id
				hasDst = true
				if dstMode != object.ModeGitlink && t.wt != nil && t.wt.Workspace() != nil {
					if st, stErr := t.wt.Workspace().Lstat(ctx, p); stErr == nil {
						switch st.Kind {
						case worktree.KindRegular:
							if rc, rErr := t.wt.Workspace().Open(ctx, p); rErr == nil {
								hID, hErr := object.HashObject(ctx, t.format(), object.KindBlob, int64(st.Size), rc)
								_ = rc.Close()
								if hErr == nil {
									dstID = hID
								}
							}
						case worktree.KindSymlink:
							if linkTarget, rErr := t.wt.Workspace().Readlink(ctx, p); rErr == nil {
								hID, hErr := object.HashObject(ctx, t.format(), object.KindBlob, int64(len(linkTarget)), strings.NewReader(linkTarget))
								if hErr == nil {
									dstID = hID
								}
							}
						case worktree.KindDirectory:
						}
					} else {
						hasDst = false
						dstMode = 0
						dstID = object.ID{}
					}
				}
			}
		}

		if srcMode != object.ModeGitlink && dstMode != object.ModeGitlink {
			continue
		}
		if opts.Cached && hasSrc == hasDst && (!hasSrc || (srcMode == dstMode && srcID == dstID)) {
			continue
		}

		var (
			decl      *rulesub.Declaration
			subName   string
			choice    rulesub.Choice
			populated bool
			childRepo *repository.Repository
			closeFn   func() error
		)
		if d, ok := declSet.ByPath(p); ok {
			if !d.Safe() {
				return out, checkDeclarationSafety(d)
			}
			decl = &d
			subName = d.Name
			ch, cErr := t.resolveChoice(ctx, d, p)
			if cErr != nil {
				return out, cErr
			}
			choice = ch
		}
		if sErr := t.checkWorkspaceSymlinkSafety(subName, p); sErr != nil {
			return out, sErr
		}

		if t.resolver != nil {
			req := ResolveRequest{
				Name:                subName,
				HasDeclaration:      decl != nil,
				Path:                p,
				ForWrite:            false,
				SubmodulePathConfig: subPathCfg,
				AllMappings:         allMappings,
				CaseFold:            caseFold,
			}
			if subPathCfg {
				var hasMap bool
				if t.cfg != nil && subName != "" {
					m, orig, ok, mErr := t.lookupConfiguredGitDir(ctx, subName, subPathCfg, allMappings, false)
					if mErr != nil {
						return out, mErr
					}
					if ok {
						hasMap = true
						req.ConfiguredMapping = opt.Of(m)
						req.MappingOrigin = orig
					}
				}
				if !hasMap {
					req.Name = ""
					req.HasDeclaration = false
					req.SubmodulePathConfig = false
				}
			}
			handle, rErr := t.resolver.ResolveSubmodule(ctx, req)
			if rErr != nil {
				return out, rErr
			}
			if handle != nil && handle.Populated() {
				cRepo, cWT, cClose, oErr := handle.Open(ctx)
				if oErr != nil && !errors.Is(oErr, repository.ErrNoRepository) {
					return out, oErr
				}
				if cRepo != nil {
					populated = true
					childRepo = cRepo
					closeFn = cClose
					if !opts.Cached && dstMode == object.ModeGitlink {
						hRef := effectiveChildHeadRef(cRepo, cWT)
						if hRes, hErr := reference.Resolve(ctx, cRepo.References(), hRef); hErr == nil && !hRes.Unborn {
							dstID = hRes.ID
						} else {
							dstID = object.ID{}
						}
					}
				}
			}
		}

		var status SummaryStatus
		switch {
		case !hasSrc && hasDst:
			status = SummaryAdded
		case hasSrc && !hasDst:
			status = SummaryDeleted
		case hasSrc && hasDst && srcMode != dstMode:
			status = SummaryTypeChanged
		case hasSrc && hasDst && srcID != dstID:
			status = SummaryModified
		default:
			callCloser(closeFn)
			continue
		}

		if opts.ForStatus && status != SummaryAdded && choice.Ignore == rulesub.IgnoreAll {
			callCloser(closeFn)
			continue
		}

		if (status == SummaryAdded || status == SummaryModified) && !populated {
			callCloser(closeFn)
			continue
		}

		rec := SummaryRecord{
			Path:       p,
			Status:     status,
			SourceMode: srcMode,
			SourceID:   srcID,
			DestMode:   dstMode,
			DestID:     dstID,
		}

		if status == SummaryDeleted {
			callCloser(closeFn)
			out = append(out, rec)
			continue
		}

		if childRepo == nil && t.resolver != nil && subName != "" {
			reqRet := ResolveRequest{
				Name:                subName,
				HasDeclaration:      decl != nil,
				Path:                p,
				ForWrite:            true,
				SubmodulePathConfig: subPathCfg,
				AllMappings:         allMappings,
				CaseFold:            caseFold,
			}
			canResolveRetained := !subPathCfg
			if subPathCfg && t.cfg != nil {
				m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, subName, subPathCfg, allMappings, false)
				if mErr != nil {
					return out, mErr
				}
				if hasMap {
					canResolveRetained = true
					reqRet.ConfiguredMapping = opt.Of(m)
					reqRet.MappingOrigin = orig
				}
			}
			if canResolveRetained {
				if hRet, rErr := t.resolver.ResolveSubmodule(ctx, reqRet); rErr == nil && hRet != nil && hRet.RetainedGitDirExists() {
					if cRepo, _, cClose, oErr := hRet.Open(ctx); oErr == nil {
						childRepo = cRepo
						closeFn = cClose
					}
				}
			}
		}

		var (
			srcCommit  object.Commit
			missingSrc bool
			dstCommit  object.Commit
			missingDst bool
		)
		if srcMode == object.ModeGitlink {
			if childRepo == nil || srcID.IsAbsent() {
				missingSrc = true
			} else if obj, oErr := childRepo.Objects().Object(ctx, srcID); oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) {
					missingSrc = true
				} else {
					callCloser(closeFn)
					return out, oErr
				}
			} else if c, ok := obj.(object.Commit); ok {
				srcCommit = c
			} else {
				missingSrc = true
			}
		}
		if dstMode == object.ModeGitlink {
			if childRepo == nil || dstID.IsAbsent() {
				missingDst = true
			} else if obj, oErr := childRepo.Objects().Object(ctx, dstID); oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) {
					missingDst = true
				} else {
					callCloser(closeFn)
					return out, oErr
				}
			} else if c, ok := obj.(object.Commit); ok {
				dstCommit = c
			} else {
				missingDst = true
			}
		}

		if missingSrc || missingDst {
			if dstMode == object.ModeGitlink {
				rec.Warning = &SummaryMissingWarning{
					Path:               p,
					MissingSource:      missingSrc,
					SourceID:           srcID,
					MissingDestination: missingDst,
					DestinationID:      dstID,
				}
			}
			callCloser(closeFn)
			out = append(out, rec)
			continue
		}

		if srcMode == object.ModeGitlink && dstMode == object.ModeGitlink {
			var allSym []SummaryCommit
			_, wErr := revision.Walk(ctx, revision.WalkDefinition{
				Symmetric: &revision.SymmetricPair{
					Left:  srcCommit,
					Right: dstCommit,
				},
				Options: revision.WalkOptions{
					FirstParent: true,
					TrackSides:  true,
				},
			}, func(we revision.WalkEntry) error {
				dir := DirectionDestinationOnly
				if we.Side == revision.SideLeft {
					dir = DirectionSourceOnly
				}
				subj, mErr := readCommitSubject(ctx, we.Commit)
				if mErr != nil {
					return mErr
				}
				allSym = append(allSym, SummaryCommit{
					ID:        we.Commit.ID(),
					Direction: dir,
					Subject:   subj,
				})
				return nil
			})
			if wErr != nil {
				callCloser(closeFn)
				return out, wErr
			}
			rec.TotalCommits = len(allSym)
			rec.HasTotalCount = true
			if limit > 0 && len(allSym) > limit {
				rec.Commits = allSym[:limit]
			} else {
				rec.Commits = allSym
			}
		} else {
			endpoint := cmp.Or[object.Commit](dstCommit, srcCommit)
			dir := DirectionDestinationOnly
			if srcCommit != nil {
				dir = DirectionSourceOnly
			}
			count := 0
			var firstCommit *SummaryCommit
			_, wErr := revision.Walk(ctx, revision.WalkDefinition{
				Starts: []object.Commit{endpoint},
				Options: revision.WalkOptions{
					FirstParent: true,
				},
			}, func(we revision.WalkEntry) error {
				if count == 0 {
					subj, mErr := readCommitSubject(ctx, we.Commit)
					if mErr != nil {
						return mErr
					}
					sc := SummaryCommit{
						ID:        we.Commit.ID(),
						Direction: dir,
						Subject:   subj,
					}
					firstCommit = &sc
				}
				count++
				return nil
			})
			if wErr != nil {
				callCloser(closeFn)
				return out, wErr
			}
			rec.TotalCommits = count
			rec.HasTotalCount = true
			if firstCommit != nil {
				rec.Commits = []SummaryCommit{*firstCommit}
			}
		}

		callCloser(closeFn)
		out = append(out, rec)
	}
	return out, nil
}
