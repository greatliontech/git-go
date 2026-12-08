package diff

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
)

type noIndexSideKind uint8

const (
	noIndexSideAbsent noIndexSideKind = iota
	noIndexSideBytes
	noIndexSideContent
	noIndexSidePath
)

// NoIndexSide represents one standalone comparison input for [NoIndex]:
// an absent side (`/dev/null`), a caller-supplied byte or content stream
// (`100644`), or a file, symbolic link, or directory inside a confined
// [worktree.Workspace].
type NoIndexSide struct {
	kind        noIndexSideKind
	label       string
	data        []byte
	content     object.Content
	ws          worktree.Workspace
	relPath     string
	displayPath string
}

// AbsentSide constructs an absent [NoIndexSide] (`/dev/null`).
func AbsentSide() NoIndexSide {
	return NoIndexSide{kind: noIndexSideAbsent}
}

// BytesSide constructs a caller-supplied byte-stream [NoIndexSide] of mode
// `100644` with the given display label (defaulting when empty to `"-"`).
func BytesSide(label string, data []byte) NoIndexSide {
	return NoIndexSide{
		kind:  noIndexSideBytes,
		label: cmp.Or(label, "-"),
		data:  bytes.Clone(data),
	}
}

// ContentSide constructs a caller-supplied [object.Content] stream
// [NoIndexSide] of mode `100644` with the given display label (defaulting when
// empty to `"-"`).
func ContentSide(label string, src object.Content) NoIndexSide {
	return NoIndexSide{
		kind:    noIndexSideContent,
		label:   cmp.Or(label, "-"),
		content: src,
	}
}

// PathSide constructs a workspace-backed [NoIndexSide] addressing `relPath`
// inside `ws` (`""` for the workspace root directory) and rendering paths under
// `displayPath` (defaulting when empty to `relPath`).
func PathSide(ws worktree.Workspace, relPath, displayPath string) NoIndexSide {
	cleanRel := strings.TrimSuffix(relPath, "/")
	disp := strings.TrimSuffix(displayPath, "/")
	if disp == "" {
		disp = cleanRel
	}
	return NoIndexSide{
		kind:        noIndexSidePath,
		ws:          ws,
		relPath:     cleanRel,
		displayPath: disp,
	}
}

// NoIndexOptions configures [NoIndex]. Use [DefaultNoIndexOptions] for standard
// Git `--no-index` defaults.
type NoIndexOptions struct {
	Format         object.Format
	PathPrefixes   []string
	Selector       diff.Selector
	Swap           bool
	RelativePrefix string
	Attrs          attr.Reader
	Filter         worktree.Filter
	RegexCompiler  regex.Compiler
	RegexLocale    regex.Locale
	GlobCompiler   pattern.GlobCompiler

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

// DefaultNoIndexOptions returns [NoIndexOptions] populated with standard Git
// `--no-index` defaults (`Format: object.SHA1`, rename detection at 50%,
// `IncludePatch: true`, `"a/"`/`"b/"` render options, and default dirstat and
// whitespace settings).
func DefaultNoIndexOptions() NoIndexOptions {
	det := diff.DefaultGitDetectionOptions()
	det.Mode = diff.DetectRenames
	pipeOpts := content.DefaultPipelineOptions()
	pipeOpts.Detection.Policy = diff.GitDetectionPolicy(det)
	return NoIndexOptions{
		Format:             object.SHA1,
		Pipeline:           pipeOpts,
		Content:            content.DefaultOptions(),
		Dirstat:            content.DefaultDirstatOptions(),
		WhitespaceRule:     whitespace.DefaultRule(),
		ConflictMarkerSize: DefaultConflictMarkerSize,
		IncludePatch:       true,
		PatchRender:        patch.DefaultRenderOptions(),
	}
}

func validateNoIndexSide(op, field string, s NoIndexSide) error {
	switch s.kind {
	case noIndexSideAbsent, noIndexSideBytes:
		return nil
	case noIndexSideContent:
		if s.content == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    field,
				Reason:    "ContentSide requires a non-nil object.Content",
			}
		}
		return nil
	case noIndexSidePath:
		if s.ws == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    field,
				Reason:    "PathSide requires a non-nil worktree.Workspace",
			}
		}
		if err := worktree.ValidatePath(s.relPath, true); err != nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    field,
				Value:     s.relPath,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		return nil
	default:
		return &InvalidOptionsError{
			Operation: op,
			Option:    field,
			Reason:    "unrecognized NoIndexSide kind",
		}
	}
}

type inspectedNoIndexNode struct {
	present  bool
	isDir    bool
	isStream bool
	mode     object.Mode
	dispPath string
	ws       worktree.Workspace
	relPath  string
	stream   []byte
}

func inspectTopNoIndexSide(ctx context.Context, s NoIndexSide) (inspectedNoIndexNode, error) {
	switch s.kind {
	case noIndexSideAbsent:
		return inspectedNoIndexNode{present: false}, nil
	case noIndexSideBytes:
		return inspectedNoIndexNode{
			present:  true,
			isStream: true,
			mode:     object.ModeRegular,
			dispPath: s.label,
			stream:   s.data,
		}, nil
	case noIndexSideContent:
		rc, err := s.content.Open(ctx)
		if err != nil {
			return inspectedNoIndexNode{}, err
		}
		raw, rdErr := io.ReadAll(rc)
		clErr := rc.Close()
		if jErr := errors.Join(rdErr, clErr); jErr != nil {
			return inspectedNoIndexNode{}, jErr
		}
		return inspectedNoIndexNode{
			present:  true,
			isStream: true,
			mode:     object.ModeRegular,
			dispPath: s.label,
			stream:   raw,
		}, nil
	case noIndexSidePath:
		if s.relPath == "" {
			return inspectedNoIndexNode{
				present:  true,
				isDir:    true,
				mode:     object.ModeDir,
				dispPath: s.displayPath,
				ws:       s.ws,
				relPath:  "",
			}, nil
		}
		ent, err := s.ws.Lstat(ctx, s.relPath)
		if err != nil {
			return inspectedNoIndexNode{}, err
		}
		switch ent.Kind {
		case worktree.KindDirectory:
			return inspectedNoIndexNode{
				present:  true,
				isDir:    true,
				mode:     object.ModeDir,
				dispPath: s.displayPath,
				ws:       s.ws,
				relPath:  s.relPath,
			}, nil
		case worktree.KindRegular, worktree.KindSymlink:
			props := s.ws.Properties()
			return inspectedNoIndexNode{
				present:  true,
				isDir:    false,
				mode:     workspaceEntryMode(ent, props.SupportsExecutable, props.SupportsSymlinks, object.ModeRegular),
				dispPath: s.displayPath,
				ws:       s.ws,
				relPath:  s.relPath,
			}, nil
		default:
			return inspectedNoIndexNode{}, &InvalidOptionsError{
				Operation: "NoIndex",
				Option:    "PathSide",
				Value:     s.displayPath,
				Reason:    "unsupported filesystem entry kind for standalone diff",
			}
		}
	default:
		return inspectedNoIndexNode{}, nil
	}
}

func pathBasename(p string) string {
	trimmed := strings.TrimSuffix(p, "/")
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func joinSlash(prefix, elem string) string {
	if prefix == "" {
		return elem
	}
	return strings.TrimSuffix(prefix, "/") + "/" + elem
}

func inlineBlobEntry(ctx context.Context, format object.Format, mode object.Mode, data []byte) (object.Entry, object.ID, error) {
	blob, err := object.NewBlob(ctx, format, object.NewBytesContent(data))
	if err != nil {
		return nil, object.ID{}, err
	}
	entMode := mode
	if entMode == 0 {
		entMode = object.ModeRegular
	}
	ent, err := object.NewEntry("blob", entMode, blob)
	if err != nil {
		return nil, object.ID{}, err
	}
	return ent, blob.ID(), nil
}

// NoIndex compares two standalone inputs (`oldSide` and `newSide`) without
// requiring any repository.
func NoIndex(ctx context.Context, oldSide, newSide NoIndexSide, opts NoIndexOptions) (Result, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in NoIndex is misuse")
	}
	format := opts.Format
	if format == object.FormatUnset {
		format = object.SHA1
	}
	if !format.Valid() {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "Format",
			Value:     format.String(),
			Reason:    "unknown object format",
		}
	}
	if err := validateNoIndexSide("NoIndex", "oldSide", oldSide); err != nil {
		return Result{}, err
	}
	if err := validateNoIndexSide("NoIndex", "newSide", newSide); err != nil {
		return Result{}, err
	}
	if err := validateFilter("NoIndex", "Filter", opts.Filter); err != nil {
		return Result{}, err
	}
	if opts.Pipeline.Search.Kind == content.PickaxeObjects {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "Pipeline.Search.Kind",
			Reason:    "find-object requires a repository",
		}
	}

	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "GlobCompiler",
			Reason:    "nil GlobCompilerFunc",
		}
	}
	compileCtx := context.Background()
	if ctx.Err() == nil {
		compileCtx = ctx
	}
	psSel := opts.Selector
	if fn, ok := psSel.(diff.SelectorFunc); ok && fn == nil {
		psSel = nil
	}
	if psSel != nil && len(opts.PathPrefixes) > 0 {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "Selector",
			Reason:    "Selector and PathPrefixes are mutually exclusive",
		}
	}
	if psSel == nil && len(opts.PathPrefixes) > 0 {
		for _, raw := range opts.PathPrefixes {
			if strings.HasPrefix(raw, "/") {
				return Result{}, &InvalidOptionsError{
					Operation: "NoIndex",
					Option:    "PathPrefixes",
					Value:     raw,
					Reason:    "absolute path-prefix filter is not allowed in standalone diff",
				}
			}
		}
		ps, err := pathspec.ParseWithCompiler(compileCtx, "", pathspec.ScopeWholeTree, opts.GlobCompiler, opts.PathPrefixes...)
		if err != nil {
			return Result{}, &InvalidOptionsError{
				Operation: "NoIndex",
				Option:    "PathPrefixes",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		psSel = ps.SelectorWithAttrs(opts.Attrs)
	}

	relPrefix := effectiveRelativePrefix(false, opts.RelativePrefix, "")
	if _, err := validateSharedOutputOptions(
		"NoIndex",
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
	); err != nil {
		return Result{}, err
	}

	// Check already-raised cancellation before reading streams or workspaces.
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	left, err := inspectTopNoIndexSide(ctx, oldSide)
	if err != nil {
		return Result{}, err
	}
	right, err := inspectTopNoIndexSide(ctx, newSide)
	if err != nil {
		return Result{}, err
	}

	if (left.isStream && right.isDir) || (left.isDir && right.isStream) {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "Side",
			Reason:    "cannot compare a byte stream to a directory",
		}
	}

	bothDirs := left.present && left.isDir && right.present && right.isDir
	oneDirAbsentOther := (left.present && left.isDir && !right.present) || (!left.present && right.present && right.isDir)
	if psSel != nil && !bothDirs && !oneDirAbsentOther {
		return Result{}, &InvalidOptionsError{
			Operation: "NoIndex",
			Option:    "PathPrefixes",
			Reason:    "path-prefix filters are only supported when comparing directories",
		}
	}

	// Top-level directory + file DWIM: append file's basename to directory path!
	if left.present && left.isDir && right.present && !right.isDir && !right.isStream {
		base := pathBasename(cmp.Or(right.dispPath, right.relPath))
		subRel := joinSlash(left.relPath, base)
		subDisp := joinSlash(left.dispPath, base)
		left, err = inspectTopNoIndexSide(ctx, PathSide(left.ws, subRel, subDisp))
		if err != nil {
			return Result{}, err
		}
	} else if right.present && right.isDir && left.present && !left.isDir && !left.isStream {
		base := pathBasename(cmp.Or(left.dispPath, left.relPath))
		subRel := joinSlash(right.relPath, base)
		subDisp := joinSlash(right.dispPath, base)
		right, err = inspectTopNoIndexSide(ctx, PathSide(right.ws, subRel, subDisp))
		if err != nil {
			return Result{}, err
		}
	}

	overlay := newOverlayContentSource(format, nil)
	var rawDiffs []diff.TreeDifference
	var copySources []diff.Side
	wantHarderCopies := requiresCopyInventory(opts.Pipeline)
	fl := normFilter(opts.Filter)

	loadNodeBytesAndSide := func(isNew bool, n inspectedNoIndexNode) (diff.Side, []byte, error) {
		if !n.present {
			return diff.Side{}, nil, nil
		}
		if n.isStream {
			origSize := uint64(len(n.stream))
			norm := n.stream
			if fl != nil {
				rc, fErr := fl.Convert(ctx, worktree.FilterRequest{
					Path:      n.dispPath,
					Direction: worktree.FilterClean,
				}, bytes.NewReader(n.stream))
				if fErr != nil {
					return diff.Side{}, nil, fErr
				}
				convBytes, rdErr := io.ReadAll(rc)
				clErr := rc.Close()
				if jErr := errors.Join(rdErr, clErr); jErr != nil {
					return diff.Side{}, nil, jErr
				}
				norm = convBytes
			}
			ent, _, iErr := inlineBlobEntry(ctx, format, object.ModeRegular, norm)
			if iErr != nil {
				return diff.Side{}, nil, iErr
			}
			overlay.put(isNew, n.dispPath, object.ModeRegular, object.ID{}, norm, origSize)
			return diff.Side{
				Present: true,
				Path:    n.dispPath,
				Mode:    object.ModeRegular,
				ID:      object.ID{},
				Entry:   ent,
			}, norm, nil
		}
		wsEnt, lErr := n.ws.Lstat(ctx, n.relPath)
		if lErr != nil {
			return diff.Side{}, nil, lErr
		}
		norm, origSize, blobID, rErr := readWorkspaceNormalized(ctx, format, n.ws, n.relPath, wsEnt, false, fl, object.ID{})
		if rErr != nil {
			return diff.Side{}, nil, rErr
		}
		ent, _, iErr := inlineBlobEntry(ctx, format, n.mode, norm)
		if iErr != nil {
			return diff.Side{}, nil, iErr
		}
		overlay.put(isNew, n.dispPath, n.mode, blobID, norm, origSize)
		return diff.Side{
			Present: true,
			Path:    n.dispPath,
			Mode:    n.mode,
			ID:      blobID,
			Entry:   ent,
		}, norm, nil
	}

	emitLeafPair := func(n1, n2 inspectedNoIndexNode) error {
		if opts.Swap {
			n1, n2 = n2, n1
		}
		s1, b1, err1 := loadNodeBytesAndSide(false, n1)
		if err1 != nil {
			return err1
		}
		s2, b2, err2 := loadNodeBytesAndSide(true, n2)
		if err2 != nil {
			return err2
		}
		if !s1.Present && !s2.Present {
			return nil
		}
		if wantHarderCopies && s1.Present {
			copySources = append(copySources, s1)
		}
		if s1.Present && s2.Present && s1.Mode == s2.Mode && len(b1) == len(b2) && bytes.Equal(b1, b2) {
			return nil
		}
		switch {
		case !s1.Present && s2.Present:
			s1.Path = s2.Path
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusAdded,
				Old:    s1,
				New:    s2,
			})
		case s1.Present && !s2.Present:
			s2.Path = s1.Path
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: diff.StatusDeleted,
				Old:    s1,
				New:    s2,
			})
		default:
			st := diff.StatusModified
			if !diff.SameInterpretedFileType(s1.Mode, s2.Mode) {
				st = diff.StatusTypeChanged
			}
			rawDiffs = append(rawDiffs, diff.TreeDifference{
				Status: st,
				Old:    s1,
				New:    s2,
			})
		}
		return nil
	}

	readFilteredDirNames := func(n inspectedNoIndexNode, matchPrefix string) ([]worktree.WorkspaceEntry, error) {
		entries, rErr := n.ws.ReadDir(ctx, n.relPath)
		if rErr != nil {
			return nil, rErr
		}
		var kept []worktree.WorkspaceEntry
		for _, e := range entries {
			if e.Name == "" || e.Name == "." || e.Name == ".." {
				continue
			}
			if psSel != nil {
				candRel := joinSlash(matchPrefix, e.Name)
				kind := diff.SubjectRegular
				if e.Kind == worktree.KindDirectory {
					kind = diff.SubjectDirectory
				}
				selRes, sErr := diff.ApplySelector(ctx, psSel, diff.SelectInput{
					Path:  candRel,
					Kind:  kind,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return nil, sErr
				}
				if e.Kind == worktree.KindDirectory {
					if !selRes.Select && selRes.Descendants == diff.DescendantsExclude {
						continue
					}
				} else if !selRes.Select {
					continue
				}
			}
			kept = append(kept, e)
		}
		slices.SortFunc(kept, func(a, b worktree.WorkspaceEntry) int {
			return strings.Compare(a.Name, b.Name)
		})
		return kept, nil
	}

	childNode := func(parent inspectedNoIndexNode, ent worktree.WorkspaceEntry) (inspectedNoIndexNode, error) {
		cRel := joinSlash(parent.relPath, ent.Name)
		cDisp := joinSlash(parent.dispPath, ent.Name)
		switch ent.Kind {
		case worktree.KindDirectory:
			return inspectedNoIndexNode{
				present:  true,
				isDir:    true,
				mode:     object.ModeDir,
				dispPath: cDisp,
				ws:       parent.ws,
				relPath:  cRel,
			}, nil
		case worktree.KindRegular, worktree.KindSymlink:
			props := parent.ws.Properties()
			return inspectedNoIndexNode{
				present:  true,
				isDir:    false,
				mode:     workspaceEntryMode(ent, props.SupportsExecutable, props.SupportsSymlinks, object.ModeRegular),
				dispPath: cDisp,
				ws:       parent.ws,
				relPath:  cRel,
			}, nil
		default:
			return inspectedNoIndexNode{}, &InvalidOptionsError{
				Operation: "DiffNoIndex",
				Option:    "PathSide",
				Value:     cDisp,
				Reason:    "unsupported filesystem entry kind in directory tree",
			}
		}
	}

	var walkNodes func(n1, n2 inspectedNoIndexNode, matchPrefix string) error
	walkNodes = func(n1, n2 inspectedNoIndexNode, matchPrefix string) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		// File paired with directory: emit the file's deletion/addition alongside the
		// directory's recursive addition/deletion.
		if n1.present && n2.present && n1.isDir != n2.isDir {
			if n1.isDir {
				if err := emitLeafPair(inspectedNoIndexNode{}, n2); err != nil {
					return err
				}
				n2 = inspectedNoIndexNode{}
			} else {
				if err := emitLeafPair(n1, inspectedNoIndexNode{}); err != nil {
					return err
				}
				n1 = inspectedNoIndexNode{}
			}
		}

		if (n1.present && n1.isDir) || (n2.present && n2.isDir) {
			var list1, list2 []worktree.WorkspaceEntry
			if n1.present {
				var err1 error
				list1, err1 = readFilteredDirNames(n1, matchPrefix)
				if err1 != nil {
					return err1
				}
			}
			if n2.present {
				var err2 error
				list2, err2 = readFilteredDirNames(n2, matchPrefix)
				if err2 != nil {
					return err2
				}
			}
			i1, i2 := 0, 0
			for i1 < len(list1) || i2 < len(list2) {
				var cmpName int
				switch {
				case i1 >= len(list1):
					cmpName = 1
				case i2 >= len(list2):
					cmpName = -1
				default:
					cmpName = strings.Compare(list1[i1].Name, list2[i2].Name)
				}
				var c1, c2 inspectedNoIndexNode
				var name string
				if cmpName <= 0 {
					name = list1[i1].Name
					var cErr error
					c1, cErr = childNode(n1, list1[i1])
					if cErr != nil {
						return cErr
					}
					i1++
				}
				if cmpName >= 0 {
					name = list2[i2].Name
					var cErr error
					c2, cErr = childNode(n2, list2[i2])
					if cErr != nil {
						return cErr
					}
					i2++
				}
				if err := walkNodes(c1, c2, joinSlash(matchPrefix, name)); err != nil {
					return err
				}
			}
			return nil
		}

		return emitLeafPair(n1, n2)
	}

	if err := walkNodes(left, right, ""); err != nil {
		return Result{}, err
	}

	// Bytes in `overlay` are already inbound-normalized once while preserving
	// raw pre-conversion sizes in `metadataSize`; pass `Filter: nil`
	// so downstream stages never convert a second time.
	sharedOpts := Options{
		MaxDepth:           -1,
		Swap:               opts.Swap,
		RegexCompiler:      opts.RegexCompiler,
		RegexLocale:        opts.RegexLocale,
		GlobCompiler:       opts.GlobCompiler,
		Attrs:              opts.Attrs,
		Pipeline:           opts.Pipeline,
		Content:            opts.Content,
		Drivers:            opts.Drivers,
		IncludeStat:        opts.IncludeStat,
		IncludeDirstat:     opts.IncludeDirstat,
		Dirstat:            opts.Dirstat,
		CheckWhitespace:    opts.CheckWhitespace,
		WhitespaceRule:     opts.WhitespaceRule,
		ConflictMarkerSize: opts.ConflictMarkerSize,
		IncludePatch:       opts.IncludePatch,
		PatchRender:        opts.PatchRender,
		AllowProgramExec:   opts.AllowProgramExec,
		TempCleaner:        opts.TempCleaner,
		Events:             opts.Events,
	}

	out, err := executeDiffOutputs(
		ctx,
		"NoIndex",
		format,
		nil,
		overlay,
		rawDiffs,
		copySources,
		nil,
		nil,
		true,
		true,
		relPrefix,
		sharedOpts,
	)
	if err != nil {
		return Result{}, err
	}
	return out, nil
}
