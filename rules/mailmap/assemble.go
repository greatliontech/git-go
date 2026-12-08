package mailmap

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

const (
	rootMailmapPath     = ".mailmap"
	defaultBareBlobSpec = "HEAD:.mailmap"
)

// Source loads parsed mailmap entries from a single configured rule source.
type Source interface {
	Origin() SourceOrigin
	Validate() error
	Load(ctx context.Context) ([]Entry, error)
}

// BlobResolver resolves a mailmap blob expression (such as "HEAD:.mailmap") to
// an [object.Object], reporting found=false without an error when the
// expression does not resolve to an existing object.
type BlobResolver interface {
	ResolveMailmapObject(ctx context.Context, spec string) (obj object.Object, found bool, err error)
}

// BlobResolverFunc adapts an ordinary function to [BlobResolver]. A nil
// BlobResolverFunc is rejected with [*InvalidOptionsError] matching
// [ErrInvalidOptions].
type BlobResolverFunc func(ctx context.Context, spec string) (object.Object, bool, error)

// ResolveMailmapObject invokes f(ctx, spec), returning [*InvalidOptionsError]
// ahead of cancellation when f is nil.
func (f BlobResolverFunc) ResolveMailmapObject(ctx context.Context, spec string) (object.Object, bool, error) {
	if ctx == nil {
		panic("rules/mailmap: nil context.Context in BlobResolverFunc.ResolveMailmapObject is misuse")
	}
	if f == nil {
		return nil, false, &InvalidOptionsError{
			Option: "BlobResolver",
			Reason: "nil mailmap blob resolver",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return f(ctx, spec)
}

// FileOpener opens an external mailmap file stream, reporting found=false
// without an error when the configured file is absent.
type FileOpener interface {
	OpenMailmapFile(ctx context.Context) (rc io.ReadCloser, found bool, err error)
}

// FileOpenerFunc adapts an ordinary function to [FileOpener]. A nil
// FileOpenerFunc is rejected with [*InvalidOptionsError] matching
// [ErrInvalidOptions].
type FileOpenerFunc func(ctx context.Context) (io.ReadCloser, bool, error)

// OpenMailmapFile invokes f(ctx), returning [*InvalidOptionsError] ahead of
// cancellation when f is nil.
func (f FileOpenerFunc) OpenMailmapFile(ctx context.Context) (io.ReadCloser, bool, error) {
	if ctx == nil {
		panic("rules/mailmap: nil context.Context in FileOpenerFunc.OpenMailmapFile is misuse")
	}
	if f == nil {
		return nil, false, &InvalidOptionsError{
			Option: "File",
			Reason: "nil external mailmap file opener",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return f(ctx)
}

var (
	_ BlobResolver = (BlobResolverFunc)(nil)
	_ FileOpener   = (FileOpenerFunc)(nil)
	_ Source       = (*bytesSource)(nil)
	_ Source       = (*worktreeSource)(nil)
	_ Source       = (*treeSource)(nil)
	_ Source       = (*objectSource)(nil)
	_ Source       = (*blobSpecSource)(nil)
	_ Source       = (*externalFileSource)(nil)
)

func checkCtx(ctx context.Context, op string) {
	if ctx == nil {
		panic("rules/mailmap: nil context.Context in " + op + " is misuse")
	}
}

func validateOrigin(origin SourceOrigin) error {
	if !origin.IsZero() && !origin.Kind.Valid() {
		return &InvalidOptionsError{
			Option: "Origin",
			Value:  origin.Kind.String(),
			Reason: "invalid source origin kind",
		}
	}
	return nil
}

func isNilBlobResolver(r BlobResolver) bool {
	if r == nil {
		return true
	}
	fn, ok := r.(BlobResolverFunc)
	return ok && fn == nil
}

func isNilFileOpener(o FileOpener) bool {
	if o == nil {
		return true
	}
	fn, ok := o.(FileOpenerFunc)
	return ok && fn == nil
}

type bytesSource struct {
	data   []byte
	origin SourceOrigin
}

// BytesSource constructs an immutable in-memory [Source] by cloning data at
// construction time.
func BytesSource(data []byte, origin SourceOrigin) Source {
	if origin.IsZero() {
		origin = SourceOrigin{Kind: SourceBytes}
	}
	return &bytesSource{
		data:   slices.Clone(data),
		origin: origin,
	}
}

func (s *bytesSource) Origin() SourceOrigin { return s.origin }

func (s *bytesSource) Validate() error {
	return validateOrigin(s.origin)
}

func (s *bytesSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "BytesSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ParseBytes(s.data, s.origin), nil
}

type worktreeSource struct {
	ws     worktree.Workspace
	origin SourceOrigin
}

// WorktreeSource constructs a [Source] that reads the root ".mailmap" regular
// file from ws, treating a missing entry or a final symbolic link as
// contributing zero entries without opening the link.
func WorktreeSource(ws worktree.Workspace, origin SourceOrigin) Source {
	if origin.IsZero() {
		origin = SourceOrigin{Kind: SourceWorktree, Name: rootMailmapPath}
	}
	return &worktreeSource{
		ws:     ws,
		origin: origin,
	}
}

func (s *worktreeSource) Origin() SourceOrigin { return s.origin }

func (s *worktreeSource) Validate() error {
	if err := validateOrigin(s.origin); err != nil {
		return err
	}
	if s.ws == nil {
		return &InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil workspace",
		}
	}
	return nil
}

func (s *worktreeSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "WorktreeSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for attempt := range 2 {
		ent, err := s.ws.Lstat(ctx, rootMailmapPath)
		if err != nil {
			if errors.Is(err, worktree.ErrNoEntry) {
				return nil, nil
			}
			return nil, &SourceError{
				Origin: s.origin,
				Err:    err,
			}
		}
		switch ent.Kind {
		case worktree.KindSymlink:
			return nil, nil
		case worktree.KindRegular:
			rc, oErr := s.ws.Open(ctx, rootMailmapPath)
			if oErr != nil {
				if errors.Is(oErr, worktree.ErrNoEntry) && attempt == 0 {
					continue
				}
				if errors.Is(oErr, worktree.ErrNoEntry) {
					return nil, nil
				}
				return nil, &SourceError{
					Origin: s.origin,
					Err:    oErr,
				}
			}
			data, rErr := io.ReadAll(rc)
			cErr := rc.Close()
			if rErr != nil {
				return nil, &SourceError{
					Origin: s.origin,
					Err:    rErr,
				}
			}
			if cErr != nil {
				return nil, &SourceError{
					Origin: s.origin,
					Err:    cErr,
				}
			}
			return ParseBytes(data, s.origin), nil
		case worktree.KindDirectory:
			return nil, &SourceError{
				Origin: s.origin,
				Err: &worktree.WorkspaceError{
					Kind:  worktree.ErrStorageFailure,
					Op:    "mailmap",
					Path:  rootMailmapPath,
					Cause: errors.New("entry is a directory"),
				},
			}
		default:
			return nil, &SourceError{
				Origin: s.origin,
				Err: &worktree.WorkspaceError{
					Kind:  worktree.ErrStorageFailure,
					Op:    "mailmap",
					Path:  rootMailmapPath,
					Cause: errors.New("entry is not a regular file"),
				},
			}
		}
	}
	return nil, nil
}

type treeSource struct {
	tree   object.Tree
	objs   object.Reader
	origin SourceOrigin
}

// TreeSource constructs a [Source] that looks up root ".mailmap" in tree and
// parses its blob bytes, returning zero entries when ".mailmap" is absent and
// failing with [object.ErrUnexpectedObjectType] when ".mailmap" resolves to a
// non-blob entry.
func TreeSource(tree object.Tree, objs object.Reader, origin SourceOrigin) Source {
	if origin.IsZero() {
		origin = SourceOrigin{Kind: SourceTree, Name: rootMailmapPath}
	}
	return &treeSource{
		tree:   tree,
		objs:   objs,
		origin: origin,
	}
}

func (s *treeSource) Origin() SourceOrigin { return s.origin }

func (s *treeSource) Validate() error {
	if err := validateOrigin(s.origin); err != nil {
		return err
	}
	if s.tree == nil {
		return &InvalidOptionsError{
			Option: "Tree",
			Reason: "nil object tree",
		}
	}
	return nil
}

func (s *treeSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "TreeSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.tree.Kind() != object.KindTree {
		return nil, &SourceError{
			Origin: s.origin,
			Err: &object.UnexpectedObjectTypeError{
				ID:       s.tree.ID(),
				Expected: object.KindTree,
				Actual:   s.tree.Kind(),
			},
		}
	}
	effObjs := s.objs
	if effObjs == nil {
		effObjs = object.BoundReader(s.tree)
	}
	cur := s.tree
	if effObjs != nil {
		if bound, ok := object.BindReader(cur, effObjs).(object.Tree); ok {
			cur = bound
		}
	}
	entry, err := cur.Entry(ctx, rootMailmapPath)
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return nil, nil
		}
		return nil, &SourceError{
			Origin: s.origin,
			Err:    err,
		}
	}
	switch entry.Mode() {
	case object.ModeDir:
		return nil, &SourceError{
			Origin: s.origin,
			Err: &object.UnexpectedObjectTypeError{
				ID:       entry.TargetID(),
				Expected: object.KindBlob,
				Actual:   object.KindTree,
			},
		}
	case object.ModeGitlink:
		return nil, &SourceError{
			Origin: s.origin,
			Err: &object.UnexpectedObjectTypeError{
				ID:       entry.TargetID(),
				Expected: object.KindBlob,
				Actual:   object.KindCommit,
			},
		}
	}
	obj, hasObj := entry.Object()
	if !hasObj || obj == nil {
		if effObjs == nil {
			return nil, &SourceError{
				Origin: s.origin,
				Err: &object.CapabilityUnavailableError{
					Capability: "object.Reader",
					Subject:    rootMailmapPath,
				},
			}
		}
		var oErr error
		obj, oErr = effObjs.Object(ctx, entry.TargetID())
		if oErr != nil {
			return nil, &SourceError{
				Origin: s.origin,
				Err:    oErr,
			}
		}
	}
	return readMailmapBlobObject(ctx, obj, effObjs, s.origin)
}

type objectSource struct {
	obj    object.Object
	objs   object.Reader
	origin SourceOrigin
}

// ObjectSource constructs a [Source] that reads an already-resolved blob
// [object.Object], failing with [object.ErrUnexpectedObjectType] if obj is not
// a blob.
func ObjectSource(obj object.Object, objs object.Reader, origin SourceOrigin) Source {
	if origin.IsZero() {
		name := ""
		if obj != nil && obj.ID().IsSet() {
			name = obj.ID().String()
		}
		origin = SourceOrigin{Kind: SourceBlob, Name: name}
	}
	return &objectSource{
		obj:    obj,
		objs:   objs,
		origin: origin,
	}
}

func (s *objectSource) Origin() SourceOrigin { return s.origin }

func (s *objectSource) Validate() error {
	if err := validateOrigin(s.origin); err != nil {
		return err
	}
	if s.obj == nil {
		return &InvalidOptionsError{
			Option: "Object",
			Reason: "nil object",
		}
	}
	return nil
}

func (s *objectSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "ObjectSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readMailmapBlobObject(ctx, s.obj, s.objs, s.origin)
}

type blobSpecSource struct {
	spec     string
	resolver BlobResolver
	objs     object.Reader
	origin   SourceOrigin
}

// BlobSpecSource constructs a [Source] that resolves spec via resolver and
// parses the resulting blob, returning zero entries when resolver reports
// found=false and failing with [object.ErrUnexpectedObjectType] when the
// resolved object is not a blob.
func BlobSpecSource(spec string, resolver BlobResolver, objs object.Reader, origin SourceOrigin) Source {
	if origin.IsZero() {
		origin = SourceOrigin{Kind: SourceBlob, Name: spec}
	}
	return &blobSpecSource{
		spec:     spec,
		resolver: resolver,
		objs:     objs,
		origin:   origin,
	}
}

func (s *blobSpecSource) Origin() SourceOrigin { return s.origin }

func (s *blobSpecSource) Validate() error {
	if err := validateOrigin(s.origin); err != nil {
		return err
	}
	if s.spec == "" {
		return &InvalidOptionsError{
			Option: "BlobSpec",
			Reason: "empty blob spec",
		}
	}
	if isNilBlobResolver(s.resolver) {
		return &InvalidOptionsError{
			Option: "BlobResolver",
			Reason: "nil blob resolver",
		}
	}
	return nil
}

func (s *blobSpecSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "BlobSpecSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, found, err := s.resolver.ResolveMailmapObject(ctx, s.spec)
	if err != nil {
		return nil, &SourceError{
			Origin: s.origin,
			Err:    err,
		}
	}
	if !found || obj == nil {
		return nil, nil
	}
	return readMailmapBlobObject(ctx, obj, s.objs, s.origin)
}

type externalFileSource struct {
	opener FileOpener
	origin SourceOrigin
}

// ExternalFileSource constructs a [Source] that opens an external mailmap file
// via opener and parses its contents, returning zero entries when opener
// reports found=false.
func ExternalFileSource(opener FileOpener, origin SourceOrigin) Source {
	if origin.IsZero() {
		origin = SourceOrigin{Kind: SourceFile}
	}
	return &externalFileSource{
		opener: opener,
		origin: origin,
	}
}

func (s *externalFileSource) Origin() SourceOrigin { return s.origin }

func (s *externalFileSource) Validate() error {
	if err := validateOrigin(s.origin); err != nil {
		return err
	}
	if isNilFileOpener(s.opener) {
		return &InvalidOptionsError{
			Option: "File",
			Reason: "nil file opener",
		}
	}
	return nil
}

func (s *externalFileSource) Load(ctx context.Context) ([]Entry, error) {
	checkCtx(ctx, "ExternalFileSource.Load")
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rc, found, err := s.opener.OpenMailmapFile(ctx)
	if err != nil {
		return nil, &SourceError{
			Origin: s.origin,
			Err:    err,
		}
	}
	if !found || rc == nil {
		if rc != nil {
			_ = rc.Close()
		}
		return nil, nil
	}
	data, rErr := io.ReadAll(rc)
	cErr := rc.Close()
	if rErr != nil {
		return nil, &SourceError{
			Origin: s.origin,
			Err:    rErr,
		}
	}
	if cErr != nil {
		return nil, &SourceError{
			Origin: s.origin,
			Err:    cErr,
		}
	}
	return ParseBytes(data, s.origin), nil
}

func readMailmapBlobObject(ctx context.Context, obj object.Object, objs object.Reader, origin SourceOrigin) ([]Entry, error) {
	if obj.Kind() != object.KindBlob {
		return nil, &SourceError{
			Origin: origin,
			Err: &object.UnexpectedObjectTypeError{
				ID:       obj.ID(),
				Expected: object.KindBlob,
				Actual:   obj.Kind(),
			},
		}
	}
	if objs != nil {
		obj = object.BindReader(obj, objs)
	}
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, &SourceError{
			Origin: origin,
			Err:    err,
		}
	}
	return ParseBytes(data, origin), nil
}

// Assemble validates all non-nil sources ahead of cancellation and source I/O,
// loads each source in slice order, and returns an immutable [Mailmap] without
// returning partial results on error.
func Assemble(ctx context.Context, sources ...Source) (*Mailmap, error) {
	checkCtx(ctx, "Assemble")
	for _, src := range sources {
		if src == nil {
			continue
		}
		if err := validateOrigin(src.Origin()); err != nil {
			return nil, err
		}
		if err := src.Validate(); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var all []Entry
	for _, src := range sources {
		if src == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := src.Load(ctx)
		if err != nil {
			var srcErr *SourceError
			var optErr *InvalidOptionsError
			if errors.As(err, &srcErr) || errors.As(err, &optErr) {
				return nil, err
			}
			return nil, &SourceError{
				Origin: src.Origin(),
				Err:    err,
			}
		}
		all = append(all, entries...)
	}
	return NewFromEntries(all), nil
}

// CompatibilityOptions configures mailmap source selection in standard
// compatibility order: root ".mailmap" (from Worktree or Tree), then blob
// mailmap, then external file mailmap.
type CompatibilityOptions struct {
	Bare           bool
	Worktree       worktree.Workspace
	WorktreeOrigin SourceOrigin
	Tree           object.Tree
	TreeOrigin     SourceOrigin
	Objects        object.Reader
	BlobSpec       opt.Val[string]
	BlobOrigin     SourceOrigin
	BlobResolver   BlobResolver
	File           FileOpener
	FileOrigin     SourceOrigin
}

// DefaultCompatibilityOptions returns zero-value [CompatibilityOptions] with no
// sources selected.
func DefaultCompatibilityOptions() CompatibilityOptions {
	return CompatibilityOptions{}
}

// AssembleCompatibility validates opts ahead of cancellation and reads the
// selected compatibility sources in fixed precedence order (root ".mailmap",
// blob mailmap, external file mailmap), defaulting an unset blob mailmap to
// "HEAD:.mailmap" when Bare is true and Tree is nil.
func AssembleCompatibility(ctx context.Context, opts CompatibilityOptions) (*Mailmap, error) {
	checkCtx(ctx, "AssembleCompatibility")
	for _, orig := range []SourceOrigin{
		opts.WorktreeOrigin,
		opts.TreeOrigin,
		opts.BlobOrigin,
		opts.FileOrigin,
	} {
		if err := validateOrigin(orig); err != nil {
			return nil, err
		}
	}
	if opts.Tree != nil && opts.Worktree != nil {
		return nil, &InvalidOptionsError{
			Option: "Tree",
			Reason: "Tree and Worktree are mutually exclusive",
		}
	}
	if opts.Bare && opts.Worktree != nil {
		return nil, &InvalidOptionsError{
			Option: "Worktree",
			Reason: "Worktree cannot be set when Bare is true",
		}
	}
	blobSpec, hasBlobSpec := opts.BlobSpec.Get()

	var sources []Source
	if opts.Tree != nil {
		sources = append(sources, TreeSource(opts.Tree, opts.Objects, opts.TreeOrigin))
		if hasBlobSpec && blobSpec != "" {
			if isNilBlobResolver(opts.BlobResolver) {
				return nil, &InvalidOptionsError{
					Option: "BlobResolver",
					Reason: "BlobSpec requires non-nil BlobResolver",
				}
			}
			sources = append(sources, BlobSpecSource(blobSpec, opts.BlobResolver, opts.Objects, opts.BlobOrigin))
		}
	} else {
		if opts.Worktree != nil {
			sources = append(sources, WorktreeSource(opts.Worktree, opts.WorktreeOrigin))
		}
		if hasBlobSpec {
			if blobSpec != "" {
				if isNilBlobResolver(opts.BlobResolver) {
					return nil, &InvalidOptionsError{
						Option: "BlobResolver",
						Reason: "BlobSpec requires non-nil BlobResolver",
					}
				}
				sources = append(sources, BlobSpecSource(blobSpec, opts.BlobResolver, opts.Objects, opts.BlobOrigin))
			}
		} else if opts.Bare {
			if isNilBlobResolver(opts.BlobResolver) {
				return nil, &InvalidOptionsError{
					Option: "BlobResolver",
					Reason: "Bare assembly without explicit BlobSpec requires BlobResolver for HEAD:.mailmap",
				}
			}
			sources = append(sources, BlobSpecSource(defaultBareBlobSpec, opts.BlobResolver, opts.Objects, opts.BlobOrigin))
		}
	}

	if opts.File != nil {
		sources = append(sources, ExternalFileSource(opts.File, opts.FileOrigin))
	}
	return Assemble(ctx, sources...)
}
