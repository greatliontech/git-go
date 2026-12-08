package diff

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
)

// DefaultConflictMarkerSize is Git's default conflict marker size (7).
const DefaultConflictMarkerSize = text.DefaultMarkerSize

// ResolveAttrRule resolves a path's "whitespace" gitattribute state over
// defaultRule. A zero defaultRule.TabWidth defaults to
// [whitespace.DefaultTabWidth] (8); any other out-of-range TabWidth or mutually
// exclusive flag combination on defaultRule fails with
// [*whitespace.InvalidRuleError].
func ResolveAttrRule(defaultRule whitespace.Rule, state attr.State) (whitespace.Rule, error) {
	if defaultRule.TabWidth == 0 {
		defaultRule.TabWidth = whitespace.DefaultTabWidth
	}
	if err := whitespace.ValidateRule(defaultRule); err != nil {
		return whitespace.Rule{}, err
	}
	switch state.Mode() {
	case attr.Set:
		return whitespace.Rule{Flags: whitespace.AllSetFlags(), TabWidth: defaultRule.TabWidth}, nil
	case attr.Unset:
		return whitespace.Rule{Flags: 0, TabWidth: defaultRule.TabWidth}, nil
	case attr.Value:
		return whitespace.ParseRule(state.Value())
	default:
		return defaultRule, nil
	}
}

// ResolveConflictMarkerSize parses a `conflict-marker-size` gitattribute value
// in the C locale as a base-10 signed 32-bit integer, falling back to
// DefaultConflictMarkerSize (7) when empty, non-numeric, out of 32-bit range,
// or <= 0.
func ResolveConflictMarkerSize(attrValue string) int {
	size, _ := text.ParseMarkerSizeAttribute("", attrValue)
	return size
}

// FindingKind classifies a --check finding.
type FindingKind uint8

const (
	// FindingConflictMarker reports a leftover conflict marker on an added line.
	FindingConflictMarker FindingKind = iota
	// FindingWhitespace reports a whitespace violation on an added line.
	FindingWhitespace
	// FindingIncompleteLine reports a missing final newline after an added line (`whitespace.IncompleteLine`).
	FindingIncompleteLine
	// FindingBlankAtEOF reports new blank line(s) at EOF (`whitespace.BlankAtEOF`).
	FindingBlankAtEOF
)

// WhitespaceFinding represents one finding produced by CheckWhitespace.
type WhitespaceFinding struct {
	Kind      FindingKind
	Path      string
	Line      int
	Flags     whitespace.Flag
	AddedLine string
}

// CheckResult holds the findings produced by CheckWhitespace and whether any
// finding was reported.
type CheckResult struct {
	Findings  []WhitespaceFinding
	HasErrors bool
}

// WhitespaceRuleFunc resolves the per-path whitespace.Rule and conflict-marker
// size for path over defaultRule and defaultMarkerSize.
type WhitespaceRuleFunc func(ctx context.Context, path string, defaultRule whitespace.Rule, defaultMarkerSize int) (whitespace.Rule, int, error)

// AttrRuleResolver returns a [WhitespaceRuleFunc] that resolves per-path
// `whitespace` and `conflict-marker-size` gitattributes from attrs over
// defaultRule and defaultMarkerSize (returning defaultRule and
// defaultMarkerSize without consulting attributes when attrs is nil).
func AttrRuleResolver(attrs attr.Reader) WhitespaceRuleFunc {
	if fn, ok := attrs.(attr.ReaderFunc); ok && fn == nil {
		attrs = nil
	}
	return func(ctx context.Context, path string, defaultRule whitespace.Rule, defaultMarkerSize int) (whitespace.Rule, int, error) {
		if ctx == nil {
			panic("porcelain/diff: nil context.Context in AttrRuleResolver is misuse")
		}
		r := defaultRule
		if r.TabWidth == 0 {
			r.TabWidth = whitespace.DefaultTabWidth
		}
		if err := whitespace.ValidateRule(r); err != nil {
			return whitespace.Rule{}, 0, &InvalidOptionsError{
				Operation: "AttrRuleResolver",
				Option:    "defaultRule",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if defaultMarkerSize < 0 {
			return whitespace.Rule{}, 0, &InvalidOptionsError{
				Operation: "AttrRuleResolver",
				Option:    "defaultMarkerSize",
				Value:     strconv.Itoa(defaultMarkerSize),
				Reason:    "conflict marker size must be non-negative",
			}
		}
		if err := ctx.Err(); err != nil {
			return whitespace.Rule{}, 0, err
		}
		if attrs == nil || path == "" {
			return r, defaultMarkerSize, nil
		}
		states, err := attr.Check(ctx, attrs, path, "whitespace", "conflict-marker-size")
		if err != nil {
			return whitespace.Rule{}, 0, err
		}
		resolvedWS, err := ResolveAttrRule(r, states[0])
		if err != nil {
			return whitespace.Rule{}, 0, &InvalidOptionsError{
				Operation: "AttrRuleResolver",
				Option:    "whitespace",
				Value:     states[0].Value(),
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		markerSize := defaultMarkerSize
		switch states[1].Mode() {
		case attr.Value:
			markerSize = ResolveConflictMarkerSize(states[1].Value())
		case attr.Set, attr.Unset:
			markerSize = DefaultConflictMarkerSize
		}
		return resolvedWS, markerSize, nil
	}
}

// CheckOptions configures CheckWhitespace (`git diff --check`). Zero values
// disable whitespace flags and conflict-marker checks unless resolved per-path;
// use DefaultCheckOptions for standard Git `--check` defaults.
type CheckOptions struct {
	DefaultRule        whitespace.Rule
	ConflictMarkerSize int
	RuleResolver       WhitespaceRuleFunc
	RelativePrefix     string
	Source             diff.ContentSource
	Content            content.Options
	InboundConverter   diff.InboundConverter
	WorktreeOldSide    bool
	WorktreeNewSide    bool
}

// DefaultCheckOptions returns CheckOptions populated with Git's default
// whitespace rule, default 7-character conflict-marker size, and standard
// content options.
func DefaultCheckOptions() CheckOptions {
	return CheckOptions{
		DefaultRule:        whitespace.DefaultRule(),
		ConflictMarkerSize: DefaultConflictMarkerSize,
		Content:            content.DefaultOptions(),
	}
}

// CheckWhitespace runs Git's `--check` whitespace and conflict-marker check
// across pairs.
func CheckWhitespace(ctx context.Context, pairs []diff.TreeDifference, opts CheckOptions) (CheckResult, error) {
	if ctx == nil {
		panic("porcelain/diff: nil context.Context in CheckWhitespace is misuse")
	}
	if fn, ok := opts.InboundConverter.(diff.InboundConverterFunc); ok && fn == nil {
		opts.InboundConverter = nil
	}
	if fn, ok := opts.Content.BinaryClassifier.(diff.BinaryClassifierFunc); ok && fn == nil {
		opts.Content.BinaryClassifier = nil
	}
	if fn, ok := opts.Content.Profiles.(content.ProfileResolverFunc); ok && fn == nil {
		opts.Content.Profiles = nil
	}

	defaultRule := opts.DefaultRule
	if defaultRule.TabWidth == 0 {
		defaultRule.TabWidth = whitespace.DefaultTabWidth
	}
	if err := whitespace.ValidateRule(defaultRule); err != nil {
		return CheckResult{}, &InvalidOptionsError{
			Operation: "CheckWhitespace",
			Option:    "CheckOptions.DefaultRule",
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if opts.ConflictMarkerSize < 0 {
		return CheckResult{}, &InvalidOptionsError{
			Operation: "CheckWhitespace",
			Option:    "CheckOptions.ConflictMarkerSize",
			Value:     strconv.Itoa(opts.ConflictMarkerSize),
			Reason:    "conflict marker size must be non-negative",
		}
	}
	if err := validateCheckInputs(ctx, pairs, opts.Content, opts.Source); err != nil {
		return CheckResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}

	defaultMarkerSize := opts.ConflictMarkerSize
	maxCmpSize := opts.Content.Lines.MaxComparisonSize

	var findings []WhitespaceFinding
	for _, p := range pairs {
		if err := ctx.Err(); err != nil {
			return CheckResult{}, err
		}
		if p.Status == diff.StatusUnmerged || (!p.Old.Present && !p.New.Present) {
			continue
		}
		// skip a pair whose new side is absent.
		if !p.New.Present {
			continue
		}

		nameA := p.Old.Path
		nameB := p.New.Path
		if nameA == "" {
			nameA = nameB
		}
		other := ""
		if nameB != "" && nameB != nameA {
			other = nameB
		}
		attrPath := other
		if attrPath == "" {
			attrPath = nameA
		}
		if opts.RelativePrefix != "" {
			nameA = diff.StripRelativePrefix(nameA, opts.RelativePrefix)
			if other != "" {
				other = diff.StripRelativePrefix(other, opts.RelativePrefix)
			}
		}
		filename := nameA
		if other != "" {
			filename = other
		}

		wsRule := defaultRule
		markerSize := defaultMarkerSize
		if opts.RuleResolver != nil {
			r, m, err := opts.RuleResolver(ctx, attrPath, defaultRule, defaultMarkerSize)
			if err != nil {
				return CheckResult{}, err
			}
			if r.TabWidth == 0 {
				r.TabWidth = whitespace.DefaultTabWidth
			}
			if err := whitespace.ValidateRule(r); err != nil {
				return CheckResult{}, &InvalidOptionsError{
					Operation: "CheckWhitespace",
					Option:    "RuleResolver",
					Value:     attrPath,
					Reason:    err.Error(),
					Cause:     err,
				}
			}
			if m < 0 {
				return CheckResult{}, &InvalidOptionsError{
					Operation: "CheckWhitespace",
					Option:    "RuleResolver",
					Value:     strconv.Itoa(m),
					Reason:    "conflict marker size must be non-negative",
				}
			}
			wsRule = r
			markerSize = m
		}

		// Symbolic link targets routinely omit a trailing newline, so suppress
		// IncompleteLine on symlink entries.
		if p.New.Mode == object.ModeSymlink {
			wsRule.Flags &^= whitespace.IncompleteLine
		}

		prof, err := content.ResolveSideProfile(ctx, opts.Content.Profiles, attrPath)
		if err != nil {
			return CheckResult{}, err
		}

		newLoaded, err := loadCheckSide(ctx, true, p.New, prof, false, opts)
		if err != nil {
			return CheckResult{}, err
		}

		// Skip pairs whose new side is classified as binary.
		if newLoaded.IsBinary {
			continue
		}

		oldLoaded, err := loadCheckSide(ctx, false, p.Old, prof, true, opts)
		if err != nil {
			return CheckResult{}, err
		}

		// Compare raw lines with 1 context line and exact byte-identity matching.
		lineRes, err := lines.CompareBytes(ctx, oldLoaded.RawBytes, newLoaded.RawBytes, lines.Options{
			Algorithm:         lines.Myers(),
			IndentHeuristic:   false,
			ContextLines:      1,
			Funcname:          nil,
			MaxComparisonSize: maxCmpSize,
		})
		if err != nil {
			return CheckResult{}, err
		}

		for _, h := range lineRes.Hunks {
			lineno := h.NewRange.Start
			for _, hl := range h.Lines {
				switch hl.Kind {
				case lines.HunkLineContext:
					lineno++
				case lines.HunkLineAdded:
					lineno++
					rawText := hl.Line.Raw
					hasNL := hl.Line.HasFinalLF()
					// Per-line whitespace and conflict-marker checks inspect a
					// newline-terminated record even when the final line lacks
					// a trailing LF; the missing final LF itself is reported
					// separately via FindingIncompleteLine below.
					lineWithNL := rawText
					if !hasNL {
						lineWithNL = rawText + "\n"
					}
					if isConflictMarkerLine(lineWithNL, markerSize) {
						findings = append(findings, WhitespaceFinding{
							Kind: FindingConflictMarker,
							Path: filename,
							Line: lineno,
						})
					}
					bad, _ := whitespace.CheckLine(lineWithNL, wsRule)
					if bad != 0 {
						addedNoNL := strings.TrimSuffix(lineWithNL, "\n")
						findings = append(findings, WhitespaceFinding{
							Kind:      FindingWhitespace,
							Path:      filename,
							Line:      lineno,
							Flags:     bad,
							AddedLine: addedNoNL,
						})
					}
					if !hasNL && (wsRule.Flags&whitespace.IncompleteLine) != 0 {
						findings = append(findings, WhitespaceFinding{
							Kind:  FindingIncompleteLine,
							Path:  filename,
							Line:  lineno,
							Flags: whitespace.IncompleteLine,
						})
					}
				}
			}
		}

		// Report newly added trailing blank lines at EOF when BlankAtEOF is enabled.
		if (wsRule.Flags & whitespace.BlankAtEOF) != 0 {
			blankAtEOF := whitespace.FirstAddedBlankAtEOF(oldLoaded.RawBytes, newLoaded.RawBytes)
			if blankAtEOF > 0 {
				findings = append(findings, WhitespaceFinding{
					Kind:  FindingBlankAtEOF,
					Path:  filename,
					Line:  blankAtEOF,
					Flags: whitespace.BlankAtEOF,
				})
			}
		}
	}

	return CheckResult{
		Findings:  findings,
		HasErrors: len(findings) > 0,
	}, nil
}

func loadCheckSide(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	profile content.PathProfile,
	forceReadBinary bool,
	opts CheckOptions,
) (content.LoadedSide, error) {
	if side.Present && side.Mode == object.ModeGitlink {
		if err := ctx.Err(); err != nil {
			return content.LoadedSide{}, err
		}
		raw := []byte("Subproject commit " + side.ID.String() + "\n")
		isBin := profile.Binary == diff.BinaryBinary
		var textBytes []byte
		if !isBin {
			textBytes = raw
		}
		return content.LoadedSide{
			RawBytes:  raw,
			RawLoaded: true,
			TextBytes: textBytes,
			Size:      uint64(len(raw)),
			IsBinary:  isBin,
		}, nil
	}

	contentOpts := opts.Content
	contentOpts.ForceText = false
	contentOpts.AllowTextconv = false

	worktreeSide := opts.WorktreeOldSide
	if isNew {
		worktreeSide = opts.WorktreeNewSide
	}

	loaded, err := content.LoadSideContent(ctx, isNew, side, profile, content.SideLoadOptions{
		Source:           opts.Source,
		Content:          contentOpts,
		InboundConverter: opts.InboundConverter,
		WorktreeSide:     worktreeSide,
		ForceReadBinary:  forceReadBinary,
	})
	if err != nil {
		var invCmp *diff.InvalidComparisonOptionsError
		if errors.As(err, &invCmp) {
			return content.LoadedSide{}, &InvalidOptionsError{
				Operation: "CheckWhitespace",
				Option:    cmp.Or(invCmp.Option, "content_source"),
				Value:     invCmp.Value,
				Reason:    invCmp.Reason,
			}
		}
		var capErr *diff.CapabilityUnavailableError
		if errors.As(err, &capErr) && capErr.Capability == "content_source" {
			return content.LoadedSide{}, &InvalidOptionsError{
				Operation: "CheckWhitespace",
				Option:    "Source",
				Reason:    capErr.Reason,
			}
		}
		return content.LoadedSide{}, err
	}
	return loaded, nil
}

// isConflictMarkerLine reports whether line begins with markerSize repeated
// conflict-marker bytes ('<', '=', '|', or '>') followed by required trailing
// whitespace (' ' for '<' and '>', or any ASCII whitespace byte for '=' and '|').
func isConflictMarkerLine(line string, markerSize int) bool {
	if markerSize <= 0 || len(line) < markerSize+1 {
		return false
	}
	first := line[0]
	switch first {
	case '=', '>', '<', '|':
	default:
		return false
	}
	for i := 1; i < markerSize; i++ {
		if line[i] != first {
			return false
		}
	}
	after := line[markerSize]
	if (first == '<' || first == '>') && after != ' ' {
		return false
	}
	switch after {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func validateCheckInputs(
	ctx context.Context,
	pairs []diff.TreeDifference,
	contentOpts content.Options,
	source diff.ContentSource,
) error {
	valOpts := contentOpts
	valOpts.IgnoreLinePatterns = nil
	if _, err := content.ValidateContentWalkInput(ctx, pairs, valOpts, source, 0, false); err != nil {
		var cwErr *content.WalkValidationError
		if errors.As(err, &cwErr) {
			return &InvalidOptionsError{
				Operation: "CheckWhitespace",
				Option:    cmp.Or(cwErr.Option, cwErr.Role),
				Value:     cwErr.Value,
				Reason:    cwErr.Reason,
				Cause:     cwErr.Cause,
			}
		}
		return err
	}
	return nil
}
