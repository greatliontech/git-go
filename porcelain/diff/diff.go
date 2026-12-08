package diff

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

// Mode selects the comparison endpoints of [Diff].
type Mode uint8

const (
	// ModeAuto infers the comparison mode from typed endpoints, `Operands`, and `Cached`.
	ModeAuto Mode = iota
	// ModeIndexToWorktree compares the index against worktree files (`git diff`).
	ModeIndexToWorktree
	// ModeTreeToIndex compares a tree (default `HEAD`, or the empty tree when unborn) against the index (`git diff --cached`).
	ModeTreeToIndex
	// ModeTreeToWorktree compares a tree against worktree files (`git diff <commit>`).
	ModeTreeToWorktree
	// ModeTreeToTree compares two trees (`git diff <A> <B>`, `<A>..<B>`, `<A>...<B>`).
	ModeTreeToTree
	// ModeBlobToBlob compares two blob objects (`git diff <blob1> <blob2>`).
	ModeBlobToBlob
	// ModeBlobToWorktree compares a blob object against a single worktree path (`git diff <blob> <path>`).
	ModeBlobToWorktree
)

// Valid reports whether m is a recognized [Mode].
func (m Mode) Valid() bool {
	return m <= ModeBlobToWorktree
}

// String returns the canonical name of m.
func (m Mode) String() string {
	switch m {
	case ModeAuto:
		return "auto"
	case ModeIndexToWorktree:
		return "index-to-worktree"
	case ModeTreeToIndex:
		return "tree-to-index"
	case ModeTreeToWorktree:
		return "tree-to-worktree"
	case ModeTreeToTree:
		return "tree-to-tree"
	case ModeBlobToBlob:
		return "blob-to-blob"
	case ModeBlobToWorktree:
		return "blob-to-worktree"
	default:
		return fmt.Sprintf("Mode(%d)", uint8(m))
	}
}

type endpointKind uint8

const (
	endpointUnset endpointKind = iota
	endpointTree
	endpointCommit
	endpointBlob
	endpointID
	endpointWorktree
)

// Endpoint identifies one typed comparison side for [Diff]: an [object.Tree],
// [object.Commit], [object.Blob], [object.ID] (with optional synthetic blob
// path and file mode), or a relative worktree file path on `New`
// (`ModeBlobToWorktree`). The zero value is unset.
type Endpoint struct {
	kind     endpointKind
	tree     object.Tree
	commit   object.Commit
	blob     object.Blob
	id       object.ID
	path     string
	blobMode object.Mode
}

// TreeEndpoint constructs an [Endpoint] addressing tr.
func TreeEndpoint(tr object.Tree) Endpoint {
	return Endpoint{kind: endpointTree, tree: tr}
}

// CommitEndpoint constructs an [Endpoint] addressing cm.
func CommitEndpoint(cm object.Commit) Endpoint {
	return Endpoint{kind: endpointCommit, commit: cm}
}

// BlobEndpoint constructs an [Endpoint] addressing bl.
func BlobEndpoint(bl object.Blob) Endpoint {
	return Endpoint{kind: endpointBlob, blob: bl}
}

// IDEndpoint constructs an [Endpoint] addressing id.
func IDEndpoint(id object.ID) Endpoint {
	return Endpoint{kind: endpointID, id: id}
}

// WorktreeEndpoint constructs an [Endpoint] addressing a relative worktree file
// path on `New` for `ModeBlobToWorktree`.
func WorktreeEndpoint(path string) Endpoint {
	return Endpoint{kind: endpointWorktree, path: path}
}

// WithBlobMetadata attaches a synthetic path and file mode (`100644`, `100755`,
// or `120000`) to a blob or blob-resolving ID [Endpoint].
func (e Endpoint) WithBlobMetadata(path string, mode object.Mode) Endpoint {
	e.path = path
	e.blobMode = mode
	return e
}

// IsZero reports whether e is the unset zero [Endpoint].
func (e Endpoint) IsZero() bool {
	return e.kind == endpointUnset && e.path == "" && e.blobMode == 0
}

// Options configures [Diff] using plain scalar, typed [Endpoint], and narrow
// capability fields. Use [DefaultOptions] for standard Git porcelain diff
// defaults.
type Options struct {
	Mode      Mode
	Operands  []string
	Old       Endpoint
	New       Endpoint
	Cached    bool
	MergeBase bool
	Symmetric bool
	Swap      bool
	MaxDepth  int

	// Conflict-stage and index/worktree flags.
	CompareStage       index.Stage
	IntentToAddVisible bool
	AutoRefreshIndex   bool
	UseStatCache       bool
	StatCache          index.StatOptions
	HonorEntryFlags    bool
	LockWaitBound      time.Duration

	// Submodule ignore settings.
	IgnoreSubmodules           submodule.IgnoreMode
	ConfiguredIgnoreSubmodules submodule.IgnoreMode
	PerSubmoduleIgnore         map[string]submodule.IgnoreMode

	// Path selection, relative prefixes, attributes, and filters.
	CommandPrefix  string
	Relative       bool
	RelativePrefix string
	Pathspecs      []string
	Selector       diff.Selector
	Attrs          attr.Reader
	Filter         worktree.Filter

	// Revision resolution hooks.
	Disambiguate   revision.DisambiguationHint
	DateParser     revparse.DateParser
	Tracking       revision.TrackingSource
	OperationNames revparse.OperationNameSource
	RegexCompiler  regex.Compiler
	RegexLocale    regex.Locale
	GlobCompiler   pattern.GlobCompiler

	// Post-comparison pipeline, content, diffstat, dirstat, whitespace, and patch options.
	Pipeline           content.PipelineOptions
	Content            content.Options
	Drivers            map[string]driver.Driver
	IncludeStat        bool
	IncludeDirstat     bool
	Dirstat            content.DirstatOptions
	CheckWhitespace    bool
	WhitespaceRule     whitespace.Rule
	ConflictMarkerSize int
	IncludePatch       bool
	PatchRender        patch.RenderOptions
	AllowProgramExec   bool
	TempCleaner        patch.TempFileCleaner
	Events             EventSink
}

// DefaultOptions returns [Options] populated with standard Git porcelain diff
// defaults (`MaxDepth: -1` for unlimited recursion where `0` limits to
// top-level entries, `AutoRefreshIndex: true`, `UseStatCache: true`,
// `HonorEntryFlags: true`, `CompareStage: index.StageOurs`, rename detection
// enabled at 50% on `Pipeline.Detection.Policy`, `IncludePatch: true`,
// standard `"a/"`/`"b/"` render options, and default dirstat and whitespace
// rules).
func DefaultOptions() Options {
	det := diff.DefaultGitDetectionOptions()
	det.Mode = diff.DetectRenames
	pipeOpts := content.DefaultPipelineOptions()
	pipeOpts.Detection.Policy = diff.GitDetectionPolicy(det)
	return Options{
		Mode:               ModeAuto,
		MaxDepth:           -1,
		CompareStage:       index.StageOurs,
		AutoRefreshIndex:   true,
		UseStatCache:       true,
		StatCache:          index.DefaultStatOptions(),
		HonorEntryFlags:    true,
		Pipeline:           pipeOpts,
		Content:            content.DefaultOptions(),
		Dirstat:            content.DefaultDirstatOptions(),
		WhitespaceRule:     whitespace.DefaultRule(),
		ConflictMarkerSize: DefaultConflictMarkerSize,
		IncludePatch:       true,
		PatchRender:        patch.DefaultRenderOptions(),
	}
}

// Result holds the structured outcome of [Diff] or [NoIndex].
type Result struct {
	Mode           Mode
	MergeBaseID    object.ID
	Diffs          []diff.TreeDifference
	Conflicted     []worktree.ConflictedEntry
	Detection      diff.DetectionReport
	Stat           *content.StatSummary
	Dirstat        []content.DirstatEntry
	Whitespace     *CheckResult
	Patch          *patch.Patch
	PatchBytes     []byte
	IndexRefreshed bool
	Notices        []string
}

func requiresCopyInventory(pipeOpts content.PipelineOptions) bool {
	if pipeOpts.Detection.Policy == nil {
		return false
	}
	cpr, ok := pipeOpts.Detection.Policy.(diff.CopyInventoryRequirer)
	return ok && cpr.RequiresCopyInventory()
}

type overlayEntry struct {
	data         []byte
	metadataSize uint64
}

type overlayContentSource struct {
	base   diff.ContentSource
	bySide map[sideKey]overlayEntry
	byID   map[object.ID]overlayEntry
}

type sideKey struct {
	isNew bool
	path  string
	mode  object.Mode
	id    object.ID
}

func newOverlayContentSource(format object.Format, objs object.Reader) *overlayContentSource {
	s := &overlayContentSource{
		base:   diff.ReaderContentSource(objs),
		bySide: make(map[sideKey]overlayEntry),
		byID:   make(map[object.ID]overlayEntry),
	}
	if format.Valid() {
		s.byID[format.EmptyBlobID()] = overlayEntry{data: []byte{}, metadataSize: 0}
	}
	return s
}

func (s *overlayContentSource) put(isNew bool, path string, mode object.Mode, id object.ID, data []byte, metadataSize uint64) {
	ent := overlayEntry{
		data:         bytes.Clone(data),
		metadataSize: metadataSize,
	}
	s.bySide[sideKey{isNew: isNew, path: path, mode: mode, id: id}] = ent
	if id.IsSet() && !id.IsNull() {
		s.byID[id] = ent
	}
}

func (s *overlayContentSource) lookup(isNew bool, side diff.Side, hasDirection bool) (overlayEntry, bool) {
	if hasDirection {
		if ent, ok := s.bySide[sideKey{isNew: isNew, path: side.Path, mode: side.Mode, id: side.ID}]; ok {
			return ent, true
		}
	} else {
		// When direction is unknown and `side.Entry` carries an inline blob for an
		// unset/null ID (e.g. two `-` streams in `NoIndex`), defer to `s.base`
		// so old and new stream entries do not collide on `bySide[false]`.
		if (!side.ID.IsSet() || side.ID.IsNull()) && side.Entry != nil {
			if obj, ok := side.Entry.Object(); ok && obj != nil {
				return overlayEntry{}, false
			}
		}
		if ent, ok := s.bySide[sideKey{isNew: false, path: side.Path, mode: side.Mode, id: side.ID}]; ok {
			return ent, true
		}
		if ent, ok := s.bySide[sideKey{isNew: true, path: side.Path, mode: side.Mode, id: side.ID}]; ok {
			return ent, true
		}
	}
	if side.ID.IsSet() && !side.ID.IsNull() {
		if ent, ok := s.byID[side.ID]; ok {
			return ent, true
		}
	}
	return overlayEntry{}, false
}

func (s *overlayContentSource) Format() object.Format {
	if fmter, ok := diff.UnwrapContentSourceAs[object.Formatter](s.base); ok {
		return fmter.Format()
	}
	return object.FormatUnset
}

func (s *overlayContentSource) Size(ctx context.Context, side diff.Side) (uint64, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in overlayContentSource.Size is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	isNew, hasDir := diff.SideDirection(ctx)
	if ent, ok := s.lookup(isNew, side, hasDir); ok {
		return ent.metadataSize, nil
	}
	return s.base.Size(ctx, side)
}

func (s *overlayContentSource) Read(ctx context.Context, side diff.Side) ([]byte, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in overlayContentSource.Read is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	isNew, hasDir := diff.SideDirection(ctx)
	if ent, ok := s.lookup(isNew, side, hasDir); ok {
		return bytes.Clone(ent.data), nil
	}
	return s.base.Read(ctx, side)
}

func (s *overlayContentSource) Open(ctx context.Context, side diff.Side) (io.ReadCloser, uint64, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in overlayContentSource.Open is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	isNew, hasDir := diff.SideDirection(ctx)
	if ent, ok := s.lookup(isNew, side, hasDir); ok {
		return io.NopCloser(bytes.NewReader(ent.data)), ent.metadataSize, nil
	}
	if opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](s.base); ok {
		return opener.Open(ctx, side)
	}
	raw, err := s.base.Read(ctx, side)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(raw)), uint64(len(raw)), nil
}

func effectiveRelativePrefix(relative bool, explicitRel, cmdPrefix string) string {
	if explicitRel != "" {
		return strings.TrimSuffix(explicitRel, "/") + "/"
	}
	if relative && cmdPrefix != "" {
		return strings.TrimSuffix(cmdPrefix, "/") + "/"
	}
	return ""
}

func validateSharedOutputOptions(
	op string,
	format object.Format,
	pipeOpts content.PipelineOptions,
	contentOpts content.Options,
	drivers map[string]driver.Driver,
	attrs attr.Reader,
	allowExec bool,
	includeDirstat bool,
	dirstatOpts content.DirstatOptions,
	checkWS bool,
	wsRule whitespace.Rule,
	markerSize int,
	includePatch bool,
	renderOpts patch.RenderOptions,
	relPrefix string,
) (content.Options, error) {
	if err := lines.ValidateOptions(contentOpts.Lines); err != nil {
		return content.Options{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Content.Lines",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	checkPipe := pipeOpts
	if checkPipe.Detection.CopySources == nil {
		checkPipe.Detection.CopySources = []diff.Side{}
	}
	if err := content.ValidatePipelineOptions(checkPipe); err != nil {
		return content.Options{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Pipeline",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if contentOpts.Profiles == nil && (attrs != nil || len(drivers) > 0) {
		contentOpts.Profiles = driver.NewResolver(driver.ResolverOptions{
			AttrReader:                attrs,
			Drivers:                   drivers,
			RequiresProgramPermission: true,
			AllowProgramExecution:     allowExec,
		})
	}
	if includeDirstat {
		if err := content.ValidateDirstatOptions(dirstatOpts); err != nil {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "Dirstat",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	if checkWS {
		r := wsRule
		if r.TabWidth == 0 {
			r.TabWidth = whitespace.DefaultTabWidth
		}
		if err := whitespace.ValidateRule(r); err != nil {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "WhitespaceRule",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if markerSize < 0 {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "ConflictMarkerSize",
				Value:     strconv.Itoa(markerSize),
				Reason:    "conflict marker size must be non-negative",
			}
		}
	}
	if includePatch {
		ro := renderOpts
		if !ro.Format.Valid() {
			ro.Format = format
		}
		if ro.RelativePrefix == "" {
			ro.RelativePrefix = relPrefix
		}
		if strings.IndexByte(ro.SrcPrefix, 0) >= 0 || strings.IndexByte(ro.SrcPrefix, '\n') >= 0 {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "PatchRender.SrcPrefix",
				Value:     ro.SrcPrefix,
				Reason:    "prefix must not contain NUL or LF",
			}
		}
		if strings.IndexByte(ro.DstPrefix, 0) >= 0 || strings.IndexByte(ro.DstPrefix, '\n') >= 0 {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "PatchRender.DstPrefix",
				Value:     ro.DstPrefix,
				Reason:    "prefix must not contain NUL or LF",
			}
		}
		if err := patch.ValidateCompressionLevel(ro.CompressionLevel); err != nil {
			return content.Options{}, &InvalidOptionsError{
				Operation: op,
				Option:    "PatchRender.CompressionLevel",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	return contentOpts, nil
}

func isValidBlobMode(m object.Mode) bool {
	return m == object.ModeRegular || m == object.ModeExecutable || m == object.ModeSymlink
}

func hasObjectEndpoint(ep Endpoint) bool {
	return ep.kind == endpointTree || ep.kind == endpointCommit || ep.kind == endpointBlob || ep.kind == endpointID
}

func validateEndpoint(targetFmt object.Format, sideLabel string, ep Endpoint) error {
	switch ep.kind {
	case endpointUnset:
		if ep.path != "" || ep.blobMode != 0 {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "blob metadata requires BlobEndpoint or IDEndpoint",
			}
		}
		return nil
	case endpointTree:
		if ep.tree == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "TreeEndpoint requires non-nil object.Tree",
			}
		}
		if ep.path != "" || ep.blobMode != 0 {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "blob metadata is only valid on BlobEndpoint or IDEndpoint",
			}
		}
		return checkObjectFormat(targetFmt, sideLabel, ep.tree)
	case endpointCommit:
		if ep.commit == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "CommitEndpoint requires non-nil object.Commit",
			}
		}
		if ep.path != "" || ep.blobMode != 0 {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "blob metadata is only valid on BlobEndpoint or IDEndpoint",
			}
		}
		return checkObjectFormat(targetFmt, sideLabel, ep.commit)
	case endpointBlob:
		if ep.blob == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "BlobEndpoint requires non-nil object.Blob",
			}
		}
		if ep.blobMode != 0 && !isValidBlobMode(ep.blobMode) {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Value:     ep.blobMode.String(),
				Reason:    "blob mode must be 100644, 100755, or 120000",
			}
		}
		return checkObjectFormat(targetFmt, sideLabel, ep.blob)
	case endpointID:
		if !ep.id.IsSet() {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "IDEndpoint requires a set object.ID",
			}
		}
		if ep.blobMode != 0 && !isValidBlobMode(ep.blobMode) {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Value:     ep.blobMode.String(),
				Reason:    "blob mode must be 100644, 100755, or 120000",
			}
		}
		return object.ValidateLookupID(targetFmt, ep.id)
	case endpointWorktree:
		if sideLabel != "New" {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "WorktreeEndpoint is only valid on New",
			}
		}
		if ep.path == "" {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "WorktreeEndpoint requires a non-empty path",
			}
		}
		if ep.blobMode != 0 {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "blob metadata is not valid on WorktreeEndpoint",
			}
		}
		return nil
	default:
		return &InvalidOptionsError{
			Operation: "Diff",
			Option:    sideLabel,
			Reason:    "unrecognized Endpoint kind",
		}
	}
}

func checkObjectFormat(targetFmt object.Format, optionName string, obj object.Object) error {
	if obj == nil {
		return nil
	}
	if obj.Format() != targetFmt {
		return &object.FormatMismatchError{Expected: targetFmt, Actual: obj.Format(), ID: obj.ID()}
	}
	return nil
}

func resolveWorktreePathOption(cmdPrefix, rawPath string) (string, error) {
	if strings.HasPrefix(rawPath, "./") || strings.HasPrefix(rawPath, "../") || cmdPrefix != "" {
		comps, requireDir, err := revision.ResolveTreePrefixPath(cmdPrefix, rawPath)
		if err != nil {
			return "", err
		}
		if requireDir || len(comps) == 0 {
			return "", errors.New("worktree comparison target must be a file path, not a directory")
		}
		resolved := strings.Join(comps, "/")
		if err := worktree.ValidatePath(resolved, false); err != nil {
			return "", err
		}
		return resolved, nil
	}
	if err := worktree.ValidatePath(rawPath, false); err != nil {
		return "", err
	}
	return rawPath, nil
}

func extractSingleLiteralPathspec(compileCtx context.Context, opts Options) (string, error) {
	ps, err := pathspec.ParseWithCompiler(compileCtx, opts.CommandPrefix, pathspec.ScopePrefix, opts.GlobCompiler, opts.Pathspecs[0])
	if err != nil {
		return "", &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Pathspecs",
			Value:     opts.Pathspecs[0],
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	items := ps.Items()
	if len(items) != 1 || ps.HasWildcard() || ps.HasExclude() || ps.HasAttrPredicates() ||
		items[0].CaseFold || items[0].Mode == pathspec.PatternGlob || items[0].Match == "" ||
		items[0].NoWildcardLen != len(items[0].Match) {
		return "", &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Pathspecs",
			Value:     opts.Pathspecs[0],
			Reason:    "blob-to-worktree comparison requires a single literal file path",
		}
	}
	if err := worktree.ValidatePath(items[0].Match, false); err != nil {
		return "", &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Pathspecs",
			Value:     opts.Pathspecs[0],
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return items[0].Match, nil
}

func validateDiffOptions(ctx context.Context, target Target, opts Options) (diff.Selector, string, []revparse.Expression, error) {
	if !opts.Mode.Valid() {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Mode",
			Value:     opts.Mode.String(),
			Reason:    "unknown diff mode",
		}
	}
	if opts.MaxDepth < -1 {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "MaxDepth",
			Value:     strconv.Itoa(opts.MaxDepth),
			Reason:    fmt.Sprintf("MaxDepth %d must be >= -1", opts.MaxDepth),
		}
	}
	if opts.CompareStage > index.StageTheirs {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "CompareStage",
			Value:     strconv.Itoa(int(opts.CompareStage)),
			Reason:    "CompareStage must be 0 (default ours) or 1..3",
		}
	}
	if opts.IgnoreSubmodules != 0 && !opts.IgnoreSubmodules.Valid() {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "IgnoreSubmodules",
			Value:     opts.IgnoreSubmodules.String(),
			Reason:    "unknown submodule.IgnoreMode",
		}
	}
	if opts.ConfiguredIgnoreSubmodules != 0 && !opts.ConfiguredIgnoreSubmodules.Valid() {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "ConfiguredIgnoreSubmodules",
			Value:     opts.ConfiguredIgnoreSubmodules.String(),
			Reason:    "unknown submodule.IgnoreMode",
		}
	}
	for name, lvl := range opts.PerSubmoduleIgnore {
		if lvl != 0 && !lvl.Valid() {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "PerSubmoduleIgnore[" + name + "]",
				Value:     lvl.String(),
				Reason:    "unknown submodule.IgnoreMode",
			}
		}
	}
	if err := validateFilter("Diff", "Filter", opts.Filter); err != nil {
		return nil, "", nil, err
	}
	if err := validateEndpoint(target.format, "Old", opts.Old); err != nil {
		return nil, "", nil, err
	}
	if err := validateEndpoint(target.format, "New", opts.New); err != nil {
		return nil, "", nil, err
	}

	oldObj := hasObjectEndpoint(opts.Old)
	newObj := hasObjectEndpoint(opts.New)
	direct := oldObj || newObj
	if direct && len(opts.Operands) > 0 {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Operands",
			Reason:    "Operands and typed object endpoints are mutually exclusive",
		}
	}
	if newObj && !oldObj {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Old",
			Reason:    "setting a typed new-side object endpoint requires a typed old-side endpoint",
		}
	}
	if opts.New.kind == endpointWorktree && !oldObj && len(opts.Operands) == 0 {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "New",
			Reason:    "WorktreeEndpoint on New requires Old or a blob operand",
		}
	}

	if opts.MergeBase && opts.Symmetric {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "MergeBase",
			Reason:    "MergeBase cannot be combined with Symmetric",
		}
	}
	if opts.Symmetric && opts.Cached {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Symmetric",
			Reason:    "Symmetric cannot be combined with Cached",
		}
	}

	var parsedOps []revparse.Expression
	if !direct {
		if len(opts.Operands) > 2 {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Operands",
				Reason:    "unsupported number of operands (combined multi-parent diff is not supported)",
			}
		}
		if opts.Symmetric && len(opts.Operands) != 2 {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Symmetric",
				Reason:    "Symmetric requires exactly two operands",
			}
		}
		if opts.MergeBase && (len(opts.Operands) < 1 || len(opts.Operands) > 2) {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "MergeBase",
				Reason:    "MergeBase requires one or two revision operands",
			}
		}
		pOpts := revparse.DefaultParseOptions()
		pOpts.DateParser = opts.DateParser
		parsedOps = make([]revparse.Expression, len(opts.Operands))
		for i, opStr := range opts.Operands {
			parsed, pErr := revparse.ParseWithOptions(target.format, opStr, pOpts)
			if pErr != nil {
				return nil, "", nil, pErr
			}
			parsedOps[i] = parsed
			if opts.MergeBase && parsed.IsRange() {
				return nil, "", nil, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "MergeBase",
					Value:     opStr,
					Reason:    "MergeBase does not accept range or negative revision operands",
				}
			}
		}
		if len(parsedOps) == 1 {
			if rk, isRng := parsedOps[0].RangeKind(); isRng {
				if rk == revparse.RangeNegative {
					return nil, "", nil, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Operands",
						Value:     opts.Operands[0],
						Reason:    "single negative operand is invalid for diff",
					}
				}
				if rk == revparse.RangeAllParents {
					return nil, "", nil, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Operands",
						Value:     opts.Operands[0],
						Reason:    "unsupported range operator for diff",
					}
				}
				if opts.Cached {
					return nil, "", nil, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Cached",
						Value:     opts.Operands[0],
						Reason:    "Cached cannot be combined with a commit range operand",
					}
				}
				if opts.Mode != ModeAuto && opts.Mode != ModeTreeToTree {
					return nil, "", nil, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Mode",
						Value:     opts.Mode.String(),
						Reason:    "range operand requires tree-to-tree mode",
					}
				}
			}
		} else if len(parsedOps) == 2 {
			negCount := 0
			for i, parsed := range parsedOps {
				if rk, isRng := parsed.RangeKind(); isRng {
					if opts.Symmetric {
						return nil, "", nil, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "Operands",
							Value:     opts.Operands[i],
							Reason:    "expected commit revision, got range expression",
						}
					}
					if rk != revparse.RangeNegative {
						return nil, "", nil, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "Operands",
							Value:     opts.Operands[i],
							Reason:    "range expression cannot be combined with additional operands",
						}
					}
					negCount++
				}
			}
			if negCount == 2 {
				return nil, "", nil, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Reason:    "both diff operands cannot be negative",
				}
			}
		}
	} else {
		if opts.Symmetric && (!oldObj || !newObj) {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Symmetric",
				Reason:    "Symmetric requires both old and new commit endpoints",
			}
		}
		if opts.MergeBase && !oldObj {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "MergeBase",
				Reason:    "MergeBase requires at least one commit endpoint",
			}
		}
	}

	if opts.UseStatCache || opts.AutoRefreshIndex || opts.StatCache != (index.StatOptions{}) {
		if err := index.ValidateStatOptions(opts.StatCache); err != nil {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "StatCache",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}

	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "GlobCompiler",
			Reason:    "nil GlobCompilerFunc",
		}
	}
	compileCtx := context.Background()
	if ctx.Err() == nil {
		compileCtx = ctx
	}
	sel := opts.Selector
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		sel = nil
	}
	if sel != nil && len(opts.Pathspecs) > 0 {
		return nil, "", nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Selector",
			Reason:    "Selector and Pathspecs are mutually exclusive",
		}
	}
	var resolvedWTPath string
	if opts.New.kind == endpointWorktree {
		if sel != nil || len(opts.Pathspecs) > 0 {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "New",
				Reason:    "WorktreeEndpoint cannot be combined with Pathspecs or Selector",
			}
		}
		wp, wErr := resolveWorktreePathOption(opts.CommandPrefix, opts.New.path)
		if wErr != nil {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "New",
				Value:     opts.New.path,
				Reason:    wErr.Error(),
				Cause:     wErr,
			}
		}
		resolvedWTPath = wp
	}
	if sel == nil && len(opts.Pathspecs) > 0 {
		ps, err := pathspec.ParseWithCompiler(compileCtx, opts.CommandPrefix, pathspec.ScopePrefix, opts.GlobCompiler, opts.Pathspecs...)
		if err != nil {
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Pathspecs",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		sel = ps.SelectorWithAttrs(opts.Attrs)
	}

	// Upfront mode/capability validation when mode is already determined before
	// store reads.
	knownMode := opts.Mode
	if knownMode == ModeAuto && !direct && len(opts.Operands) == 0 {
		if opts.Cached {
			knownMode = ModeTreeToIndex
		} else {
			knownMode = ModeIndexToWorktree
		}
	}
	if !direct && len(opts.Operands) == 0 {
		switch knownMode {
		case ModeTreeToTree, ModeTreeToWorktree, ModeBlobToBlob, ModeBlobToWorktree:
			return nil, "", nil, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Operands",
				Reason:    fmt.Sprintf("mode %s requires explicit endpoints or operands", knownMode),
			}
		}
	}
	if err := checkModeTargetCapabilities(target, knownMode, opts.MaxDepth >= 0); err != nil {
		return nil, "", nil, err
	}

	relPrefix := effectiveRelativePrefix(opts.Relative, opts.RelativePrefix, opts.CommandPrefix)
	if _, err := validateSharedOutputOptions(
		"Diff",
		target.format,
		opts.Pipeline,
		opts.Content,
		opts.Drivers,
		opts.Attrs,
		opts.AllowProgramExec,
		opts.IncludeDirstat,
		opts.Dirstat,
		opts.CheckWhitespace,
		opts.WhitespaceRule,
		opts.ConflictMarkerSize,
		opts.IncludePatch,
		opts.PatchRender,
		relPrefix,
	); err != nil {
		return nil, "", nil, err
	}
	return sel, resolvedWTPath, parsedOps, nil
}

func checkModeTargetCapabilities(target Target, m Mode, hasMaxDepth bool) error {
	switch m {
	case ModeIndexToWorktree:
		if target.idx == nil || target.ws == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Target",
				Reason:    "index-to-worktree diff requires non-nil Index and Workspace on Target",
			}
		}
		if hasMaxDepth {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "MaxDepth",
				Reason:    "max-depth is not supported for worktree diffs",
			}
		}
	case ModeTreeToIndex:
		if target.idx == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Target.Index",
				Reason:    "tree-to-index diff requires non-nil Index on Target",
			}
		}
		if hasMaxDepth {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "MaxDepth",
				Reason:    "max-depth is not supported for index diffs",
			}
		}
	case ModeTreeToWorktree, ModeBlobToWorktree:
		if target.ws == nil {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Target.Workspace",
				Reason:    m.String() + " diff requires non-nil Workspace on Target",
			}
		}
		if hasMaxDepth {
			return &InvalidOptionsError{
				Operation: "Diff",
				Option:    "MaxDepth",
				Reason:    "max-depth is not supported for worktree diffs",
			}
		}
	}
	return nil
}

type resolvedOperand struct {
	raw       string
	negative  bool
	obj       object.Object
	peeled    object.Object
	entryPath string
	entryMode object.Mode
	inMem     bool
}

func buildRevResolveOptions(target Target, opts Options) revparse.ResolveOptions {
	ro := revparse.DefaultResolveOptions()
	ro.CommandPrefix = opts.CommandPrefix
	ro.Disambiguate = opts.Disambiguate
	ro.DateParser = opts.DateParser
	ro.Tracking = opts.Tracking
	ro.OperationNames = opts.OperationNames
	ro.RegexCompiler = opts.RegexCompiler
	ro.RegexLocale = opts.RegexLocale
	ro.History = target.historySource()
	if target.idx != nil {
		ro.Index = target.idx
	}
	return ro
}

func resolveHeadCommitOptional(ctx context.Context, target Target) (object.Commit, object.Tree, bool, error) {
	if target.refs == nil {
		return nil, nil, true, nil
	}
	res, err := reference.Resolve(ctx, target.refs, target.HeadRef())
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return nil, nil, true, nil
		}
		return nil, nil, false, err
	}
	if res.Unborn || res.ID.IsAbsent() {
		return nil, nil, true, nil
	}
	obj, err := target.objs.Object(ctx, res.ID)
	if err != nil {
		return nil, nil, false, err
	}
	cm, err := revision.PeelToCommit(ctx, obj)
	if err != nil {
		return nil, nil, false, err
	}
	tr, err := cm.Tree(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	return cm, tr, false, nil
}

func uniqueMergeBase(ctx context.Context, op string, a, b object.Commit, refLabels []string) (object.Commit, error) {
	mbRes, err := revision.MergeBases(ctx, a, b)
	if err != nil {
		return nil, err
	}
	if len(mbRes.Bases) == 0 {
		return nil, &PreconditionFailedError{
			Operation: op,
			Check:     "merge-base",
			Refs:      refLabels,
			Reason:    "no merge base found",
		}
	}
	if len(mbRes.Bases) > 1 {
		return nil, &PreconditionFailedError{
			Operation: op,
			Check:     "merge-base",
			Refs:      refLabels,
			Reason:    "multiple merge bases found",
		}
	}
	return mbRes.Bases[0], nil
}

func resolveDirectSingleEndpoint(
	ctx context.Context,
	target Target,
	sideLabel string,
	ep Endpoint,
) (resolvedOperand, bool, error) {
	switch ep.kind {
	case endpointTree:
		bound := object.BindReader(ep.tree, target.objs)
		return resolvedOperand{
			raw:    ep.tree.ID().String(),
			obj:    bound,
			peeled: bound,
			inMem:  true,
		}, true, nil
	case endpointCommit:
		bound := object.BindReader(ep.commit, target.objs)
		return resolvedOperand{
			raw:    ep.commit.ID().String(),
			obj:    bound,
			peeled: bound,
		}, true, nil
	case endpointBlob:
		return resolvedOperand{
			raw:       cmp.Or(ep.path, ep.blob.ID().String()),
			obj:       ep.blob,
			peeled:    ep.blob,
			entryPath: ep.path,
			entryMode: ep.blobMode,
			inMem:     true,
		}, true, nil
	case endpointID:
		rawObj, err := target.objs.Object(ctx, ep.id)
		if err != nil {
			return resolvedOperand{}, false, err
		}
		peeled, err := revision.PeelNonTag(ctx, rawObj)
		if err != nil {
			return resolvedOperand{}, false, err
		}
		if peeled.Kind() != object.KindBlob && (ep.path != "" || ep.blobMode != 0) {
			return resolvedOperand{}, false, &InvalidOptionsError{
				Operation: "Diff",
				Option:    sideLabel,
				Reason:    "blob metadata is only valid when " + sideLabel + " IDEndpoint resolves to a blob",
			}
		}
		return resolvedOperand{
			raw:       ep.id.String(),
			obj:       rawObj,
			peeled:    peeled,
			entryPath: ep.path,
			entryMode: ep.blobMode,
		}, true, nil
	default:
		return resolvedOperand{}, false, nil
	}
}

// Diff executes a repository-backed comparison across tree-to-tree,
// tree-to-index (`--cached`), index-to-worktree, tree-to-worktree,
// blob-to-blob, or blob-to-worktree endpoints.
func Diff(ctx context.Context, target Target, opts Options) (Result, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in Diff is misuse")
	}
	if err := target.validateBase("Diff"); err != nil {
		return Result{}, err
	}
	sel, resolvedWTPath, parsedOps, err := validateDiffOptions(ctx, target, opts)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	var notices []string
	ro := buildRevResolveOptions(target, opts)

	var effMode Mode
	var oldTree, newTree object.Tree
	var oldBlob, newBlob resolvedOperand
	var mergeBaseID object.ID

	direct := hasObjectEndpoint(opts.Old) || hasObjectEndpoint(opts.New)

	// 1. Handle explicit Symmetric (`A`, `B`) or single range operand (`A..B`, `A...B`, `A^!`, `A^-N`).
	if opts.Symmetric {
		if opts.Mode != ModeAuto && opts.Mode != ModeTreeToTree {
			return Result{}, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Mode",
				Value:     opts.Mode.String(),
				Reason:    "Symmetric comparison is only valid with tree-to-tree mode",
			}
		}
		var c0, c1 object.Commit
		var lbl0, lbl1 string
		if direct {
			r0, _, dErr0 := resolveDirectSingleEndpoint(ctx, target, "Old", opts.Old)
			if dErr0 != nil {
				return Result{}, dErr0
			}
			r1, _, dErr1 := resolveDirectSingleEndpoint(ctx, target, "New", opts.New)
			if dErr1 != nil {
				return Result{}, dErr1
			}
			var ok0, ok1 bool
			c0, ok0 = r0.peeled.(object.Commit)
			c1, ok1 = r1.peeled.(object.Commit)
			if !ok0 || !ok1 {
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Symmetric",
					Reason:    "Symmetric requires commit endpoints",
				}
			}
			lbl0, lbl1 = r0.raw, r1.raw
		} else {
			lbl0, lbl1 = opts.Operands[0], opts.Operands[1]
			c0, err = resolveCommitParsed(ctx, target, ro, parsedOps[0], lbl0)
			if err != nil {
				return Result{}, err
			}
			c1, err = resolveCommitParsed(ctx, target, ro, parsedOps[1], lbl1)
			if err != nil {
				return Result{}, err
			}
		}
		mbRes, err := revision.MergeBases(ctx, c0, c1)
		if err != nil {
			return Result{}, err
		}
		if len(mbRes.Bases) == 0 {
			return Result{}, &PreconditionFailedError{
				Operation: "Diff",
				Check:     "merge-base",
				Refs:      []string{lbl0, lbl1},
				Reason:    fmt.Sprintf("%s...%s: no merge base", lbl0, lbl1),
			}
		}
		base := mbRes.Bases[0]
		mergeBaseID = base.ID()
		if len(mbRes.Bases) > 1 {
			emitNotice(ctx, opts.Events, &notices, "Diff", "merge-base",
				fmt.Sprintf("%s...%s: multiple merge bases, using %s", lbl0, lbl1, base.ID()))
		}
		oldTree, err = base.Tree(ctx)
		if err != nil {
			return Result{}, err
		}
		newTree, err = c1.Tree(ctx)
		if err != nil {
			return Result{}, err
		}
		effMode = ModeTreeToTree
	} else if !direct && len(parsedOps) == 1 && parsedOps[0].IsRange() {
		rawRange := opts.Operands[0]
		evalRes, err := revparse.Eval(ctx, target.objs, target.aliasedRefs(), parsedOps[0], ro)
		if err != nil {
			return Result{}, err
		}
		rr := evalRes.Range
		switch rr.Kind {
		case revparse.RangeTwoDot, revparse.RangeCommitOnly, revparse.RangeExcludeParent:
			if len(rr.Walk.Excludes) != 1 || len(rr.Walk.Starts) != 1 {
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Value:     rawRange,
					Reason:    "range diff requires single start and exclude commits (combined multi-parent diff is not supported)",
				}
			}
			oldTree, err = rr.Walk.Excludes[0].Tree(ctx)
			if err != nil {
				return Result{}, err
			}
			newTree, err = rr.Walk.Starts[0].Tree(ctx)
			if err != nil {
				return Result{}, err
			}
			effMode = ModeTreeToTree
		case revparse.RangeSymmetric:
			leftExpr, rightExpr, _ := parsedOps[0].RangeEndpoints()
			leftName, _ := leftExpr.Spelling()
			rightName, _ := rightExpr.Spelling()
			if len(rr.MergeBases) == 0 {
				return Result{}, &PreconditionFailedError{
					Operation: "Diff",
					Check:     "merge-base",
					Refs:      []string{leftName, rightName},
					Reason:    fmt.Sprintf("%s: no merge base", rawRange),
				}
			}
			base := rr.MergeBases[0]
			mergeBaseID = base.ID()
			if len(rr.MergeBases) > 1 {
				emitNotice(ctx, opts.Events, &notices, "Diff", "merge-base",
					fmt.Sprintf("%s: multiple merge bases, using %s", rawRange, base.ID()))
			}
			oldTree, err = base.Tree(ctx)
			if err != nil {
				return Result{}, err
			}
			newTree, err = rr.Right.Tree(ctx)
			if err != nil {
				return Result{}, err
			}
			effMode = ModeTreeToTree
		default:
			return Result{}, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Operands",
				Value:     rawRange,
				Reason:    "unsupported range operator for diff",
			}
		}
	} else {
		var resolved []resolvedOperand
		if direct {
			r0, ok0, dErr0 := resolveDirectSingleEndpoint(ctx, target, "Old", opts.Old)
			if dErr0 != nil {
				return Result{}, dErr0
			}
			if ok0 {
				resolved = append(resolved, r0)
			}
			r1, ok1, dErr1 := resolveDirectSingleEndpoint(ctx, target, "New", opts.New)
			if dErr1 != nil {
				return Result{}, dErr1
			}
			if ok1 {
				resolved = append(resolved, r1)
			}
		} else {
			resolved = make([]resolvedOperand, 0, len(parsedOps))
			for i, parsed := range parsedOps {
				rawOp := opts.Operands[i]
				neg := false
				targetExpr := parsed
				if inner, isNeg := parsed.NegativeTarget(); isNeg {
					neg = true
					targetExpr = inner
				}
				objRes, eErr := revparse.ResolveObject(ctx, target.objs, target.aliasedRefs(), targetExpr, ro)
				if eErr != nil {
					return Result{}, eErr
				}
				rawObj, oErr := target.objs.Object(ctx, objRes.ID)
				if oErr != nil {
					return Result{}, oErr
				}
				peeled, peelErr := revision.PeelNonTag(ctx, rawObj)
				if peelErr != nil {
					return Result{}, peelErr
				}
				roItem := resolvedOperand{
					raw:      rawOp,
					negative: neg,
					obj:      rawObj,
					peeled:   peeled,
				}
				if peeled.Kind() == object.KindBlob {
					roItem.entryPath = objRes.Path
					roItem.entryMode = objRes.Mode
				}
				resolved = append(resolved, roItem)
			}
		}

		switch len(resolved) {
		case 0:
			switch {
			case opts.Mode == ModeTreeToIndex || (opts.Mode == ModeAuto && opts.Cached):
				effMode = ModeTreeToIndex
				_, headTree, _, hErr := resolveHeadCommitOptional(ctx, target)
				if hErr != nil {
					return Result{}, hErr
				}
				oldTree = headTree
			case opts.Mode == ModeIndexToWorktree || (opts.Mode == ModeAuto && !opts.Cached):
				effMode = ModeIndexToWorktree
			default:
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Reason:    fmt.Sprintf("mode %s requires explicit endpoints or operands", opts.Mode),
				}
			}

		case 1:
			r0 := resolved[0]
			if r0.negative {
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Value:     r0.raw,
					Reason:    "single negative operand is invalid for diff",
				}
			}
			switch r0.peeled.Kind() {
			case object.KindBlob:
				if opts.Cached || opts.MergeBase || (opts.Mode != ModeAuto && opts.Mode != ModeBlobToWorktree) {
					return Result{}, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Operands",
						Value:     r0.raw,
						Reason:    "single blob operand is only valid for blob-to-worktree comparison",
					}
				}
				if resolvedWTPath == "" {
					if opts.Selector != nil {
						return Result{}, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "Selector",
							Reason:    "blob-to-worktree comparison requires WorktreeEndpoint or a single literal Pathspecs entry rather than Selector",
						}
					}
					if len(opts.Pathspecs) != 1 {
						return Result{}, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "Pathspecs",
							Reason:    "blob-to-worktree comparison requires WorktreeEndpoint or exactly one literal path",
						}
					}
					compileCtx := context.Background()
					if ctx.Err() == nil {
						compileCtx = ctx
					}
					var lErr error
					resolvedWTPath, lErr = extractSingleLiteralPathspec(compileCtx, opts)
					if lErr != nil {
						return Result{}, lErr
					}
				}
				oldBlob = r0
				effMode = ModeBlobToWorktree

			case object.KindCommit, object.KindTree:
				switch {
				case opts.Mode == ModeTreeToIndex || (opts.Mode == ModeAuto && opts.Cached):
					effMode = ModeTreeToIndex
				case opts.Mode == ModeTreeToWorktree || (opts.Mode == ModeAuto && !opts.Cached):
					effMode = ModeTreeToWorktree
				default:
					return Result{}, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Mode",
						Value:     opts.Mode.String(),
						Reason:    "single tree-ish operand requires tree-to-index or tree-to-worktree mode",
					}
				}
				if opts.MergeBase {
					cm0, ok := r0.peeled.(object.Commit)
					if !ok {
						return Result{}, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "MergeBase",
							Value:     r0.raw,
							Reason:    "MergeBase requires a commit operand",
						}
					}
					headCm, _, unborn, hErr := resolveHeadCommitOptional(ctx, target)
					if hErr != nil {
						return Result{}, hErr
					}
					headName := target.HeadRef().String()
					if unborn || headCm == nil {
						return Result{}, &PreconditionFailedError{
							Operation: "Diff",
							Check:     "head",
							Refs:      []string{headName},
							Reason:    fmt.Sprintf("unable to resolve %s commit for --merge-base", headName),
						}
					}
					mb, mbErr := uniqueMergeBase(ctx, "Diff", cm0, headCm, []string{r0.raw, headName})
					if mbErr != nil {
						return Result{}, mbErr
					}
					mergeBaseID = mb.ID()
					oldTree, err = mb.Tree(ctx)
					if err != nil {
						return Result{}, err
					}
				} else {
					oldTree, err = extractTree(ctx, r0.peeled)
					if err != nil {
						return Result{}, err
					}
				}

			default:
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Value:     r0.raw,
					Reason:    "unsupported object kind for diff",
				}
			}

		case 2:
			r0, r1 := resolved[0], resolved[1]
			if r0.peeled.Kind() == object.KindBlob && r1.peeled.Kind() == object.KindBlob {
				if r0.negative || r1.negative || opts.Cached || opts.MergeBase || len(opts.Pathspecs) > 0 || sel != nil || opts.New.kind == endpointWorktree || (opts.Mode != ModeAuto && opts.Mode != ModeBlobToBlob) {
					return Result{}, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Operands",
						Reason:    "two-blob diff cannot be combined with negative revisions, Cached, MergeBase, Pathspecs, Selector, WorktreeEndpoint, or tree/worktree modes",
					}
				}
				oldBlob, newBlob = r0, r1
				effMode = ModeBlobToBlob
			} else if isTreeishKind(r0.peeled.Kind()) && isTreeishKind(r1.peeled.Kind()) {
				if opts.Cached || opts.New.kind == endpointWorktree || (opts.Mode != ModeAuto && opts.Mode != ModeTreeToTree) {
					return Result{}, &InvalidOptionsError{
						Operation: "Diff",
						Option:    "Mode",
						Reason:    "two tree-ish operands require tree-to-tree mode without Cached or WorktreeEndpoint",
					}
				}
				if r1.negative && !r0.negative {
					r0, r1 = r1, r0
				}
				if opts.MergeBase {
					cm0, ok0 := r0.peeled.(object.Commit)
					cm1, ok1 := r1.peeled.(object.Commit)
					if !ok0 || !ok1 {
						return Result{}, &InvalidOptionsError{
							Operation: "Diff",
							Option:    "MergeBase",
							Reason:    "MergeBase requires commit operands",
						}
					}
					mb, mbErr := uniqueMergeBase(ctx, "Diff", cm0, cm1, []string{r0.raw, r1.raw})
					if mbErr != nil {
						return Result{}, mbErr
					}
					mergeBaseID = mb.ID()
					oldTree, err = mb.Tree(ctx)
					if err != nil {
						return Result{}, err
					}
					newTree, err = cm1.Tree(ctx)
					if err != nil {
						return Result{}, err
					}
				} else {
					oldTree, err = extractTree(ctx, r0.peeled)
					if err != nil {
						return Result{}, err
					}
					newTree, err = extractTree(ctx, r1.peeled)
					if err != nil {
						return Result{}, err
					}
				}
				effMode = ModeTreeToTree
			} else {
				return Result{}, &InvalidOptionsError{
					Operation: "Diff",
					Option:    "Operands",
					Reason:    "cannot mix blob and tree-ish operands",
				}
			}

		default:
			return Result{}, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Operands",
				Reason:    "unsupported number of operands (combined multi-parent diff is not supported)",
			}
		}
	}

	if opts.New.kind == endpointWorktree && effMode != ModeBlobToWorktree {
		return Result{}, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "New",
			Reason:    "WorktreeEndpoint is only valid in blob-to-worktree mode",
		}
	}

	if err := checkModeTargetCapabilities(target, effMode, opts.MaxDepth >= 0); err != nil {
		return Result{}, err
	}

	relPrefix := effectiveRelativePrefix(opts.Relative, opts.RelativePrefix, opts.CommandPrefix)
	overlay := newOverlayContentSource(target.format, target.objs)
	oldDirtySubs := make(map[string]bool)
	newDirtySubs := make(map[string]bool)
	var rawDiffs []diff.TreeDifference
	var copySources []diff.Side
	var conflicted []worktree.ConflictedEntry
	var statDirtyCleanObserved bool

	wantHarderCopies := requiresCopyInventory(opts.Pipeline)
	fl := effectiveFilter(target, opts)

	subIns := normSubmoduleInspector(target.submodules)
	resolveSubIgnore := func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error) {
		var insp SubmoduleInspection
		if subIns != nil {
			var iErr error
			insp, iErr = subIns.InspectSubmodule(ctx, path, recordedID)
			if iErr != nil {
				return 0, SubmoduleInspection{}, iErr
			}
		}
		var perSub submodule.IgnoreMode
		if insp.Name != "" {
			perSub = opts.PerSubmoduleIgnore[insp.Name]
		}
		if perSub == 0 {
			perSub = opts.PerSubmoduleIgnore[path]
		}
		lvl := submodule.ResolveIgnoreMode(opts.IgnoreSubmodules, perSub, insp.DeclaredIgnore, opts.ConfiguredIgnoreSubmodules)
		return lvl, insp, nil
	}

	switch effMode {
	case ModeTreeToTree:
		walkOpts := diff.DefaultTreeWalkOptions()
		walkOpts.Selector = sel
		walkOpts.RelativePrefix = relPrefix
		if opts.MaxDepth >= 0 {
			walkOpts.MaxDepth = opt.Of(opts.MaxDepth)
		}
		diffs, tErr := diff.Trees(ctx, oldTree, newTree, walkOpts)
		if tErr != nil {
			return Result{}, tErr
		}
		for _, td := range diffs {
			if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
				return Result{}, err
			}
		}
		if wantHarderCopies {
			copySrcTree := oldTree
			if opts.Swap {
				copySrcTree = newTree
			}
			copySources, err = diff.CollectCopySources(ctx, copySrcTree, walkOpts)
			if err != nil {
				return Result{}, err
			}
		}

	case ModeBlobToBlob:
		p0 := cmp.Or(oldBlob.entryPath, oldBlob.raw)
		p1 := cmp.Or(newBlob.entryPath, newBlob.raw)
		m0 := cmp.Or(oldBlob.entryMode, object.ModeRegular)
		m1 := cmp.Or(newBlob.entryMode, object.ModeRegular)
		if oldBlob.inMem {
			b0, rErr := object.ReadAll(ctx, oldBlob.peeled)
			if rErr != nil {
				return Result{}, rErr
			}
			overlay.put(false, p0, m0, oldBlob.peeled.ID(), b0, uint64(len(b0)))
		}
		if newBlob.inMem {
			b1, rErr := object.ReadAll(ctx, newBlob.peeled)
			if rErr != nil {
				return Result{}, rErr
			}
			overlay.put(true, p1, m1, newBlob.peeled.ID(), b1, uint64(len(b1)))
		}
		if (relPrefix == "" || (strings.HasPrefix(p0, relPrefix) && strings.HasPrefix(p1, relPrefix))) &&
			(oldBlob.peeled.ID() != newBlob.peeled.ID() || m0 != m1) {
			st := diff.StatusModified
			if !diff.SameInterpretedFileType(m0, m1) {
				st = diff.StatusTypeChanged
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: st,
				Old:    diff.Side{Path: p0, Mode: m0, ID: oldBlob.peeled.ID(), Present: true},
				New:    diff.Side{Path: p1, Mode: m1, ID: newBlob.peeled.ID(), Present: true},
			})
		}

	case ModeBlobToWorktree:
		wtPath := resolvedWTPath
		wsEnt, lErr := target.ws.Lstat(ctx, wtPath)
		if lErr != nil {
			return Result{}, lErr
		}
		if wsEnt.Kind != worktree.KindRegular && wsEnt.Kind != worktree.KindSymlink {
			return Result{}, &InvalidOptionsError{
				Operation: "Diff",
				Option:    "Pathspecs",
				Value:     wtPath,
				Reason:    "target path is not a regular file or symbolic link",
			}
		}
		props := target.ws.Properties()
		checkExec, supportSymlinks := effectiveWorkspaceModeFlags(props, opts)
		wtMode := workspaceEntryMode(wsEnt, checkExec, supportSymlinks, oldBlob.entryMode)
		blobMode := oldBlob.entryMode
		if blobMode == 0 {
			blobMode = wtMode
		}
		blobPath := cmp.Or(oldBlob.entryPath, wtPath)
		if oldBlob.inMem {
			b0, rErr := object.ReadAll(ctx, oldBlob.peeled)
			if rErr != nil {
				return Result{}, rErr
			}
			overlay.put(false, blobPath, blobMode, oldBlob.peeled.ID(), b0, uint64(len(b0)))
		}
		treatAsSymlink := blobMode == object.ModeSymlink && !supportSymlinks
		wtBytes, wtOrigSize, wtID, rErr := readWorkspaceNormalized(ctx, target.format, target.ws, wtPath, wsEnt, treatAsSymlink, fl, oldBlob.peeled.ID())
		if rErr != nil {
			return Result{}, rErr
		}
		if relPrefix == "" || (strings.HasPrefix(blobPath, relPrefix) && strings.HasPrefix(wtPath, relPrefix)) {
			if oldBlob.peeled.ID() != wtID || blobMode != wtMode {
				overlay.put(true, wtPath, wtMode, wtID, wtBytes, wtOrigSize)
				st := diff.StatusModified
				if !diff.SameInterpretedFileType(blobMode, wtMode) {
					st = diff.StatusTypeChanged
				}
				rawDiffs = append(rawDiffs, diff.TreeDifference{
					Status: st,
					Old:    diff.Side{Path: blobPath, Mode: blobMode, ID: oldBlob.peeled.ID(), Present: true},
					New:    diff.Side{Path: wtPath, Mode: wtMode, ID: wtID, Present: true},
				})
			}
		}

	case ModeTreeToIndex:
		rawDiffs, copySources, conflicted, err = diffTreeToIndex(
			ctx, target, oldTree, sel, relPrefix, opts, overlay, wantHarderCopies, resolveSubIgnore,
		)
		if err != nil {
			return Result{}, err
		}

	case ModeIndexToWorktree:
		rawDiffs, copySources, conflicted, statDirtyCleanObserved, err = diffIndexToWorktree(
			ctx, target, sel, relPrefix, opts, fl, overlay, newDirtySubs, wantHarderCopies, resolveSubIgnore,
		)
		if err != nil {
			return Result{}, err
		}

	case ModeTreeToWorktree:
		rawDiffs, copySources, statDirtyCleanObserved, err = diffTreeToWorktree(
			ctx, target, oldTree, sel, relPrefix, opts, fl, overlay, newDirtySubs, wantHarderCopies, resolveSubIgnore,
		)
		if err != nil {
			return Result{}, err
		}
	}

	if opts.Swap {
		rawDiffs = swapDifferences(rawDiffs)
		oldDirtySubs, newDirtySubs = newDirtySubs, oldDirtySubs
		swapOverlayDirections(overlay)
	}

	worktreeOld := false
	worktreeNew := false
	switch effMode {
	case ModeIndexToWorktree, ModeTreeToWorktree, ModeBlobToWorktree:
		if opts.Swap {
			worktreeOld = true
		} else {
			worktreeNew = true
		}
	}

	out, err := executeDiffOutputs(
		ctx,
		"Diff",
		target.format,
		target.objs,
		overlay,
		rawDiffs,
		copySources,
		oldDirtySubs,
		newDirtySubs,
		worktreeOld,
		worktreeNew,
		relPrefix,
		opts,
	)
	if err != nil {
		return Result{Notices: notices}, err
	}

	out.Mode = effMode
	out.MergeBaseID = mergeBaseID
	out.Conflicted = conflicted
	out.Notices = notices

	// Explicit stat-dirty clean index metadata refresh.
	if opts.AutoRefreshIndex && statDirtyCleanObserved {
		refreshed, rErr := refreshDiffIndex(ctx, target, opts, fl, subIns, resolveSubIgnore)
		if rErr != nil {
			return out, rErr
		}
		out.IndexRefreshed = refreshed
	}

	return out, nil
}

func refreshDiffIndex(
	ctx context.Context,
	target Target,
	opts Options,
	fl worktree.Filter,
	subIns SubmoduleInspector,
	resolveSubIgnore func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error),
) (bool, error) {
	if target.wt != nil && target.wt.IndexStore() != nil {
		refOpts := worktree.RefreshOptions{
			Stat:          opts.StatCache,
			Filter:        fl,
			LockWaitBound: opts.LockWaitBound,
		}
		if subIns != nil {
			refOpts.SubmoduleHandler = worktree.SubmoduleStatusHandlerFunc(func(ctx context.Context, path string, recordedID object.ID) (worktree.SubmoduleStatus, error) {
				lvl, insp, sErr := resolveSubIgnore(ctx, path, recordedID)
				if sErr != nil {
					return worktree.SubmoduleStatus{}, sErr
				}
				return worktree.SubmoduleStatus{
					ActualCommitID:   insp.ActualCommitID,
					NewCommits:       insp.NewCommits && lvl != submodule.IgnoreAll,
					ModifiedContent:  insp.ModifiedContent && lvl != submodule.IgnoreAll && lvl != submodule.IgnoreDirty,
					UntrackedContent: insp.UntrackedContent && lvl == submodule.IgnoreNone,
					IgnoreUntracked:  lvl != submodule.IgnoreNone,
					IgnoreAll:        lvl == submodule.IgnoreAll,
				}, nil
			})
		}
		mut, err := target.wt.RefreshIndex(ctx, refOpts)
		if err != nil {
			return false, err
		}
		return len(mut.Updated) > 0 || len(mut.Added) > 0 || len(mut.Removed) > 0, nil
	}

	if target.idx == nil || target.ws == nil {
		return false, nil
	}

	runRefreshOnClone := func(snap index.Snapshot) (*index.Index, bool, error) {
		if snap.Index == nil {
			return nil, false, nil
		}
		workIdx := snap.Index.Clone()
		props := target.ws.Properties()
		effStat := opts.StatCache
		effStat.CheckExecutable = effStat.CheckExecutable && props.SupportsExecutable
		effStat.SupportSymlinks = effStat.SupportSymlinks && props.SupportsSymlinks
		if snap.HasMTime {
			effStat.IndexMTimeSec = snap.MTimeSec
			effStat.IndexMTimeNsec = snap.MTimeNsec
		}
		mut, rErr := index.Refresh(ctx, workIdx, effStat, func(ctx context.Context, e index.Entry) (index.ObservedStat, bool, func(context.Context) (bool, error), error) {
			wsEnt, lErr := target.ws.Lstat(ctx, e.Path)
			if lErr != nil {
				if errors.Is(lErr, worktree.ErrNoEntry) {
					return index.ObservedStat{}, false, nil, nil
				}
				return index.ObservedStat{}, false, nil, lErr
			}
			if wsEnt.Kind != worktree.KindRegular && wsEnt.Kind != worktree.KindSymlink {
				return index.ObservedStat{}, false, nil, nil
			}
			return wsEnt.Stat, true, func(ctx context.Context) (bool, error) {
				wtMode := workspaceEntryMode(wsEnt, effStat.CheckExecutable, effStat.SupportSymlinks, e.Mode)
				if wtMode != e.Mode {
					return false, nil
				}
				treatAsSymlink := e.Mode == object.ModeSymlink && !effStat.SupportSymlinks
				_, _, wtID, bErr := readWorkspaceNormalized(ctx, target.format, target.ws, e.Path, wsEnt, treatAsSymlink, fl, e.ID)
				if bErr != nil {
					return false, bErr
				}
				return wtID == e.ID, nil
			}, nil
		})
		if rErr != nil {
			return nil, false, rErr
		}
		return workIdx, len(mut.Updated) > 0, nil
	}

	if locker, ok := index.UnwrapAs[index.Locker](target.idx); ok {
		lease, lErr := locker.LockIndex(ctx, opts.LockWaitBound)
		if lErr != nil {
			return false, lErr
		}
		committed := false
		defer func() {
			if !committed {
				_ = lease.Rollback()
			}
		}()
		workIdx, changed, rErr := runRefreshOnClone(lease.Snapshot())
		if rErr != nil || !changed {
			return false, rErr
		}
		if _, cErr := lease.Commit(ctx, workIdx); cErr != nil {
			return false, cErr
		}
		committed = true
		return true, nil
	}

	if repl, ok := index.UnwrapAs[index.Replacer](target.idx); ok {
		snap, rErr := target.idx.ReadIndex(ctx)
		if rErr != nil {
			return false, rErr
		}
		workIdx, changed, uErr := runRefreshOnClone(snap)
		if uErr != nil || !changed {
			return false, uErr
		}
		if _, wErr := repl.ReplaceIndex(ctx, snap, workIdx); wErr != nil {
			return false, wErr
		}
		return true, nil
	}

	return false, nil
}

func resolveCommitParsed(
	ctx context.Context,
	target Target,
	ro revparse.ResolveOptions,
	parsed revparse.Expression,
	raw string,
) (object.Commit, error) {
	if parsed.IsRange() {
		return nil, &InvalidOptionsError{
			Operation: "Diff",
			Option:    "Operands",
			Value:     raw,
			Reason:    "expected commit revision, got range expression",
		}
	}
	objRes, err := revparse.ResolveObject(ctx, target.objs, target.aliasedRefs(), parsed, ro)
	if err != nil {
		return nil, err
	}
	obj, err := target.objs.Object(ctx, objRes.ID)
	if err != nil {
		return nil, err
	}
	return revision.PeelToCommit(ctx, obj)
}

func isTreeishKind(k object.Kind) bool {
	return k == object.KindCommit || k == object.KindTree
}

func extractTree(ctx context.Context, peeled object.Object) (object.Tree, error) {
	switch v := peeled.(type) {
	case object.Tree:
		return v, nil
	case object.Commit:
		return v.Tree(ctx)
	default:
		return nil, &object.UnexpectedObjectTypeError{
			ID:       peeled.ID(),
			Expected: object.KindTree,
			Actual:   peeled.Kind(),
		}
	}
}

func filterSubmoduleTreeDiff(
	ctx context.Context,
	td diff.TreeDifference,
	resolveSubIgnore func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error),
	out *[]diff.TreeDifference,
) error {
	switch {
	case !td.Old.Present && td.New.Present && td.New.Mode == object.ModeGitlink:
		lvl, _, err := resolveSubIgnore(ctx, td.New.Path, td.New.ID)
		if err != nil {
			return err
		}
		if lvl == submodule.IgnoreAll {
			return nil
		}
	case td.Old.Present && !td.New.Present && td.Old.Mode == object.ModeGitlink:
		lvl, _, err := resolveSubIgnore(ctx, td.Old.Path, td.Old.ID)
		if err != nil {
			return err
		}
		if lvl == submodule.IgnoreAll {
			return nil
		}
	case td.Old.Present && td.New.Present && td.Old.Mode == object.ModeGitlink && td.New.Mode == object.ModeGitlink:
		lvl, _, err := resolveSubIgnore(ctx, td.New.Path, td.New.ID)
		if err != nil {
			return err
		}
		if lvl == submodule.IgnoreAll {
			return nil
		}
	}
	*out = append(*out, td)
	return nil
}

type inboundConverterFilter struct {
	ic diff.InboundConverter
}

func (f *inboundConverterFilter) Convert(ctx context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in Filter.Convert is misuse")
	}
	if src == nil {
		return nil, &InvalidOptionsError{
			Operation: "Filter.Convert",
			Option:    "src",
			Reason:    "source reader must not be nil",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil || f.ic == nil || req.Direction != worktree.FilterClean {
		return io.NopCloser(src), nil
	}
	raw, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	converted, _, err := f.ic.ConvertToGit(ctx, req.Path, raw)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(converted)), nil
}

// NewInboundFilter adapts a [diff.InboundConverter] to an inbound
// ([worktree.FilterClean]) [worktree.Filter] for [Options.Filter] and
// [NoIndexOptions.Filter]. Smudge conversions pass through unchanged.
func NewInboundFilter(ic diff.InboundConverter) worktree.Filter {
	if ic == nil {
		return nil
	}
	if fn, ok := ic.(diff.InboundConverterFunc); ok && fn == nil {
		return nil
	}
	return &inboundConverterFilter{ic: ic}
}

func validateFilter(op, field string, fl worktree.Filter) error {
	if fn, ok := fl.(worktree.FilterFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    field,
			Reason:    "FilterFunc must not be nil",
		}
	}
	return nil
}

func normFilter(fl worktree.Filter) worktree.Filter {
	if fl == nil {
		return nil
	}
	if fn, ok := fl.(worktree.FilterFunc); ok && fn == nil {
		return nil
	}
	return fl
}

func effectiveFilter(target Target, opts Options) worktree.Filter {
	if fl := normFilter(opts.Filter); fl != nil {
		return fl
	}
	if target.wt != nil {
		return normFilter(target.wt.Filter())
	}
	return nil
}

func effectiveWorkspaceModeFlags(props worktree.WorkspaceProperties, opts Options) (checkExec, supportSymlinks bool) {
	if opts.UseStatCache || opts.AutoRefreshIndex || opts.StatCache != (index.StatOptions{}) {
		return props.SupportsExecutable && opts.StatCache.CheckExecutable,
			props.SupportsSymlinks && opts.StatCache.SupportSymlinks
	}
	return props.SupportsExecutable, props.SupportsSymlinks
}

func workspaceEntryMode(ent worktree.WorkspaceEntry, checkExec, supportSymlinks bool, indexMode object.Mode) object.Mode {
	switch ent.Kind {
	case worktree.KindSymlink:
		return object.ModeSymlink
	case worktree.KindRegular:
		if indexMode == object.ModeSymlink && !supportSymlinks {
			return object.ModeSymlink
		}
		if checkExec {
			if ent.Executable {
				return object.ModeExecutable
			}
			return object.ModeRegular
		}
		if indexMode == object.ModeExecutable {
			return object.ModeExecutable
		}
		return object.ModeRegular
	default:
		return 0
	}
}

func readWorkspaceNormalized(
	ctx context.Context,
	format object.Format,
	ws worktree.Workspace,
	path string,
	ent worktree.WorkspaceEntry,
	treatAsSymlink bool,
	fl worktree.Filter,
	treeBlobID object.ID,
) ([]byte, uint64, object.ID, error) {
	var raw []byte
	var origSize uint64
	switch ent.Kind {
	case worktree.KindSymlink:
		linkTarget, err := ws.Readlink(ctx, path)
		if err != nil {
			return nil, 0, object.ID{}, err
		}
		raw = []byte(linkTarget)
		origSize = uint64(len(raw))
	default:
		b, err := ws.ReadFile(ctx, path)
		if err != nil {
			return nil, 0, object.ID{}, err
		}
		origSize = uint64(len(b))
		raw = b
		if !treatAsSymlink && fl != nil {
			rc, fErr := fl.Convert(ctx, worktree.FilterRequest{
				Path:       path,
				Direction:  worktree.FilterClean,
				TreeBlobID: treeBlobID,
			}, bytes.NewReader(raw))
			if fErr != nil {
				return nil, 0, object.ID{}, fErr
			}
			cleaned, rdErr := io.ReadAll(rc)
			clErr := rc.Close()
			if jErr := errors.Join(rdErr, clErr); jErr != nil {
				return nil, 0, object.ID{}, jErr
			}
			raw = cleaned
		}
	}
	id, err := object.HashObject(ctx, format, object.KindBlob, int64(len(raw)), bytes.NewReader(raw))
	if err != nil {
		return nil, 0, object.ID{}, err
	}
	return raw, origSize, id, nil
}

type flatTreeLeaf struct {
	path  string
	mode  object.Mode
	id    object.ID
	entry object.Entry
}

func flattenTreeLeaves(ctx context.Context, objs object.Reader, tr object.Tree, prefix string, out *[]flatTreeLeaf) error {
	if tr == nil {
		return nil
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		rel := e.Name()
		if prefix != "" {
			rel = prefix + "/" + rel
		}
		if e.Mode() == object.ModeDir {
			var subTree object.Tree
			if inl, ok := e.Object(); ok {
				subTree, _ = inl.(object.Tree)
			}
			if subTree == nil {
				subObj, oErr := objs.Object(ctx, e.TargetID())
				if oErr != nil {
					return oErr
				}
				var isTree bool
				subTree, isTree = subObj.(object.Tree)
				if !isTree {
					return &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: subObj.Kind()}
				}
			}
			if err := flattenTreeLeaves(ctx, objs, subTree, rel, out); err != nil {
				return err
			}
			continue
		}
		*out = append(*out, flatTreeLeaf{
			path:  rel,
			mode:  e.Mode(),
			id:    e.TargetID(),
			entry: e,
		})
	}
	return nil
}

type expandedIndexState struct {
	snap       index.Snapshot
	stage0     []index.Entry
	conflicted map[string][]index.Entry
	confOrder  []string
}

func loadExpandedIndex(ctx context.Context, target Target) (expandedIndexState, error) {
	snap, err := target.idx.ReadIndex(ctx)
	if err != nil {
		return expandedIndexState{}, err
	}
	idx := index.New(target.format)
	if snap.Index != nil {
		if snap.Index.Format() != target.format {
			return expandedIndexState{}, &object.FormatMismatchError{
				Expected: target.format,
				Actual:   snap.Index.Format(),
			}
		}
		idx = snap.Index
	}

	out := expandedIndexState{
		snap:       snap,
		conflicted: make(map[string][]index.Entry),
	}
	all := idx.Entries()
	for _, e := range all {
		if e.Stage.IsConflict() {
			if _, exists := out.conflicted[e.Path]; !exists {
				out.confOrder = append(out.confOrder, e.Path)
			}
			out.conflicted[e.Path] = append(out.conflicted[e.Path], e)
		}
	}
	slices.Sort(out.confOrder)

	for _, e := range all {
		if _, isConf := out.conflicted[e.Path]; isConf {
			continue
		}
		if e.Mode == object.ModeDir {
			subObj, oErr := target.objs.Object(ctx, e.ID)
			if oErr != nil {
				return expandedIndexState{}, oErr
			}
			subTree, ok := subObj.(object.Tree)
			if !ok {
				return expandedIndexState{}, &object.UnexpectedObjectTypeError{ID: e.ID, Expected: object.KindTree, Actual: subObj.Kind()}
			}
			pfx := strings.TrimSuffix(e.Path, "/")
			var leaves []flatTreeLeaf
			if err := flattenTreeLeaves(ctx, target.objs, subTree, pfx, &leaves); err != nil {
				return expandedIndexState{}, err
			}
			for _, lf := range leaves {
				if _, isConf := out.conflicted[lf.path]; isConf {
					continue
				}
				out.stage0 = append(out.stage0, index.Entry{
					Path:  lf.path,
					Mode:  lf.mode,
					ID:    lf.id,
					Stage: index.StageMerged,
					Flags: index.Flags{SkipWorktree: true},
				})
			}
			continue
		}
		out.stage0 = append(out.stage0, e)
	}
	slices.SortFunc(out.stage0, func(a, b index.Entry) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out, nil
}

func buildConflictedEntry(
	ctx context.Context,
	path string,
	stageEnts []index.Entry,
	ws worktree.Workspace,
	opts Options,
) (worktree.ConflictedEntry, error) {
	var ce worktree.ConflictedEntry
	ce.Path = path
	var mask uint8
	var anyMode object.Mode
	for _, se := range stageEnts {
		if !se.Stage.IsConflict() {
			continue
		}
		slot := int(se.Stage - 1)
		ce.Stages[slot] = worktree.ConflictStageSlot{
			Present: true,
			Mode:    se.Mode,
			ID:      se.ID,
		}
		mask |= 1 << slot
		anyMode = se.Mode
	}
	switch mask {
	case 1:
		ce.Code = worktree.ConflictBothDeleted
	case 2:
		ce.Code = worktree.ConflictAddedByUs
	case 3:
		ce.Code = worktree.ConflictDeletedByThem
	case 4:
		ce.Code = worktree.ConflictAddedByThem
	case 5:
		ce.Code = worktree.ConflictDeletedByUs
	case 6:
		ce.Code = worktree.ConflictBothAdded
	default:
		ce.Code = worktree.ConflictBothModified
	}
	if ws != nil {
		if wsEnt, lErr := ws.Lstat(ctx, path); lErr == nil {
			checkExec, supportSymlinks := effectiveWorkspaceModeFlags(ws.Properties(), opts)
			ce.WorktreeMode = workspaceEntryMode(wsEnt, checkExec, supportSymlinks, anyMode)
		} else if !errors.Is(lErr, worktree.ErrNoEntry) {
			return worktree.ConflictedEntry{}, lErr
		}
	}
	return ce, nil
}

func selectLeafPath(ctx context.Context, sel diff.Selector, relPrefix, path string, mode object.Mode) (bool, error) {
	if relPrefix != "" && !strings.HasPrefix(path, relPrefix) {
		return false, nil
	}
	if sel == nil {
		return true, nil
	}
	kind := diff.SubjectRegular
	if mode == object.ModeGitlink {
		kind = diff.SubjectSubmodule
	}
	res, err := diff.ApplySelector(ctx, sel, diff.SelectInput{
		Path:  path,
		Kind:  kind,
		Shape: diff.ShapeFilesOnly,
	})
	if err != nil {
		return false, err
	}
	return res.Select, nil
}

func diffTreeToIndex(
	ctx context.Context,
	target Target,
	oldTree object.Tree,
	sel diff.Selector,
	relPrefix string,
	opts Options,
	_ *overlayContentSource,
	wantHarderCopies bool,
	resolveSubIgnore func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error),
) ([]diff.TreeDifference, []diff.Side, []worktree.ConflictedEntry, error) {
	idxState, err := loadExpandedIndex(ctx, target)
	if err != nil {
		return nil, nil, nil, err
	}

	var treeLeaves []flatTreeLeaf
	if err := flattenTreeLeaves(ctx, target.objs, oldTree, "", &treeLeaves); err != nil {
		return nil, nil, nil, err
	}
	slices.SortFunc(treeLeaves, func(a, b flatTreeLeaf) int {
		return strings.Compare(a.path, b.path)
	})
	treeByPath := make(map[string]flatTreeLeaf, len(treeLeaves))
	for _, lf := range treeLeaves {
		treeByPath[lf.path] = lf
	}

	type idxSlot struct {
		hasStage0  bool
		stage0     index.Entry
		conflicted []index.Entry
	}
	idxByPath := make(map[string]idxSlot, len(idxState.stage0)+len(idxState.confOrder))
	for _, e := range idxState.stage0 {
		if e.Flags.IntentToAdd && !opts.IntentToAddVisible {
			continue
		}
		if e.Flags.IntentToAdd && opts.IntentToAddVisible && e.ID.IsAbsent() {
			e.ID = target.format.EmptyBlobID()
		}
		idxByPath[e.Path] = idxSlot{hasStage0: true, stage0: e}
	}
	for _, p := range idxState.confOrder {
		idxByPath[p] = idxSlot{conflicted: idxState.conflicted[p]}
	}

	pathSet := make(map[string]struct{}, len(treeByPath)+len(idxByPath))
	for p := range treeByPath {
		pathSet[p] = struct{}{}
	}
	for p := range idxByPath {
		pathSet[p] = struct{}{}
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)

	var rawDiffs []diff.TreeDifference
	var copySources []diff.Side
	var conflicted []worktree.ConflictedEntry

	for _, p := range allPaths {
		if cErr := ctx.Err(); cErr != nil {
			return nil, nil, nil, cErr
		}
		tLeaf, inTree := treeByPath[p]
		iSlot, inIdx := idxByPath[p]

		checkMode := tLeaf.mode
		if !inTree {
			if iSlot.hasStage0 {
				checkMode = iSlot.stage0.Mode
			} else if len(iSlot.conflicted) > 0 {
				checkMode = iSlot.conflicted[0].Mode
			}
		}
		keep, sErr := selectLeafPath(ctx, sel, relPrefix, p, checkMode)
		if sErr != nil {
			return nil, nil, nil, sErr
		}
		if !keep {
			continue
		}

		if wantHarderCopies {
			if !opts.Swap && inTree && tLeaf.mode != object.ModeGitlink {
				copySources = append(copySources, diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry})
			} else if opts.Swap && inIdx && iSlot.hasStage0 && iSlot.stage0.Mode != object.ModeGitlink {
				copySources = append(copySources, diff.Side{Path: p, Mode: iSlot.stage0.Mode, ID: iSlot.stage0.ID, Present: true})
			}
		}

		if len(iSlot.conflicted) > 0 {
			ce, bErr := buildConflictedEntry(ctx, p, iSlot.conflicted, target.ws, opts)
			if bErr != nil {
				return nil, nil, nil, bErr
			}
			conflicted = append(conflicted, ce)
			var oldSide diff.Side
			if inTree {
				oldSide = diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry}
			} else {
				oldSide = diff.Side{Path: p}
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusUnmerged,
				Old:    oldSide,
				New:    diff.Side{Path: p},
			})
			continue
		}

		switch {
		case inTree && !inIdx:
			td := diff.TreeDifference{
				Status: diff.StatusDeleted,
				Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
				New:    diff.Side{Path: p},
			}
			if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
				return nil, nil, nil, err
			}
		case !inTree && inIdx:
			e := iSlot.stage0
			td := diff.TreeDifference{
				Status: diff.StatusAdded,
				Old:    diff.Side{Path: p},
				New:    diff.Side{Path: p, Mode: e.Mode, ID: e.ID, Present: true},
			}
			if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
				return nil, nil, nil, err
			}
		case inTree && inIdx:
			e := iSlot.stage0
			if tLeaf.mode == e.Mode && tLeaf.id == e.ID {
				continue
			}
			st := diff.StatusModified
			if !diff.SameInterpretedFileType(tLeaf.mode, e.Mode) {
				st = diff.StatusTypeChanged
			}
			td := diff.TreeDifference{
				Status: st,
				Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
				New:    diff.Side{Path: p, Mode: e.Mode, ID: e.ID, Present: true},
			}
			if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
				return nil, nil, nil, err
			}
		}
	}

	return rawDiffs, copySources, conflicted, nil
}

func diffIndexToWorktree(
	ctx context.Context,
	target Target,
	sel diff.Selector,
	relPrefix string,
	opts Options,
	fl worktree.Filter,
	overlay *overlayContentSource,
	newDirtySubs map[string]bool,
	wantHarderCopies bool,
	resolveSubIgnore func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error),
) ([]diff.TreeDifference, []diff.Side, []worktree.ConflictedEntry, bool, error) {
	idxState, err := loadExpandedIndex(ctx, target)
	if err != nil {
		return nil, nil, nil, false, err
	}

	props := target.ws.Properties()
	checkExec, supportSymlinks := effectiveWorkspaceModeFlags(props, opts)
	effStat := opts.StatCache
	if opts.UseStatCache {
		effStat.CheckExecutable = checkExec
		effStat.SupportSymlinks = supportSymlinks
		if idxState.snap.HasMTime {
			effStat.IndexMTimeSec = idxState.snap.MTimeSec
			effStat.IndexMTimeNsec = idxState.snap.MTimeNsec
		}
	}
	cmpStage := opts.CompareStage
	if cmpStage == index.StageMerged {
		cmpStage = index.StageOurs
	}

	type combinedItem struct {
		path       string
		hasStage0  bool
		stage0     index.Entry
		conflicted []index.Entry
	}
	items := make([]combinedItem, 0, len(idxState.stage0)+len(idxState.confOrder))
	for _, e := range idxState.stage0 {
		items = append(items, combinedItem{path: e.Path, hasStage0: true, stage0: e})
	}
	for _, p := range idxState.confOrder {
		items = append(items, combinedItem{path: p, conflicted: idxState.conflicted[p]})
	}
	slices.SortFunc(items, func(a, b combinedItem) int {
		return strings.Compare(a.path, b.path)
	})

	var rawDiffs []diff.TreeDifference
	var copySources []diff.Side
	var conflicted []worktree.ConflictedEntry
	statDirtyCleanObserved := false

	compareEntryAgainstWorktree := func(e index.Entry, isConflictedStage bool) error {
		if e.Mode == object.ModeGitlink {
			lvl, insp, sErr := resolveSubIgnore(ctx, e.Path, e.ID)
			if sErr != nil {
				return sErr
			}
			if lvl == submodule.IgnoreAll {
				return nil
			}
			wtID := e.ID
			if insp.ActualCommitID.IsSet() && !insp.ActualCommitID.IsNull() {
				wtID = insp.ActualCommitID
			}
			isDirty := insp.DirtyUnderMode(lvl)
			hasNewCommits := insp.NewCommits && wtID != e.ID
			if !hasNewCommits && !isDirty {
				return nil
			}
			if isDirty {
				newDirtySubs[e.Path] = true
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusModified,
				Old:    diff.Side{Path: e.Path, Mode: object.ModeGitlink, ID: e.ID, Present: true},
				New:    diff.Side{Path: e.Path, Mode: object.ModeGitlink, ID: wtID, Present: true},
			})
			return nil
		}

		if !isConflictedStage && opts.HonorEntryFlags && (e.Flags.SkipWorktree || e.Flags.AssumeValid) {
			if wantHarderCopies && !opts.Swap && !e.Flags.IntentToAdd {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: e.Mode, ID: e.ID, Present: true})
			}
			return nil
		}

		wsEnt, lErr := target.ws.Lstat(ctx, e.Path)
		if lErr != nil {
			if errors.Is(lErr, worktree.ErrNoEntry) {
				if e.Flags.IntentToAdd && !opts.IntentToAddVisible {
					return nil
				}
				oldID := e.ID
				if e.Flags.IntentToAdd && oldID.IsAbsent() {
					oldID = target.format.EmptyBlobID()
				}
				rawDiffs = append(rawDiffs, diff.TreeDifference{
					Status: diff.StatusDeleted,
					Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true},
					New:    diff.Side{Path: e.Path},
				})
				return nil
			}
			return lErr
		}

		if wsEnt.Kind == worktree.KindDirectory || wsEnt.Kind == worktree.KindOther {
			if e.Flags.IntentToAdd && !opts.IntentToAddVisible {
				return nil
			}
			oldID := e.ID
			if e.Flags.IntentToAdd && oldID.IsAbsent() {
				oldID = target.format.EmptyBlobID()
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusDeleted,
				Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true},
				New:    diff.Side{Path: e.Path},
			})
			return nil
		}

		wtMode := workspaceEntryMode(wsEnt, checkExec, supportSymlinks, e.Mode)
		treatAsSymlink := e.Mode == object.ModeSymlink && !supportSymlinks

		// Intent-to-add.
		if e.Flags.IntentToAdd && !opts.IntentToAddVisible {
			wtBytes, wtOrigSize, wtID, rErr := readWorkspaceNormalized(ctx, target.format, target.ws, e.Path, wsEnt, treatAsSymlink, fl, object.ID{})
			if rErr != nil {
				return rErr
			}
			overlay.put(true, e.Path, wtMode, wtID, wtBytes, wtOrigSize)
			if wantHarderCopies && opts.Swap {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: wtMode, ID: wtID, Present: true})
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusAdded,
				Old:    diff.Side{Path: e.Path},
				New:    diff.Side{Path: e.Path, Mode: wtMode, ID: wtID, Present: true},
			})
			return nil
		}

		oldID := e.ID
		if e.Flags.IntentToAdd && oldID.IsAbsent() {
			oldID = target.format.EmptyBlobID()
		}

		// Stat-cache fast check.
		statMatched := false
		statDirty := false
		if !isConflictedStage && !e.Flags.IntentToAdd && opts.UseStatCache {
			cmpStat, cErr := index.CompareStat(e, wsEnt.Stat, effStat)
			if cErr != nil {
				return cErr
			}
			if cmpStat.Verdict == index.StatMatches {
				statMatched = true
			} else {
				statDirty = true
			}
		}
		if statMatched {
			if wantHarderCopies {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true})
			}
			return nil
		}

		wtBytes, wtOrigSize, wtID, rErr := readWorkspaceNormalized(ctx, target.format, target.ws, e.Path, wsEnt, treatAsSymlink, fl, oldID)
		if rErr != nil {
			return rErr
		}
		kindDiffers := !diff.SameInterpretedFileType(e.Mode, wtMode)
		modeDiffers := kindDiffers || (checkExec && (e.Mode == object.ModeExecutable) != (wtMode == object.ModeExecutable))

		// equal modes and normalized bytes (`wtID == oldID`) omit the clean entry
		// regardless of `AutoRefreshIndex`, recording `statDirtyCleanObserved` so
		// `AutoRefreshIndex: true` refreshes its cached stat!
		if !modeDiffers && wtID == oldID {
			if statDirty && !isConflictedStage && !e.Flags.IntentToAdd {
				statDirtyCleanObserved = true
			}
			if wantHarderCopies {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true})
			}
			return nil
		}

		overlay.put(true, e.Path, wtMode, wtID, wtBytes, wtOrigSize)
		if wantHarderCopies {
			if !opts.Swap {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true})
			} else {
				copySources = append(copySources, diff.Side{Path: e.Path, Mode: wtMode, ID: wtID, Present: true})
			}
		}
		st := diff.StatusModified
		if kindDiffers {
			st = diff.StatusTypeChanged
		}
		rawDiffs = append(rawDiffs, diff.TreeDifference{
			Status: st,
			Old:    diff.Side{Path: e.Path, Mode: e.Mode, ID: oldID, Present: true},
			New:    diff.Side{Path: e.Path, Mode: wtMode, ID: wtID, Present: true},
		})
		return nil
	}

	for _, item := range items {
		if cErr := ctx.Err(); cErr != nil {
			return nil, nil, nil, false, cErr
		}
		mode := item.stage0.Mode
		if !item.hasStage0 && len(item.conflicted) > 0 {
			mode = item.conflicted[0].Mode
		}
		keep, sErr := selectLeafPath(ctx, sel, relPrefix, item.path, mode)
		if sErr != nil {
			return nil, nil, nil, false, sErr
		}
		if !keep {
			continue
		}

		if len(item.conflicted) > 0 {
			ce, bErr := buildConflictedEntry(ctx, item.path, item.conflicted, target.ws, opts)
			if bErr != nil {
				return nil, nil, nil, false, bErr
			}
			conflicted = append(conflicted, ce)
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusUnmerged,
				Old:    diff.Side{Path: item.path},
				New:    diff.Side{Path: item.path, Mode: ce.WorktreeMode, Present: ce.WorktreeMode != 0},
			})
			// Compare the selected conflict stage against the worktree file when present.
			for _, se := range item.conflicted {
				if se.Stage == cmpStage {
					if err := compareEntryAgainstWorktree(se, true); err != nil {
						return nil, nil, nil, false, err
					}
					break
				}
			}
			continue
		}

		if err := compareEntryAgainstWorktree(item.stage0, false); err != nil {
			return nil, nil, nil, false, err
		}
	}

	return rawDiffs, copySources, conflicted, statDirtyCleanObserved, nil
}

func diffTreeToWorktree(
	ctx context.Context,
	target Target,
	oldTree object.Tree,
	sel diff.Selector,
	relPrefix string,
	opts Options,
	fl worktree.Filter,
	overlay *overlayContentSource,
	newDirtySubs map[string]bool,
	wantHarderCopies bool,
	resolveSubIgnore func(ctx context.Context, path string, recordedID object.ID) (submodule.IgnoreMode, SubmoduleInspection, error),
) ([]diff.TreeDifference, []diff.Side, bool, error) {
	hasIndex := target.idx != nil
	var idxState expandedIndexState
	if hasIndex {
		var err error
		idxState, err = loadExpandedIndex(ctx, target)
		if err != nil {
			return nil, nil, false, err
		}
	}

	var treeLeaves []flatTreeLeaf
	if err := flattenTreeLeaves(ctx, target.objs, oldTree, "", &treeLeaves); err != nil {
		return nil, nil, false, err
	}
	treeByPath := make(map[string]flatTreeLeaf, len(treeLeaves))
	for _, lf := range treeLeaves {
		treeByPath[lf.path] = lf
	}

	type trackedIdxItem struct {
		entry        index.Entry
		isConflicted bool
	}
	idxByPath := make(map[string]trackedIdxItem, len(idxState.stage0)+len(idxState.confOrder))
	for _, e := range idxState.stage0 {
		idxByPath[e.Path] = trackedIdxItem{entry: e}
	}
	for _, p := range idxState.confOrder {
		if ents := idxState.conflicted[p]; len(ents) > 0 {
			idxByPath[p] = trackedIdxItem{entry: ents[0], isConflicted: true}
		}
	}

	pathSet := make(map[string]struct{}, len(treeByPath)+len(idxByPath))
	for p := range treeByPath {
		pathSet[p] = struct{}{}
	}
	for p := range idxByPath {
		pathSet[p] = struct{}{}
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)

	props := target.ws.Properties()
	checkExec, supportSymlinks := effectiveWorkspaceModeFlags(props, opts)
	effStat := opts.StatCache
	if opts.UseStatCache {
		effStat.CheckExecutable = checkExec
		effStat.SupportSymlinks = supportSymlinks
		if idxState.snap.HasMTime {
			effStat.IndexMTimeSec = idxState.snap.MTimeSec
			effStat.IndexMTimeNsec = idxState.snap.MTimeNsec
		}
	}

	var rawDiffs []diff.TreeDifference
	var copySources []diff.Side
	statDirtyCleanObserved := false

	for _, p := range allPaths {
		if cErr := ctx.Err(); cErr != nil {
			return nil, nil, false, cErr
		}
		tLeaf, inTree := treeByPath[p]
		iItem, inIdx := idxByPath[p]
		iEnt := iItem.entry

		checkMode := tLeaf.mode
		if !inTree && inIdx {
			checkMode = iEnt.Mode
		}
		keep, sErr := selectLeafPath(ctx, sel, relPrefix, p, checkMode)
		if sErr != nil {
			return nil, nil, false, sErr
		}
		if !keep {
			continue
		}

		if wantHarderCopies && !opts.Swap && inTree && tLeaf.mode != object.ModeGitlink {
			copySources = append(copySources, diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry})
		}

		if inIdx && !iItem.isConflicted && opts.HonorEntryFlags && (iEnt.Flags.SkipWorktree || iEnt.Flags.AssumeValid) {
			if !inTree {
				td := diff.TreeDifference{
					Status: diff.StatusAdded,
					Old:    diff.Side{Path: p},
					New:    diff.Side{Path: p, Mode: iEnt.Mode, ID: iEnt.ID, Present: true},
				}
				if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
					return nil, nil, false, err
				}
			} else if tLeaf.mode != iEnt.Mode || tLeaf.id != iEnt.ID {
				st := diff.StatusModified
				if !diff.SameInterpretedFileType(tLeaf.mode, iEnt.Mode) {
					st = diff.StatusTypeChanged
				}
				td := diff.TreeDifference{
					Status: st,
					Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
					New:    diff.Side{Path: p, Mode: iEnt.Mode, ID: iEnt.ID, Present: true},
				}
				if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
					return nil, nil, false, err
				}
			}
			continue
		}

		if hasIndex && !inIdx && inTree {
			td := diff.TreeDifference{
				Status: diff.StatusDeleted,
				Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
				New:    diff.Side{Path: p},
			}
			if err := filterSubmoduleTreeDiff(ctx, td, resolveSubIgnore, &rawDiffs); err != nil {
				return nil, nil, false, err
			}
			continue
		}

		isGitlink := (inIdx && iEnt.Mode == object.ModeGitlink) || (!hasIndex && inTree && tLeaf.mode == object.ModeGitlink)
		if isGitlink {
			recID := iEnt.ID
			if !inIdx {
				recID = tLeaf.id
			}
			lvl, insp, sErr := resolveSubIgnore(ctx, p, recID)
			if sErr != nil {
				return nil, nil, false, sErr
			}
			if lvl == submodule.IgnoreAll {
				continue
			}
			wtID := recID
			if insp.ActualCommitID.IsSet() && !insp.ActualCommitID.IsNull() {
				wtID = insp.ActualCommitID
			}
			isDirty := insp.DirtyUnderMode(lvl)
			if isDirty {
				newDirtySubs[p] = true
			}
			if !inTree {
				rawDiffs = append(rawDiffs, diff.TreeDifference{
					Status: diff.StatusAdded,
					Old:    diff.Side{Path: p},
					New:    diff.Side{Path: p, Mode: object.ModeGitlink, ID: wtID, Present: true},
				})
			} else if tLeaf.mode != object.ModeGitlink || tLeaf.id != wtID || isDirty {
				st := diff.StatusModified
				if !diff.SameInterpretedFileType(tLeaf.mode, object.ModeGitlink) {
					st = diff.StatusTypeChanged
				}
				rawDiffs = append(rawDiffs, diff.TreeDifference{
					Status: st,
					Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
					New:    diff.Side{Path: p, Mode: object.ModeGitlink, ID: wtID, Present: true},
				})
			}
			continue
		}

		wsEnt, lErr := target.ws.Lstat(ctx, p)
		if lErr != nil {
			if errors.Is(lErr, worktree.ErrNoEntry) {
				if inTree {
					rawDiffs = append(rawDiffs, diff.TreeDifference{
						Status: diff.StatusDeleted,
						Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
						New:    diff.Side{Path: p},
					})
				}
				continue
			}
			return nil, nil, false, lErr
		}
		if wsEnt.Kind == worktree.KindDirectory || wsEnt.Kind == worktree.KindOther {
			if inTree {
				rawDiffs = append(rawDiffs, diff.TreeDifference{
					Status: diff.StatusDeleted,
					Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
					New:    diff.Side{Path: p},
				})
			}
			continue
		}

		fallbackMode := tLeaf.mode
		refBlobID := tLeaf.id
		if inIdx {
			fallbackMode = iEnt.Mode
			refBlobID = iEnt.ID
		}
		wtMode := workspaceEntryMode(wsEnt, checkExec, supportSymlinks, fallbackMode)
		treatAsSymlink := fallbackMode == object.ModeSymlink && !supportSymlinks
		var wtID object.ID
		var wtBytes []byte
		var wtOrigSize uint64
		var haveWTBytes bool
		if inIdx && !iItem.isConflicted && !iEnt.Flags.IntentToAdd && opts.UseStatCache {
			cmpStat, cErr := index.CompareStat(iEnt, wsEnt.Stat, effStat)
			if cErr != nil {
				return nil, nil, false, cErr
			}
			if cmpStat.Verdict == index.StatMatches {
				wtMode = iEnt.Mode
				wtID = iEnt.ID
			}
		}
		if wtID.IsAbsent() {
			var rErr error
			wtBytes, wtOrigSize, wtID, rErr = readWorkspaceNormalized(ctx, target.format, target.ws, p, wsEnt, treatAsSymlink, fl, refBlobID)
			if rErr != nil {
				return nil, nil, false, rErr
			}
			haveWTBytes = true
			if opts.UseStatCache && inIdx && !iItem.isConflicted && !iEnt.Flags.IntentToAdd && wtMode == iEnt.Mode && wtID == iEnt.ID {
				statDirtyCleanObserved = true
			} else {
				overlay.put(true, p, wtMode, wtID, wtBytes, wtOrigSize)
			}
		}

		if wantHarderCopies && opts.Swap {
			if haveWTBytes {
				overlay.put(false, p, wtMode, wtID, wtBytes, wtOrigSize)
			}
			copySources = append(copySources, diff.Side{Path: p, Mode: wtMode, ID: wtID, Present: true})
		}

		if !inTree {
			if haveWTBytes {
				overlay.put(true, p, wtMode, wtID, wtBytes, wtOrigSize)
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusAdded,
				Old:    diff.Side{Path: p},
				New:    diff.Side{Path: p, Mode: wtMode, ID: wtID, Present: true},
			})
			continue
		}
		if tLeaf.mode == wtMode && tLeaf.id == wtID {
			continue
		}
		if haveWTBytes {
			overlay.put(true, p, wtMode, wtID, wtBytes, wtOrigSize)
		}
		st := diff.StatusModified
		if !diff.SameInterpretedFileType(tLeaf.mode, wtMode) {
			st = diff.StatusTypeChanged
		}
		rawDiffs = append(rawDiffs, diff.TreeDifference{
			Status: st,
			Old:    diff.Side{Path: p, Mode: tLeaf.mode, ID: tLeaf.id, Present: true, Entry: tLeaf.entry},
			New:    diff.Side{Path: p, Mode: wtMode, ID: wtID, Present: true},
		})
	}

	return rawDiffs, copySources, statDirtyCleanObserved, nil
}

func swapDifferences(in []diff.TreeDifference) []diff.TreeDifference {
	out := make([]diff.TreeDifference, len(in))
	for i, td := range in {
		sw := diff.TreeDifference{
			Status: td.Status,
			Old:    td.New,
			New:    td.Old,
			Score:  td.Score,
		}
		switch td.Status {
		case diff.StatusAdded:
			sw.Status = diff.StatusDeleted
		case diff.StatusDeleted:
			sw.Status = diff.StatusAdded
		}
		out[i] = sw
	}
	return out
}

func swapOverlayDirections(overlay *overlayContentSource) {
	if len(overlay.bySide) == 0 {
		return
	}
	next := make(map[sideKey]overlayEntry, len(overlay.bySide))
	for k, v := range overlay.bySide {
		k.isNew = !k.isNew
		next[k] = v
	}
	overlay.bySide = next
}

func executeDiffOutputs(
	ctx context.Context,
	op string,
	format object.Format,
	objs object.Reader,
	overlay *overlayContentSource,
	rawDiffs []diff.TreeDifference,
	copySources []diff.Side,
	oldDirtySubs map[string]bool,
	newDirtySubs map[string]bool,
	worktreeOld bool,
	worktreeNew bool,
	relPrefix string,
	opts Options,
) (Result, error) {
	contentOpts, err := validateSharedOutputOptions(
		op,
		format,
		opts.Pipeline,
		opts.Content,
		opts.Drivers,
		opts.Attrs,
		opts.AllowProgramExec,
		opts.IncludeDirstat,
		opts.Dirstat,
		opts.CheckWhitespace,
		opts.WhitespaceRule,
		opts.ConflictMarkerSize,
		opts.IncludePatch,
		opts.PatchRender,
		relPrefix,
	)
	if err != nil {
		return Result{}, err
	}

	if contentOpts.RegexCompiler == nil {
		contentOpts.RegexCompiler = opts.RegexCompiler
	}
	if contentOpts.Locale == "" {
		contentOpts.Locale = string(opts.RegexLocale)
	}

	pipeOpts := opts.Pipeline
	if pipeOpts.Detection.Policy != nil {
		if pipeOpts.Detection.Content == nil {
			pipeOpts.Detection.Content = overlay
		}
		if requiresCopyInventory(pipeOpts) && pipeOpts.Detection.CopySources == nil {
			if copySources == nil {
				copySources = []diff.Side{}
			}
			pipeOpts.Detection.CopySources = copySources
		} else if len(copySources) > 0 && len(pipeOpts.Detection.CopySources) == 0 {
			pipeOpts.Detection.CopySources = copySources
		}
	}
	if pipeOpts.Break.Enabled && pipeOpts.Break.Content == nil {
		pipeOpts.Break.Content = overlay
	}
	if pipeOpts.Search.Source == nil {
		pipeOpts.Search.Source = overlay
	}
	pipeOpts.Search.WorktreeOldSide = worktreeOld
	pipeOpts.Search.WorktreeNewSide = worktreeNew
	if pipeOpts.Search.Content.RegexCompiler == nil {
		pipeOpts.Search.Content.RegexCompiler = opts.RegexCompiler
	}
	if pipeOpts.Search.Content.Locale == "" {
		pipeOpts.Search.Content.Locale = string(opts.RegexLocale)
	}
	if pipeOpts.Search.Content.Profiles == nil {
		pipeOpts.Search.Content.Profiles = contentOpts.Profiles
	}

	pipeRes, err := content.RunPipeline(ctx, rawDiffs, pipeOpts)
	if err != nil {
		return Result{}, err
	}

	out := Result{
		Diffs:     pipeRes.Diffs,
		Detection: pipeRes.Report,
	}

	// Note: worktree bytes stored in `overlay` are already inbound-normalized
	// once while preserving raw pre-conversion sizes in `metadataSize`;
	// downstream stages read from `overlay` so filter conversion never runs twice.
	if opts.IncludeStat {
		stSummary, stErr := content.ComputeStat(ctx, out.Diffs, content.StatOptions{
			RelativePrefix:  relPrefix,
			Source:          overlay,
			Content:         contentOpts,
			WorktreeOldSide: worktreeOld,
			WorktreeNewSide: worktreeNew,
		})
		if stErr != nil {
			return out, stErr
		}
		out.Stat = &stSummary
	}

	if opts.IncludeDirstat {
		dsOpts := opts.Dirstat
		dsOpts.Source = overlay
		dsOpts.Content = contentOpts
		dsOpts.WorktreeOldSide = worktreeOld
		dsOpts.WorktreeNewSide = worktreeNew
		dsEntries, dsErr := content.ComputeDirstat(ctx, out.Diffs, dsOpts)
		if dsErr != nil {
			return out, dsErr
		}
		out.Dirstat = dsEntries
	}

	if opts.CheckWhitespace {
		wsOpts := CheckOptions{
			DefaultRule:        opts.WhitespaceRule,
			ConflictMarkerSize: opts.ConflictMarkerSize,
			RuleResolver:       AttrRuleResolver(opts.Attrs),
			RelativePrefix:     relPrefix,
			Source:             overlay,
			Content:            contentOpts,
			WorktreeOldSide:    worktreeOld,
			WorktreeNewSide:    worktreeNew,
		}
		wsRes, wsErr := CheckWhitespace(ctx, out.Diffs, wsOpts)
		if wsErr != nil {
			return out, wsErr
		}
		out.Whitespace = &wsRes
	}

	if opts.IncludePatch {
		renderOpts := opts.PatchRender
		if !renderOpts.Format.Valid() {
			renderOpts.Format = format
		}
		if renderOpts.RelativePrefix == "" {
			renderOpts.RelativePrefix = relPrefix
		}
		if opts.Swap {
			renderOpts.SrcPrefix, renderOpts.DstPrefix = renderOpts.DstPrefix, renderOpts.SrcPrefix
		}
		contentOpts.AllowProgramExec = opts.AllowProgramExec
		buildOpts := patch.BuildOptions{
			Source:              overlay,
			Content:             contentOpts,
			Render:              renderOpts,
			SubmoduleMode:       patch.SubmoduleShort,
			OldDirtySubmodules:  maps.Clone(oldDirtySubs),
			NewDirtySubmodules:  maps.Clone(newDirtySubs),
			WorktreeOldSide:     worktreeOld,
			WorktreeNewSide:     worktreeNew,
			DetectionPolicyName: pipeRes.Report.Evidence.PolicyName,
			TempCleaner:         opts.TempCleaner,
		}
		built, bErr := patch.Build(ctx, out.Diffs, buildOpts)
		if bErr != nil {
			return out, bErr
		}
		rawPatch, fErr := patch.Format(ctx, built, renderOpts)
		if fErr != nil {
			return out, fErr
		}
		out.Patch = &built
		out.PatchBytes = rawPatch
	}

	return out, nil
}
