// Package archive generates tar and zip archives from Git trees with
// .gitattributes rule resolution (export-ignore and export-subst) and outbound
// smudge filtering over transport/archive. All tree, attribute, filter, and
// output dependencies are supplied explicitly through options without reading
// ambient Git configuration or OS globals.
//
// # Start Here
//
//   - [Generate] and [DefaultOptions]: stream an archive from a tree with
//     optional attribute rules, path filtering, and content conversion.
//   - [BuildRuleSet] and [DefaultRuleOptions]: assemble .gitattributes rules
//     from the archived tree or from a worktree with index fallback.
//   - [NewAttributeResolver] and [NewFilterConverter]: adapt attribute rules
//     and worktree filters for direct use with transport/archive.
package archive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/transport"
	tarchive "github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/git-go/worktree"
)

var archiveAttrNames = []string{"export-ignore", "export-subst"}

// RuleOptions configures [BuildRuleSet] using plain scalar fields and explicit
// rule sources.
//
// By default (`WorktreeAttributes == false`), in-tree `.gitattributes` rules
// are read directly from `Tree` via `Objects` without consulting a worktree or
// index. When `WorktreeAttributes == true`, in-tree rules are read from
// `Workspace` with native fallback to `Index` without changing which content
// `Tree` is archived.
type RuleOptions struct {
	Tree               object.Tree
	Objects            object.Reader
	WorktreeAttributes bool
	Workspace          worktree.Workspace
	Index              index.Reader
	LocalSources       []attr.Source
	UserSources        []attr.Source
	SystemSources      []attr.Source
	CaseFold           bool
	CacheSources       bool
}

// DefaultRuleOptions returns baseline [RuleOptions] with `WorktreeAttributes`
// false and `CacheSources` true.
func DefaultRuleOptions() RuleOptions {
	return RuleOptions{
		CacheSources: true,
	}
}

// BuildRuleSet constructs an [*attr.RuleSet] selecting in-tree `.gitattributes`
// from `opts.Tree` by default or from `opts.Workspace` with `opts.Index`
// fallback when `opts.WorktreeAttributes` is true, including only explicitly
// supplied local, user, and system rule sources.
func BuildRuleSet(ctx context.Context, opts RuleOptions) (*attr.RuleSet, error) {
	if ctx == nil {
		panic("archive: nil context.Context in BuildRuleSet is misuse")
	}
	if opts.Tree == nil {
		return nil, &tarchive.InvalidOptionsError{
			Option: "Tree",
			Reason: "nil archived object.Tree",
		}
	}
	if opts.WorktreeAttributes && opts.Workspace == nil && opts.Index == nil {
		return nil, &tarchive.InvalidOptionsError{
			Option: "WorktreeAttributes",
			Reason: "Workspace or Index is required when WorktreeAttributes is true",
		}
	}
	if treeID := opts.Tree.ID(); treeID.IsAbsent() || !treeID.Format().Valid() {
		return nil, &object.InvalidIDError{Format: treeID.Format()}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var treeSrc attr.TreeSource
	modeDir := attr.ModeIndex
	var attrWS worktree.Workspace
	var attrIdx index.Reader
	if opts.WorktreeAttributes {
		var chain []attr.TreeSource
		if opts.Workspace != nil {
			chain = append(chain, attr.WorkspaceTreeSource(opts.Workspace))
			modeDir = attr.ModeWorkingTree
			attrWS = opts.Workspace
		}
		if opts.Index != nil {
			chain = append(chain, attr.IndexTreeSource(opts.Index, opts.Objects))
			attrIdx = opts.Index
		}
		treeSrc = attr.FallbackTreeSource(chain...)
	} else {
		treeSrc = attr.ObjectTreeSource(opts.Tree, opts.Objects)
	}

	return attr.NewRuleSet(ctx, attr.Options{
		Tree:          treeSrc,
		LocalSources:  opts.LocalSources,
		UserSources:   opts.UserSources,
		SystemSources: opts.SystemSources,
		CaseFold:      opts.CaseFold,
		CacheSources:  opts.CacheSources,
		ModeDirection: modeDir,
		Workspace:     attrWS,
		Index:         attrIdx,
	})
}

type ruleSetAttributeResolver struct {
	rules *attr.RuleSet
}

func (r *ruleSetAttributeResolver) ResolveEntryAttributes(ctx context.Context, path string, isDir bool) (tarchive.EntryAttributes, error) {
	if ctx == nil {
		panic("archive: nil context.Context in EntryAttributeResolver.ResolveEntryAttributes is misuse")
	}
	if r == nil || r.rules == nil {
		return tarchive.EntryAttributes{}, nil
	}
	queryPath := path
	kind := attr.SubjectFile
	if isDir {
		kind = attr.SubjectDirectory
		queryPath = strings.TrimSuffix(queryPath, "/")
		if queryPath == "" {
			return tarchive.EntryAttributes{}, nil
		}
	}
	qRes, err := r.rules.Query(ctx, queryPath, kind, archiveAttrNames)
	if err != nil {
		return tarchive.EntryAttributes{}, err
	}
	var out tarchive.EntryAttributes
	for _, ans := range qRes.Answers {
		switch ans.Name {
		case "export-ignore":
			out.ExportIgnore = ans.State.Mode() == attr.Set
		case "export-subst":
			out.ExportSubst = ans.State.Mode() == attr.Set
		}
	}
	return out, nil
}

// NewAttributeResolver adapts an [*attr.RuleSet] to
// [tarchive.EntryAttributeResolver], treating only [attr.Set] as active for
// `export-ignore` and `export-subst`.
func NewAttributeResolver(rules *attr.RuleSet) tarchive.EntryAttributeResolver {
	return &ruleSetAttributeResolver{rules: rules}
}

type filterContentConverter struct {
	flt worktree.Filter
}

func (c *filterContentConverter) ConvertArchiveContent(
	ctx context.Context,
	path string,
	content []byte,
	meta tarchive.ContentConvertMetadata,
) ([]byte, error) {
	if ctx == nil {
		panic("archive: nil context.Context in ContentConverter.ConvertArchiveContent is misuse")
	}
	if c == nil || c.flt == nil {
		return content, nil
	}
	rc, err := c.flt.Convert(ctx, worktree.FilterRequest{
		Path:       path,
		Direction:  worktree.FilterSmudge,
		TreeBlobID: meta.BlobID,
	}, bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	out, rErr := io.ReadAll(rc)
	cErr := rc.Close()
	if jErr := errors.Join(rErr, cErr); jErr != nil {
		return nil, jErr
	}
	return out, nil
}

// NewFilterConverter adapts an outbound [worktree.Filter]
// ([worktree.FilterSmudge]) to [tarchive.ContentConverter].
func NewFilterConverter(flt worktree.Filter) tarchive.ContentConverter {
	if flt == nil {
		return nil
	}
	if fn, ok := flt.(worktree.FilterFunc); ok && fn == nil {
		return nil
	}
	return &filterContentConverter{flt: flt}
}

// DefaultCompressionLevel selects the archive format's standard compression
// level in [Options.CompressionLevel] (leaving `0` to mean uncompressed/store).
const DefaultCompressionLevel = -1

// Options configures [Generate] using plain scalar fields, rule-assembly
// sources, and a single [tarchive.ContentConverter] seam.
//
// Callers holding an outbound [worktree.Filter] adapt it via
// [NewFilterConverter]; callers holding a prebuilt
// [tarchive.EntryAttributeResolver] invoke [tarchive.Generate] directly.
type Options struct {
	Profile                  tarchive.Profile
	Tree                     object.Tree
	Commit                   object.Commit
	RefName                  string
	Objects                  object.Reader
	Output                   io.Writer
	Format                   string
	CustomFilters            []tarchive.CustomTarFilter
	Prefix                   string
	Timestamp                time.Time
	Clock                    object.Clock
	TarUmask                 int
	CompressionLevel         int
	ZipTimezoneOffsetMinutes int16
	Paths                    []string
	Selector                 diff.Selector
	PathValidator            index.EntryValidator
	Converter                tarchive.ContentConverter
	Expander                 tarchive.FormatExpander
	MaxPlaceholderBytes      int
	MaxExpandedBytes         int64
	References               transport.ReferenceSource
	AddedEntries             []tarchive.AddedEntry
	BigFileThreshold         uint64
	Verbose                  bool
	Events                   transport.EventSink

	// Attribute rule assembly.
	WorktreeAttributes bool
	Workspace          worktree.Workspace
	Index              index.Reader
	LocalSources       []attr.Source
	UserSources        []attr.Source
	SystemSources      []attr.Source
	CaseFold           bool
	CacheAttrSources   bool
}

// DefaultOptions returns standard [Options] initialized from
// [tarchive.DefaultGenerateOptions], `CompressionLevel: DefaultCompressionLevel`
// (`-1`), and `CacheAttrSources: true` (leaving `WorktreeAttributes` false until
// explicitly enabled).
func DefaultOptions() Options {
	base := tarchive.DefaultGenerateOptions()
	return Options{
		Profile:             base.Profile,
		Format:              base.Format,
		TarUmask:            base.TarUmask,
		CompressionLevel:    DefaultCompressionLevel,
		MaxPlaceholderBytes: base.MaxPlaceholderBytes,
		MaxExpandedBytes:    base.MaxExpandedBytes,
		CacheAttrSources:    true,
	}
}

// Generate assembles the archive attribute [attr.RuleSet] (from `opts.Tree` by
// default, or from `opts.Workspace` with `opts.Index` fallback when
// `opts.WorktreeAttributes` is true without changing which content tree is
// archived) and streams the archive via [tarchive.Generate].
func Generate(ctx context.Context, opts Options) (tarchive.GenerateResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in Generate is misuse")
	}
	res := tarchive.GenerateResult{
		Profile: opts.Profile,
		Format:  opts.Format,
	}
	if fn, ok := opts.Converter.(tarchive.ContentConverterFunc); ok && fn == nil {
		return res, &tarchive.InvalidOptionsError{
			Option: "Converter",
			Reason: "nil tarchive.ContentConverterFunc",
		}
	}
	if opts.WorktreeAttributes && opts.Workspace == nil && opts.Index == nil {
		return res, &tarchive.InvalidOptionsError{
			Option: "WorktreeAttributes",
			Reason: "Workspace or Index is required when WorktreeAttributes is true",
		}
	}
	var tsOpt opt.Val[int64]
	if !opts.Timestamp.IsZero() {
		tsOpt = opt.Of(opts.Timestamp.Unix())
	}
	var compOpt opt.Val[int]
	if opts.CompressionLevel != DefaultCompressionLevel {
		compOpt = opt.Of(opts.CompressionLevel)
	}
	gen := tarchive.GenerateOptions{
		Profile:                  opts.Profile,
		Tree:                     opts.Tree,
		Commit:                   opts.Commit,
		RefName:                  opts.RefName,
		Objects:                  opts.Objects,
		Output:                   opts.Output,
		Format:                   opts.Format,
		CustomFilters:            opts.CustomFilters,
		Prefix:                   opts.Prefix,
		Timestamp:                tsOpt,
		Clock:                    opts.Clock,
		TarUmask:                 opts.TarUmask,
		CompressionLevel:         compOpt,
		ZipTimezoneOffsetMinutes: opts.ZipTimezoneOffsetMinutes,
		Paths:                    opts.Paths,
		Selector:                 opts.Selector,
		PathValidator:            opts.PathValidator,
		Converter:                opts.Converter,
		Expander:                 opts.Expander,
		MaxPlaceholderBytes:      opts.MaxPlaceholderBytes,
		MaxExpandedBytes:         opts.MaxExpandedBytes,
		References:               opts.References,
		AddedEntries:             opts.AddedEntries,
		BigFileThreshold:         opts.BigFileThreshold,
		Verbose:                  opts.Verbose,
		Events:                   opts.Events,
	}
	if err := tarchive.ValidateGenerateOptions(gen); err != nil {
		return res, err
	}
	if gen.Tree != nil {
		rs, err := BuildRuleSet(ctx, RuleOptions{
			Tree:               gen.Tree,
			Objects:            gen.Objects,
			WorktreeAttributes: opts.WorktreeAttributes,
			Workspace:          opts.Workspace,
			Index:              opts.Index,
			LocalSources:       opts.LocalSources,
			UserSources:        opts.UserSources,
			SystemSources:      opts.SystemSources,
			CaseFold:           opts.CaseFold,
			CacheSources:       opts.CacheAttrSources,
		})
		if err != nil {
			return res, err
		}
		gen.Attributes = NewAttributeResolver(rs)
	}
	return tarchive.Generate(ctx, gen)
}
