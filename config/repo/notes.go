package repo

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
)

// DefaultNotesRef is the default notes reference (`refs/notes/commits`).
const DefaultNotesRef = "refs/notes/commits"

// NotesCombineMode identifies a notes rewrite/combine policy
// (`overwrite`, `ignore`, `concatenate`, or `cat_sort_uniq`).
type NotesCombineMode string

const (
	// NotesCombineConcatenate is the default rewrite combine mode (`concatenate`).
	NotesCombineConcatenate NotesCombineMode = "concatenate"
	// NotesCombineOverwrite replaces destination notes (`overwrite`).
	NotesCombineOverwrite NotesCombineMode = "overwrite"
	// NotesCombineIgnore preserves existing destination notes (`ignore`).
	NotesCombineIgnore NotesCombineMode = "ignore"
	// NotesCombineCatSortUniq deduplicates sorted lines (`cat_sort_uniq`).
	NotesCombineCatSortUniq NotesCombineMode = "cat_sort_uniq"
)

// Valid reports whether m is a defined [NotesCombineMode].
func (m NotesCombineMode) Valid() bool {
	switch m {
	case NotesCombineConcatenate, NotesCombineOverwrite, NotesCombineIgnore, NotesCombineCatSortUniq:
		return true
	default:
		return false
	}
}

// CombineFunc returns the [notes.CombineFunc] corresponding to m, defaulting to
// [notes.CombineConcatenate] when m is empty.
func (m NotesCombineMode) CombineFunc() notes.CombineFunc {
	switch m {
	case NotesCombineOverwrite:
		return notes.CombineOverwrite
	case NotesCombineIgnore:
		return notes.CombineIgnore
	case NotesCombineCatSortUniq:
		return notes.CombineCatSortUniq
	default:
		return notes.CombineConcatenate
	}
}

// ParseNotesCombineMode parses a case-insensitive notes combine mode name
// (`overwrite`, `ignore`, `concatenate`, or `cat_sort_uniq`).
func ParseNotesCombineMode(raw string) (NotesCombineMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "overwrite":
		return NotesCombineOverwrite, true
	case "ignore":
		return NotesCombineIgnore, true
	case "concatenate":
		return NotesCombineConcatenate, true
	case "cat_sort_uniq":
		return NotesCombineCatSortUniq, true
	default:
		return "", false
	}
}

// ExpandNotesRef expands an explicit caller notes reference spelling: names
// beginning `"refs/notes/"` are kept as-is, names beginning `"notes/"` gain
// `"refs/"`, and all other spellings gain `"refs/notes/"`.
func ExpandNotesRef(raw string) (reference.Name, error) {
	var full string
	switch {
	case strings.HasPrefix(raw, "refs/notes/"):
		full = raw
	case strings.HasPrefix(raw, "notes/"):
		full = "refs/" + raw
	default:
		full = "refs/notes/" + raw
	}
	if !refpolicy.IsValidRefName(full) {
		return reference.Name{}, &config.ConversionError{
			Type:   "notesRef",
			Value:  raw,
			Detail: fmt.Sprintf("invalid notes reference %q", full),
		}
	}
	return reference.NewName(full)
}

// NotesRefConfigInput supplies explicit option and environment overrides for
// [TranslateNotesRef].
type NotesRefConfigInput struct {
	ExplicitRef opt.Val[string]
	EnvNotesRef opt.Val[string]
}

// DefaultNotesRefConfigInput returns baseline zero-value [NotesRefConfigInput].
func DefaultNotesRefConfigInput() NotesRefConfigInput {
	return NotesRefConfigInput{}
}

// TranslateNotesRef resolves the active notes reference in precedence order:
// explicit option (expanded via [ExpandNotesRef]) -> `EnvNotesRef` (full
// reference name) -> `core.notesRef` (full reference name) ->
// `refs/notes/commits`.
func TranslateNotesRef(view *config.View, input NotesRefConfigInput) (reference.Name, *config.Origin, error) {
	if expRef, ok := input.ExplicitRef.Get(); ok {
		if strings.TrimSpace(expRef) == "" {
			return reference.Name{}, nil, &config.ConversionError{
				Type:   "notesRef",
				Value:  expRef,
				Detail: "explicit notes reference must not be empty",
			}
		}
		n, err := ExpandNotesRef(expRef)
		if err != nil {
			return reference.Name{}, nil, err
		}
		return n, nil, nil
	}
	if envRef, ok := input.EnvNotesRef.Get(); ok {
		if !refpolicy.IsValidRefName(envRef) {
			return reference.Name{}, nil, &config.ConversionError{
				Type:   "GIT_NOTES_REF",
				Value:  envRef,
				Detail: fmt.Sprintf("invalid notes reference %q", envRef),
			}
		}
		n, err := reference.NewName(envRef)
		if err != nil {
			return reference.Name{}, nil, err
		}
		return n, nil, nil
	}
	if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "notesRef"), config.SelectAllValues())
		if err != nil {
			return reference.Name{}, nil, err
		}
		if ok {
			orig := entry.Origin
			val, sErr := entry.StringValue()
			if sErr != nil {
				return reference.Name{}, &orig, sErr
			}
			if val == "" || !refpolicy.IsValidRefName(val) {
				return reference.Name{}, &orig, &config.ConversionError{
					Key:    entry.Key,
					Type:   "core.notesRef",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("invalid core.notesRef %q", val),
				}
			}
			n, nErr := reference.NewName(val)
			if nErr != nil {
				return reference.Name{}, &orig, &config.ConversionError{
					Key:    entry.Key,
					Type:   "core.notesRef",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: nErr.Error(),
				}
			}
			return n, &orig, nil
		}
	}
	return reference.MustNewName(DefaultNotesRef), nil, nil
}

// TranslateNotesMergeConfig resolves a notes merge strategy in precedence
// order: explicit strategy -> `notes.<local-name>.mergeStrategy` ->
// `notes.mergeStrategy` -> [notes.StrategyManual].
func TranslateNotesMergeConfig(
	view *config.View,
	localRef reference.Name,
	explicitStrategy string,
) (notes.MergeStrategy, *config.Origin, error) {
	if explicitStrategy != "" {
		s, err := notes.ParseMergeStrategy(explicitStrategy)
		if err != nil {
			return 0, nil, err
		}
		return s, nil, nil
	}
	if view == nil {
		return notes.StrategyManual, nil, nil
	}

	if shortName, ok := strings.CutPrefix(localRef.String(), "refs/notes/"); ok && shortName != "" {
		if subKey, kErr := config.NewKey("notes", shortName, "mergeStrategy"); kErr == nil {
			entry, found, _, lErr := config.LookupEffective(*view, subKey, config.SelectAllValues())
			if lErr != nil {
				return 0, nil, lErr
			}
			if found {
				orig := entry.Origin
				val, sErr := entry.StringValue()
				if sErr != nil {
					return 0, &orig, sErr
				}
				strat, pErr := notes.ParseMergeStrategy(val)
				if pErr != nil {
					return 0, &orig, &config.ConversionError{
						Key:    entry.Key,
						Type:   entry.Key.String(),
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("unknown notes merge strategy %q", val),
					}
				}
				return strat, &orig, nil
			}
		}
	}

	entry, found, _, err := config.LookupEffective(*view, config.MustNewKey("notes", "", "mergeStrategy"), config.SelectAllValues())
	if err != nil {
		return 0, nil, err
	}
	if found {
		orig := entry.Origin
		val, sErr := entry.StringValue()
		if sErr != nil {
			return 0, &orig, sErr
		}
		strat, pErr := notes.ParseMergeStrategy(val)
		if pErr != nil {
			return 0, &orig, &config.ConversionError{
				Key:    entry.Key,
				Type:   "notes.mergeStrategy",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("unknown notes merge strategy %q", val),
			}
		}
		return strat, &orig, nil
	}
	return notes.StrategyManual, nil, nil
}

// NotesRewriteConfigInput supplies command and environment inputs for
// [TranslateNotesRewriteConfig].
type NotesRewriteConfigInput struct {
	Command        string
	EnvRewriteRef  opt.Val[string]
	EnvRewriteMode opt.Val[string]
}

// DefaultNotesRewriteConfigInput returns baseline zero-value [NotesRewriteConfigInput].
func DefaultNotesRewriteConfigInput() NotesRewriteConfigInput {
	return NotesRewriteConfigInput{}
}

// NotesRewriteConfig holds the resolved rewrite enablement, combine mode, and
// expanded `refs/notes/` destinations for `notes.rewrite.*`.
type NotesRewriteConfig struct {
	Enabled     bool
	Mode        NotesCombineMode
	Refs        []reference.Name
	IgnoredRefs []string
}

// TranslateNotesRewriteConfig translates `notes.rewrite.<command>` (default
// `true`), `notes.rewriteMode` (default `concatenate`, overridden by
// `EnvRewriteMode`), and `notes.rewriteRef` (overridden by colon-separated
// `EnvRewriteRef`), expanding globs against refs and retaining only
// `refs/notes/` destinations.
func TranslateNotesRewriteConfig(
	ctx context.Context,
	view *config.View,
	refs reference.Reader,
	input NotesRewriteConfigInput,
) (NotesRewriteConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateNotesRewriteConfig is misuse")
	}
	out := NotesRewriteConfig{
		Enabled: true,
		Mode:    NotesCombineConcatenate,
	}

	cmd := strings.ToLower(strings.TrimSpace(input.Command))
	if view != nil && cmd != "" {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() == "notes" &&
				strings.EqualFold(entry.Key.Subsection(), "rewrite") &&
				entry.Key.Name() == cmd {
				b, bErr := entry.Bool()
				if bErr != nil {
					return NotesRewriteConfig{}, bErr
				}
				out.Enabled = b
			}
		}
	}

	if envMode, ok := input.EnvRewriteMode.Get(); ok {
		m, ok := ParseNotesCombineMode(envMode)
		if !ok {
			return NotesRewriteConfig{}, &config.ConversionError{
				Type:   "GIT_NOTES_REWRITE_MODE",
				Value:  envMode,
				Detail: fmt.Sprintf("bad notes rewrite mode %q", envMode),
			}
		}
		out.Mode = m
	} else if view != nil {
		entry, found, _, err := config.LookupEffective(*view, config.MustNewKey("notes", "", "rewriteMode"), config.SelectAllValues())
		if err != nil {
			return NotesRewriteConfig{}, err
		}
		if found {
			val, sErr := entry.StringValue()
			if sErr != nil {
				return NotesRewriteConfig{}, sErr
			}
			m, ok := ParseNotesCombineMode(val)
			if !ok {
				return NotesRewriteConfig{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "notes.rewriteMode",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("bad notes.rewriteMode value %q", val),
				}
			}
			out.Mode = m
		}
	}

	var rawPatterns []string
	if envRef, fromEnv := input.EnvRewriteRef.Get(); fromEnv {
		for _, part := range strings.Split(envRef, ":") {
			if part == "" {
				continue
			}
			if !strings.HasPrefix(part, "refs/notes/") {
				out.IgnoredRefs = append(out.IgnoredRefs, part)
				continue
			}
			rawPatterns = append(rawPatterns, part)
		}
	} else if view != nil {
		entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("notes", "", "rewriteRef"), config.SelectAllValues())
		if err != nil {
			return NotesRewriteConfig{}, err
		}
		for _, entry := range entries {
			val, sErr := entry.StringValue()
			if sErr != nil {
				return NotesRewriteConfig{}, sErr
			}
			if !strings.HasPrefix(val, "refs/notes/") {
				out.IgnoredRefs = append(out.IgnoredRefs, val)
				continue
			}
			rawPatterns = append(rawPatterns, val)
		}
	}

	if !out.Enabled || len(rawPatterns) == 0 {
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return NotesRewriteConfig{}, err
	}

	seen := make(map[reference.Name]bool)
	appendRef := func(name reference.Name) {
		if !strings.HasPrefix(name.String(), "refs/notes/") {
			out.IgnoredRefs = append(out.IgnoredRefs, name.String())
			return
		}
		if !seen[name] {
			seen[name] = true
			out.Refs = append(out.Refs, name)
		}
	}

	for _, pat := range rawPatterns {
		if !strings.HasPrefix(pat, "refs/notes/") {
			out.IgnoredRefs = append(out.IgnoredRefs, pat)
			continue
		}
		if hasGlobSpecials(pat) {
			if refs == nil {
				continue
			}
			matcher := wildmatch.Compile(pat, wildmatch.Options{})
			var matched []reference.Name
			if sc, ok := reference.UnwrapAs[reference.Scanner](refs); ok {
				if err := sc.Each(ctx, "refs/notes/", func(r reference.Ref) error {
					if matcher.Match(r.Name) {
						if nm, nErr := reference.NewName(r.Name); nErr == nil {
							matched = append(matched, nm)
						}
					}
					return nil
				}); err != nil {
					return NotesRewriteConfig{}, err
				}
			}
			slices.SortFunc(matched, func(a, b reference.Name) int {
				return strings.Compare(a.String(), b.String())
			})
			for _, n := range matched {
				appendRef(n)
			}
			continue
		}

		if !refpolicy.IsValidRefName(pat) {
			out.IgnoredRefs = append(out.IgnoredRefs, pat)
			continue
		}
		if n, err := reference.NewName(pat); err == nil {
			appendRef(n)
		}
	}

	return out, nil
}

func hasGlobSpecials(s string) bool {
	return strings.ContainsAny(s, "*?[")
}
