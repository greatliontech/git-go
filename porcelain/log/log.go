package log

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/revparse"
)

func hasRegexCompiler(c regex.Compiler) bool {
	if c == nil {
		return false
	}
	if fn, ok := c.(regex.CompilerFunc); ok && fn == nil {
		return false
	}
	return true
}

func hasLogDateParser(dp revparse.DateParser) bool {
	if dp == nil {
		return false
	}
	if fn, ok := dp.(revparse.DateParserFunc); ok && fn == nil {
		return false
	}
	return true
}

func normalizeDiffSelector(sel diff.Selector) diff.Selector {
	if sel == nil {
		return nil
	}
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return nil
	}
	return sel
}

func readContentBytes(ctx context.Context, cnt object.Content) ([]byte, error) {
	rc, err := cnt.Open(ctx)
	if err != nil {
		return nil, err
	}
	raw, rdErr := io.ReadAll(rc)
	clErr := rc.Close()
	if joined := errors.Join(rdErr, clErr); joined != nil {
		return nil, joined
	}
	return raw, nil
}

func wrapRevisionWalkError(op string, err error) error {
	if err == nil {
		return nil
	}
	var invW *revision.InvalidWalkOptionsError
	if errors.As(err, &invW) {
		return &InvalidOptionsError{
			Operation: op,
			Option:    invW.Option,
			Reason:    invW.Reason,
			Cause:     err,
		}
	}
	return err
}

// DiffMergesMode controls merge parent-comparison mode in [Log] and [Show].
type DiffMergesMode uint8

const (
	// DiffMergesUnset applies the context default (`DiffMergesFirstParent` when
	// `FirstParent` is true, or `DiffMergesOff` in `Log` unless explicitly enabled).
	DiffMergesUnset DiffMergesMode = iota
	// DiffMergesOff suppresses parent tree comparisons on merge commits (`off`, `none`).
	DiffMergesOff
	// DiffMergesFirstParent compares merge commits against their first parent (`first-parent`, `1`).
	DiffMergesFirstParent
	// DiffMergesSeparate compares merge commits against each parent in order (`separate`).
	DiffMergesSeparate
	// DiffMergesOn selects `ConfiguredDiffMerges` (which itself defaults to [DiffMergesSeparate]) (`on`, `-m`).
	DiffMergesOn
)

// Valid reports whether m is a recognized [DiffMergesMode].
func (m DiffMergesMode) Valid() bool {
	return m <= DiffMergesOn
}

// String returns the canonical Git spelling of m.
func (m DiffMergesMode) String() string {
	switch m {
	case DiffMergesUnset:
		return "unset"
	case DiffMergesOff:
		return "off"
	case DiffMergesFirstParent:
		return "first-parent"
	case DiffMergesSeparate:
		return "separate"
	case DiffMergesOn:
		return "on"
	default:
		return fmt.Sprintf("DiffMergesMode(%d)", uint8(m))
	}
}

// ParseDiffMergesOption parses a `--diff-merges=<mode>` value (`off`/`none`,
// `first-parent`/`1`, `separate`, `on`/`m`), rejecting unsupported combined or
// remerge modes (`c`/`combined`, `cc`/`dense-combined`, `r`/`remerge`) and
// unknown values.
func ParseDiffMergesOption(value string) (DiffMergesMode, error) {
	switch value {
	case "off", "none":
		return DiffMergesOff, nil
	case "first-parent", "1":
		return DiffMergesFirstParent, nil
	case "separate":
		return DiffMergesSeparate, nil
	case "on", "m":
		return DiffMergesOn, nil
	case "c", "combined", "cc", "dense-combined", "r", "remerge":
		return DiffMergesUnset, &InvalidOptionsError{
			Operation: "ParseDiffMergesOption",
			Option:    "DiffMerges",
			Value:     value,
			Reason:    fmt.Sprintf("unsupported multi-parent combined/remerge display mode %q", value),
		}
	default:
		return DiffMergesUnset, &InvalidOptionsError{
			Operation: "ParseDiffMergesOption",
			Option:    "DiffMerges",
			Value:     value,
			Reason:    fmt.Sprintf("unknown merge comparison mode %q", value),
		}
	}
}

// ParentComparison holds the structured two-tree comparison between one parent
// (or the empty tree for a root commit when `ShowRoot` is true) and a commit's
// result tree.
type ParentComparison struct {
	ParentID   object.ID
	IsRoot     bool
	Diffs      []diff.TreeDifference
	Stat       *content.StatSummary
	Patch      *patch.Patch
	PatchBytes []byte
}

// SignatureRecord holds the structured signature verification verdict for a
// commit or tag.
type SignatureRecord struct {
	Signed      bool
	Valid       bool
	FormatName  string
	Signer      string
	KeyID       string
	Fingerprint string
	TrustLevel  string
	RawStatus   []byte
}

func verdictToRecord(v signature.Verdict) SignatureRecord {
	var fmtName string
	if v.SigFormat != nil {
		fmtName = v.SigFormat.Name()
	}
	return SignatureRecord{
		Signed:      v.Signed,
		Valid:       v.Valid,
		FormatName:  fmtName,
		Signer:      v.Signer,
		KeyID:       v.KeyID,
		Fingerprint: v.Fingerprint,
		TrustLevel:  v.TrustLevel,
		RawStatus:   slices.Clone(v.RawStatus),
	}
}

// MergeTagRecord holds the structured verification record for an embedded
// `mergetag` header on a commit.
type MergeTagRecord struct {
	ParentIndex         int
	TagName             string
	TargetID            object.ID
	TargetKind          object.Kind
	TargetMatchesParent bool
	Signature           SignatureRecord
}

// NoteRecord holds one structured note attached to a walked commit.
type NoteRecord struct {
	Ref     reference.Name
	NoteID  object.ID
	Content []byte
}

// ReflogEntryRecord holds structured reference-history metadata on a reflog
// walk entry.
type ReflogEntryRecord struct {
	Name         reference.Name
	Position     int
	Entry        reflog.Entry
	DateSelected bool
}

// CommitRecord represents one walked commit and all requested structured
// metadata, decorations, notes, signatures, line-range mappings, and tree
// comparisons.
type CommitRecord struct {
	Commit            object.Commit
	ID                object.ID
	TreeID            object.ID
	Parents           []object.ID
	OriginalParents   []object.ID
	Author            object.Identity
	Committer         object.Identity
	Message           []byte
	Boundary          bool
	Side              revision.SymmetricSide
	PatchEquivalent   bool
	Source            string
	FollowedPath      string
	FollowSourcePath  string
	Decorations       []Decoration
	Notes             []NoteRecord
	CommitSignature   *SignatureRecord
	MergeTags         []MergeTagRecord
	Reflog            *ReflogEntryRecord
	Comparisons       []ParentComparison
	TrackedLineRanges []TrackedFileRange
}

// Unlimited marks an unbounded count or parent-count limit (`-1`) in
// [RevisionQueryOptions] and [LastModifiedOptions], leaving `0` to mean
// literal zero (`--max-count=0`, `--max-parents=0`).
const Unlimited = -1

// RevisionQueryOptions configures commit-walk and object-selection queries
// ([RevListCount], [DiskUsage], and embedded [Options]) using plain scalar,
// time, and narrow capability fields. Use [DefaultRevisionQueryOptions] for
// unbounded walk limits (`Unlimited`).
type RevisionQueryOptions struct {
	// Revision selection & enumeration.
	Operands              []string
	Selectors             []RevisionSelector
	SingleWorktree        bool
	IgnoreMissing         bool
	NamespacePrefix       namespace.Prefix
	HideRefRulesBySection map[HiddenRefSection][]refpolicy.HideRefRule
	Disambiguate          revision.DisambiguationHint
	DateParser            revparse.DateParser
	Tracking              revision.TrackingSource
	OperationNames        revparse.OperationNameSource

	// Walk modes.
	NoWalk            revision.NoWalkMode
	ReflogWalk        bool
	ReflogStarts      []revision.ReflogStart
	MergeConflictWalk bool
	ConflictHead      object.ID

	// Ordering, bounds, simplification, and side/equivalence filters.
	Order             revision.WalkOrder
	FirstParent       bool
	Reverse           bool
	Boundary          bool
	MaximalOnly       bool
	AncestryPath      bool
	AncestryRevisions []string
	AncestryAnchors   []object.Commit
	Since             time.Time
	SinceFilterOnly   bool
	Until             time.Time
	Skip              int
	MaxCount          int
	OldestCount       int
	MinParents        int
	MaxParents        int
	TrackSides        bool
	SideFilter        revision.SideFilter
	PatchEquivalence  revision.PatchEquivalence
	Simplification    revision.SimplificationMode
	Sparse            bool
	RewriteParents    bool
	ShowPulls         bool
	RemoveEmpty       bool

	// Message / author / committer / reflog grep filters.
	GrepPatterns       []string
	AuthorPatterns     []string
	CommitterPatterns  []string
	ReflogGrepPatterns []string
	PatternEngine      revision.PatternEngine
	RegexCompiler      regex.Compiler
	GlobCompiler       pattern.GlobCompiler
	CaseFold           bool
	AllMatch           bool
	InvertMatch        bool
	RegexLocale        regex.Locale
	UTF8               bool
	TargetEncoding     string
	EncodingConverter  revision.EncodingConverter
	IdentityMapper     revision.IdentityMapper

	// Pathspecs & attributes for history simplification.
	CommandPrefix string
	Pathspecs     []string
	Selector      diff.Selector
	Attrs         attr.Reader

	// Metadata source tracking & events.
	TrackSources bool
	Events       EventSink
}

// DefaultRevisionQueryOptions returns [RevisionQueryOptions] with `MaxCount`,
// `OldestCount`, and `MaxParents` set to [Unlimited] (`-1`).
func DefaultRevisionQueryOptions() RevisionQueryOptions {
	return RevisionQueryOptions{
		MaxCount:    Unlimited,
		OldestCount: Unlimited,
		MaxParents:  Unlimited,
	}
}

// Options configures [Log] and [OpenStream] using [RevisionQueryOptions] plus
// `log`-specific rename following, `-L` line-range history, decorations, notes,
// signature verification, and per-commit diff/patch rendering. Use
// [DefaultOptions] for standard Git `log` defaults.
type Options struct {
	RevisionQueryOptions

	// Single-file rename following & full-diff display.
	Follow             bool
	ConfiguredFollow   bool
	FollowRenameLimit  int
	FollowMinimumScore int
	FullDiff           bool

	// Line-range history (`-L`).
	LineRanges []LineRangeSpec

	// Decorations, notes, and signatures.
	Decorate            DecorationMode
	IncludeDefaultNotes bool
	NotesRefs           []reference.Name
	VerifySignatures    bool
	SignatureVerifier   signature.Verifier
	SignatureFormats    []signature.Format

	// Per-commit tree diff, diffstat, and patch generation.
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
}

// DefaultOptions returns [Options] initialized with
// [DefaultRevisionQueryOptions] and standard Git `log` defaults (`ShowRoot: true`,
// `Pipeline` with 50% rename detection, `Content: content.DefaultOptions()`,
// `PatchRender: patch.DefaultRenderOptions()`).
func DefaultOptions() Options {
	pipeOpts := content.DefaultPipelineOptions()
	gitDet := diff.DefaultGitDetectionOptions()
	gitDet.Mode = diff.DetectRenames
	pipeOpts.Detection.Policy = diff.GitDetectionPolicy(gitDet)
	return Options{
		RevisionQueryOptions: DefaultRevisionQueryOptions(),
		ShowRoot:             true,
		Pipeline:             pipeOpts,
		Content:              content.DefaultOptions(),
		PatchRender:          patch.DefaultRenderOptions(),
	}
}

// Result holds the structured output of [Log].
type Result struct {
	Commits []CommitRecord
	Report  revision.WalkReport
	Notices []string
}

// Stream yields [CommitRecord] values incrementally in walk order without
// buffering the entire repository commit history or patches in memory.
type Stream struct {
	ctx        context.Context
	done       bool
	pullStop   func()
	nextRecord func() (CommitRecord, error)
	report     revision.WalkReport
	notices    []string
}

// Next advances the stream and returns the next [CommitRecord], or [io.EOF]
// when traversal completes or after the stream is closed or terminated by an
// error.
func (s *Stream) Next() (CommitRecord, error) {
	if s == nil {
		panic("porcelain/log: nil *Stream in Next is misuse")
	}
	if s.done || s.nextRecord == nil {
		return CommitRecord{}, io.EOF
	}
	rec, err := s.nextRecord()
	if err != nil {
		s.closePull()
		return CommitRecord{}, err
	}
	return rec, nil
}

// Close releases any underlying walk resources. Close is idempotent.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.closePull()
	return nil
}

func (s *Stream) closePull() {
	s.done = true
	if s.pullStop != nil {
		stop := s.pullStop
		s.pullStop = nil
		stop()
	}
}

// Report returns the shallow and promised-cut [revision.WalkReport] observed by
// the stream upon completion.
func (s *Stream) Report() revision.WalkReport {
	if s == nil {
		return revision.WalkReport{}
	}
	return revision.WalkReport{
		Shallow:      s.report.Shallow,
		PromisedCuts: slices.Clone(s.report.PromisedCuts),
	}
}

// Notices returns a copy of any non-fatal notices (such as pruned reflog
// objects) emitted while opening the stream.
func (s *Stream) Notices() []string {
	if s == nil || len(s.notices) == 0 {
		return nil
	}
	return slices.Clone(s.notices)
}

// CountResult holds structured non-boundary commit counts from [RevListCount].
type CountResult struct {
	Total           int
	Left            int
	Right           int
	NonEquivalent   int
	PatchEquivalent int
	Report          revision.WalkReport
	Notices         []string
}

// DiskUsageOptions configures [DiskUsage].
type DiskUsageOptions struct {
	RevisionQueryOptions
	IncludeObjects bool
}

// DefaultDiskUsageOptions returns standard [DiskUsageOptions] initialized with
// [DefaultRevisionQueryOptions].
func DefaultDiskUsageOptions() DiskUsageOptions {
	return DiskUsageOptions{
		RevisionQueryOptions: DefaultRevisionQueryOptions(),
	}
}

// DiskUsageResult holds the exact stored on-disk byte sum of selected objects
// and dependency walk reports from [DiskUsage].
type DiskUsageResult struct {
	Bytes        uint64
	ObjectCount  int
	WalkReport   revision.WalkReport
	ObjectReport revision.ObjectWalkReport
	Notices      []string
}

func validateRevisionQueryOptions(op string, opts RevisionQueryOptions) error {
	sel := normalizeDiffSelector(opts.Selector)
	if len(opts.Operands) > 0 && len(opts.Selectors) > 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors",
			Reason:    "cannot specify both Operands and Selectors; wrap mixed CLI operands with OperandSelector",
		}
	}
	if len(opts.AncestryRevisions) > 0 && len(opts.AncestryAnchors) > 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "AncestryAnchors",
			Reason:    "cannot specify both AncestryRevisions and AncestryAnchors",
		}
	}
	if len(opts.Pathspecs) > 0 && sel != nil {
		return &InvalidOptionsError{Operation: op, Option: "Selector", Reason: "Pathspecs and Selector cannot both be set"}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return &InvalidOptionsError{Operation: op, Option: "GlobCompiler", Reason: "typed-nil GlobCompilerFunc"}
	}
	if opts.MaxCount < Unlimited {
		return &InvalidOptionsError{Operation: op, Option: "MaxCount", Value: strconv.Itoa(opts.MaxCount), Reason: "MaxCount must be >= -1"}
	}
	if opts.OldestCount < Unlimited {
		return &InvalidOptionsError{Operation: op, Option: "OldestCount", Value: strconv.Itoa(opts.OldestCount), Reason: "OldestCount must be >= -1"}
	}
	if opts.MaxParents < Unlimited {
		return &InvalidOptionsError{Operation: op, Option: "MaxParents", Value: strconv.Itoa(opts.MaxParents), Reason: "MaxParents must be >= -1"}
	}
	if opts.MinParents < 0 {
		return &InvalidOptionsError{Operation: op, Option: "MinParents", Value: strconv.Itoa(opts.MinParents), Reason: "MinParents must be >= 0"}
	}
	if opts.MaxCount >= 0 && opts.OldestCount >= 0 {
		return &InvalidOptionsError{Operation: op, Option: "OldestCount", Reason: "cannot specify both MaxCount and OldestCount"}
	}
	if opts.Since.IsZero() && opts.SinceFilterOnly {
		return &InvalidOptionsError{Operation: op, Option: "SinceFilterOnly", Reason: "SinceFilterOnly requires a non-zero Since timestamp"}
	}
	if opts.ReflogWalk {
		if opts.NoWalk != revision.NoWalkNone {
			return &InvalidOptionsError{Operation: op, Option: "ReflogWalk", Reason: "ReflogWalk cannot be combined with NoWalk"}
		}
		if opts.MergeConflictWalk {
			return &InvalidOptionsError{Operation: op, Option: "ReflogWalk", Reason: "ReflogWalk cannot be combined with MergeConflictWalk"}
		}
		if opts.Reverse {
			return &InvalidOptionsError{Operation: op, Option: "Reverse", Reason: "ReflogWalk cannot be combined with Reverse"}
		}
		if opts.AncestryPath || len(opts.AncestryAnchors) > 0 || len(opts.AncestryRevisions) > 0 {
			return &InvalidOptionsError{Operation: op, Option: "AncestryPath", Reason: "ReflogWalk cannot be combined with AncestryPath"}
		}
		if opts.SideFilter != revision.SideFilterNone || opts.TrackSides {
			return &InvalidOptionsError{Operation: op, Option: "SideFilter", Reason: "ReflogWalk cannot be combined with symmetric side tracking or filtering"}
		}
		if opts.PatchEquivalence != revision.PatchEquivNone {
			return &InvalidOptionsError{Operation: op, Option: "PatchEquivalence", Reason: "ReflogWalk cannot be combined with patch-equivalence options"}
		}
		for _, st := range opts.ReflogStarts {
			if !st.Selector.Valid() {
				return &InvalidOptionsError{Operation: op, Option: "ReflogStarts.Selector", Value: st.Selector.String(), Reason: "unknown reflog start selector"}
			}
			if st.Name.IsZero() {
				return &InvalidOptionsError{Operation: op, Option: "ReflogStarts.Name", Reason: "empty reference name in ReflogStarts"}
			}
			if st.Selector == revision.ReflogSelectIndex && st.Index < 0 {
				return &InvalidOptionsError{Operation: op, Option: "ReflogStarts.Index", Reason: "negative reflog index selector"}
			}
			if st.Selector != revision.ReflogSelectIndex && st.Index != 0 {
				return &InvalidOptionsError{Operation: op, Option: "ReflogStarts.Index", Reason: "non-zero Index requires ReflogSelectIndex"}
			}
			if st.Selector != revision.ReflogSelectDate && st.Time != (object.RecordedTime{}) {
				return &InvalidOptionsError{Operation: op, Option: "ReflogStarts.Time", Reason: "non-zero Time requires ReflogSelectDate"}
			}
		}
	} else {
		if len(opts.ReflogGrepPatterns) > 0 {
			return &InvalidOptionsError{Operation: op, Option: "ReflogGrepPatterns", Reason: "ReflogGrepPatterns requires ReflogWalk"}
		}
		if len(opts.ReflogStarts) > 0 {
			return &InvalidOptionsError{Operation: op, Option: "ReflogStarts", Reason: "ReflogStarts requires ReflogWalk"}
		}
	}
	return nil
}

func validateLogOptions(op string, opts Options) error {
	if err := validateRevisionQueryOptions(op, opts.RevisionQueryOptions); err != nil {
		return err
	}
	sel := normalizeDiffSelector(opts.Selector)
	if !opts.Decorate.Valid() {
		return &InvalidOptionsError{Operation: op, Option: "Decorate", Value: opts.Decorate.String(), Reason: "unknown decoration mode"}
	}
	if !opts.DiffMerges.Valid() {
		return &InvalidOptionsError{Operation: op, Option: "DiffMerges", Value: opts.DiffMerges.String(), Reason: "unknown merge comparison mode"}
	}
	if !opts.ConfiguredDiffMerges.Valid() || opts.ConfiguredDiffMerges == DiffMergesOn {
		return &InvalidOptionsError{Operation: op, Option: "ConfiguredDiffMerges", Value: opts.ConfiguredDiffMerges.String(), Reason: "invalid configured merge comparison mode"}
	}
	if opts.VerifySignatures && opts.SignatureVerifier == nil {
		return &InvalidOptionsError{Operation: op, Option: "SignatureVerifier", Reason: "VerifySignatures requires a non-nil SignatureVerifier"}
	}
	if opts.FollowRenameLimit < 0 {
		return &InvalidOptionsError{Operation: op, Option: "FollowRenameLimit", Reason: "FollowRenameLimit must be >= 0"}
	}
	if opts.FollowMinimumScore < 0 || opts.FollowMinimumScore > diff.MaxGitScore {
		return &InvalidOptionsError{Operation: op, Option: "FollowMinimumScore", Reason: "FollowMinimumScore must be within [0, MaxGitScore]"}
	}
	if len(opts.LineRanges) > 0 {
		if len(opts.Pathspecs) > 0 || sel != nil {
			return &InvalidOptionsError{Operation: op, Option: "LineRanges", Reason: "line-range history cannot be combined with accompanying pathspecs"}
		}
		if opts.FullDiff {
			return &InvalidOptionsError{Operation: op, Option: "FullDiff", Reason: "line-range history cannot be combined with FullDiff"}
		}
		if opts.ReflogWalk || opts.MergeConflictWalk || opts.NoWalk != revision.NoWalkNone {
			return &InvalidOptionsError{Operation: op, Option: "LineRanges", Reason: "line-range history cannot be combined with ReflogWalk, MergeConflictWalk, or NoWalk"}
		}
	}
	if err := lines.ValidateOptions(opts.Content.Lines); err != nil {
		return &InvalidOptionsError{
			Operation: op,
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
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Pipeline",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return nil
}

func resolveEffectiveDiffMerges(opts Options) (mode DiffMergesMode, explicit bool) {
	cfgDef := opts.ConfiguredDiffMerges
	if cfgDef == DiffMergesUnset {
		cfgDef = DiffMergesSeparate
	}
	switch opts.DiffMerges {
	case DiffMergesOff:
		return DiffMergesOff, true
	case DiffMergesFirstParent:
		return DiffMergesFirstParent, true
	case DiffMergesSeparate:
		return DiffMergesSeparate, true
	case DiffMergesOn:
		return cfgDef, true
	default:
		if opts.FirstParent {
			return DiffMergesFirstParent, false
		}
		return DiffMergesOff, false
	}
}

func buildPathspecSelector(
	op string,
	prefix string,
	rawPathspecs []string,
	explicitSel diff.Selector,
	glob pattern.GlobCompiler,
	attrs attr.Reader,
) (diff.Selector, *pathspec.Pathspec, error) {
	explicitSel = normalizeDiffSelector(explicitSel)
	if explicitSel != nil {
		return explicitSel, nil, nil
	}
	if len(rawPathspecs) == 0 {
		return nil, nil, nil
	}
	ps, err := pathspec.ParseWithCompiler(context.Background(), prefix, pathspec.ScopePrefix, glob, rawPathspecs...)
	if err != nil {
		return nil, nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Pathspecs",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return ps.SelectorWithAttrs(attrs), &ps, nil
}

func exactPathsSelector(paths []string) diff.Selector {
	if len(paths) == 0 {
		return nil
	}
	exact := make(map[string]struct{}, len(paths))
	dirPrefixes := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		exact[p] = struct{}{}
		dirPrefixes = append(dirPrefixes, p)
	}
	return diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Kind == diff.SubjectDirectory {
			pfx := in.Path + "/"
			for _, p := range dirPrefixes {
				if strings.HasPrefix(p, pfx) {
					return diff.Selection{
						Select:      false,
						Descendants: diff.DescendantsInclude,
					}, nil
				}
			}
			return diff.Selection{
				Select:      false,
				Descendants: diff.DescendantsExclude,
			}, nil
		}
		_, ok := exact[in.Path]
		return diff.Selection{
			Select:      ok,
			Descendants: diff.DescendantsExclude,
		}, nil
	})
}

func literalPathspecSelector(op string, paths []string, attrs attr.Reader) (diff.Selector, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	items := make([]pathspec.ItemSpec, len(paths))
	for i, p := range paths {
		items[i] = pathspec.ItemSpec{
			Path:    p,
			Mode:    pathspec.PatternLiteral,
			FromTop: true,
		}
	}
	ps, err := pathspec.New(pathspec.Spec{Items: items})
	if err != nil {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "Pathspecs",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return ps.SelectorWithAttrs(attrs), nil
}

func resolveConflictHead(ctx context.Context, target Target, conflictHead object.ID) (object.ID, string, error) {
	if conflictHead.IsSet() && !conflictHead.IsNull() {
		return conflictHead, "MERGE_HEAD", nil
	}
	if target.state != nil {
		st, err := target.state.ReadState(ctx)
		if err != nil {
			return object.ID{}, "", err
		}
		if st.Native != nil {
			ns := st.Native
			if ns.Merge != nil && len(ns.Merge.Heads) > 0 && ns.Merge.Heads[0].IsSet() && !ns.Merge.Heads[0].IsNull() {
				return ns.Merge.Heads[0], "MERGE_HEAD", nil
			}
			if ns.CherryPickHead.IsSet() && !ns.CherryPickHead.IsNull() {
				return ns.CherryPickHead, "CHERRY_PICK_HEAD", nil
			}
			if ns.Sequencer != nil && ns.Sequencer.CherryPickHead.IsSet() && !ns.Sequencer.CherryPickHead.IsNull() {
				return ns.Sequencer.CherryPickHead, "CHERRY_PICK_HEAD", nil
			}
			if ns.RevertHead.IsSet() && !ns.RevertHead.IsNull() {
				return ns.RevertHead, "REVERT_HEAD", nil
			}
			if ns.Sequencer != nil && ns.Sequencer.RevertHead.IsSet() && !ns.Sequencer.RevertHead.IsNull() {
				return ns.Sequencer.RevertHead, "REVERT_HEAD", nil
			}
			if ns.RebaseHead.IsSet() && !ns.RebaseHead.IsNull() {
				return ns.RebaseHead, "REBASE_HEAD", nil
			}
			if ns.Rebase != nil && ns.Rebase.StoppedSHA.IsSet() && !ns.Rebase.StoppedSHA.IsNull() {
				return ns.Rebase.StoppedSHA, "REBASE_HEAD", nil
			}
		}
	}
	if target.refs != nil {
		for _, pseudo := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD"} {
			nm, nErr := reference.NewName(pseudo)
			if nErr != nil {
				continue
			}
			res, rErr := reference.Resolve(ctx, target.refs, nm)
			if rErr != nil {
				if isSkippableEnumeratedRefError(rErr, false) {
					continue
				}
				return object.ID{}, "", rErr
			}
			if !res.Unborn && !res.ID.IsAbsent() {
				return res.ID, pseudo, nil
			}
		}
	}
	return object.ID{}, "", nil
}

func collectConflictedPaths(ctx context.Context, target Target, baseSel diff.Selector) ([]string, error) {
	if target.idx == nil {
		return nil, nil
	}
	snap, err := target.idx.ReadIndex(ctx)
	if err != nil {
		return nil, err
	}
	if snap.Index == nil {
		return nil, nil
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, ent := range snap.Index.Entries() {
		if ent.Stage == index.StageMerged {
			continue
		}
		if _, dup := seen[ent.Path]; dup {
			continue
		}
		if baseSel != nil {
			kind := diff.SubjectRegular
			if ent.Mode == object.ModeGitlink {
				kind = diff.SubjectSubmodule
			}
			selRes, sErr := diff.ApplySelector(ctx, baseSel, diff.SelectInput{
				Path:  ent.Path,
				Kind:  kind,
				Shape: diff.ShapeFilesOnly,
			})
			if sErr != nil {
				return nil, sErr
			}
			if !selRes.Select {
				continue
			}
		}
		seen[ent.Path] = struct{}{}
		paths = append(paths, ent.Path)
	}
	slices.Sort(paths)
	return paths, nil
}

func loadNotesTrees(ctx context.Context, target Target, opts Options) ([]loadedNotesRef, error) {
	var refs []reference.Name
	if opts.IncludeDefaultNotes {
		refs = append(refs, reference.MustNewName("refs/notes/commits"))
	}
	for _, nr := range opts.NotesRefs {
		if !nr.IsZero() && !slices.Contains(refs, nr) {
			refs = append(refs, nr)
		}
	}
	if len(refs) == 0 || target.refs == nil {
		return nil, nil
	}
	var out []loadedNotesRef
	for _, nr := range refs {
		res, rErr := reference.Resolve(ctx, target.refs, nr)
		if rErr != nil {
			if isSkippableEnumeratedRefError(rErr, true) {
				continue
			}
			return nil, rErr
		}
		if res.Unborn || res.ID.IsAbsent() {
			continue
		}
		obj, oErr := target.objs.Object(ctx, res.ID)
		if oErr != nil {
			return nil, oErr
		}
		peeled, pErr := revision.PeelToTree(ctx, obj)
		if pErr != nil {
			if errors.Is(pErr, object.ErrUnexpectedObjectType) {
				continue
			}
			return nil, pErr
		}
		nt, nErr := objnotes.Open(ctx, target.format, peeled)
		if nErr != nil {
			return nil, nErr
		}
		out = append(out, loadedNotesRef{ref: nr, tree: nt})
	}
	return out, nil
}

type loadedNotesRef struct {
	ref  reference.Name
	tree *objnotes.Tree
}

func lookupCommitNotes(ctx context.Context, notesList []loadedNotesRef, commitID object.ID) ([]NoteRecord, error) {
	if len(notesList) == 0 {
		return nil, nil
	}
	var out []NoteRecord
	for _, ln := range notesList {
		blob, ok, err := ln.tree.Get(ctx, commitID)
		if err != nil {
			return nil, err
		}
		if !ok || blob == nil {
			continue
		}
		data, rErr := object.ReadAll(ctx, blob)
		if rErr != nil {
			return nil, rErr
		}
		out = append(out, NoteRecord{
			Ref:     ln.ref,
			NoteID:  blob.ID(),
			Content: data,
		})
	}
	return out, nil
}

func verifyCommitAndMergeTags(
	ctx context.Context,
	cm object.Commit,
	parents []object.Commit,
	verifier signature.Verifier,
	formats []signature.Format,
) (*SignatureRecord, []MergeTagRecord, error) {
	verdict, err := signature.Verify(ctx, cm, verifier, formats...)
	if err != nil {
		return nil, nil, err
	}
	rec := verdictToRecord(verdict)

	headers, hErr := cm.ExtraHeaders(ctx)
	if hErr != nil {
		return &rec, nil, hErr
	}
	var mergeTags []MergeTagRecord
	for _, hdr := range headers {
		if hdr.Name != "mergetag" {
			continue
		}
		split, sErr := signature.SplitMergeTag(ctx, cm.Format(), hdr, formats...)
		if sErr != nil {
			return &rec, nil, sErr
		}
		mtVerdict, vErr := signature.VerifySplit(ctx, split, verifier)
		if vErr != nil {
			return &rec, nil, vErr
		}
		rawTagBytes := []byte(hdr.Value)
		if hdr.Value != "" {
			rawTagBytes = []byte(hdr.Value + "\n")
		}
		var (
			tagName   string
			targetID  object.ID
			targetKnd object.Kind
		)
		tagContent := object.NewBytesContent(rawTagBytes)
		if tagID, idErr := object.ComputeID(ctx, cm.Format(), object.KindTag, tagContent); idErr == nil {
			if tagObj, dErr := object.NewLazyObject(tagID, object.KindTag, tagContent, nil); dErr == nil {
				if tg, ok := tagObj.(object.Tag); ok {
					tagName, _ = tg.Name(ctx)
					if tgt, tErr := tg.Target(ctx); tErr == nil && tgt != nil {
						targetID = tgt.ID()
						targetKnd = tgt.Kind()
					}
				}
			}
		}
		parentIdx := -1
		matchesParent := false
		for i, p := range parents {
			if p.ID() == targetID {
				parentIdx = i
				matchesParent = true
				break
			}
		}
		mergeTags = append(mergeTags, MergeTagRecord{
			ParentIndex:         parentIdx,
			TagName:             tagName,
			TargetID:            targetID,
			TargetKind:          targetKnd,
			TargetMatchesParent: matchesParent,
			Signature:           verdictToRecord(mtVerdict),
		})
	}
	return &rec, mergeTags, nil
}

func populateCommitRecordMetadata(
	ctx context.Context,
	op string,
	cm object.Commit,
	parentIDs []object.ID,
	origParentIDs []object.ID,
	origParentCommits []object.Commit,
	sourceTracker *tipSourceTracker,
	decorations map[object.ID][]Decoration,
	notesList []loadedNotesRef,
	opts Options,
) (CommitRecord, error) {
	tr, err := cm.Tree(ctx)
	if err != nil {
		return CommitRecord{}, err
	}
	author, err := cm.Author(ctx)
	if err != nil {
		return CommitRecord{}, err
	}
	committer, err := cm.Committer(ctx)
	if err != nil {
		return CommitRecord{}, err
	}
	msgCnt, err := cm.Message(ctx)
	if err != nil {
		return CommitRecord{}, err
	}
	msgBytes, err := readContentBytes(ctx, msgCnt)
	if err != nil {
		return CommitRecord{}, err
	}

	rec := CommitRecord{
		Commit:          cm,
		ID:              cm.ID(),
		TreeID:          tr.ID(),
		Parents:         parentIDs,
		OriginalParents: origParentIDs,
		Author:          author,
		Committer:       committer,
		Message:         msgBytes,
	}
	if sourceTracker != nil {
		src, sErr := sourceTracker.Lookup(ctx, cm.ID())
		if sErr != nil {
			return CommitRecord{}, wrapRevisionWalkError(op, sErr)
		}
		rec.Source = src
	}
	if decorations != nil {
		rec.Decorations = slices.Clone(decorations[cm.ID()])
	}
	if len(notesList) > 0 {
		nRecs, nErr := lookupCommitNotes(ctx, notesList, cm.ID())
		if nErr != nil {
			return CommitRecord{}, nErr
		}
		rec.Notes = nRecs
	}
	if opts.VerifySignatures {
		sigRec, mtRecs, sErr := verifyCommitAndMergeTags(ctx, cm, origParentCommits, opts.SignatureVerifier, opts.SignatureFormats)
		if sErr != nil {
			return CommitRecord{}, sErr
		}
		rec.CommitSignature = sigRec
		rec.MergeTags = mtRecs
	}
	return rec, nil
}

func buildMessageFilter(op string, opts RevisionQueryOptions, notesList []loadedNotesRef) (*revision.MessageFilter, error) {
	hasAny := len(opts.GrepPatterns) > 0 ||
		len(opts.AuthorPatterns) > 0 ||
		len(opts.CommitterPatterns) > 0 ||
		len(opts.ReflogGrepPatterns) > 0
	if !hasAny {
		return nil, nil
	}
	if !opts.PatternEngine.Valid() {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "PatternEngine",
			Value:     opts.PatternEngine.String(),
			Reason:    "unknown message pattern engine",
		}
	}
	mf := &revision.MessageFilter{
		Patterns:          slices.Clone(opts.GrepPatterns),
		AuthorPatterns:    slices.Clone(opts.AuthorPatterns),
		CommitterPatterns: slices.Clone(opts.CommitterPatterns),
		ReflogPatterns:    slices.Clone(opts.ReflogGrepPatterns),
		Engine:            opts.PatternEngine,
		RegexCompiler:     opts.RegexCompiler,
		CaseFold:          opts.CaseFold,
		AllMatch:          opts.AllMatch,
		Invert:            opts.InvertMatch,
		Locale:            opts.RegexLocale,
		UTF8:              opts.UTF8,
		TargetEncoding:    opts.TargetEncoding,
		EncodingConverter: opts.EncodingConverter,
		IdentityMapper:    opts.IdentityMapper,
	}
	if len(notesList) > 0 {
		mf.NoteLookup = revision.NoteLookupFunc(func(ctx context.Context, commitID object.ID) ([]byte, bool, error) {
			recs, err := lookupCommitNotes(ctx, notesList, commitID)
			if err != nil || len(recs) == 0 {
				return nil, false, err
			}
			var combined []byte
			for i, r := range recs {
				if i > 0 && len(combined) > 0 && combined[len(combined)-1] != '\n' {
					combined = append(combined, '\n')
				}
				combined = append(combined, r.Content...)
			}
			return combined, true, nil
		})
	}
	return mf, nil
}

func hasPickaxeSearch(s content.ContentSearchOptions) bool {
	if s.Kind != content.PickaxeNone {
		return true
	}
	if s.Predicate != nil {
		if fn, ok := s.Predicate.(content.DiffPredicateFunc); !ok || fn != nil {
			return true
		}
	}
	if s.OccurrenceMatcher != nil {
		if fn, ok := s.OccurrenceMatcher.(content.OccurrenceMatcherFunc); !ok || fn != nil {
			return true
		}
	}
	if s.ChangedLineMatcher != nil {
		if fn, ok := s.ChangedLineMatcher.(lines.LineMatcherFunc); !ok || fn != nil {
			return true
		}
	}
	return false
}

func hasDiffSelection(p content.PipelineOptions) bool {
	return hasPickaxeSearch(p.Search) || content.StatusFilterActive(p.StatusFilter)
}

func ensureTreeCopySources(ctx context.Context, oldTree object.Tree, det *diff.DetectionOptions) error {
	if det == nil || det.Policy == nil || det.CopySources != nil {
		return nil
	}
	cir, ok := det.Policy.(diff.CopyInventoryRequirer)
	if !ok || !cir.RequiresCopyInventory() {
		return nil
	}
	if oldTree == nil {
		det.CopySources = []diff.Side{}
		return nil
	}
	cs, err := diff.CollectCopySources(ctx, oldTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return err
	}
	if cs == nil {
		cs = []diff.Side{}
	}
	det.CopySources = cs
	return nil
}

func anyNonEmptyComparison(comps []ParentComparison) bool {
	for _, c := range comps {
		if len(c.Diffs) > 0 {
			return true
		}
	}
	return false
}

type preparedCommitDiff struct {
	contentOpts content.Options
	pipeOpts    content.PipelineOptions
	source      diff.ContentSource
}

func buildPreparedCommitDiff(ctx context.Context, target Target, opts Options) (preparedCommitDiff, error) {
	contentOpts := opts.Content
	if contentOpts.RegexCompiler == nil {
		contentOpts.RegexCompiler = opts.RegexCompiler
	}
	if contentOpts.Locale == "" {
		contentOpts.Locale = string(opts.RegexLocale)
	}
	if contentOpts.Profiles == nil && (opts.Attrs != nil || len(opts.Drivers) > 0) {
		contentOpts.Profiles = driver.NewResolver(driver.ResolverOptions{
			AttrReader: opts.Attrs,
			Drivers:    opts.Drivers,
		})
	}

	src := diff.ReaderContentSource(target.objs)
	pipeOpts := opts.Pipeline
	if pipeOpts.Detection.Content == nil {
		pipeOpts.Detection.Content = src
	}
	if pipeOpts.Break.Enabled && pipeOpts.Break.Content == nil {
		pipeOpts.Break.Content = src
	}
	if pipeOpts.Search.Source == nil {
		pipeOpts.Search.Source = src
	}
	if pipeOpts.Search.Content.RegexCompiler == nil {
		pipeOpts.Search.Content.RegexCompiler = opts.RegexCompiler
	}
	if pipeOpts.Search.Content.Locale == "" {
		pipeOpts.Search.Content.Locale = string(opts.RegexLocale)
	}
	if pipeOpts.Search.Content.Profiles == nil {
		pipeOpts.Search.Content.Profiles = contentOpts.Profiles
	}
	if hasPickaxeSearch(pipeOpts.Search) {
		preSearch, err := content.PrecompileContentSearch(ctx, pipeOpts.Search)
		if err != nil {
			return preparedCommitDiff{}, err
		}
		pipeOpts.Search = preSearch
	}
	return preparedCommitDiff{
		contentOpts: contentOpts,
		pipeOpts:    pipeOpts,
		source:      src,
	}, nil
}

func finalizeCommitComparison(
	ctx context.Context,
	target Target,
	parentID object.ID,
	isRoot bool,
	diffs []diff.TreeDifference,
	policyName string,
	contentOpts content.Options,
	src diff.ContentSource,
	opts Options,
	wantStat bool,
	wantPatch bool,
) (ParentComparison, error) {
	comp := ParentComparison{
		ParentID: parentID,
		IsRoot:   isRoot,
		Diffs:    diffs,
	}
	if wantStat {
		stOpts := content.DefaultStatOptions()
		stOpts.Source = src
		stOpts.Content = contentOpts
		summary, sErr := content.ComputeStat(ctx, diffs, stOpts)
		if sErr != nil {
			return ParentComparison{}, sErr
		}
		comp.Stat = &summary
	}
	if wantPatch {
		renderOpts := opts.PatchRender
		renderOpts.Format = target.format
		bOpts := patch.DefaultBuildOptions()
		bOpts.Source = src
		bOpts.Content = contentOpts
		bOpts.Render = renderOpts
		bOpts.DetectionPolicyName = policyName
		built, bErr := patch.Build(ctx, diffs, bOpts)
		if bErr != nil {
			return ParentComparison{}, bErr
		}
		rawBytes, fErr := patch.Format(ctx, built, renderOpts)
		if fErr != nil {
			return ParentComparison{}, fErr
		}
		comp.Patch = &built
		comp.PatchBytes = rawBytes
	}
	return comp, nil
}

func compareTreesForCommit(
	ctx context.Context,
	target Target,
	oldTree object.Tree,
	newTree object.Tree,
	parentID object.ID,
	isRoot bool,
	treeSel diff.Selector,
	prepDiff preparedCommitDiff,
	opts Options,
	wantStat bool,
	wantPatch bool,
) (ParentComparison, error) {
	dtOpts := diff.DefaultTreeWalkOptions()
	dtOpts.Selector = treeSel
	rawDiffs, err := diff.Trees(ctx, oldTree, newTree, dtOpts)
	if err != nil {
		return ParentComparison{}, err
	}

	pipeOpts := prepDiff.pipeOpts
	if err := ensureTreeCopySources(ctx, oldTree, &pipeOpts.Detection); err != nil {
		return ParentComparison{}, err
	}
	pRes, err := content.RunPipeline(ctx, rawDiffs, pipeOpts)
	if err != nil {
		return ParentComparison{}, err
	}
	return finalizeCommitComparison(
		ctx,
		target,
		parentID,
		isRoot,
		pRes.Diffs,
		pRes.Report.Evidence.PolicyName,
		prepDiff.contentOpts,
		prepDiff.source,
		opts,
		wantStat,
		wantPatch,
	)
}

func compareSingleFollowTreesForCommit(
	ctx context.Context,
	target Target,
	oldTree object.Tree,
	newTree object.Tree,
	parentID object.ID,
	isRoot bool,
	followedPath string,
	prepDiff preparedCommitDiff,
	opts Options,
	wantStat bool,
	wantPatch bool,
) (ParentComparison, error) {
	dtOpts := diff.DefaultTreeWalkOptions()
	dtOpts.Selector = exactPathsSelector([]string{followedPath})
	rawDiffs, err := diff.Trees(ctx, oldTree, newTree, dtOpts)
	if err != nil {
		return ParentComparison{}, err
	}

	pipeOpts := prepDiff.pipeOpts
	src := prepDiff.source
	var followPolicyName string

	if !isRoot && len(rawDiffs) == 1 && !rawDiffs[0].Old.Present && rawDiffs[0].New.Present {
		fullDiffs, fErr := diff.Trees(ctx, oldTree, newTree, diff.DefaultTreeWalkOptions())
		if fErr != nil {
			return ParentComparison{}, fErr
		}
		if pipeOpts.Break.Enabled {
			fullDiffs, fErr = diff.BreakRewrites(ctx, fullDiffs, pipeOpts.Break)
			if fErr != nil {
				return ParentComparison{}, fErr
			}
		}
		copySources, csErr := diff.CollectCopySources(ctx, oldTree, diff.DefaultTreeWalkOptions())
		if csErr != nil {
			return ParentComparison{}, csErr
		}
		if copySources == nil {
			copySources = []diff.Side{}
		}
		gitOpts := diff.DefaultGitDetectionOptions()
		gitOpts.Mode = diff.DetectCopies
		gitOpts.FindCopiesHarder = true
		gitOpts.SingleFollow = followedPath
		if opts.FollowMinimumScore > 0 {
			gitOpts.MinimumScore = opts.FollowMinimumScore
		}
		if opts.FollowRenameLimit > 0 {
			gitOpts.RenameLimit = opts.FollowRenameLimit
		}
		detOpts := diff.DefaultDetectionOptions()
		detOpts.Policy = diff.GitDetectionPolicy(gitOpts)
		detOpts.Content = src
		detOpts.CopySources = copySources
		rep, dErr := diff.Detect(ctx, fullDiffs, detOpts)
		if dErr != nil {
			return ParentComparison{}, dErr
		}
		followPolicyName = rep.Evidence.PolicyName
		detDiffs := rep.Differences
		if pipeOpts.Break.Enabled {
			detDiffs = diff.MergeBroken(detDiffs)
		}
		for _, d := range detDiffs {
			if d.New.Present && d.New.Path == followedPath {
				rawDiffs = []diff.TreeDifference{d}
				break
			}
		}
		pipeOpts.Detection.Policy = nil
		pipeOpts.Break.Enabled = false
	} else {
		pipeOpts.Detection.Policy = nil
	}

	pRes, err := content.RunPipeline(ctx, rawDiffs, pipeOpts)
	if err != nil {
		return ParentComparison{}, err
	}
	return finalizeCommitComparison(
		ctx,
		target,
		parentID,
		isRoot,
		pRes.Diffs,
		cmp.Or(pRes.Report.Evidence.PolicyName, followPolicyName),
		prepDiff.contentOpts,
		src,
		opts,
		wantStat,
		wantPatch,
	)
}

type sourcePQItem struct {
	cm   object.Commit
	ts   int64
	seq  int
	src  string
	excl bool
}

type sourceMaxHeap []sourcePQItem

func (h sourceMaxHeap) Len() int { return len(h) }
func (h sourceMaxHeap) Less(i, j int) bool {
	if h[i].ts != h[j].ts {
		return h[i].ts > h[j].ts
	}
	if h[i].excl != h[j].excl {
		return h[i].excl
	}
	return h[i].seq < h[j].seq
}
func (h sourceMaxHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *sourceMaxHeap) Push(x any)   { *h = append(*h, x.(sourcePQItem)) }
func (h *sourceMaxHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

type tipSourceTracker struct {
	gt            *revision.GraphTracker
	initStarts    []object.Commit
	initExcludes  []object.Commit
	initSym       *revision.SymmetricPair
	initial       map[object.ID]string
	firstParent   bool
	ignoreMissing bool

	initialized bool
	sources     map[object.ID]string
	excluded    map[object.ID]struct{}
	posEnqueued map[object.ID]struct{}
	pq          sourceMaxHeap
	nextSeq     int
}

func newTipSourceTracker(
	starts []object.Commit,
	excludes []object.Commit,
	sym *revision.SymmetricPair,
	initial map[object.ID]string,
	firstParent bool,
	ignoreMissing bool,
) *tipSourceTracker {
	if len(initial) == 0 {
		return nil
	}
	var symCopy *revision.SymmetricPair
	if sym != nil {
		cp := *sym
		symCopy = &cp
	}
	return &tipSourceTracker{
		gt:            revision.NewGraphTracker(),
		initStarts:    slices.Clone(starts),
		initExcludes:  slices.Clone(excludes),
		initSym:       symCopy,
		initial:       initial,
		firstParent:   firstParent,
		ignoreMissing: ignoreMissing,
	}
}

func (t *tipSourceTracker) enqueueExcluded(ctx context.Context, cm object.Commit) error {
	if cm == nil {
		return nil
	}
	id := cm.ID()
	if _, seen := t.excluded[id]; seen {
		return nil
	}
	ts, pres, err := t.gt.CommitterTime(ctx, cm, false, true)
	if err != nil {
		if t.ignoreMissing && errors.Is(err, object.ErrNotFound) {
			return nil
		}
		return err
	}
	if !pres {
		return nil
	}
	t.excluded[id] = struct{}{}
	heap.Push(&t.pq, sourcePQItem{
		cm:   cm,
		ts:   ts,
		seq:  t.nextSeq,
		excl: true,
	})
	t.nextSeq++
	return nil
}

func (t *tipSourceTracker) enqueuePositive(ctx context.Context, cm object.Commit, src string) error {
	if cm == nil {
		return nil
	}
	id := cm.ID()
	if src == "" {
		src = id.String()
	}
	if _, seen := t.sources[id]; !seen {
		t.sources[id] = src
	}
	if _, isEx := t.excluded[id]; isEx {
		return nil
	}
	if _, pushed := t.posEnqueued[id]; pushed {
		return nil
	}
	ts, pres, err := t.gt.CommitterTime(ctx, cm, true, false)
	if err != nil {
		if t.ignoreMissing && errors.Is(err, object.ErrNotFound) {
			return nil
		}
		return err
	}
	if !pres {
		return nil
	}
	t.posEnqueued[id] = struct{}{}
	heap.Push(&t.pq, sourcePQItem{
		cm:  cm,
		ts:  ts,
		seq: t.nextSeq,
		src: t.sources[id],
	})
	t.nextSeq++
	return nil
}

func (t *tipSourceTracker) ensureInitialized(ctx context.Context) error {
	if t.initialized {
		return nil
	}
	t.initialized = true
	t.sources = make(map[object.ID]string, len(t.initial)*2)
	t.excluded = make(map[object.ID]struct{}, len(t.initExcludes))
	t.posEnqueued = make(map[object.ID]struct{}, len(t.initial)*2)

	for _, ex := range t.initExcludes {
		if err := t.enqueueExcluded(ctx, ex); err != nil {
			return err
		}
	}
	if t.initSym != nil {
		if err := t.enqueuePositive(ctx, t.initSym.Left, t.initial[t.initSym.Left.ID()]); err != nil {
			return err
		}
		if err := t.enqueuePositive(ctx, t.initSym.Right, t.initial[t.initSym.Right.ID()]); err != nil {
			return err
		}
	}
	for _, st := range t.initStarts {
		if err := t.enqueuePositive(ctx, st, t.initial[st.ID()]); err != nil {
			return err
		}
	}
	return nil
}

func (t *tipSourceTracker) Lookup(ctx context.Context, commitID object.ID) (string, error) {
	if t == nil {
		return "", nil
	}
	if err := t.ensureInitialized(ctx); err != nil {
		return "", err
	}
	for t.pq.Len() > 0 {
		if src, ok := t.sources[commitID]; ok {
			return src, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		cur := heap.Pop(&t.pq).(sourcePQItem)
		if cur.excl {
			parents, pres, pErr := t.gt.ExpandParents(ctx, cur.cm, revision.ExpandParentsOptions{
				Started:  false,
				Excluded: true,
			})
			if pErr != nil {
				if t.ignoreMissing && errors.Is(pErr, object.ErrNotFound) {
					continue
				}
				return "", pErr
			}
			if !pres {
				continue
			}
			for _, p := range parents {
				if err := t.enqueueExcluded(ctx, p); err != nil {
					return "", err
				}
			}
			continue
		}

		if _, isEx := t.excluded[cur.cm.ID()]; isEx {
			continue
		}
		parents, pres, pErr := t.gt.ExpandParents(ctx, cur.cm, revision.ExpandParentsOptions{
			Started:         true,
			Excluded:        false,
			FirstParentOnly: t.firstParent,
		})
		if pErr != nil {
			if t.ignoreMissing && errors.Is(pErr, object.ErrNotFound) {
				continue
			}
			return "", pErr
		}
		if !pres {
			continue
		}
		for _, p := range parents {
			if err := t.enqueuePositive(ctx, p, cur.src); err != nil {
				return "", err
			}
		}
	}
	return t.sources[commitID], nil
}

func validateAndParseReflogWalkInputs(op string, target Target, opts RevisionQueryOptions) ([]revparse.Expression, error) {
	if target.reflogs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "reflog.Reader",
			Subject:    op,
		}
	}
	for _, sel := range opts.Selectors {
		if sel.Negative {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors.Negative",
				Reason:    "ReflogWalk does not admit negative tips",
			}
		}
		if sel.Kind != SelectorOperand || sel.Expression == "" || sel.ID.IsSet() || sel.Commit != nil || sel.Symmetric != nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors",
				Reason:    "ReflogWalk requires positive reference operands",
			}
		}
	}
	rawOps := slices.Clone(opts.Operands)
	for _, sel := range opts.Selectors {
		rawOps = append(rawOps, sel.Expression)
	}
	if len(opts.ReflogStarts) == 0 && len(rawOps) == 0 {
		headExpr, hErr := revparse.NewReference(target.HeadRef())
		if hErr != nil {
			return nil, hErr
		}
		return []revparse.Expression{headExpr}, nil
	}
	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = opts.DateParser
	parsed := make([]revparse.Expression, 0, len(rawOps))
	for _, raw := range rawOps {
		expr, pErr := revparse.ParseWithOptions(target.format, raw, pOpts)
		if pErr != nil {
			return nil, pErr
		}
		if expr.IsRange() {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "Operands",
				Value:     raw,
				Reason:    "ReflogWalk does not admit negative tips or revision ranges",
			}
		}
		for _, fi := range expr.Forms() {
			for _, cd := range fi.CategoryDependencies {
				if cd.Dependencies.Has(revparse.DepDateParser) && !hasLogDateParser(opts.DateParser) {
					return nil, &InvalidOptionsError{
						Operation: op,
						Option:    "DateParser",
						Value:     raw,
						Reason:    "textual reflog @{date} selector requires DateParser",
					}
				}
			}
		}
		parsed = append(parsed, expr)
	}
	return parsed, nil
}

func resolveReflogWalkStarts(
	ctx context.Context,
	target Target,
	opts RevisionQueryOptions,
	parsed []revparse.Expression,
) (*revision.ReflogWalk, error) {
	starts := slices.Clone(opts.ReflogStarts)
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
	for _, expr := range parsed {
		objRes, rErr := revparse.ResolveObject(ctx, target.objs, aliasedRefs, expr, ro)
		if rErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(rErr) {
				continue
			}
			return nil, rErr
		}
		obj, oErr := target.objs.Object(ctx, objRes.ID)
		if oErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(oErr) {
				continue
			}
			return nil, oErr
		}
		peeled, pErr := revision.PeelNonTag(ctx, obj)
		if pErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(pErr) {
				continue
			}
			return nil, pErr
		}
		if peeled.Kind() != object.KindCommit {
			continue
		}

		st, ok, sErr := revparse.ResolveReflogStart(ctx, aliasedRefs, expr, ro)
		if sErr != nil {
			if opts.IgnoreMissing && isMissingRevisionError(sErr) {
				continue
			}
			return nil, sErr
		}
		if ok {
			starts = append(starts, st)
		}
	}
	return &revision.ReflogWalk{
		Starts:  starts,
		Reflogs: target.aliasedReflogs(),
		Objects: target.objs,
	}, nil
}

func buildBaseWalkOptions(opts RevisionQueryOptions, fullDiff bool, msgFilter *revision.MessageFilter, pathSel diff.Selector) revision.WalkOptions {
	walkOpts := revision.DefaultWalkOptions()
	walkOpts.Order = opts.Order
	walkOpts.FirstParent = opts.FirstParent
	walkOpts.Reverse = opts.Reverse
	walkOpts.Boundary = opts.Boundary
	walkOpts.MaximalOnly = opts.MaximalOnly
	walkOpts.NoWalk = opts.NoWalk
	walkOpts.AncestryPath = opts.AncestryPath || len(opts.AncestryAnchors) > 0 || len(opts.AncestryRevisions) > 0
	if !opts.Since.IsZero() {
		walkOpts.MinTime = opt.Of(opts.Since.Unix())
		walkOpts.PruneMinTime = !opts.SinceFilterOnly
	}
	if !opts.Until.IsZero() {
		walkOpts.MaxTime = opt.Of(opts.Until.Unix())
	}
	walkOpts.Skip = opts.Skip
	if opts.MaxCount >= 0 {
		walkOpts.MaxCount = opt.Of(opts.MaxCount)
	}
	if opts.OldestCount >= 0 {
		walkOpts.OldestCount = opt.Of(opts.OldestCount)
	}
	walkOpts.MinParents = opts.MinParents
	if opts.MaxParents >= 0 {
		walkOpts.MaxParents = opt.Of(opts.MaxParents)
	}
	walkOpts.TrackSides = opts.TrackSides || opts.SideFilter != revision.SideFilterNone || opts.PatchEquivalence != revision.PatchEquivNone
	walkOpts.SideFilter = opts.SideFilter
	walkOpts.PatchEquivalence = opts.PatchEquivalence
	walkOpts.MessageFilter = msgFilter
	walkOpts.PathSelector = pathSel
	walkOpts.Simplification = opts.Simplification
	walkOpts.Sparse = opts.Sparse
	walkOpts.RewriteParents = opts.RewriteParents
	walkOpts.FullDiff = fullDiff
	walkOpts.ShowPulls = opts.ShowPulls
	walkOpts.RemoveEmpty = opts.RemoveEmpty
	return walkOpts
}

func validateWalkAndFilterCapabilities(op string, walkOpts revision.WalkOptions, msgFilter *revision.MessageFilter) error {
	if vErr := revision.ValidateWalkOptions(walkOpts); vErr != nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "WalkOptions",
			Reason:    vErr.Error(),
			Cause:     vErr,
		}
	}
	if msgFilter != nil && (len(msgFilter.Patterns) > 0 || len(msgFilter.AuthorPatterns) > 0 || len(msgFilter.CommitterPatterns) > 0 || len(msgFilter.ReflogPatterns) > 0) {
		if msgFilter.Engine != revision.PatternFixed && !hasRegexCompiler(msgFilter.RegexCompiler) {
			var dialect regex.Dialect
			switch msgFilter.Engine {
			case revision.PatternBRE:
				dialect = regex.DialectBRE
			case revision.PatternERE:
				dialect = regex.DialectERE
			case revision.PatternPCRE:
				dialect = regex.DialectPerl
			}
			return &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    dialect,
				Detail:     "Log message/author/committer regex filtering requires RegexCompiler",
			}
		}
	}
	return nil
}

func prevalidateAncestryRevisions(op string, format object.Format, dateParser revparse.DateParser, revs []string) error {
	if len(revs) == 0 {
		return nil
	}
	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = dateParser
	for _, revStr := range revs {
		parsed, pErr := revparse.ParseWithOptions(format, revStr, pOpts)
		if pErr != nil {
			return pErr
		}
		if parsed.IsRange() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "AncestryRevisions",
				Value:     revStr,
				Reason:    "ancestry anchor must resolve to a single commit, not a range",
			}
		}
	}
	return nil
}

func resolveAncestryAnchors(ctx context.Context, op string, target Target, opts RevisionQueryOptions) ([]object.Commit, error) {
	if len(opts.AncestryAnchors) == 0 && len(opts.AncestryRevisions) == 0 {
		return nil, nil
	}
	out := make([]object.Commit, 0, len(opts.AncestryAnchors)+len(opts.AncestryRevisions))
	out = append(out, opts.AncestryAnchors...)
	if len(opts.AncestryRevisions) > 0 {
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
		pOpts := revparse.DefaultParseOptions()
		pOpts.DateParser = opts.DateParser
		aliasedRefs := target.aliasedRefs()
		for _, revStr := range opts.AncestryRevisions {
			parsed, pErr := revparse.ParseWithOptions(target.format, revStr, pOpts)
			if pErr != nil {
				return nil, pErr
			}
			ev, eErr := revparse.Eval(ctx, target.objs, aliasedRefs, parsed, ro)
			if eErr != nil {
				return nil, eErr
			}
			if ev.IsRange {
				return nil, &InvalidOptionsError{
					Operation: op,
					Option:    "AncestryRevisions",
					Value:     revStr,
					Reason:    "ancestry anchor must resolve to a single commit, not a range",
				}
			}
			obj, oErr := target.objs.Object(ctx, ev.Object.ID)
			if oErr != nil {
				return nil, oErr
			}
			cm, plErr := revision.PeelToCommit(ctx, obj)
			if plErr != nil {
				return nil, plErr
			}
			out = append(out, cm)
		}
	}
	return out, nil
}

type preparedLogWalk struct {
	walkDef       revision.WalkDefinition
	explicitRoots []revision.ExplicitRoot
	sourceTracker *tipSourceTracker
	decorations   map[object.ID][]Decoration
	notesList     []loadedNotesRef
	pathSel       diff.Selector
	prepDiff      preparedCommitDiff
}

func prepareRevisionWalk(
	ctx context.Context,
	op string,
	target Target,
	opts RevisionQueryOptions,
	logExtras *Options,
	includeObjects bool,
	notices *[]string,
) (preparedLogWalk, error) {
	if logExtras != nil {
		if err := validateLogOptions(op, *logExtras); err != nil {
			return preparedLogWalk{}, err
		}
	} else {
		if err := validateRevisionQueryOptions(op, opts); err != nil {
			return preparedLogWalk{}, err
		}
	}
	if opts.ConflictHead.IsSet() && opts.ConflictHead.Format() != target.format {
		return preparedLogWalk{}, &object.FormatMismatchError{Expected: target.format, Actual: opts.ConflictHead.Format()}
	}
	for _, anc := range opts.AncestryAnchors {
		if anc == nil {
			return preparedLogWalk{}, &InvalidOptionsError{Operation: op, Option: "AncestryAnchors", Reason: "ancestry anchor commit must not be nil"}
		}
		if anc.Format() != target.format {
			return preparedLogWalk{}, &object.FormatMismatchError{Expected: target.format, Actual: anc.Format()}
		}
	}

	var parsedReflogs []revparse.Expression
	if opts.ReflogWalk {
		var rErr error
		parsedReflogs, rErr = validateAndParseReflogWalkInputs(op, target, opts)
		if rErr != nil {
			return preparedLogWalk{}, rErr
		}
	} else if opts.MergeConflictWalk {
		if len(opts.Operands) > 0 || len(opts.Selectors) > 0 {
			return preparedLogWalk{}, &InvalidOptionsError{
				Operation: op,
				Option:    "MergeConflictWalk",
				Reason:    "MergeConflictWalk cannot be combined with Operands or Selectors",
			}
		}
	} else {
		if err := validateAllSelectorSteps(op, target.format, opts.DateParser, opts.Operands, opts.Selectors); err != nil {
			return preparedLogWalk{}, err
		}
	}
	if err := prevalidateAncestryRevisions(op, target.format, opts.DateParser, opts.AncestryRevisions); err != nil {
		return preparedLogWalk{}, err
	}

	pathSel, compiledPS, err := buildPathspecSelector(op, opts.CommandPrefix, opts.Pathspecs, opts.Selector, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return preparedLogWalk{}, err
	}

	preMsgFilter, err := buildMessageFilter(op, opts, nil)
	if err != nil {
		return preparedLogWalk{}, err
	}

	fullDiff := false
	if logExtras != nil {
		fullDiff = logExtras.FullDiff
	}
	walkOpts := buildBaseWalkOptions(opts, fullDiff, preMsgFilter, pathSel)

	var prepDiff preparedCommitDiff
	if logExtras != nil {
		followPathSpec := func(ps *pathspec.Pathspec) (string, bool) {
			if ps == nil {
				return "", false
			}
			items := ps.Items()
			if len(items) != 1 {
				return "", false
			}
			it := items[0]
			if ps.HasExclude() || ps.HasWildcard() || ps.HasAttrPredicates() || it.CaseFold {
				return "", true
			}
			return it.Match, false
		}
		effFollow := logExtras.Follow
		if !effFollow && logExtras.ConfiguredFollow && compiledPS != nil {
			if fp, badMagic := followPathSpec(compiledPS); fp != "" && !badMagic {
				effFollow = true
			}
		}
		if effFollow {
			var followPath string
			if compiledPS != nil {
				fp, badMagic := followPathSpec(compiledPS)
				if badMagic || fp == "" {
					return preparedLogWalk{}, &InvalidOptionsError{
						Operation: op,
						Option:    "Follow",
						Reason:    "rename following requires exactly one literal pathspec without disallowed magic",
					}
				}
				followPath = fp
			} else if len(opts.Pathspecs) == 1 {
				followPath = strings.TrimPrefix(opts.Pathspecs[0], "/")
			} else if pathSel != nil {
				if fpp, ok := diff.UnwrapSelectorAs[revision.FollowPathProvider](pathSel); ok {
					fp, badMagic := fpp.FollowPathSpec()
					if !badMagic {
						followPath = fp
					}
				}
			}
			if followPath == "" {
				return preparedLogWalk{}, &InvalidOptionsError{
					Operation: op,
					Option:    "Follow",
					Reason:    "rename following requires exactly one file path",
				}
			}
			fOpts := revision.DefaultFollowOptions(followPath)
			fOpts.ShowRootDiff = logExtras.ShowRoot
			effDM, _ := resolveEffectiveDiffMerges(*logExtras)
			switch effDM {
			case DiffMergesSeparate:
				fOpts.MergeMode = revision.FollowMergeSeparate
			case DiffMergesFirstParent:
				fOpts.MergeMode = revision.FollowMergeFirstParent
			default:
				fOpts.MergeMode = revision.FollowMergeOmit
			}
			if logExtras.FollowRenameLimit > 0 {
				fOpts.RenameLimit = logExtras.FollowRenameLimit
			}
			if logExtras.FollowMinimumScore > 0 {
				fOpts.MinimumScore = logExtras.FollowMinimumScore
			}
			walkOpts.Follow = &fOpts
		}
	}

	// Complete all option and capability validation BEFORE checking ctx.Err and
	// BEFORE store reads.
	if err := validateWalkAndFilterCapabilities(op, walkOpts, preMsgFilter); err != nil {
		return preparedLogWalk{}, err
	}
	if logExtras != nil {
		prepDiff, err = buildPreparedCommitDiff(ctx, target, *logExtras)
		if err != nil {
			return preparedLogWalk{}, err
		}
	}
	if cErr := ctx.Err(); cErr != nil {
		return preparedLogWalk{}, cErr
	}

	var notesList []loadedNotesRef
	var decMode DecorationMode
	if logExtras != nil {
		notesList, err = loadNotesTrees(ctx, target, *logExtras)
		if err != nil {
			return preparedLogWalk{}, err
		}
		if len(notesList) > 0 && preMsgFilter != nil {
			msgFilter, mErr := buildMessageFilter(op, opts, notesList)
			if mErr != nil {
				return preparedLogWalk{}, mErr
			}
			walkOpts.MessageFilter = msgFilter
		}
		decMode = logExtras.Decorate
	}

	decorations, err := loadCommitDecorations(ctx, target, decMode)
	if err != nil {
		return preparedLogWalk{}, err
	}
	if walkOpts.Simplification == revision.SimplifyByDecoration {
		allDecs := decorations
		if decMode != DecorateFull {
			var dErr error
			allDecs, dErr = loadCommitDecorations(ctx, target, DecorateFull)
			if dErr != nil {
				return preparedLogWalk{}, dErr
			}
		}
		for id := range allDecs {
			walkOpts.DecorationIDs = append(walkOpts.DecorationIDs, id)
		}
	}

	ancAnchors, err := resolveAncestryAnchors(ctx, op, target, opts)
	if err != nil {
		return preparedLogWalk{}, err
	}
	walkOpts.AncestryAnchors = ancAnchors

	var (
		walkDef       revision.WalkDefinition
		explicitRoots []revision.ExplicitRoot
		sourceTracker *tipSourceTracker
	)
	if opts.ReflogWalk {
		rw, rErr := resolveReflogWalkStarts(ctx, target, opts, parsedReflogs)
		if rErr != nil {
			return preparedLogWalk{}, rErr
		}
		walkDef = revision.WalkDefinition{
			Reflog:  rw,
			Options: walkOpts,
		}
	} else if opts.MergeConflictWalk {
		headRef := target.HeadRef()
		headStr := headRef.String()
		if target.refs == nil {
			return preparedLogWalk{}, &PreconditionFailedError{
				Operation: op,
				Check:     "merge-head",
				Subject:   headStr,
				Reason:    "conflict-history walk requires reference.Reader",
			}
		}
		hRes, hErr := reference.Resolve(ctx, target.refs, headRef)
		if hErr != nil && !errors.Is(hErr, reference.ErrNotExist) && !errors.Is(hErr, reference.ErrUnresolvable) {
			return preparedLogWalk{}, hErr
		}
		if hErr != nil || hRes.Unborn || hRes.ID.IsAbsent() {
			return preparedLogWalk{}, &PreconditionFailedError{
				Operation: op,
				Check:     "merge-head",
				Subject:   headStr,
				Reason:    fmt.Sprintf("%s is absent or unborn for conflict-history walk", headStr),
				Cause:     hErr,
			}
		}
		confHeadID, confHeadName, cErr := resolveConflictHead(ctx, target, opts.ConflictHead)
		if cErr != nil {
			return preparedLogWalk{}, cErr
		}
		if confHeadID.IsAbsent() {
			return preparedLogWalk{}, &PreconditionFailedError{
				Operation: op,
				Check:     "conflict-head",
				Reason:    "none of MERGE_HEAD, CHERRY_PICK_HEAD, REVERT_HEAD, or REBASE_HEAD is present",
			}
		}
		headObj, oErr := target.objs.Object(ctx, hRes.ID)
		if oErr != nil {
			return preparedLogWalk{}, oErr
		}
		headCm, pErr := revision.PeelToCommit(ctx, headObj)
		if pErr != nil {
			return preparedLogWalk{}, pErr
		}
		otherObj, oErr := target.objs.Object(ctx, confHeadID)
		if oErr != nil {
			return preparedLogWalk{}, oErr
		}
		otherCm, pErr := revision.PeelToCommit(ctx, otherObj)
		if pErr != nil {
			return preparedLogWalk{}, pErr
		}
		mbRes, bErr := revision.MergeBases(ctx, headCm, otherCm)
		if bErr != nil {
			return preparedLogWalk{}, bErr
		}
		bases := mbRes.Bases
		confPaths, cpErr := collectConflictedPaths(ctx, target, pathSel)
		if cpErr != nil {
			return preparedLogWalk{}, cpErr
		}
		if len(confPaths) > 0 {
			confSel, sErr := literalPathspecSelector(op, confPaths, opts.Attrs)
			if sErr != nil {
				return preparedLogWalk{}, sErr
			}
			walkOpts.PathSelector = confSel
			pathSel = confSel
		} else {
			walkOpts.PathSelector = nil
			pathSel = nil
		}
		walkOpts.TrackSides = true
		walkDef = revision.WalkDefinition{
			Excludes: bases,
			Symmetric: &revision.SymmetricPair{
				Left:  headCm,
				Right: otherCm,
			},
			Options: walkOpts,
		}
		if opts.TrackSources {
			sourceTracker = newTipSourceTracker(nil, bases, walkDef.Symmetric, map[object.ID]string{
				headCm.ID():  headStr,
				otherCm.ID(): cmp.Or(confHeadName, "MERGE_HEAD"),
			}, opts.FirstParent, opts.IgnoreMissing)
		}
	} else {
		revRes, rErr := resolveRevisionInputs(ctx, target, revisionEvalInput{
			op:             op,
			operands:       opts.Operands,
			selectors:      opts.Selectors,
			defaultHEAD:    true,
			ignoreMissing:  opts.IgnoreMissing,
			trackSources:   opts.TrackSources,
			includeObjects: includeObjects,
			singleWorktree: opts.SingleWorktree,
			nsPrefix:       opts.NamespacePrefix,
			commandPrefix:  opts.CommandPrefix,
			regexLocale:    opts.RegexLocale,
			hideRules:      opts.HideRefRulesBySection,
			disambiguate:   opts.Disambiguate,
			dateParser:     opts.DateParser,
			tracking:       opts.Tracking,
			opNames:        opts.OperationNames,
			regexCompiler:  opts.RegexCompiler,
			globCompiler:   opts.GlobCompiler,
			events:         opts.Events,
			notices:        notices,
		})
		if rErr != nil {
			return preparedLogWalk{}, rErr
		}
		walkDef = revRes.walk
		walkDef.Options = walkOpts
		explicitRoots = revRes.explicitRoots
		if opts.TrackSources {
			sourceTracker = newTipSourceTracker(
				walkDef.Starts,
				walkDef.Excludes,
				walkDef.Symmetric,
				revRes.tipSources,
				opts.FirstParent,
				opts.IgnoreMissing,
			)
		}
	}

	return preparedLogWalk{
		walkDef:       walkDef,
		explicitRoots: explicitRoots,
		sourceTracker: sourceTracker,
		decorations:   decorations,
		notesList:     notesList,
		pathSel:       pathSel,
		prepDiff:      prepDiff,
	}, nil
}

// OpenStream validates opts, resolves revisions, and opens an incremental
// [Stream] yielding [CommitRecord] values in walk order without buffering the
// entire history in memory. Callers must invoke [Stream.Close] when done.
func OpenStream(ctx context.Context, target Target, opts Options) (*Stream, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in OpenStream is misuse")
	}
	var notices []string
	return openStream(ctx, "OpenStream", target, opts, &notices)
}

func openStream(ctx context.Context, op string, target Target, opts Options, notices *[]string) (*Stream, error) {
	if err := target.validate(op); err != nil {
		return nil, err
	}
	if len(opts.LineRanges) > 0 {
		return openLineRangeStream(ctx, op, target, opts, notices)
	}

	effDiffMerges, explicitDiffMerges := resolveEffectiveDiffMerges(opts)
	diffSelActive := hasDiffSelection(opts.Pipeline)
	wantOutputDiff := opts.IncludeTreeDiff || opts.IncludeStat || opts.IncludePatch
	mergesNeedDiff := opts.DiffMerges == DiffMergesSeparate || opts.DiffMerges == DiffMergesFirstParent
	wantPatchAll := opts.IncludePatch
	wantPatchMerges := opts.IncludePatch || (mergesNeedDiff && !opts.IncludeTreeDiff && !opts.IncludeStat)

	prep, err := prepareRevisionWalk(ctx, op, target, opts.RevisionQueryOptions, &opts, false, notices)
	if err != nil {
		return nil, err
	}
	walkDef := prep.walkDef
	if len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil {
		return &Stream{
			ctx:     ctx,
			done:    true,
			notices: slices.Clone(*notices),
		}, nil
	}

	if ((explicitDiffMerges && (effDiffMerges == DiffMergesSeparate || effDiffMerges == DiffMergesFirstParent)) || opts.Pipeline.Search.Kind == content.PickaxeObjects) && opts.Simplification == revision.SimplifyDefault {
		walkDef.Options.Simplification = revision.SimplifyFullHistory
	}

	if err := revision.ValidateWalkDefinition(walkDef); err != nil {
		return nil, wrapRevisionWalkError(op, err)
	}

	emptyTree, err := object.NewTree(ctx, target.format, nil)
	if err != nil {
		return nil, err
	}

	computeCommitComps := func(
		cCtx context.Context,
		cm object.Commit,
		cmpParents []object.Commit,
		followedPath string,
		forSelection bool,
	) ([]ParentComparison, error) {
		isMerge := len(cmpParents) > 1
		if !isMerge && !(wantOutputDiff || forSelection) {
			return nil, nil
		}
		if isMerge && (!((wantOutputDiff || mergesNeedDiff || forSelection) && effDiffMerges != DiffMergesOff)) {
			return nil, nil
		}
		tr, tErr := cm.Tree(cCtx)
		if tErr != nil {
			return nil, tErr
		}
		singleFollow := !opts.FullDiff && followedPath != ""
		var diffSel diff.Selector
		if !opts.FullDiff && !singleFollow {
			diffSel = prep.pathSel
		}
		runOne := func(oldTr object.Tree, pID object.ID, isRoot bool, wantPatch bool) (ParentComparison, error) {
			if singleFollow {
				return compareSingleFollowTreesForCommit(cCtx, target, oldTr, tr, pID, isRoot, followedPath, prep.prepDiff, opts, opts.IncludeStat, wantPatch)
			}
			return compareTreesForCommit(cCtx, target, oldTr, tr, pID, isRoot, diffSel, prep.prepDiff, opts, opts.IncludeStat, wantPatch)
		}

		var comps []ParentComparison
		switch len(cmpParents) {
		case 0:
			if opts.ShowRoot {
				comp, cErr := runOne(emptyTree, object.ID{}, true, wantPatchAll)
				if cErr != nil {
					return nil, cErr
				}
				comps = append(comps, comp)
			}
		case 1:
			pTree, ptErr := cmpParents[0].Tree(cCtx)
			if ptErr != nil {
				if isPromisedErr(ptErr) || (opts.IgnoreMissing && isMissingRevisionError(ptErr)) {
					return nil, nil
				}
				return nil, ptErr
			}
			comp, cErr := runOne(pTree, cmpParents[0].ID(), false, wantPatchAll)
			if cErr != nil {
				return nil, cErr
			}
			comps = append(comps, comp)
		default:
			var selectedParents []object.Commit
			switch effDiffMerges {
			case DiffMergesFirstParent:
				selectedParents = cmpParents[:1]
			case DiffMergesSeparate:
				selectedParents = cmpParents
			}
			for _, p := range selectedParents {
				pTree, ptErr := p.Tree(cCtx)
				if ptErr != nil {
					if isPromisedErr(ptErr) || (opts.IgnoreMissing && isMissingRevisionError(ptErr)) {
						continue
					}
					return nil, ptErr
				}
				comp, cErr := runOne(pTree, p.ID(), false, wantPatchMerges)
				if cErr != nil {
					return nil, cErr
				}
				comps = append(comps, comp)
			}
		}
		return comps, nil
	}

	type compCacheKey struct {
		id        object.ID
		followed  string
		reflogPos int
	}
	var cachedComps map[compCacheKey][]ParentComparison
	if diffSelActive {
		cachedComps = make(map[compCacheKey][]ParentComparison)
		walkDef.Options.Predicate = revision.SelectionPredicateFunc(func(pCtx context.Context, cand revision.SelectionCandidate) (bool, error) {
			var origParents []object.Commit
			reflogPos := -1
			if cand.Reflog != nil {
				origParents = cand.Parents
				reflogPos = cand.Reflog.Position
			} else {
				var pErr error
				origParents, pErr = cand.Commit.Parents(pCtx)
				if pErr != nil {
					return false, pErr
				}
			}
			comps, cErr := computeCommitComps(pCtx, cand.Commit, origParents, cand.FollowedPath, true)
			if cErr != nil {
				return false, cErr
			}
			if !anyNonEmptyComparison(comps) {
				return false, nil
			}
			cachedComps[compCacheKey{id: cand.Commit.ID(), followed: cand.FollowedPath, reflogPos: reflogPos}] = comps
			return true, nil
		})
	}

	seq, reportFn := revision.WalkSeq(ctx, walkDef)
	pullNext, pullStop := iter.Pull2(seq)

	stream := &Stream{
		ctx:      ctx,
		pullStop: pullStop,
		notices:  slices.Clone(*notices),
	}
	stream.nextRecord = func() (CommitRecord, error) {
		if cErr := ctx.Err(); cErr != nil {
			return CommitRecord{}, cErr
		}
		ent, wErr, ok := pullNext()
		if !ok {
			stream.report = reportFn()
			return CommitRecord{}, io.EOF
		}
		if wErr != nil {
			return CommitRecord{}, wrapRevisionWalkError(op, wErr)
		}
		if cErr := ctx.Err(); cErr != nil {
			return CommitRecord{}, cErr
		}

		cm := ent.Commit
		parentIDs := make([]object.ID, len(ent.Parents))
		for i, p := range ent.Parents {
			parentIDs[i] = p.ID()
		}
		origParentIDs := make([]object.ID, len(ent.OriginalParents))
		for i, p := range ent.OriginalParents {
			origParentIDs[i] = p.ID()
		}

		rec, rErr := populateCommitRecordMetadata(
			ctx,
			op,
			cm,
			parentIDs,
			origParentIDs,
			ent.OriginalParents,
			prep.sourceTracker,
			prep.decorations,
			prep.notesList,
			opts,
		)
		if rErr != nil {
			return CommitRecord{}, rErr
		}
		rec.Boundary = ent.Boundary
		rec.Side = ent.Side
		rec.PatchEquivalent = ent.PatchEquivalent
		rec.FollowedPath = ent.FollowedPath
		rec.FollowSourcePath = ent.FollowSourcePath
		reflogPos := -1
		if ent.Reflog != nil {
			reflogPos = ent.Reflog.Position
			rec.Reflog = &ReflogEntryRecord{
				Name:         ent.Reflog.Name,
				Position:     ent.Reflog.Position,
				Entry:        ent.Reflog.Entry,
				DateSelected: ent.Reflog.DateSelected,
			}
		}

		isMerge := len(ent.OriginalParents) > 1
		emitComps := wantOutputDiff || (isMerge && mergesNeedDiff && effDiffMerges != DiffMergesOff)
		if emitComps {
			key := compCacheKey{id: cm.ID(), followed: ent.FollowedPath, reflogPos: reflogPos}
			if comps, hasCached := cachedComps[key]; hasCached && !ent.Boundary {
				delete(cachedComps, key)
				rec.Comparisons = comps
			} else {
				comps, cErr := computeCommitComps(ctx, cm, ent.OriginalParents, ent.FollowedPath, false)
				if cErr != nil {
					return CommitRecord{}, cErr
				}
				rec.Comparisons = comps
			}
		} else if cachedComps != nil {
			delete(cachedComps, compCacheKey{id: cm.ID(), followed: ent.FollowedPath, reflogPos: reflogPos})
		}

		return rec, nil
	}
	return stream, nil
}

// Log executes a programmatic commit-history query over target.
func Log(ctx context.Context, target Target, opts Options) (Result, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in Log is misuse")
	}
	var notices []string
	s, err := openStream(ctx, "Log", target, opts, &notices)
	if err != nil {
		return Result{Notices: notices}, err
	}
	defer s.Close()

	var records []CommitRecord
	for {
		rec, nErr := s.Next()
		if errors.Is(nErr, io.EOF) {
			break
		}
		if nErr != nil {
			return Result{Notices: s.Notices()}, nErr
		}
		records = append(records, rec)
	}
	return Result{
		Commits: records,
		Report:  s.Report(),
		Notices: s.Notices(),
	}, nil
}

// RevListCount returns structured integer counts of selected non-boundary
// commits.
func RevListCount(ctx context.Context, target Target, opts RevisionQueryOptions) (CountResult, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in RevListCount is misuse")
	}
	if err := target.validate("RevListCount"); err != nil {
		return CountResult{}, err
	}
	opts.TrackSources = false
	var notices []string
	prep, err := prepareRevisionWalk(ctx, "RevListCount", target, opts, nil, false, &notices)
	if err != nil {
		return CountResult{Notices: notices}, err
	}
	walkDef := prep.walkDef
	if len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil {
		return CountResult{Notices: notices}, nil
	}
	entries, report, err := revision.Collect(ctx, walkDef)
	if err != nil {
		return CountResult{Notices: notices}, wrapRevisionWalkError("RevListCount", err)
	}
	res := CountResult{
		Report:  report,
		Notices: notices,
	}
	for _, ent := range entries {
		if ent.Boundary {
			continue
		}
		res.Total++
		switch ent.Side {
		case revision.SideLeft:
			res.Left++
		case revision.SideRight:
			res.Right++
		}
		if ent.PatchEquivalent {
			res.PatchEquivalent++
		} else {
			res.NonEquivalent++
		}
	}
	return res, nil
}

// DiskUsage returns the exact integer byte sum of the selected objects' stored
// on-disk sizes in target's object store.
func DiskUsage(ctx context.Context, target Target, opts DiskUsageOptions) (DiskUsageResult, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in DiskUsage is misuse")
	}
	if err := target.validate("DiskUsage"); err != nil {
		return DiskUsageResult{}, err
	}
	queryOpts := opts.RevisionQueryOptions
	queryOpts.TrackSources = false

	var notices []string
	prep, err := prepareRevisionWalk(ctx, "DiskUsage", target, queryOpts, nil, opts.IncludeObjects, &notices)
	if err != nil {
		return DiskUsageResult{Notices: notices}, err
	}
	walkDef := prep.walkDef

	seen := make(map[object.ID]struct{})
	var totalBytes uint64
	addID := func(id object.ID) error {
		if _, dup := seen[id]; dup {
			return nil
		}
		seen[id] = struct{}{}
		sz, sErr := object.StoredSize(ctx, target.objs, id)
		if sErr != nil {
			return sErr
		}
		totalBytes += sz
		return nil
	}

	var (
		walkRep revision.WalkReport
		objRep  revision.ObjectWalkReport
	)

	if opts.IncludeObjects {
		if len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil && len(prep.explicitRoots) == 0 {
			return DiskUsageResult{Notices: notices}, nil
		}
		owDef := revision.ObjectWalkDefinition{
			Commits: walkDef,
			Roots:   prep.explicitRoots,
		}
		var entries []revision.ObjectWalkEntry
		var wErr error
		entries, objRep, wErr = revision.CollectObjects(ctx, target.objs, owDef)
		if wErr != nil {
			return DiskUsageResult{Notices: notices}, wrapRevisionWalkError("DiskUsage", wErr)
		}
		walkRep = revision.WalkReport{
			Shallow:      objRep.Shallow,
			PromisedCuts: objRep.PromisedCuts,
		}
		for _, ent := range entries {
			if err := addID(ent.ID); err != nil {
				return DiskUsageResult{
					WalkReport:   walkRep,
					ObjectReport: objRep,
					Notices:      notices,
				}, err
			}
		}
	} else {
		if len(walkDef.Starts) == 0 && walkDef.Symmetric == nil && walkDef.Reflog == nil {
			return DiskUsageResult{Notices: notices}, nil
		}
		var entries []revision.WalkEntry
		var wErr error
		entries, walkRep, wErr = revision.Collect(ctx, walkDef)
		if wErr != nil {
			return DiskUsageResult{Notices: notices}, wrapRevisionWalkError("DiskUsage", wErr)
		}
		for _, ent := range entries {
			if ent.Boundary {
				continue
			}
			if err := addID(ent.Commit.ID()); err != nil {
				return DiskUsageResult{
					WalkReport: walkRep,
					Notices:    notices,
				}, err
			}
		}
	}

	return DiskUsageResult{
		Bytes:        totalBytes,
		ObjectCount:  len(seen),
		WalkReport:   walkRep,
		ObjectReport: objRep,
		Notices:      notices,
	}, nil
}
