package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
)

const autoCommentCandidates = "#;@!$%^&|:"

// MergeContentAlgorithmContext selects how [BuildMergeContentOptions] resolves
// the default line-diff algorithm when no explicit algorithm is supplied.
type MergeContentAlgorithmContext uint8

const (
	// AlgorithmContextBasicTree retains Histogram regardless of `diff.algorithm`.
	AlgorithmContextBasicTree MergeContentAlgorithmContext = 0
	// AlgorithmContextUIMerge applies `diff.algorithm` when configured,
	// defaulting to Histogram otherwise.
	AlgorithmContextUIMerge MergeContentAlgorithmContext = 1
	// AlgorithmContextMergeFile retains Myers regardless of `diff.algorithm`.
	AlgorithmContextMergeFile MergeContentAlgorithmContext = 2
)

// Valid reports whether c is a defined [MergeContentAlgorithmContext].
func (c MergeContentAlgorithmContext) Valid() bool {
	return c <= AlgorithmContextMergeFile
}

// String returns the canonical name of c.
func (c MergeContentAlgorithmContext) String() string {
	switch c {
	case AlgorithmContextBasicTree:
		return "basic-tree"
	case AlgorithmContextUIMerge:
		return "ui-merge"
	case AlgorithmContextMergeFile:
		return "merge-file"
	default:
		return fmt.Sprintf("MergeContentAlgorithmContext(%d)", uint8(c))
	}
}

// MergeDriverConfig holds the resolved configuration settings for one named
// `merge.<name>.*` low-level content merge driver.
type MergeDriverConfig struct {
	Name         string
	Description  string
	Command      string
	HasCommand   bool
	Recursive    string
	HasRecursive bool
	Origin       config.Origin
}

// MergeContentConfigBundle holds resolved content-merge configuration settings
// from `merge.default`, `merge.conflictStyle`, `diff.algorithm`, and
// `merge.<name>.{name,driver,recursive}`.
type MergeContentConfigBundle struct {
	DefaultDriver          string
	ConflictStyle          mergetext.ConflictStyle
	HasConflictStyle       bool
	ConfiguredAlgorithm    lines.Algorithm
	HasConfiguredAlgorithm bool
	Drivers                []MergeDriverConfig
}

// TranslateMergeContentConfig translates `merge.default`,
// `merge.conflictStyle`, `diff.algorithm`, and
// `merge.<name>.{name,driver,recursive}` from view in configuration order.
func TranslateMergeContentConfig(view *config.View) (MergeContentConfigBundle, error) {
	out := MergeContentConfigBundle{
		ConflictStyle: mergetext.StyleMerge,
	}
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "default"), config.SelectAllValues()); err != nil {
		return MergeContentConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return MergeContentConfigBundle{}, sErr
		}
		out.DefaultDriver = val
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "conflictStyle"), config.SelectAllValues()); err != nil {
		return MergeContentConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return MergeContentConfigBundle{}, sErr
		}
		style, valid := mergetext.ParseConflictStyle(val)
		if !valid {
			return MergeContentConfigBundle{}, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "unknown merge.conflictStyle (want merge, diff3, or zdiff3)",
			}
		}
		out.ConflictStyle = style
		out.HasConflictStyle = true
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "algorithm"), config.SelectAllValues()); err != nil {
		return MergeContentConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return MergeContentConfigBundle{}, sErr
		}
		alg, valid := ParseAlgorithmName(val)
		if !valid {
			return MergeContentConfigBundle{}, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "unknown diff.algorithm (want myers, minimal, patience, or histogram)",
			}
		}
		out.ConfiguredAlgorithm = alg
		out.HasConfiguredAlgorithm = true
	}

	entries, _ := view.Entries()
	byName := make(map[string]*MergeDriverConfig)
	var names []string
	ensure := func(name string) *MergeDriverConfig {
		cfg, exists := byName[name]
		if !exists {
			cfg = &MergeDriverConfig{Name: name}
			byName[name] = cfg
			names = append(names, name)
		}
		return cfg
	}

	for _, entry := range entries {
		if entry.Key.Section() != "merge" || !entry.Key.HasSubsection() {
			continue
		}
		drvName := entry.Key.Subsection()
		switch entry.Key.Name() {
		case "name":
			val, sErr := entry.StringValue()
			if sErr != nil {
				return MergeContentConfigBundle{}, sErr
			}
			cfg := ensure(drvName)
			cfg.Description = val
			if !cfg.HasCommand {
				cfg.Origin = entry.Origin
			}
		case "driver":
			val, sErr := entry.StringValue()
			if sErr != nil {
				return MergeContentConfigBundle{}, sErr
			}
			cfg := ensure(drvName)
			cfg.Command = val
			cfg.HasCommand = true
			cfg.Origin = entry.Origin
		case "recursive":
			val, sErr := entry.StringValue()
			if sErr != nil {
				return MergeContentConfigBundle{}, sErr
			}
			cfg := ensure(drvName)
			cfg.Recursive = val
			cfg.HasRecursive = true
			if !cfg.HasCommand {
				cfg.Origin = entry.Origin
			}
		}
	}

	if len(names) > 0 {
		out.Drivers = make([]MergeDriverConfig, 0, len(names))
		for _, n := range names {
			out.Drivers = append(out.Drivers, *byName[n])
		}
	}
	return out, nil
}

// BuildMergeContentOptionsRequest configures [BuildMergeContentOptions].
type BuildMergeContentOptionsRequest struct {
	Bundle              MergeContentConfigBundle
	Context             MergeContentAlgorithmContext
	Profile             mergetext.Profile
	ExplicitAlgorithm   lines.Algorithm
	ExplicitStyle       opt.Val[mergetext.ConflictStyle]
	CallerDrivers       []mergetext.NamedDriver
	Attributes          attr.Reader
	Authorizer          host.ProgramAuthorizer
	Runner              host.ProgramRunner
	ShellProgram        string
	WorkingDir          string
	Env                 []string
	TempDir             string
	SkipExternalDrivers bool
	Events              MergeCommandDriverEventSink
}

// BuildMergeContentOptions constructs typed [mergetext.Options] from req,
// wiring `merge.default`, `merge.conflictStyle`, algorithm context rules,
// configured `%O %A %B` command drivers (marking drivers lacking `.driver` with
// `MissingCommand: true`), caller-supplied in-process drivers, and optional
// [attr.Reader] evaluation.
func BuildMergeContentOptions(req BuildMergeContentOptionsRequest) (mergetext.Options, error) {
	if !req.Context.Valid() {
		return mergetext.Options{}, &InvalidMergeConfigError{
			Reason: fmt.Sprintf("invalid MergeContentAlgorithmContext %v", req.Context),
		}
	}
	if !req.Profile.Valid() {
		return mergetext.Options{}, &InvalidMergeConfigError{
			Reason: fmt.Sprintf("invalid mergetext.Profile %v", req.Profile),
		}
	}

	opts := mergetext.DefaultOptions()
	opts.Profile = req.Profile

	switch {
	case req.ExplicitAlgorithm != nil:
		opts.Algorithm = req.ExplicitAlgorithm
	case req.Context == AlgorithmContextMergeFile:
		opts.Algorithm = lines.Myers()
	case req.Context == AlgorithmContextUIMerge && req.Bundle.HasConfiguredAlgorithm && req.Bundle.ConfiguredAlgorithm != nil:
		opts.Algorithm = req.Bundle.ConfiguredAlgorithm
	default:
		opts.Algorithm = lines.Histogram()
	}

	if st, ok := req.ExplicitStyle.Get(); ok {
		opts.Style = st
	} else if req.Bundle.HasConflictStyle {
		opts.Style = req.Bundle.ConflictStyle
	}

	callerByName := make(map[string]mergetext.NamedDriver, len(req.CallerDrivers))
	for _, cd := range req.CallerDrivers {
		callerByName[cd.Name] = cd
	}

	var named []mergetext.NamedDriver
	seen := make(map[string]struct{}, len(req.Bundle.Drivers)+len(req.CallerDrivers))
	for _, cd := range req.CallerDrivers {
		named = append(named, cd)
		seen[cd.Name] = struct{}{}
	}
	for _, cfg := range req.Bundle.Drivers {
		if _, overridden := callerByName[cfg.Name]; overridden {
			continue
		}
		seen[cfg.Name] = struct{}{}
		var recOpt opt.Val[string]
		if cfg.HasRecursive {
			recOpt = opt.Of(cfg.Recursive)
		}
		if !cfg.HasCommand {
			named = append(named, mergetext.NamedDriver{
				Name:           cfg.Name,
				Description:    cfg.Description,
				Recursive:      recOpt,
				MissingCommand: true,
			})
			continue
		}
		drv := NewMergeCommandDriver(MergeCommandDriverOptions{
			Name:         cfg.Name,
			Command:      cfg.Command,
			Origin:       cfg.Origin,
			Authorizer:   req.Authorizer,
			Runner:       req.Runner,
			ShellProgram: req.ShellProgram,
			WorkingDir:   req.WorkingDir,
			Env:          slices.Clone(req.Env),
			TempDir:      req.TempDir,
			Skip:         req.SkipExternalDrivers,
			Events:       req.Events,
		})
		named = append(named, mergetext.NamedDriver{
			Name:        cfg.Name,
			Description: cfg.Description,
			Driver:      drv,
			Recursive:   recOpt,
		})
	}

	drvSet, err := mergetext.DefaultDriverSet(named...)
	if err != nil {
		return mergetext.Options{}, err
	}
	opts.Drivers = drvSet
	opts.Selector = mergetext.DefaultSelector(req.Bundle.DefaultDriver)
	if req.Attributes != nil {
		opts.Attributes = NewMergeAttributeResolver(req.Attributes)
	}
	return opts, nil
}

// NewMergeAttributeResolver adapts an [attr.Reader] (`merge` and
// `conflict-marker-size` attributes) to [mergetext.AttributeResolver]. It
// panics if reader is nil.
func NewMergeAttributeResolver(reader attr.Reader) mergetext.AttributeResolver {
	if reader == nil {
		panic("config/repo: nil attr.Reader in NewMergeAttributeResolver is misuse")
	}
	return mergetext.AttributeResolverFunc(func(ctx context.Context, path string) (mergetext.PathAttributes, error) {
		states, err := reader.CheckAttrs(ctx, path, []string{"merge", "conflict-marker-size"})
		if err != nil {
			return mergetext.PathAttributes{}, err
		}
		var out mergetext.PathAttributes
		if len(states) >= 1 {
			switch states[0].Mode() {
			case attr.Unspecified:
				out.Merge = mergetext.UnspecifiedMergeAttr()
			case attr.Set:
				out.Merge = mergetext.SetMergeAttr()
			case attr.Unset:
				out.Merge = mergetext.UnsetMergeAttr()
			case attr.Value:
				out.Merge = mergetext.ValueMergeAttr(states[0].Value())
			}
		}
		if len(states) >= 2 && states[1].Mode() == attr.Value {
			size, notice := mergetext.ParseMarkerSizeAttribute(path, states[1].Value())
			out.MarkerSize = size
			if notice != nil {
				out.MarkerSizeNotice = *notice
				out.HasMarkerSizeNotice = true
			}
		}
		return out, nil
	})
}

// MergeTreeConfigBundle holds resolved tree- and commit-merge configuration
// settings from `merge.renames`/`diff.renames`,
// `merge.renameLimit`/`diff.renameLimit`, `merge.directoryRenames`,
// `merge.renormalize`, `core.abbrev`, and content merge keys.
type MergeTreeConfigBundle struct {
	DetectRenames    bool
	RenameLimit      int
	DirectoryRenames merge.DirectoryRenamePolicy
	Renormalize      bool
	BaseAbbrevLen    int
	Abbreviator      object.IDAbbreviator
	Content          MergeContentConfigBundle
}

func parseRenameConfigEntry(entry config.Entry) (bool, error) {
	mode, err := parseRenamesSetting(entry, entry.Key.String())
	if err != nil {
		return false, err
	}
	return mode != diff.DetectNone, nil
}

// TranslateMergeTreeConfig translates `merge.renames` over `diff.renames`,
// `merge.renameLimit` over `diff.renameLimit`, `merge.directoryRenames`,
// `merge.renormalize`, `core.abbrev`, and [TranslateMergeContentConfig] from
// view.
func TranslateMergeTreeConfig(
	view *config.View,
	resolver object.PrefixResolver,
	approxObjectCount uint64,
	format object.Format,
) (MergeTreeConfigBundle, error) {
	if !format.Valid() {
		format = object.SHA1
	}
	contentBundle, err := TranslateMergeContentConfig(view)
	if err != nil {
		return MergeTreeConfigBundle{}, err
	}
	abbreviator, effAbbrev, _, err := TranslateAbbrevConfig(view, resolver, approxObjectCount, format)
	if err != nil {
		return MergeTreeConfigBundle{}, err
	}
	baseAbbrevLen := 7
	if effAbbrev == format.HexSize() {
		baseAbbrevLen = 0
	} else if effAbbrev >= object.MinAbbrevLen {
		baseAbbrevLen = effAbbrev
	}

	out := MergeTreeConfigBundle{
		DetectRenames:    true,
		RenameLimit:      diff.DefaultMergeRenameLimit,
		DirectoryRenames: merge.DirectoryRenamesConflict,
		BaseAbbrevLen:    baseAbbrevLen,
		Abbreviator:      abbreviator,
		Content:          contentBundle,
	}
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "renames"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		v, pErr := parseRenameConfigEntry(entry)
		if pErr != nil {
			return MergeTreeConfigBundle{}, pErr
		}
		out.DetectRenames = v
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "renames"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		v, pErr := parseRenameConfigEntry(entry)
		if pErr != nil {
			return MergeTreeConfigBundle{}, pErr
		}
		out.DetectRenames = v
	}

	rawLimit := int32(-1)
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "renameLimit"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		v, cErr := entry.Int32()
		if cErr != nil {
			return MergeTreeConfigBundle{}, cErr
		}
		rawLimit = v
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "renameLimit"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		v, cErr := entry.Int32()
		if cErr != nil {
			return MergeTreeConfigBundle{}, cErr
		}
		rawLimit = v
	}
	if rawLimit > 0 {
		out.RenameLimit = int(rawLimit)
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "directoryRenames"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		if entry.Valueless {
			out.DirectoryRenames = merge.DirectoryRenamesTrue
		} else if b, bOK := config.ParseBool(entry.Value, false); bOK {
			if b {
				out.DirectoryRenames = merge.DirectoryRenamesTrue
			} else {
				out.DirectoryRenames = merge.DirectoryRenamesFalse
			}
		} else if strings.EqualFold(entry.Value, "conflict") {
			out.DirectoryRenames = merge.DirectoryRenamesConflict
		} else {
			// Retain the conflict default for unknown string values.
			out.DirectoryRenames = merge.DirectoryRenamesConflict
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "renormalize"), config.SelectAllValues()); err != nil {
		return MergeTreeConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return MergeTreeConfigBundle{}, bErr
		}
		out.Renormalize = b
	}

	return out, nil
}

// BuildCommitMergeOptions constructs [merge.CommitMergeOptions] from b and
// optional content-driver dependencies.
func BuildCommitMergeOptions(b MergeTreeConfigBundle, contentReq BuildMergeContentOptionsRequest) (merge.CommitMergeOptions, error) {
	contentReq.Bundle = b.Content
	contentReq.Profile = mergetext.ProfileTree
	contentOpts, err := BuildMergeContentOptions(contentReq)
	if err != nil {
		return merge.CommitMergeOptions{}, err
	}
	treeOpts := merge.DefaultTreeOptions()
	treeOpts.DetectRenames = b.DetectRenames
	if !b.DetectRenames {
		treeOpts.SimilarityMinimum = 0
	}
	treeOpts.RenameLimit = b.RenameLimit
	treeOpts.DirectoryRenames = b.DirectoryRenames
	treeOpts.Renormalize = b.Renormalize
	treeOpts.Content = contentOpts
	return merge.CommitMergeOptions{
		Tree:          treeOpts,
		BaseAbbrevLen: b.BaseAbbrevLen,
	}, nil
}

// ResolveBaseAbbrevs resolves collision-disambiguated unique prefix lengths via
// `b.Abbreviator` for each non-zero object ID in ids, suitable for populating
// [merge.CommitMergeOptions.BaseAbbrevByID].
func ResolveBaseAbbrevs(ctx context.Context, b MergeTreeConfigBundle, ids []object.ID) (map[object.ID]int, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ResolveBaseAbbrevs is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	out := make(map[object.ID]int, len(ids))
	for _, id := range ids {
		if !id.IsSet() || id.IsNull() {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		if b.Abbreviator != nil {
			ab, err := b.Abbreviator.AbbreviateID(ctx, id)
			if err != nil {
				return nil, err
			}
			out[id] = len(ab)
			continue
		}
		width := b.BaseAbbrevLen
		if width <= 0 || width > id.Format().HexSize() {
			width = id.Format().HexSize()
		}
		out[id] = width
	}
	return out, nil
}

// BuildCommitMergeOptionsForCommits constructs [merge.CommitMergeOptions] from
// b and populates [merge.CommitMergeOptions.BaseAbbrevByID] with unique
// abbreviation widths for ids via [ResolveBaseAbbrevs].
func BuildCommitMergeOptionsForCommits(
	ctx context.Context,
	b MergeTreeConfigBundle,
	contentReq BuildMergeContentOptionsRequest,
	ids ...object.ID,
) (merge.CommitMergeOptions, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in BuildCommitMergeOptionsForCommits is misuse")
	}
	opts, err := BuildCommitMergeOptions(b, contentReq)
	if err != nil {
		return merge.CommitMergeOptions{}, err
	}
	abbrevMap, err := ResolveBaseAbbrevs(ctx, b, ids)
	if err != nil {
		return merge.CommitMergeOptions{}, err
	}
	opts.BaseAbbrevByID = abbrevMap
	return opts, nil
}

// SplitBranchMergeOptions splits a `branch.<name>.mergeOptions` command-line
// string using Git's shell-word quoting rules (`'...'`, `"..."`, and `\`
// escapes), rejecting unclosed quotes or trailing backslashes.
func SplitBranchMergeOptions(raw string) ([]string, error) {
	tokens, err := quote.SplitCmdline(raw)
	if err != nil {
		return nil, &InvalidMergeConfigError{
			Value:  raw,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return tokens, nil
}

// TranslateBranchMergeOptions reads and splits
// `branch.<branchShortName>.mergeOptions` from view, extracting any `-X<opt>` /
// `--strategy-option=<opt>` tokens in order.
func TranslateBranchMergeOptions(view *config.View, branchShortName string) ([]string, *config.Origin, error) {
	if view == nil || branchShortName == "" {
		return nil, nil, nil
	}
	key, err := config.NewKey("branch", branchShortName, "mergeOptions")
	if err != nil {
		return nil, nil, &InvalidMergeConfigError{
			Value:  branchShortName,
			Reason: "invalid branch subsection name",
			Cause:  err,
		}
	}
	entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
	if err != nil || !ok {
		return nil, nil, err
	}
	origin := entry.Origin
	val, sErr := entry.StringValue()
	if sErr != nil {
		return nil, &origin, sErr
	}
	words, splitErr := SplitBranchMergeOptions(val)
	if splitErr != nil {
		return nil, &origin, &InvalidMergeConfigError{
			Key:    entry.Key,
			Value:  val,
			Origin: origin,
			Reason: splitErr.Error(),
			Cause:  splitErr,
		}
	}
	var xopts []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		switch {
		case w == "-X" || w == "--strategy-option":
			if i+1 >= len(words) {
				return nil, &origin, &InvalidMergeConfigError{
					Key:    entry.Key,
					Value:  val,
					Origin: origin,
					Reason: fmt.Sprintf("option %q requires a value", w),
				}
			}
			i++
			xopts = append(xopts, words[i])
		case strings.HasPrefix(w, "-X"):
			xopts = append(xopts, strings.TrimPrefix(w, "-X"))
		case strings.HasPrefix(w, "--strategy-option="):
			xopts = append(xopts, strings.TrimPrefix(w, "--strategy-option="))
		}
	}
	return xopts, &origin, nil
}

// ParseStrategyOverrides parses ordered `-X` / `strategy_opts` tokens into
// typed [merge.TreeStrategyOverrides] for strategyName (`ort`, `recursive`, or
// `subtree`), refusing ort-specific options on `resolve` with
// [*merge.InvalidMergeOptionsError] rather than silently applying them.
func ParseStrategyOverrides(strategyName string, xopts []string) (merge.TreeStrategyOverrides, error) {
	return merge.ParseTreeStrategyOverrides(strategyName, merge.TreeStrategyOverrides{}, xopts)
}

// ApplyStrategyOptions applies ordered `-X` / `strategy_opts` tokens onto base
// for strategyName (`ort`, `recursive`, `subtree`, or another strategy),
// refusing ort-specific options on `resolve` with
// [*merge.InvalidMergeOptionsError] rather than silently applying them.
func ApplyStrategyOptions(base merge.TreeOptions, strategyName string, xopts []string) (merge.TreeOptions, error) {
	ov, err := ParseStrategyOverrides(strategyName, xopts)
	if err != nil {
		return merge.TreeOptions{}, err
	}
	return ov.Apply(base)
}

// CommitConfigBundle holds resolved commit-creation configuration settings from
// `i18n.commitEncoding`, `commit.cleanup`, `commit.gpgSign`, `user.signingKey`,
// `gpg.format`, `core.commentString`, and `core.commentChar`.
type CommitConfigBundle struct {
	Encoding       string
	CleanupMode    merge.CleanupMode
	HasCleanupMode bool
	GPGSign        bool
	SigningKey     string
	GPGFormat      string
	CommentPrefix  string
	CommentAuto    bool
}

// TranslateCommitConfig translates `i18n.commitEncoding`, `commit.cleanup`,
// `commit.gpgSign`, `user.signingKey`, `gpg.format`, `core.commentString`, and
// `core.commentChar` from view in configuration order.
func TranslateCommitConfig(view *config.View) (CommitConfigBundle, error) {
	out := CommitConfigBundle{
		CleanupMode:   merge.CleanupDefault,
		CommentPrefix: "#",
		GPGFormat:     "openpgp",
	}
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("i18n", "", "commitEncoding"), config.SelectAllValues()); err != nil {
		return CommitConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return CommitConfigBundle{}, sErr
		}
		out.Encoding = val
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("commit", "", "cleanup"), config.SelectAllValues()); err != nil {
		return CommitConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return CommitConfigBundle{}, sErr
		}
		mode, valid := merge.ParseCleanupMode(val)
		if !valid {
			return CommitConfigBundle{}, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "unknown commit.cleanup mode (want verbatim, whitespace, strip, scissors, or default)",
			}
		}
		out.CleanupMode = mode
		out.HasCleanupMode = true
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("commit", "", "gpgSign"), config.SelectAllValues()); err != nil {
		return CommitConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return CommitConfigBundle{}, bErr
		}
		out.GPGSign = b
	}

	signingKey, gpgFormat, commentPrefix, commentAuto, err := translateSigningAndCommentConfig(view)
	if err != nil {
		return CommitConfigBundle{}, err
	}
	out.SigningKey = signingKey
	out.GPGFormat = gpgFormat
	out.CommentPrefix = commentPrefix
	out.CommentAuto = commentAuto

	return out, nil
}

func translateSigningAndCommentConfig(view *config.View) (signingKey, gpgFormat, commentPrefix string, commentAuto bool, err error) {
	gpgFormat = "openpgp"
	commentPrefix = "#"
	if view == nil {
		return "", gpgFormat, commentPrefix, false, nil
	}
	if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("user", "", "signingKey"), config.SelectAllValues()); lErr != nil {
		return "", "", "", false, lErr
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return "", "", "", false, sErr
		}
		signingKey = val
	}

	if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("gpg", "", "format"), config.SelectAllValues()); lErr != nil {
		return "", "", "", false, lErr
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return "", "", "", false, sErr
		}
		switch val {
		case "openpgp", "x509", "ssh":
			gpgFormat = val
		default:
			return "", "", "", false, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "unknown gpg.format (want openpgp, x509, or ssh)",
			}
		}
	}

	// Process core.commentChar and core.commentString in exact stream order.
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "core" || entry.Key.HasSubsection() {
			continue
		}
		name := entry.Key.Name()
		if name != "commentchar" && name != "commentstring" {
			continue
		}
		val, sErr := entry.StringValue()
		if sErr != nil {
			return "", "", "", false, sErr
		}
		if strings.EqualFold(val, "auto") {
			commentPrefix = "#"
			commentAuto = true
			continue
		}
		if val == "" || strings.IndexByte(val, '\n') >= 0 || strings.IndexByte(val, 0) >= 0 {
			return "", "", "", false, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "comment prefix must be non-empty and must not contain NUL or LF",
				Cause: &merge.InvalidCommitOptionsError{
					Option: entry.Key.String(),
					Value:  val,
					Reason: "comment prefix must be non-empty and must not contain NUL or LF",
				},
			}
		}
		commentPrefix = val
		commentAuto = false
	}
	return signingKey, gpgFormat, commentPrefix, commentAuto, nil
}

// ResolveCommentPrefix resolves the effective commit comment prefix from
// bundle, explicitPrefix (which overrides bundle when non-empty), and message
// (used when `core.commentChar`/`core.commentString` is `"auto"` to pick the
// first candidate in `"#;@!$%^&|:"` absent from line starts in the non-comment
// body of message).
func ResolveCommentPrefix(bundle CommitConfigBundle, explicitPrefix string, message []byte) (string, error) {
	if explicitPrefix != "" {
		if strings.IndexByte(explicitPrefix, '\n') >= 0 || strings.IndexByte(explicitPrefix, 0) >= 0 {
			return "", &merge.InvalidCommitOptionsError{
				Option: "CommentPrefix",
				Value:  explicitPrefix,
				Reason: "comment prefix must not contain NUL or LF",
			}
		}
		return explicitPrefix, nil
	}
	if !bundle.CommentAuto {
		prefix := bundle.CommentPrefix
		if prefix == "" {
			prefix = "#"
		}
		if strings.IndexByte(prefix, '\n') >= 0 || strings.IndexByte(prefix, 0) >= 0 {
			return "", &merge.InvalidCommitOptionsError{
				Option: "CommentPrefix",
				Value:  prefix,
				Reason: "comment prefix must not contain NUL or LF",
			}
		}
		return prefix, nil
	}

	if bytes.IndexByte(message, '#') < 0 {
		return "#", nil
	}
	cutoff := max(0, len(message)-merge.IgnoredLogMessageBytes(message, "#"))
	body := message[:cutoff]
	avail := []byte(autoCommentCandidates)
	markUsed := func(b byte) {
		if idx := bytes.IndexByte(avail, b); idx >= 0 {
			avail[idx] = ' '
		}
	}
	if len(body) > 0 {
		markUsed(body[0])
	}
	for i := 0; i+1 < len(body); i++ {
		if body[i] == '\n' || body[i] == '\r' {
			markUsed(body[i+1])
		}
	}
	for _, c := range avail {
		if c != ' ' {
			return string(c), nil
		}
	}
	return "", &merge.InvalidCommitOptionsError{
		Option: "CommentPrefix",
		Value:  "auto",
		Reason: "unable to select a comment character not already beginning a line in the commit message",
	}
}

// AdaptMergeIdentityResolver bridges an [IdentityResolver] (such as
// [LikeGitIdentityResolver]) to [merge.IdentityResolver], preserving
// [*merge.NoIdentityError] when identity resolution fails. It panics if
// resolver is nil.
func AdaptMergeIdentityResolver(resolver IdentityResolver, clock object.Clock) merge.IdentityResolver {
	if resolver == nil {
		panic("config/repo: nil IdentityResolver in AdaptMergeIdentityResolver is misuse")
	}
	return merge.IdentityResolverFunc(func(ctx context.Context, role merge.IdentityRole) (merge.Actor, error) {
		var cfgRole IdentityRole
		switch role {
		case merge.IdentityAuthor:
			cfgRole = RoleAuthor
		case merge.IdentityTagger:
			cfgRole = RoleTagger
		case merge.IdentityReflog:
			cfgRole = RoleReflog
		default:
			cfgRole = RoleCommitter
		}
		var when time.Time
		if clock != nil {
			when = clock.Now()
		}
		ident, err := resolver.ResolveIdentity(IdentityResolveRequest{
			Operation: "merge",
			Role:      cfgRole,
			When:      when,
		})
		if err != nil {
			var nie *NoIdentityError
			if errors.As(err, &nie) && nie != nil {
				return merge.Actor{}, &merge.NoIdentityError{
					Role:   role,
					Reason: nie.Error(),
					Cause:  err,
				}
			}
			return merge.Actor{}, err
		}
		return *merge.ActorFromIdentity(ident), nil
	})
}

// SequenceConfigBundle holds resolved sequence planning and replay settings
// translated from `rebase.*` and `pull.twohead`.
type SequenceConfigBundle struct {
	AbbreviateCommands   bool
	MaxLabelLength       int
	Autosquash           bool
	RebaseMerges         bool
	RebaseCousins        bool
	UpdateRefs           bool
	MissingCommitsCheck  merge.MissingCommitsPolicy
	RescheduleFailedExec bool
	// ForkPointAuto is true by default (or when `rebase.forkPoint = true`) and
	// false when `rebase.forkPoint = false`. Use [SequenceConfigBundle.EffectiveForkPoint]
	// to evaluate the resolved boolean for tracking vs. explicit upstream.
	ForkPointAuto   bool
	TwoHeadStrategy string
}

// EffectiveForkPoint evaluates whether fork-point discovery is active given
// whether upstream came from branch tracking configuration
// (`fromConfiguredUpstream`), `--root`, `--keep-base`, and any explicit caller
// `--fork-point` / `--no-fork-point` override (`explicit`).
func (b SequenceConfigBundle) EffectiveForkPoint(
	fromConfiguredUpstream bool,
	root bool,
	keepBase bool,
	explicit opt.Toggle,
) bool {
	if v, ok := explicit.Get(); ok {
		return v
	}
	if root || keepBase || !fromConfiguredUpstream {
		return false
	}
	return b.ForkPointAuto
}

// TranslateSequenceConfig translates `rebase.abbreviateCommands`,
// `rebase.maxLabelLength`, `rebase.autoSquash`, `rebase.rebaseMerges`,
// `rebase.updateRefs`, `rebase.missingCommitsCheck`,
// `rebase.rescheduleFailedExec`, `rebase.forkPoint`, and `pull.twohead` from
// view.
func TranslateSequenceConfig(view *config.View) (SequenceConfigBundle, error) {
	out := SequenceConfigBundle{
		MaxLabelLength:      merge.DefaultMaxLabelLength,
		MissingCommitsCheck: merge.MissingIgnore,
		ForkPointAuto:       true,
		TwoHeadStrategy:     merge.StrategyNameOrt,
	}
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "abbreviateCommands"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return SequenceConfigBundle{}, bErr
		}
		out.AbbreviateCommands = b
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "maxLabelLength"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		v, cErr := entry.Int32()
		if cErr != nil {
			return SequenceConfigBundle{}, cErr
		}
		if v <= 0 {
			return SequenceConfigBundle{}, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  entry.Value,
				Origin: entry.Origin,
				Reason: "rebase.maxLabelLength must be positive",
			}
		}
		out.MaxLabelLength = int(v)
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "autoSquash"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return SequenceConfigBundle{}, bErr
		}
		out.Autosquash = b
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "rebaseMerges"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		if entry.Valueless {
			out.RebaseMerges = true
			out.RebaseCousins = false
		} else if b, bOK := config.ParseBool(entry.Value, false); bOK {
			out.RebaseMerges = b
			out.RebaseCousins = false
		} else {
			switch entry.Value {
			case "":
				out.RebaseMerges = true
				out.RebaseCousins = false
			case "no-rebase-cousins":
				out.RebaseMerges = true
				out.RebaseCousins = false
			case "rebase-cousins":
				out.RebaseMerges = true
				out.RebaseCousins = true
			default:
				return SequenceConfigBundle{}, &InvalidMergeConfigError{
					Key:    entry.Key,
					Value:  entry.Value,
					Origin: entry.Origin,
					Reason: "unknown rebase.rebaseMerges value (want boolean, no-rebase-cousins, or rebase-cousins)",
				}
			}
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "updateRefs"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return SequenceConfigBundle{}, bErr
		}
		out.UpdateRefs = b
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "missingCommitsCheck"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return SequenceConfigBundle{}, sErr
		}
		switch strings.ToLower(val) {
		case "", "ignore":
			out.MissingCommitsCheck = merge.MissingIgnore
		case "warn":
			out.MissingCommitsCheck = merge.MissingWarn
		case "error":
			out.MissingCommitsCheck = merge.MissingError
		default:
			return SequenceConfigBundle{}, &InvalidMergeConfigError{
				Key:    entry.Key,
				Value:  val,
				Origin: entry.Origin,
				Reason: "unknown rebase.missingCommitsCheck level (want ignore, warn, or error)",
			}
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "rescheduleFailedExec"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return SequenceConfigBundle{}, bErr
		}
		out.RescheduleFailedExec = b
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rebase", "", "forkPoint"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return SequenceConfigBundle{}, bErr
		}
		out.ForkPointAuto = b
	}

	if entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("pull", "", "twohead"), config.SelectAllValues()); err != nil {
		return SequenceConfigBundle{}, err
	} else if len(entries) > 0 {
		// pull.twohead may be multi-valued; native sequencer inspects the first entry's first space-delimited token.
		val, sErr := entries[0].StringValue()
		if sErr != nil {
			return SequenceConfigBundle{}, sErr
		}
		first := val
		if sp := strings.IndexByte(first, ' '); sp >= 0 {
			first = first[:sp]
		}
		first = strings.TrimSpace(first)
		if first != "" {
			out.TwoHeadStrategy = first
		}
	}

	return out, nil
}
