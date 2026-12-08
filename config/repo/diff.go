package repo

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/rules/driver"
)

// Default line-diff and patch configuration constants.
const (
	DefaultDiffContextLines       = 3
	DefaultDiffInterHunkLines     = 0
	DefaultDiffIndentHeuristic    = true
	DefaultBigFileThreshold       = uint64(512 * 1024 * 1024)
	DefaultLooseBinaryCompression = 1
)

// ParseAlgorithmName parses a line-diff algorithm name (`myers`/`default`,
// `minimal`, `patience`, `histogram`, case-insensitive).
func ParseAlgorithmName(name string) (lines.Algorithm, bool) {
	switch strings.ToLower(name) {
	case "myers", "default":
		return lines.Myers(), true
	case "minimal":
		return lines.Minimal(), true
	case "patience":
		return lines.Patience(), true
	case "histogram":
		return lines.Histogram(), true
	default:
		return nil, false
	}
}

func parseConfigAlgorithm(entry config.Entry) (lines.Algorithm, error) {
	val, err := entry.StringValue()
	if err != nil {
		return nil, err
	}
	alg, ok := ParseAlgorithmName(val)
	if !ok {
		return nil, &config.ConversionError{
			Key:    entry.Key,
			Type:   "diff.algorithm",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("unknown value %q for %s", val, entry.Key.String()),
		}
	}
	return alg, nil
}

// LineDiffConfigBundle holds the resolved line-diff and binary threshold
// settings translated from `diff.*` and `core.bigFileThreshold`.
type LineDiffConfigBundle struct {
	// ContextLines is the resolved context count from `diff.context` (default 3).
	ContextLines int
	// InterHunkLines is the resolved inter-hunk context count from
	// `diff.interHunkContext` (default 0).
	InterHunkLines int
	// IndentHeuristic is the resolved indent heuristic setting from
	// `diff.indentHeuristic` (default true).
	IndentHeuristic bool
	// BigFileThreshold is the resolved large-file threshold in bytes from
	// `core.bigFileThreshold` (default 512 MiB).
	BigFileThreshold uint64
	// ConfiguredAlgorithm is the configured line-diff algorithm from
	// `diff.algorithm` (default [lines.Myers]).
	ConfiguredAlgorithm lines.Algorithm
}

// PatchLineOptions returns a [lines.Options] configured from b.
func (b LineDiffConfigBundle) PatchLineOptions() lines.Options {
	opts := lines.DefaultOptions()
	if b.ConfiguredAlgorithm != nil {
		opts.Algorithm = b.ConfiguredAlgorithm
	}
	opts.ContextLines = b.ContextLines
	opts.InterHunkContextLines = b.InterHunkLines
	opts.IndentHeuristic = b.IndentHeuristic
	return opts
}

// TranslateLineDiffConfig translates `diff.context`, `diff.interHunkContext`,
// `diff.algorithm`, `diff.indentHeuristic`, and `core.bigFileThreshold` from
// view.
func TranslateLineDiffConfig(view *config.View) (LineDiffConfigBundle, error) {
	ctxLines := DefaultDiffContextLines
	interLines := DefaultDiffInterHunkLines
	indentHeuristic := DefaultDiffIndentHeuristic
	bigFileThreshold := DefaultBigFileThreshold
	configuredAlg := lines.Myers()

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "context"), config.SelectAllValues()); err != nil {
			return LineDiffConfigBundle{}, err
		} else if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return LineDiffConfigBundle{}, convErr
			}
			if v < 0 {
				return LineDiffConfigBundle{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.context",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("diff.context %d must be non-negative", v),
				}
			}
			ctxLines = int(v)
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "interHunkContext"), config.SelectAllValues()); err != nil {
			return LineDiffConfigBundle{}, err
		} else if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return LineDiffConfigBundle{}, convErr
			}
			if v < 0 {
				return LineDiffConfigBundle{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.interHunkContext",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("diff.interHunkContext %d must be non-negative", v),
				}
			}
			interLines = int(v)
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "indentHeuristic"), config.SelectAllValues()); err != nil {
			return LineDiffConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return LineDiffConfigBundle{}, convErr
			}
			indentHeuristic = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "algorithm"), config.SelectAllValues()); err != nil {
			return LineDiffConfigBundle{}, err
		} else if ok {
			alg, convErr := parseConfigAlgorithm(entry)
			if convErr != nil {
				return LineDiffConfigBundle{}, convErr
			}
			configuredAlg = alg
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "bigFileThreshold"), config.SelectAllValues()); err != nil {
			return LineDiffConfigBundle{}, err
		} else if ok {
			u, convErr := entry.Uint64()
			if convErr != nil {
				return LineDiffConfigBundle{}, convErr
			}
			bigFileThreshold = u
		}
	}

	return LineDiffConfigBundle{
		ContextLines:        ctxLines,
		InterHunkLines:      interLines,
		IndentHeuristic:     indentHeuristic,
		BigFileThreshold:    bigFileThreshold,
		ConfiguredAlgorithm: configuredAlg,
	}, nil
}

// PatchRenderConfigInput supplies format context for
// [TranslatePatchRenderConfig].
type PatchRenderConfigInput struct {
	// FormatPatch indicates `git format-patch` mode: `diff.noPrefix`,
	// `diff.mnemonicPrefix`, `diff.srcPrefix`, and `diff.dstPrefix` are ignored,
	// and `format.noPrefix` controls the default empty-prefix setting.
	FormatPatch bool
	// MnemonicSrcPrefix and MnemonicDstPrefix supply the mnemonic prefix pair
	// when `diff.mnemonicPrefix` is active (defaulting to `"a/"` and `"b/"`
	// when empty, or e.g. `"i/"` and `"w/"` for worktree diffs).
	MnemonicSrcPrefix string
	MnemonicDstPrefix string
}

// TranslatePatchRenderConfig translates `core.quotePath`, `diff.noPrefix`,
// `format.noPrefix`, `diff.mnemonicPrefix`, `diff.srcPrefix`, `diff.dstPrefix`,
// and `diff.suppressBlankEmpty` into [patch.RenderOptions] and the resolved
// `QuotePath` flag.
func TranslatePatchRenderConfig(
	view *config.View,
	input PatchRenderConfigInput,
) (patch.RenderOptions, bool, error) {
	quotePath := true
	suppressBlankEmpty := false
	srcPrefix := patch.DefaultSrcPrefix
	dstPrefix := patch.DefaultDstPrefix
	noPrefix := false
	mnemonicPrefix := false

	mnemonicSrc := input.MnemonicSrcPrefix
	if mnemonicSrc == "" {
		mnemonicSrc = patch.DefaultSrcPrefix
	}
	mnemonicDst := input.MnemonicDstPrefix
	if mnemonicDst == "" {
		mnemonicDst = patch.DefaultDstPrefix
	}

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "quotePath"), config.SelectAllValues()); err != nil {
			return patch.RenderOptions{}, false, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return patch.RenderOptions{}, false, convErr
			}
			quotePath = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "suppressBlankEmpty"), config.SelectAllValues()); err != nil {
			return patch.RenderOptions{}, false, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return patch.RenderOptions{}, false, convErr
			}
			suppressBlankEmpty = b
		}

		if input.FormatPatch {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("format", "", "noPrefix"), config.SelectAllValues()); err != nil {
				return patch.RenderOptions{}, false, err
			} else if ok {
				b, convErr := entry.Bool()
				if convErr != nil {
					return patch.RenderOptions{}, false, convErr
				}
				noPrefix = b
			}
		} else {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "noPrefix"), config.SelectAllValues()); err != nil {
				return patch.RenderOptions{}, false, err
			} else if ok {
				b, convErr := entry.Bool()
				if convErr != nil {
					return patch.RenderOptions{}, false, convErr
				}
				noPrefix = b
			}

			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "mnemonicPrefix"), config.SelectAllValues()); err != nil {
				return patch.RenderOptions{}, false, err
			} else if ok {
				b, convErr := entry.Bool()
				if convErr != nil {
					return patch.RenderOptions{}, false, convErr
				}
				mnemonicPrefix = b
			}

			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "srcPrefix"), config.SelectAllValues()); err != nil {
				return patch.RenderOptions{}, false, err
			} else if ok {
				s, convErr := entry.StringValue()
				if convErr != nil {
					return patch.RenderOptions{}, false, convErr
				}
				srcPrefix = s
			}

			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "dstPrefix"), config.SelectAllValues()); err != nil {
				return patch.RenderOptions{}, false, err
			} else if ok {
				s, convErr := entry.StringValue()
				if convErr != nil {
					return patch.RenderOptions{}, false, convErr
				}
				dstPrefix = s
			}
		}
	}

	if noPrefix {
		srcPrefix = ""
		dstPrefix = ""
	} else if mnemonicPrefix {
		srcPrefix = mnemonicSrc
		dstPrefix = mnemonicDst
	}

	ro := patch.DefaultRenderOptions()
	ro.SrcPrefix = srcPrefix
	ro.DstPrefix = dstPrefix
	ro.QuotePath = quotePath
	ro.SuppressBlankEmpty = suppressBlankEmpty
	return ro, quotePath, nil
}

// TranslateBinaryCompressionConfig translates `core.looseCompression` (checked
// first) and `core.compression` (fallback, default `1`) into a zlib compression
// level in `-1..9`.
func TranslateBinaryCompressionConfig(view *config.View) (int, *config.Origin, error) {
	if view == nil {
		return DefaultLooseBinaryCompression, nil, nil
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "looseCompression"), config.SelectAllValues()); err != nil {
		return 0, nil, err
	} else if ok {
		origin := entry.Origin
		lvl, convErr := parseCompressionLevel(entry)
		if convErr != nil {
			return 0, &origin, convErr
		}
		return lvl, &origin, nil
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "compression"), config.SelectAllValues()); err != nil {
		return 0, nil, err
	} else if ok {
		origin := entry.Origin
		lvl, convErr := parseCompressionLevel(entry)
		if convErr != nil {
			return 0, &origin, convErr
		}
		return lvl, &origin, nil
	}
	return DefaultLooseBinaryCompression, nil, nil
}

func parseCompressionLevel(entry config.Entry) (int, error) {
	v, err := entry.Int64()
	if err != nil {
		return 0, err
	}
	if v < -1 || v > 9 {
		return 0, &config.ConversionError{
			Key:    entry.Key,
			Type:   entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("compression level %d out of range [-1, 9]", v),
		}
	}
	return int(v), nil
}

// TranslateDiffDriversConfig translates `diff.<driver>.funcname`,
// `diff.<driver>.xfuncname`, `diff.<driver>.binary`, `diff.<driver>.textconv`,
// `diff.<driver>.cachetextconv`, and `diff.<driver>.algorithm` from view.
//
// When `<driver>` matches a built-in driver in [driver.BuiltinDriver], the
// built-in definition is cloned before applying configured overrides.
func TranslateDiffDriversConfig(view *config.View) (map[string]driver.Driver, error) {
	out := make(map[string]driver.Driver)
	if view == nil {
		return out, nil
	}
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "diff" || !entry.Key.HasSubsection() {
			continue
		}
		drvName := entry.Key.Subsection()
		varName := entry.Key.Name()

		switch varName {
		case "funcname", "xfuncname", "binary", "textconv", "cachetextconv", "algorithm":
		default:
			continue
		}

		drv, exists := out[drvName]
		if !exists {
			if builtin, ok := driver.BuiltinDriver(drvName); ok {
				drv = builtin
			} else {
				drv = driver.Driver{
					Name:   drvName,
					Binary: diff.BinaryAuto,
				}
			}
		}

		switch varName {
		case "funcname":
			val, convErr := entry.StringValue()
			if convErr != nil {
				return nil, convErr
			}
			drv.Funcname = content.FuncnamePattern{
				Pattern:         val,
				Dialect:         regex.DialectBRE,
				CaseInsensitive: false,
			}
		case "xfuncname":
			val, convErr := entry.StringValue()
			if convErr != nil {
				return nil, convErr
			}
			drv.Funcname = content.FuncnamePattern{
				Pattern:         val,
				Dialect:         regex.DialectERE,
				CaseInsensitive: false,
			}
		case "binary":
			mode, convErr := parseDriverBinaryTristate(entry)
			if convErr != nil {
				return nil, convErr
			}
			drv.Binary = mode
		case "textconv":
			val, convErr := entry.StringValue()
			if convErr != nil {
				return nil, convErr
			}
			if val == "" {
				return nil, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.<driver>.textconv",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("%s must not be empty", entry.Key.String()),
				}
			}
			drv.TextconvCommand = val
		case "cachetextconv":
			b, convErr := entry.Bool()
			if convErr != nil {
				return nil, convErr
			}
			drv.CacheTextconv = b
		case "algorithm":
			alg, convErr := parseConfigAlgorithm(entry)
			if convErr != nil {
				return nil, convErr
			}
			drv.Algorithm = alg
		}
		out[drvName] = drv
	}
	return out, nil
}

func parseDriverBinaryTristate(entry config.Entry) (diff.BinaryMode, error) {
	if !entry.Valueless && strings.EqualFold(entry.Value, "auto") {
		return diff.BinaryAuto, nil
	}
	b, err := entry.Bool()
	if err != nil {
		return diff.BinaryAuto, err
	}
	if b {
		return diff.BinaryBinary, nil
	}
	return diff.BinaryText, nil
}

// ParseDirstatParams parses one or more comma-separated `--dirstat` /
// `diff.dirstat` parameter lists over base in order, where later items override
// earlier ones and only the first fractional digit of a cut-off percentage is
// used.
func ParseDirstatParams(base content.DirstatOptions, paramLists ...string) (content.DirstatOptions, error) {
	out := base
	if err := content.ValidateDirstatOptions(out); err != nil {
		return content.DirstatOptions{}, err
	}

	for _, list := range paramLists {
		if list == "" {
			continue
		}
		items := strings.Split(list, ",")
		for _, item := range items {
			switch item {
			case "changes":
				out.Mode = content.DirstatChanges
			case "lines":
				out.Mode = content.DirstatLines
			case "files":
				out.Mode = content.DirstatFiles
			case "noncumulative":
				out.Cumulative = false
			case "cumulative":
				out.Cumulative = true
			default:
				if len(item) > 0 && item[0] >= '0' && item[0] <= '9' {
					permille, ok := parseDirstatCutoffPermille(item)
					if !ok {
						return content.DirstatOptions{}, &content.InvalidStatOptionsError{
							Option: "dirstat",
							Value:  item,
							Reason: fmt.Sprintf("failed to parse dirstat cut-off percentage %q", item),
						}
					}
					out.Permille = permille
				} else {
					return content.DirstatOptions{}, &content.InvalidStatOptionsError{
						Option: "dirstat",
						Value:  item,
						Reason: fmt.Sprintf("unknown dirstat parameter %q", item),
					}
				}
			}
		}
	}
	return out, nil
}

func parseDirstatCutoffPermille(s string) (int, bool) {
	if len(s) == 0 || s[0] < '0' || s[0] > '9' {
		return 0, false
	}
	i := 0
	intVal := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		intVal = intVal*10 + int(s[i]-'0')
		if intVal > 100 {
			return 0, false
		}
		i++
	}
	permille := intVal * 10
	if i < len(s) {
		if s[i] != '.' {
			return 0, false
		}
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		// Only use first fractional digit and ignore any further digits.
		permille += int(s[i] - '0')
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i != len(s) {
			return 0, false
		}
	}
	if permille < 0 || permille > 1000 {
		return 0, false
	}
	return permille, true
}

// TranslateDirstatConfig translates `diff.dirstat` from view into
// [content.DirstatOptions].
func TranslateDirstatConfig(view *config.View) (content.DirstatOptions, *config.Origin, error) {
	opts := content.DefaultDirstatOptions()
	if view == nil {
		return opts, nil, nil
	}
	entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("diff", "", "dirstat"), config.SelectAllValues())
	if err != nil {
		return content.DirstatOptions{}, nil, err
	}
	var origin *config.Origin
	for _, entry := range entries {
		orig := entry.Origin
		origin = &orig
		val, convErr := entry.StringValue()
		if convErr != nil {
			return content.DirstatOptions{}, origin, convErr
		}
		parsed, pErr := ParseDirstatParams(opts, val)
		if pErr != nil {
			return content.DirstatOptions{}, origin, &config.ConversionError{
				Key:    entry.Key,
				Type:   "diff.dirstat",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: pErr.Error(),
			}
		}
		opts = parsed
	}
	return opts, origin, nil
}

// TranslateWhitespaceCheckConfig translates `core.whitespace` from view into a
// [whitespace.Rule].
func TranslateWhitespaceCheckConfig(view *config.View) (whitespace.Rule, *config.Origin, error) {
	rule := whitespace.DefaultRule()
	if view == nil {
		return rule, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "whitespace"), config.SelectAllValues())
	if err != nil || !ok {
		return rule, nil, err
	}
	origin := entry.Origin
	val, convErr := entry.StringValue()
	if convErr != nil {
		return whitespace.Rule{}, &origin, convErr
	}
	parsed, pErr := whitespace.ParseRule(val)
	if pErr != nil {
		return whitespace.Rule{}, &origin, &config.ConversionError{
			Key:    entry.Key,
			Type:   "core.whitespace",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: pErr.Error(),
		}
	}
	return parsed, &origin, nil
}

// TranslateDetectionConfig translates `diff.renames`, `merge.renames`,
// `diff.renameLimit`, and `merge.renameLimit` from view into
// [diff.GitDetectionOptions].
func TranslateDetectionConfig(
	view *config.View,
	isMerge bool,
) (diff.GitDetectionOptions, error) {
	opts := diff.DefaultGitDetectionOptions()
	opts.Mode = diff.DetectRenames
	if isMerge {
		opts.Merge = &diff.MergeDetectionConfig{}
		opts.RenameLimit = diff.DefaultMergeRenameLimit
	}

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "renames"), config.SelectAllValues()); err != nil {
			return diff.GitDetectionOptions{}, err
		} else if ok {
			mode, convErr := parseRenamesSetting(entry, "diff.renames")
			if convErr != nil {
				return diff.GitDetectionOptions{}, convErr
			}
			opts.Mode = mode
		}
		if isMerge {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "renames"), config.SelectAllValues()); err != nil {
				return diff.GitDetectionOptions{}, err
			} else if ok {
				mode, convErr := parseRenamesSetting(entry, "merge.renames")
				if convErr != nil {
					return diff.GitDetectionOptions{}, convErr
				}
				opts.Mode = mode
			}
			if opts.Mode == diff.DetectCopies {
				opts.Mode = diff.DetectRenames
			}
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "renameLimit"), config.SelectAllValues()); err != nil {
			return diff.GitDetectionOptions{}, err
		} else if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return diff.GitDetectionOptions{}, convErr
			}
			if !isMerge && v < 0 {
				return diff.GitDetectionOptions{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.renameLimit",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("diff.renameLimit %d must be non-negative", v),
				}
			}
			opts.RenameLimit = int(v)
		}
		if isMerge {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("merge", "", "renameLimit"), config.SelectAllValues()); err != nil {
				return diff.GitDetectionOptions{}, err
			} else if ok {
				v, convErr := entry.Int32()
				if convErr != nil {
					return diff.GitDetectionOptions{}, convErr
				}
				opts.RenameLimit = int(v)
			}
			if opts.RenameLimit <= 0 {
				opts.RenameLimit = diff.DefaultMergeRenameLimit
			}
		}
	}

	return opts, nil
}

func parseRenamesSetting(entry config.Entry, keyType string) (diff.DetectionMode, error) {
	if entry.Valueless {
		return diff.DetectRenames, nil
	}
	if strings.EqualFold(entry.Value, "copy") || strings.EqualFold(entry.Value, "copies") {
		return diff.DetectCopies, nil
	}
	b, ok := config.ParseBool(entry.Value, false)
	if !ok {
		return diff.DetectNone, &config.ConversionError{
			Key:    entry.Key,
			Type:   keyType,
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("invalid value %q for %s", entry.Value, keyType),
		}
	}
	if b {
		return diff.DetectRenames, nil
	}
	return diff.DetectNone, nil
}
