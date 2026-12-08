package grep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

// TreeOperand pairs an [object.Tree] root with its caller-supplied spelling or
// revision label (such as `"HEAD"` or `"v1.0^{tree}"`) for [SourceTree]
// searches.
type TreeOperand struct {
	Tree object.Tree
	Name string
}

// Source specifies the input container to search.
type Source struct {
	Kind         SourceKind
	Trees        []TreeOperand
	Index        index.Reader
	Workspace    worktree.Workspace
	ObjectReader object.Reader
	Ignore       worktree.Ignore
}

// SubmoduleStatus classifies the availability of a gitlink encountered during
// recursive submodule grep.
type SubmoduleStatus uint8

const (
	// SubmoduleAvailable indicates the submodule is declared, active, and open
	// for recursive searching via [SubmoduleTarget.Source].
	SubmoduleAvailable SubmoduleStatus = iota + 1
	// SubmoduleInactive indicates the submodule is undeclared or inactive and is
	// recorded as skipped.
	SubmoduleInactive
	// SubmoduleUnavailable indicates the submodule is active in declarations or
	// configuration, is not populated locally, and is recorded as skipped.
	SubmoduleUnavailable
)

// String returns the canonical name of s.
func (s SubmoduleStatus) String() string {
	switch s {
	case SubmoduleAvailable:
		return "available"
	case SubmoduleInactive:
		return "inactive"
	case SubmoduleUnavailable:
		return "unavailable"
	default:
		return fmt.Sprintf("submodule-status(%d)", uint8(s))
	}
}

// SubmoduleRequest describes a gitlink entry encountered while searching with
// `RecurseSubmodules: true`.
type SubmoduleRequest struct {
	SourceKind  SourceKind
	OperandName string
	ParentTree  object.Tree
	Path        string
	LocalPath   string
	CommitID    object.ID
}

// IgnoreMode controls standard ignore-rule evaluation when enumerating
// untracked or repository-free workspace files.
type IgnoreMode uint8

const (
	// IgnoreDefault applies the source mode's default ignore policy: standard
	// ignore filtering for SourceWorktree with Untracked: true, and no ignore
	// filtering for SourceNoIndex.
	IgnoreDefault IgnoreMode = iota
	// IgnoreStandard explicitly enables standard ignore filtering on
	// SourceWorktree (Untracked: true) or SourceNoIndex.
	IgnoreStandard
	// IgnoreNone explicitly disables standard ignore filtering on
	// SourceWorktree (Untracked: true) or SourceNoIndex.
	IgnoreNone
)

// Valid reports whether m is a defined [IgnoreMode].
func (m IgnoreMode) Valid() bool {
	return m <= IgnoreNone
}

// String returns the canonical name of m.
func (m IgnoreMode) String() string {
	switch m {
	case IgnoreDefault:
		return "default"
	case IgnoreStandard:
		return "standard"
	case IgnoreNone:
		return "none"
	default:
		return fmt.Sprintf("ignore-mode(%d)", uint8(m))
	}
}

// SubmoduleTarget holds the resolved child source and rule seams for an
// active/available submodule, or its skipped status when inactive/unavailable.
type SubmoduleTarget struct {
	Status          SubmoduleStatus
	Reason          string
	Source          Source
	Attrs           attr.Reader
	ProfileResolver content.ProfileResolver
	Submodules      SubmoduleResolver
}

// SubmoduleResolver resolves a gitlink encountered during recursive grep into
// an available child [Source] or a skipped status without implicitly fetching
// or populating the child.
type SubmoduleResolver interface {
	ResolveSubmodule(ctx context.Context, req SubmoduleRequest) (SubmoduleTarget, error)
}

// SubmoduleResolverFunc adapts an ordinary function to [SubmoduleResolver].
type SubmoduleResolverFunc func(ctx context.Context, req SubmoduleRequest) (SubmoduleTarget, error)

// ResolveSubmodule invokes f(ctx, req), or reports [SubmoduleUnavailable] when
// f is nil.
func (f SubmoduleResolverFunc) ResolveSubmodule(ctx context.Context, req SubmoduleRequest) (SubmoduleTarget, error) {
	if ctx == nil {
		panic("grep: nil context.Context in SubmoduleResolverFunc.ResolveSubmodule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SubmoduleTarget{}, err
	}
	if f == nil {
		return SubmoduleTarget{
			Status: SubmoduleUnavailable,
			Reason: "nil SubmoduleResolverFunc",
		}, nil
	}
	return f(ctx, req)
}

// SkippedSubmodule records an inactive or unpopulated submodule skipped during
// recursive grep.
type SkippedSubmodule struct {
	OperandName string
	Path        string
	CommitID    object.ID
	Status      SubmoduleStatus
	Reason      string
}

// SourceOptions configures standalone source subject enumeration in
// [EnumerateSubjects].
type SourceOptions struct {
	Source            Source
	Untracked         bool
	Ignore            IgnoreMode
	RecurseSubmodules bool
	SubtreePrefix     string
	Selector          diff.Selector
	Pathspec          opt.Val[pathspec.Pathspec]
	MaxDepth          int
	Attrs             attr.Reader
	ProfileResolver   content.ProfileResolver
	Submodules        SubmoduleResolver
}

// DefaultSourceOptions returns [SourceOptions] with unlimited depth (`MaxDepth: -1`).
func DefaultSourceOptions() SourceOptions {
	return SourceOptions{
		MaxDepth: -1,
	}
}

// Subject represents one selected file enumerated from a [Source], exposing its
// ordered path, source provenance, per-container rule seams, and raw byte
// loader independently of line matching and rendering.
type Subject struct {
	Source          SourceIdentity
	Path            string
	SubtreePath     string
	LocalPath       string
	Mode            object.Mode
	Attrs           attr.Reader
	ProfileResolver content.ProfileResolver
	loadRaw         func(ctx context.Context, maxBytes int64) ([]byte, error)
}

// ReadRaw loads the exact raw bytes of s without checkout/check-in clean,
// smudge, CRLF, ident, or encoding filters, enforcing maxFileBytes when >= 0
// with [*SizeExceededError].
func (s Subject) ReadRaw(ctx context.Context, maxFileBytes int64) ([]byte, error) {
	if ctx == nil {
		panic("grep: nil context.Context in Subject.ReadRaw is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.loadRaw == nil {
		return nil, &ReadError{
			Source: s.Source,
			Path:   s.Path,
			Cause:  errors.New("uninitialized Subject loader"),
		}
	}
	return s.loadRaw(ctx, maxFileBytes)
}

func indexNeedsObjectReader(idx *index.Index) (string, bool) {
	if idx == nil {
		return "", false
	}
	if idx.HasSparseDirs() {
		return "sparse-directory worktree index requires a non-nil object.Reader", true
	}
	entries := idx.Entries()
	for i := 0; i < len(entries); {
		e := entries[i]
		j := i + 1
		for j < len(entries) && entries[j].Path == e.Path {
			j++
		}
		skip := false
		for _, ge := range entries[i:j] {
			if ge.Flags.SkipWorktree {
				skip = true
			}
		}
		i = j
		if !skip && e.Stage == index.StageMerged && isSearchableFileMode(e.Mode) && e.Flags.AssumeValid && !e.Flags.IntentToAdd {
			return "assume-unchanged worktree entries require a non-nil object.Reader", true
		}
	}
	return "", false
}

type validatedSourceScope struct {
	normPrefix string
	sel        diff.Selector
	selWild    bool
	selAnchors []string
	ps         pathspec.Pathspec
	hasPS      bool
}

func validateSourceOptions(opts SourceOptions) (validatedSourceScope, error) {
	if !opts.Source.Kind.Valid() {
		return validatedSourceScope{}, &InvalidOptionsError{
			Option: "Source.Kind",
			Reason: fmt.Sprintf("invalid grep source kind %v", opts.Source.Kind),
		}
	}
	if opts.MaxDepth < -1 {
		return validatedSourceScope{}, &InvalidOptionsError{
			Option: "MaxDepth",
			Reason: fmt.Sprintf("MaxDepth %d must be >= -1", opts.MaxDepth),
		}
	}
	if !opts.Ignore.Valid() {
		return validatedSourceScope{}, &InvalidOptionsError{
			Option: "Ignore",
			Reason: fmt.Sprintf("invalid IgnoreMode %d", opts.Ignore),
		}
	}
	sel := opts.Selector
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		sel = nil
	}
	if sel != nil && opts.Pathspec.IsSet() {
		return validatedSourceScope{}, &InvalidOptionsError{
			Option: "Selector",
			Reason: "Selector and Pathspec are mutually exclusive",
		}
	}

	switch opts.Source.Kind {
	case SourceTree:
		if opts.Source.Index != nil || opts.Source.Workspace != nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source",
				Reason: "tree search cannot combine Index or Workspace",
			}
		}
		if opts.Untracked || opts.Ignore != IgnoreDefault {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Untracked",
				Reason: "untracked and ignore-mode options apply only to workspace sources",
			}
		}
		for i, op := range opts.Source.Trees {
			if op.Tree == nil {
				return validatedSourceScope{}, &InvalidOptionsError{
					Option: "Source.Trees",
					Reason: fmt.Sprintf("nil Tree at operand index %d", i),
				}
			}
		}

	case SourceIndex:
		if len(opts.Source.Trees) > 0 || opts.Source.Workspace != nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source",
				Reason: "cached index search cannot combine Tree operands or Workspace",
			}
		}
		if opts.Source.Index == nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.Index",
				Reason: "cached index search requires a non-nil index.Reader",
			}
		}
		if opts.Source.ObjectReader == nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.ObjectReader",
				Reason: "cached index search requires a non-nil object.Reader",
			}
		}
		if opts.Untracked || opts.Ignore != IgnoreDefault {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Untracked",
				Reason: "cached index search cannot combine untracked or ignore-mode options",
			}
		}

	case SourceWorktree:
		if len(opts.Source.Trees) > 0 {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.Trees",
				Reason: "worktree search cannot combine Tree operands",
			}
		}
		if opts.Source.Workspace == nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.Workspace",
				Reason: "worktree search requires a non-nil worktree.Workspace",
			}
		}
		if opts.Source.Index == nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.Index",
				Reason: "tracked/untracked worktree search requires a non-nil index.Reader (use SourceNoIndex for repository-free search)",
			}
		}
		if opts.Untracked && opts.RecurseSubmodules {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "RecurseSubmodules",
				Reason: "untracked file search cannot be combined with RecurseSubmodules",
			}
		}
		if !opts.Untracked && opts.Ignore != IgnoreDefault {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Ignore",
				Reason: "ignore-mode options cannot be used for tracked-only worktree search",
			}
		}

	case SourceNoIndex:
		if len(opts.Source.Trees) > 0 || opts.Source.Index != nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source",
				Reason: "no-index search cannot combine Tree operands or Index",
			}
		}
		if opts.Source.Workspace == nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Source.Workspace",
				Reason: "no-index search requires a non-nil worktree.Workspace",
			}
		}
		if opts.Untracked {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Untracked",
				Reason: "no-index search cannot combine Untracked",
			}
		}
	}

	normWithSlash, err := pathspec.NormalizePrefix(opts.SubtreePrefix)
	if err != nil {
		return validatedSourceScope{}, &InvalidOptionsError{
			Option: "SubtreePrefix",
			Reason: fmt.Sprintf("invalid SubtreePrefix %q: %v", opts.SubtreePrefix, err),
			Cause:  err,
		}
	}
	normPrefix := strings.TrimSuffix(normWithSlash, "/")

	if sel != nil {
		var selWild bool
		var selAnchors []string
		if opts.MaxDepth >= 0 {
			if dp, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](sel); ok {
				hasWild, posMatches := dp.MaxDepthAnchors()
				if hasWild {
					selWild = true
				} else if len(posMatches) > 0 {
					selAnchors = make([]string, 0, len(posMatches))
					for _, m := range posMatches {
						selAnchors = append(selAnchors, strings.TrimSuffix(m, "/"))
					}
					slices.Sort(selAnchors)
				} else if normPrefix != "" {
					selAnchors = []string{normPrefix}
				}
			} else if normPrefix != "" {
				selAnchors = []string{normPrefix}
			}
		}
		return validatedSourceScope{
			normPrefix: normPrefix,
			sel:        sel,
			selWild:    selWild,
			selAnchors: selAnchors,
		}, nil
	}

	var effPS pathspec.Pathspec
	hasPS := false
	switch {
	case opts.Pathspec.IsSet():
		effPS, _ = opts.Pathspec.Get()
		hasPS = true
		if normPrefix != "" {
			psPrefix := strings.TrimSuffix(effPS.Prefix(), "/")
			if psPrefix != "" && psPrefix != normPrefix {
				return validatedSourceScope{}, &InvalidOptionsError{
					Option: "Pathspec",
					Reason: fmt.Sprintf("Pathspec prefix %q conflicts with SubtreePrefix %q", effPS.Prefix(), opts.SubtreePrefix),
				}
			}
			items := effPS.Items()
			hasPositive := false
			for _, it := range items {
				if !it.Exclude {
					hasPositive = true
					break
				}
			}
			if !hasPositive && (effPS.Prefix() == "" || effPS.EmptyScope() != pathspec.ScopePrefix) {
				spec := effPS.ToSpec()
				if spec.Prefix == "" {
					spec.Prefix = normPrefix
					for i := range spec.Items {
						if !items[i].FromTop {
							spec.Items[i].FromTop = true
						}
					}
				}
				spec.EmptyScope = pathspec.ScopePrefix
				rebuilt, pErr := pathspec.New(spec)
				if pErr != nil {
					return validatedSourceScope{}, &InvalidOptionsError{
						Option: "Pathspec",
						Reason: pErr.Error(),
						Cause:  pErr,
					}
				}
				effPS = rebuilt
			}
		}
	case normPrefix != "":
		ps, err := pathspec.New(pathspec.Spec{
			Prefix:     normPrefix,
			EmptyScope: pathspec.ScopePrefix,
		})
		if err != nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "SubtreePrefix",
				Reason: err.Error(),
				Cause:  err,
			}
		}
		effPS = ps
		hasPS = true
	case opts.MaxDepth >= 0:
		ps, err := pathspec.New(pathspec.Spec{})
		if err != nil {
			return validatedSourceScope{}, &InvalidOptionsError{
				Option: "Pathspec",
				Reason: err.Error(),
				Cause:  err,
			}
		}
		effPS = ps
		hasPS = true
	}

	return validatedSourceScope{
		normPrefix: normPrefix,
		ps:         effPS,
		hasPS:      hasPS,
	}, nil
}

// EnumerateSubjects enumerates all selected [Subject] items and any skipped
// submodules in deterministic source order without evaluating grep patterns.
func EnumerateSubjects(ctx context.Context, opts SourceOptions) ([]Subject, []SkippedSubmodule, error) {
	if ctx == nil {
		panic("grep: nil context.Context in EnumerateSubjects is misuse")
	}
	vScope, err := validateSourceOptions(opts)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, &CanceledError{Cause: err}
	}

	var subjects []Subject
	var skipped []SkippedSubmodule
	w := &subjectWalker{
		opts:          opts,
		normPrefix:    vScope.normPrefix,
		sel:           vScope.sel,
		selWild:       vScope.selWild,
		selAnchors:    vScope.selAnchors,
		ps:            vScope.ps,
		hasPS:         vScope.hasPS,
		emitSubject:   func(s Subject) error { subjects = append(subjects, s); return nil },
		emitSubmodule: func(sk SkippedSubmodule) { skipped = append(skipped, sk) },
	}
	if err := w.run(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, &CanceledError{Cause: err}
		}
		return nil, nil, err
	}
	return subjects, skipped, nil
}

type subjectWalker struct {
	opts          SourceOptions
	normPrefix    string
	sel           diff.Selector
	selWild       bool
	selAnchors    []string
	ps            pathspec.Pathspec
	hasPS         bool
	emitSubject   func(Subject) error
	emitSubmodule func(SkippedSubmodule)
}

func (w *subjectWalker) run(ctx context.Context) error {
	// Repository-free file-tree search disables submodule recursion.
	recurseSubs := w.opts.RecurseSubmodules && w.opts.Source.Kind != SourceNoIndex

	attrs := w.opts.Attrs
	if fn, ok := attrs.(attr.ReaderFunc); ok && fn == nil {
		attrs = nil
	}
	profiles := w.opts.ProfileResolver
	if fn, ok := profiles.(content.ProfileResolverFunc); ok && fn == nil {
		profiles = nil
	}
	subs := w.opts.Submodules
	if fn, ok := subs.(SubmoduleResolverFunc); ok && fn == nil {
		subs = nil
	}

	scope := walkScope{
		source:          w.opts.Source,
		recurseSubs:     recurseSubs,
		attrs:           attrs,
		profileResolver: profiles,
		submodules:      subs,
	}

	switch w.opts.Source.Kind {
	case SourceTree:
		for _, op := range w.opts.Source.Trees {
			if err := ctx.Err(); err != nil {
				return err
			}
			opScope := scope
			opScope.operandName = op.Name
			opScope.rootTreeID = op.Tree.ID()
			opScope.parentTree = op.Tree
			if err := w.walkTree(ctx, opScope, op.Tree, ""); err != nil {
				return err
			}
		}
		return nil

	case SourceIndex:
		return w.walkCachedIndex(ctx, scope)

	case SourceWorktree:
		if w.opts.Untracked {
			return w.walkWorktreeCombined(ctx, scope)
		}
		return w.walkTrackedWorktree(ctx, scope)

	case SourceNoIndex:
		return w.walkNoIndex(ctx, scope)

	default:
		return nil
	}
}

type walkScope struct {
	source          Source
	operandName     string
	rootTreeID      object.ID
	parentTree      object.Tree
	submodulePrefix string // "" or "sub/" or "sub/nested/"
	recurseSubs     bool
	attrs           attr.Reader
	profileResolver content.ProfileResolver
	submodules      SubmoduleResolver
}

func (sc walkScope) fullPath(localPath string) string {
	if sc.submodulePrefix == "" {
		return localPath
	}
	if localPath == "" {
		return strings.TrimSuffix(sc.submodulePrefix, "/")
	}
	return sc.submodulePrefix + localPath
}

func (sc walkScope) scopedAttrReader() attr.Reader {
	if sc.attrs == nil || sc.submodulePrefix == "" {
		return sc.attrs
	}
	prefix := sc.submodulePrefix
	inner := sc.attrs
	return attr.ReaderFunc(func(ctx context.Context, fullPath string, names []string) ([]attr.State, error) {
		rel := strings.TrimPrefix(fullPath, prefix)
		return inner.CheckAttrs(ctx, rel, names)
	})
}

func computeSubtreeRelativePath(fullPath, normPrefix string) string {
	if normPrefix == "" {
		return fullPath
	}
	prefixSlash := normPrefix + "/"
	if strings.HasPrefix(fullPath, prefixSlash) {
		return fullPath[len(prefixSlash):]
	}
	if fullPath == normPrefix {
		return ""
	}
	pParts := strings.Split(normPrefix, "/")
	fParts := strings.Split(fullPath, "/")
	common := 0
	for common < len(pParts) && common < len(fParts) && pParts[common] == fParts[common] {
		common++
	}
	var b strings.Builder
	for i := common; i < len(pParts); i++ {
		if b.Len() > 0 {
			b.WriteByte('/')
		}
		b.WriteString("..")
	}
	for i := common; i < len(fParts); i++ {
		if b.Len() > 0 {
			b.WriteByte('/')
		}
		b.WriteString(fParts[i])
	}
	return b.String()
}

func isSearchableFileMode(mode object.Mode) bool {
	return mode == object.ModeRegular || mode == object.ModeExecutable
}

func readObjectBounded(ctx context.Context, src SourceIdentity, path string, obj object.Object, maxBytes int64) ([]byte, error) {
	sz, err := obj.Size(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &ReadError{Source: src, Path: path, Cause: err}
	}
	if maxBytes >= 0 && (sz > uint64(maxBytes)) {
		observed := int64(sz)
		if sz > uint64(^uint64(0)>>1) {
			observed = maxBytes + 1
		}
		return nil, &SizeExceededError{
			Source:   src,
			Path:     path,
			Bound:    maxBytes,
			Observed: observed,
		}
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &ReadError{Source: src, Path: path, Cause: err}
	}
	defer func() { _ = rc.Close() }()
	return readStreamBounded(ctx, src, path, rc, maxBytes)
}

func readReaderObjectBounded(ctx context.Context, r object.Reader, src SourceIdentity, path string, id object.ID, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, &InvalidOptionsError{
			Option: "Source.ObjectReader",
			Reason: fmt.Sprintf("missing object.Reader for unbound blob %s at %q", id, path),
		}
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &ReadError{Source: src, Path: path, Cause: err}
	}
	if obj.Kind() != object.KindBlob {
		return nil, &ReadError{
			Source: src,
			Path:   path,
			Cause:  &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: obj.Kind()},
		}
	}
	return readObjectBounded(ctx, src, path, obj, maxBytes)
}

func readWorkspaceFileBounded(ctx context.Context, ws worktree.Workspace, src SourceIdentity, fullPath, localPath string, maxBytes int64) ([]byte, error) {
	rc, err := ws.Open(ctx, localPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &ReadError{Source: src, Path: fullPath, Cause: err}
	}
	defer func() { _ = rc.Close() }()
	return readStreamBounded(ctx, src, fullPath, rc, maxBytes)
}

func readStreamBounded(ctx context.Context, src SourceIdentity, path string, r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		data, err := io.ReadAll(r)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, err
			}
			return nil, &ReadError{Source: src, Path: path, Cause: err}
		}
		return data, nil
	}
	lr := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		return nil, &ReadError{Source: src, Path: path, Cause: err}
	}
	if int64(len(data)) > maxBytes {
		return nil, &SizeExceededError{
			Source:   src,
			Path:     path,
			Bound:    maxBytes,
			Observed: int64(len(data)),
		}
	}
	return data, nil
}

func withinSelectorDepth(s string, depth, maxDepth int) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			depth++
			if depth > maxDepth {
				return false
			}
		}
	}
	return depth <= maxDepth
}

func (w *subjectWalker) fileWithinSelectorMaxDepth(fullPath string) bool {
	if w.opts.MaxDepth < 0 || w.selWild {
		return true
	}
	maxDepth := w.opts.MaxDepth
	if len(w.selAnchors) == 0 {
		return withinSelectorDepth(fullPath, 0, maxDepth)
	}
	for _, anchor := range w.selAnchors {
		if anchor == "" {
			if withinSelectorDepth(fullPath, 0, maxDepth) {
				return true
			}
			continue
		}
		if fullPath == anchor {
			return true
		}
		if strings.HasPrefix(fullPath, anchor+"/") {
			if withinSelectorDepth(fullPath[len(anchor)+1:], 0, maxDepth) {
				return true
			}
		}
	}
	return false
}

func (w *subjectWalker) dirWithinSelectorMaxDepth(fullDirPath string) bool {
	if w.opts.MaxDepth < 0 || w.selWild {
		return true
	}
	maxDepth := w.opts.MaxDepth
	if len(w.selAnchors) == 0 {
		return withinSelectorDepth(fullDirPath, 1, maxDepth)
	}
	for _, anchor := range w.selAnchors {
		if anchor == "" {
			if withinSelectorDepth(fullDirPath, 1, maxDepth) {
				return true
			}
			continue
		}
		if fullDirPath == anchor || strings.HasPrefix(anchor, fullDirPath+"/") {
			return true
		}
		if strings.HasPrefix(fullDirPath, anchor+"/") {
			if withinSelectorDepth(fullDirPath[len(anchor)+1:], 1, maxDepth) {
				return true
			}
		}
	}
	return false
}

func (w *subjectWalker) matchFilePath(ctx context.Context, sc walkScope, fullPath string) (bool, error) {
	if w.sel != nil {
		if !w.fileWithinSelectorMaxDepth(fullPath) {
			return false, nil
		}
		res, err := diff.ApplySelector(ctx, w.sel, diff.SelectInput{
			Path:  fullPath,
			Kind:  diff.SubjectRegular,
			Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			return false, err
		}
		return res.Select, nil
	}
	if !w.hasPS {
		return true, nil
	}
	how, err := w.ps.MatchMaxDepth(ctx, fullPath, diff.SubjectRegular, w.opts.MaxDepth, sc.scopedAttrReader())
	if err != nil {
		return false, err
	}
	return how.Matched(), nil
}

func (w *subjectWalker) canDescendDir(ctx context.Context, fullDirPath string) (bool, error) {
	if w.sel != nil {
		if !w.dirWithinSelectorMaxDepth(fullDirPath) {
			return false, nil
		}
		res, err := diff.ApplySelector(ctx, w.sel, diff.SelectInput{
			Path:  fullDirPath,
			Kind:  diff.SubjectDirectory,
			Shape: diff.ShapeFilesOnly,
		})
		if err != nil {
			return false, err
		}
		return diff.ShouldDescend(res, diff.SubjectDirectory, diff.ShapeFilesOnly), nil
	}
	if !w.hasPS {
		return true, nil
	}
	return w.ps.CanSubtreeMatchMaxDepth(fullDirPath, w.opts.MaxDepth)
}

func (w *subjectWalker) handleSubmodule(
	ctx context.Context,
	parentScope walkScope,
	localGitlinkPath string,
	commitID object.ID,
) error {
	fullGitlinkPath := parentScope.fullPath(localGitlinkPath)
	ok, err := w.canDescendDir(ctx, fullGitlinkPath)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if parentScope.submodules == nil {
		w.emitSubmodule(SkippedSubmodule{
			OperandName: parentScope.operandName,
			Path:        fullGitlinkPath,
			CommitID:    commitID,
			Status:      SubmoduleUnavailable,
			Reason:      "no SubmoduleResolver configured",
		})
		return nil
	}
	target, err := parentScope.submodules.ResolveSubmodule(ctx, SubmoduleRequest{
		SourceKind:  parentScope.source.Kind,
		OperandName: parentScope.operandName,
		ParentTree:  parentScope.parentTree,
		Path:        fullGitlinkPath,
		LocalPath:   localGitlinkPath,
		CommitID:    commitID,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, ErrInvalidOptions) {
			return err
		}
		return &ReadError{
			Source: SourceIdentity{
				Kind:          parentScope.source.Kind,
				OperandName:   parentScope.operandName,
				TreeID:        parentScope.rootTreeID,
				ObjectID:      commitID,
				SubmodulePath: fullGitlinkPath,
			},
			Path:  fullGitlinkPath,
			Cause: err,
		}
	}
	if target.Status != SubmoduleAvailable {
		st := target.Status
		if st == 0 {
			st = SubmoduleUnavailable
		}
		w.emitSubmodule(SkippedSubmodule{
			OperandName: parentScope.operandName,
			Path:        fullGitlinkPath,
			CommitID:    commitID,
			Status:      st,
			Reason:      target.Reason,
		})
		return nil
	}

	childAttrs := target.Attrs
	if fn, ok := childAttrs.(attr.ReaderFunc); ok && fn == nil {
		childAttrs = nil
	}
	childProfiles := target.ProfileResolver
	if fn, ok := childProfiles.(content.ProfileResolverFunc); ok && fn == nil {
		childProfiles = nil
	}
	childSubs := target.Submodules
	if fn, ok := childSubs.(SubmoduleResolverFunc); ok && fn == nil {
		childSubs = nil
	}
	if childSubs == nil {
		childSubs = parentScope.submodules
	}

	childScope := walkScope{
		source:          target.Source,
		operandName:     parentScope.operandName,
		rootTreeID:      parentScope.rootTreeID,
		submodulePrefix: fullGitlinkPath + "/",
		recurseSubs:     true,
		attrs:           childAttrs,
		profileResolver: childProfiles,
		submodules:      childSubs,
	}

	switch parentScope.source.Kind {
	case SourceTree:
		if target.Source.Kind != SourceTree || len(target.Source.Trees) != 1 || target.Source.Trees[0].Tree == nil {
			return &InvalidOptionsError{
				Option: "Submodules",
				Reason: fmt.Sprintf("available tree submodule %q must supply SourceTree with one non-nil TreeOperand", fullGitlinkPath),
			}
		}
		childScope.parentTree = target.Source.Trees[0].Tree
		return w.walkTree(ctx, childScope, target.Source.Trees[0].Tree, "")

	case SourceIndex:
		if target.Source.Kind != SourceIndex || target.Source.Index == nil || target.Source.ObjectReader == nil {
			return &InvalidOptionsError{
				Option: "Submodules",
				Reason: fmt.Sprintf("available index submodule %q must supply SourceIndex with Index and ObjectReader", fullGitlinkPath),
			}
		}
		return w.walkCachedIndex(ctx, childScope)

	case SourceWorktree:
		if target.Source.Kind != SourceWorktree || target.Source.Workspace == nil || target.Source.Index == nil {
			return &InvalidOptionsError{
				Option: "Submodules",
				Reason: fmt.Sprintf("available worktree submodule %q must supply SourceWorktree with Workspace and Index", fullGitlinkPath),
			}
		}
		return w.walkTrackedWorktree(ctx, childScope)

	default:
		return nil
	}
}

func (w *subjectWalker) walkTree(ctx context.Context, sc walkScope, tr object.Tree, localBase string) error {
	entries, err := tr.Entries(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return &ReadError{
			Source: SourceIdentity{
				Kind:          SourceTree,
				OperandName:   sc.operandName,
				TreeID:        sc.rootTreeID,
				SubmodulePath: strings.TrimSuffix(sc.submodulePrefix, "/"),
			},
			Path:  strings.TrimSuffix(sc.fullPath(localBase), "/"),
			Cause: err,
		}
	}

	fullBase := sc.submodulePrefix + localBase
	scopedAttrs := sc.scopedAttrReader()

	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := ent.Name()
		mode := ent.Mode()
		localPath := localBase + name
		fullPath := fullBase + name

		switch {
		case isSearchableFileMode(mode):
			if w.sel != nil {
				if !w.fileWithinSelectorMaxDepth(fullPath) {
					continue
				}
				sel, sErr := diff.ApplySelector(ctx, w.sel, diff.SelectInput{
					Path:  fullPath,
					Kind:  diff.SubjectRegular,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return sErr
				}
				if sel.StopSiblingScan {
					return nil
				}
				if !sel.Select {
					continue
				}
			} else if w.hasPS {
				sel, sErr := w.ps.SelectTreeEntryMaxDepth(ctx, fullBase, name, diff.SubjectRegular, diff.ShapeFilesOnly, w.opts.MaxDepth, scopedAttrs)
				if sErr != nil {
					return sErr
				}
				if sel.StopSiblingScan {
					return nil
				}
				if !sel.Select {
					continue
				}
				matched, mErr := w.matchFilePath(ctx, sc, fullPath)
				if mErr != nil {
					return mErr
				}
				if !matched {
					continue
				}
			}
			srcID := SourceIdentity{
				Kind:          SourceTree,
				OperandName:   sc.operandName,
				TreeID:        sc.rootTreeID,
				ObjectID:      ent.TargetID(),
				SubmodulePath: strings.TrimSuffix(sc.submodulePrefix, "/"),
			}
			boundEntry := ent
			reader := sc.source.ObjectReader
			if obj, ok := boundEntry.Object(); (!ok || obj == nil) && reader == nil {
				return &InvalidOptionsError{
					Option: "Source.ObjectReader",
					Reason: fmt.Sprintf("unbound tree entry %q (%s) requires a non-nil object.Reader", fullPath, boundEntry.TargetID()),
				}
			}
			subj := Subject{
				Source:          srcID,
				Path:            fullPath,
				SubtreePath:     computeSubtreeRelativePath(fullPath, w.normPrefix),
				LocalPath:       localPath,
				Mode:            mode,
				Attrs:           sc.attrs,
				ProfileResolver: sc.profileResolver,
				loadRaw: func(ctx context.Context, maxBytes int64) ([]byte, error) {
					if obj, ok := boundEntry.Object(); ok && obj != nil {
						if obj.Kind() != object.KindBlob {
							return nil, &ReadError{
								Source: srcID,
								Path:   fullPath,
								Cause:  &object.UnexpectedObjectTypeError{ID: boundEntry.TargetID(), Expected: object.KindBlob, Actual: obj.Kind()},
							}
						}
						return readObjectBounded(ctx, srcID, fullPath, obj, maxBytes)
					}
					return readReaderObjectBounded(ctx, reader, srcID, fullPath, boundEntry.TargetID(), maxBytes)
				},
			}
			if err := w.emitSubject(subj); err != nil {
				return err
			}

		case mode == object.ModeDir:
			if w.sel != nil {
				if !w.dirWithinSelectorMaxDepth(fullPath) {
					continue
				}
				sel, sErr := diff.ApplySelector(ctx, w.sel, diff.SelectInput{
					Path:  fullPath,
					Kind:  diff.SubjectDirectory,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return sErr
				}
				if sel.StopSiblingScan {
					return nil
				}
				if !diff.ShouldDescend(sel, diff.SubjectDirectory, diff.ShapeFilesOnly) {
					continue
				}
			} else if w.hasPS {
				sel, sErr := w.ps.SelectTreeEntryMaxDepth(ctx, fullBase, name, diff.SubjectDirectory, diff.ShapeFilesOnly, w.opts.MaxDepth, scopedAttrs)
				if sErr != nil {
					return sErr
				}
				if sel.StopSiblingScan {
					return nil
				}
				if sel.Descendants != diff.DescendantsInclude {
					continue
				}
			}
			childTree, tErr := resolveChildTree(ctx, ent, sc.source.ObjectReader)
			if tErr != nil {
				if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) || errors.Is(tErr, ErrInvalidOptions) {
					return tErr
				}
				return &ReadError{
					Source: SourceIdentity{
						Kind:          SourceTree,
						OperandName:   sc.operandName,
						TreeID:        sc.rootTreeID,
						ObjectID:      ent.TargetID(),
						SubmodulePath: strings.TrimSuffix(sc.submodulePrefix, "/"),
					},
					Path:  fullPath,
					Cause: tErr,
				}
			}
			if err := w.walkTree(ctx, sc, childTree, localPath+"/"); err != nil {
				return err
			}

		case mode == object.ModeGitlink && sc.recurseSubs:
			if err := w.handleSubmodule(ctx, sc, localPath, ent.TargetID()); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveChildTree(ctx context.Context, ent object.Entry, r object.Reader) (object.Tree, error) {
	if obj, ok := ent.Object(); ok && obj != nil {
		if tr, ok := obj.(object.Tree); ok {
			return tr, nil
		}
		return nil, &object.UnexpectedObjectTypeError{ID: ent.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
	}
	if r == nil {
		return nil, &InvalidOptionsError{
			Option: "Source.ObjectReader",
			Reason: fmt.Sprintf("unbound subtree entry %q (%s) requires a non-nil object.Reader", ent.Name(), ent.TargetID()),
		}
	}
	obj, err := r.Object(ctx, ent.TargetID())
	if err != nil {
		return nil, err
	}
	tr, ok := obj.(object.Tree)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{ID: ent.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
	}
	return tr, nil
}

func expandedIndexEntries(ctx context.Context, sc walkScope) ([]index.Entry, []index.Entry, error) {
	snap, err := sc.source.Index.ReadIndex(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return nil, nil, &ReadError{
			Source: SourceIdentity{
				Kind:          sc.source.Kind,
				SubmodulePath: strings.TrimSuffix(sc.submodulePrefix, "/"),
			},
			Cause: err,
		}
	}
	if !snap.Present || snap.Index == nil {
		return nil, nil, nil
	}
	idx := snap.Index
	if sc.source.Kind == SourceWorktree && sc.source.ObjectReader == nil {
		if reason, needed := indexNeedsObjectReader(idx); needed {
			if sc.submodulePrefix != "" {
				return nil, nil, &InvalidOptionsError{
					Option: "Submodules",
					Reason: fmt.Sprintf("available worktree submodule %q: %s", strings.TrimSuffix(sc.submodulePrefix, "/"), reason),
				}
			}
			return nil, nil, &InvalidOptionsError{
				Option: "Source.ObjectReader",
				Reason: reason,
			}
		}
	}
	rawEntries := idx.Entries()
	if !idx.HasSparseDirs() {
		return rawEntries, rawEntries, nil
	}
	if sc.source.ObjectReader == nil {
		return nil, nil, &InvalidOptionsError{
			Option: "Source.ObjectReader",
			Reason: "sparse-directory index requires a non-nil object.Reader",
		}
	}
	cloned := idx.Clone()
	if err := index.ExpandSparse(ctx, cloned, sc.source.ObjectReader); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return nil, nil, &ReadError{
			Source: SourceIdentity{
				Kind:          sc.source.Kind,
				SubmodulePath: strings.TrimSuffix(sc.submodulePrefix, "/"),
			},
			Cause: err,
		}
	}
	return cloned.Entries(), rawEntries, nil
}

func (w *subjectWalker) walkCachedIndex(ctx context.Context, sc walkScope) error {
	entries, _, err := expandedIndexEntries(ctx, sc)
	if err != nil {
		return err
	}
	subPath := strings.TrimSuffix(sc.submodulePrefix, "/")

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		// stage-0 only, without intent-to-add, including SkipWorktree.
		if e.Stage != index.StageMerged || e.Flags.IntentToAdd {
			continue
		}
		fullPath := sc.fullPath(e.Path)
		switch {
		case isSearchableFileMode(e.Mode):
			matched, mErr := w.matchFilePath(ctx, sc, fullPath)
			if mErr != nil {
				return mErr
			}
			if !matched {
				continue
			}
			srcID := SourceIdentity{
				Kind:          SourceIndex,
				ObjectID:      e.ID,
				SubmodulePath: subPath,
			}
			blobID := e.ID
			reader := sc.source.ObjectReader
			subj := Subject{
				Source:          srcID,
				Path:            fullPath,
				SubtreePath:     computeSubtreeRelativePath(fullPath, w.normPrefix),
				LocalPath:       e.Path,
				Mode:            e.Mode,
				Attrs:           sc.attrs,
				ProfileResolver: sc.profileResolver,
				loadRaw: func(ctx context.Context, maxBytes int64) ([]byte, error) {
					return readReaderObjectBounded(ctx, reader, srcID, fullPath, blobID, maxBytes)
				},
			}
			if err := w.emitSubject(subj); err != nil {
				return err
			}

		case e.Mode == object.ModeGitlink && sc.recurseSubs:
			if err := w.handleSubmodule(ctx, sc, e.Path, e.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *subjectWalker) collectTrackedSubjects(ctx context.Context, sc walkScope, entries []index.Entry, visit func(Subject) error, seenIndexPaths map[string]struct{}) error {
	subPath := strings.TrimSuffix(sc.submodulePrefix, "/")

	for i := 0; i < len(entries); {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := entries[i]
		j := i + 1
		for j < len(entries) && entries[j].Path == e.Path {
			j++
		}
		group := entries[i:j]
		i = j

		if e.Mode == object.ModeDir {
			continue
		}
		if seenIndexPaths != nil {
			seenIndexPaths[e.Path] = struct{}{}
		}

		// omit skip-worktree entries.
		skip := false
		hasRegStage := false
		var regMode object.Mode
		for _, ge := range group {
			if ge.Flags.SkipWorktree {
				skip = true
			}
			if isSearchableFileMode(ge.Mode) {
				hasRegStage = true
				regMode = ge.Mode
			}
		}
		if skip {
			continue
		}

		fullPath := sc.fullPath(e.Path)
		if e.Stage == index.StageMerged && e.Mode == object.ModeGitlink && sc.recurseSubs {
			if err := w.handleSubmodule(ctx, sc, e.Path, e.ID); err != nil {
				return err
			}
			continue
		}
		if !hasRegStage {
			continue
		}

		matched, mErr := w.matchFilePath(ctx, sc, fullPath)
		if mErr != nil {
			return mErr
		}
		if !matched {
			continue
		}

		// use stored stage-0 bytes for assume-unchanged entries.
		if e.Stage == index.StageMerged && e.Flags.AssumeValid && !e.Flags.IntentToAdd {
			srcID := SourceIdentity{
				Kind:          SourceWorktree,
				ObjectID:      e.ID,
				SubmodulePath: subPath,
			}
			blobID := e.ID
			reader := sc.source.ObjectReader
			subj := Subject{
				Source:          srcID,
				Path:            fullPath,
				SubtreePath:     computeSubtreeRelativePath(fullPath, w.normPrefix),
				LocalPath:       e.Path,
				Mode:            e.Mode,
				Attrs:           sc.attrs,
				ProfileResolver: sc.profileResolver,
				loadRaw: func(ctx context.Context, maxBytes int64) ([]byte, error) {
					return readReaderObjectBounded(ctx, reader, srcID, fullPath, blobID, maxBytes)
				},
			}
			if err := visit(subj); err != nil {
				return err
			}
			continue
		}

		// Otherwise inspect workspace entry; omit missing or non-regular files without
		// substituting an index version.
		st, lErr := sc.source.Workspace.Lstat(ctx, e.Path)
		if lErr != nil {
			if errors.Is(lErr, worktree.ErrNoEntry) {
				continue
			}
			if errors.Is(lErr, context.Canceled) || errors.Is(lErr, context.DeadlineExceeded) {
				return lErr
			}
			return &ReadError{
				Source: SourceIdentity{Kind: SourceWorktree, SubmodulePath: subPath},
				Path:   fullPath,
				Cause:  lErr,
			}
		}
		if st.Kind != worktree.KindRegular {
			continue
		}
		mode := regMode
		if st.Executable {
			mode = object.ModeExecutable
		} else {
			mode = object.ModeRegular
		}
		srcID := SourceIdentity{
			Kind:          SourceWorktree,
			SubmodulePath: subPath,
		}
		ws := sc.source.Workspace
		localPath := e.Path
		subj := Subject{
			Source:          srcID,
			Path:            fullPath,
			SubtreePath:     computeSubtreeRelativePath(fullPath, w.normPrefix),
			LocalPath:       localPath,
			Mode:            mode,
			Attrs:           sc.attrs,
			ProfileResolver: sc.profileResolver,
			loadRaw: func(ctx context.Context, maxBytes int64) ([]byte, error) {
				return readWorkspaceFileBounded(ctx, ws, srcID, fullPath, localPath, maxBytes)
			},
		}
		if err := visit(subj); err != nil {
			return err
		}
	}
	return nil
}

func (w *subjectWalker) walkTrackedWorktree(ctx context.Context, sc walkScope) error {
	entries, _, err := expandedIndexEntries(ctx, sc)
	if err != nil {
		return err
	}
	return w.collectTrackedSubjects(ctx, sc, entries, w.emitSubject, nil)
}

func (w *subjectWalker) walkWorktreeCombined(ctx context.Context, sc walkScope) error {
	entries, rawEntries, err := expandedIndexEntries(ctx, sc)
	if err != nil {
		return err
	}
	seenIndex := make(map[string]struct{}, len(entries))
	gitlinkPaths := make(map[string]struct{})
	seenDirAncestors := make(map[string]struct{})
	recordTrackedPath := func(raw string, mode object.Mode) {
		p := strings.TrimSuffix(raw, "/")
		seenIndex[p] = struct{}{}
		if mode == object.ModeGitlink {
			gitlinkPaths[p] = struct{}{}
		}
		for slash := strings.IndexByte(p, '/'); slash >= 0; {
			seenDirAncestors[p[:slash]] = struct{}{}
			next := strings.IndexByte(p[slash+1:], '/')
			if next < 0 {
				break
			}
			slash += 1 + next
		}
	}
	for _, e := range entries {
		recordTrackedPath(e.Path, e.Mode)
	}
	for _, e := range rawEntries {
		if e.Mode == object.ModeGitlink {
			gitlinkPaths[strings.TrimSuffix(e.Path, "/")] = struct{}{}
		}
	}

	var tracked []Subject
	if err := w.collectTrackedSubjects(ctx, sc, entries, func(s Subject) error {
		tracked = append(tracked, s)
		return nil
	}, seenIndex); err != nil {
		return err
	}

	useIgnore := w.opts.Ignore != IgnoreNone
	var untracked []Subject
	if err := w.scanWorkspaceDir(ctx, sc, "", false, useIgnore, false, seenIndex, gitlinkPaths, seenDirAncestors, func(s Subject) error {
		untracked = append(untracked, s)
		return nil
	}); err != nil {
		return err
	}

	combined := make([]Subject, 0, len(tracked)+len(untracked))
	combined = append(combined, tracked...)
	combined = append(combined, untracked...)
	slices.SortFunc(combined, func(a, b Subject) int {
		return cmp.Compare(a.Path, b.Path)
	})
	for i, s := range combined {
		if i > 0 && combined[i-1].Path == s.Path {
			continue
		}
		if err := w.emitSubject(s); err != nil {
			return err
		}
	}
	return nil
}

func (w *subjectWalker) walkNoIndex(ctx context.Context, sc walkScope) error {
	useIgnore := w.opts.Ignore == IgnoreStandard
	var all []Subject
	if err := w.scanWorkspaceDir(ctx, sc, "", false, useIgnore, true, nil, nil, nil, func(s Subject) error {
		all = append(all, s)
		return nil
	}); err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b Subject) int {
		return cmp.Compare(a.Path, b.Path)
	})
	for _, s := range all {
		if err := w.emitSubject(s); err != nil {
			return err
		}
	}
	return nil
}

func isDotGitComponent(name string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strings.EqualFold(name, ".git")
	}
	return name == ".git"
}

func (w *subjectWalker) scanWorkspaceDir(
	ctx context.Context,
	sc walkScope,
	dirRel string,
	ancestorIgnored bool,
	useIgnore bool,
	noIndex bool,
	seenIndex map[string]struct{},
	gitlinkPaths map[string]struct{},
	trackedAncestors map[string]struct{},
	visit func(Subject) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ws := sc.source.Workspace
	ig := sc.source.Ignore
	if fn, ok := ig.(worktree.IgnoreFunc); ok && fn == nil {
		ig = nil
	}
	props := ws.Properties()

	entries, err := ws.ReadDir(ctx, dirRel)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return &ReadError{
			Source: SourceIdentity{Kind: sc.source.Kind},
			Path:   dirRel,
			Cause:  err,
		}
	}
	slices.SortFunc(entries, func(a, b worktree.WorkspaceEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})

	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if isDotGitComponent(ent.Name, props.CaseInsensitive) {
			continue
		}
		relPath := ent.Name
		if dirRel != "" {
			relPath = dirRel + "/" + ent.Name
		}
		fullPath := sc.fullPath(relPath)

		switch ent.Kind {
		case worktree.KindRegular:
			if seenIndex != nil {
				if _, tracked := seenIndex[relPath]; tracked {
					continue
				}
			}
			if useIgnore {
				ignored := ancestorIgnored
				if !ignored && ig != nil {
					var iErr error
					ignored, iErr = ig.IsIgnored(ctx, relPath, false)
					if iErr != nil {
						if errors.Is(iErr, context.Canceled) || errors.Is(iErr, context.DeadlineExceeded) {
							return iErr
						}
						return &ReadError{
							Source: SourceIdentity{Kind: sc.source.Kind},
							Path:   fullPath,
							Cause:  iErr,
						}
					}
				}
				if ignored {
					continue
				}
			}
			matched, mErr := w.matchFilePath(ctx, sc, fullPath)
			if mErr != nil {
				return mErr
			}
			if !matched {
				continue
			}
			mode := object.ModeRegular
			if ent.Executable {
				mode = object.ModeExecutable
			}
			srcID := SourceIdentity{Kind: sc.source.Kind}
			localCopy := relPath
			subj := Subject{
				Source:          srcID,
				Path:            fullPath,
				SubtreePath:     computeSubtreeRelativePath(fullPath, w.normPrefix),
				LocalPath:       localCopy,
				Mode:            mode,
				Attrs:           sc.attrs,
				ProfileResolver: sc.profileResolver,
				loadRaw: func(ctx context.Context, maxBytes int64) ([]byte, error) {
					return readWorkspaceFileBounded(ctx, ws, srcID, fullPath, localCopy, maxBytes)
				},
			}
			if err := visit(subj); err != nil {
				return err
			}

		case worktree.KindDirectory:
			if !noIndex && gitlinkPaths != nil {
				if _, isGitlink := gitlinkPaths[relPath]; isGitlink {
					continue
				}
			}
			hasTrackedBeneath := false
			if trackedAncestors != nil {
				_, hasTrackedBeneath = trackedAncestors[relPath]
			}
			if !noIndex && !hasTrackedBeneath {
				// Skip untracked embedded repositories (.git entry inside child directory).
				if _, gitErr := ws.Lstat(ctx, relPath+"/.git"); gitErr == nil {
					continue
				} else if !errors.Is(gitErr, worktree.ErrNoEntry) {
					if errors.Is(gitErr, context.Canceled) || errors.Is(gitErr, context.DeadlineExceeded) {
						return gitErr
					}
					return &ReadError{
						Source: SourceIdentity{Kind: sc.source.Kind},
						Path:   fullPath,
						Cause:  gitErr,
					}
				}
			}
			dirIgnored := ancestorIgnored
			if useIgnore && !dirIgnored && ig != nil {
				var iErr error
				dirIgnored, iErr = ig.IsIgnored(ctx, relPath, true)
				if iErr != nil {
					if errors.Is(iErr, context.Canceled) || errors.Is(iErr, context.DeadlineExceeded) {
						return iErr
					}
					return &ReadError{
						Source: SourceIdentity{Kind: sc.source.Kind},
						Path:   fullPath,
						Cause:  iErr,
					}
				}
			}
			if useIgnore && dirIgnored && !hasTrackedBeneath {
				continue
			}
			canDescend, dErr := w.canDescendDir(ctx, fullPath)
			if dErr != nil {
				return dErr
			}
			if !canDescend {
				continue
			}
			if err := w.scanWorkspaceDir(ctx, sc, relPath, dirIgnored, useIgnore, noIndex, seenIndex, gitlinkPaths, trackedAncestors, visit); err != nil {
				return err
			}
		}
	}
	return nil
}
