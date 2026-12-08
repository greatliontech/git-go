package config

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/regex"
)

// SkipReason classifies why an active include directive was skipped rather than
// read.
type SkipReason string

const (
	// SkipNotPermitted indicates the include target lay outside the permitted
	// include boundary.
	SkipNotPermitted SkipReason = "not permitted"
	// SkipMissing indicates a permitted include target did not exist.
	SkipMissing SkipReason = "missing"
)

// SkipRecord records an active include directive that was skipped because its
// target was outside the permitted paths or absent.
type SkipRecord struct {
	// Origin is the origin of the include.path or includeIf.<cond>.path directive.
	Origin Origin
	// RequestedPath is the path string written in the include directive.
	RequestedPath string
	// ResolvedPath is the expanded/resolved target path when available.
	ResolvedPath string
	// Reason is either SkipNotPermitted ("not permitted") or SkipMissing ("missing").
	Reason SkipReason
}

// View is an immutable, multi-scope ordered configuration view carrying
// expanded entries and any include skip records encountered during its
// construction.
type View struct {
	entries          []Entry
	skips            []SkipRecord
	protectedEntries []Entry
	protectedSkips   []SkipRecord
	hasProtected     bool
}

// NewView constructs a View from sources ordered by scope (system, global,
// local, worktree) without expanding include directives.
func NewView(sources ...Source) (View, error) {
	ordered := orderSourcesByScope(sources)
	var all []Entry
	for _, src := range ordered {
		entries, err := resolveSourceEntries(src)
		if err != nil {
			return View{}, err
		}
		all = append(all, entries...)
	}
	return View{entries: all}, nil
}

// NewViewWithSkips constructs a View from pre-expanded entries and skip
// records, cloning both slices.
func NewViewWithSkips(entries []Entry, skips []SkipRecord) View {
	return View{
		entries: slices.Clone(entries),
		skips:   slices.Clone(skips),
	}
}

// NewExpandedView constructs a View from pre-expanded full and protected entry
// and skip-record slices, cloning all slices.
func NewExpandedView(
	entries []Entry,
	skips []SkipRecord,
	protectedEntries []Entry,
	protectedSkips []SkipRecord,
	hasProtected bool,
) View {
	return View{
		entries:          slices.Clone(entries),
		skips:            slices.Clone(skips),
		protectedEntries: slices.Clone(protectedEntries),
		protectedSkips:   slices.Clone(protectedSkips),
		hasProtected:     hasProtected,
	}
}

// Skips returns a copy of the ordered include skip records encountered while
// constructing v.
func (v View) Skips() []SkipRecord {
	return slices.Clone(v.skips)
}

// Entries returns all configuration entries in scope and source order along
// with the view's include skip records.
func (v View) Entries() ([]Entry, []SkipRecord) {
	return slices.Clone(v.entries), slices.Clone(v.skips)
}

// Get returns the last entry matching k and sel along with the view's include
// skip records.
func (v View) Get(k Key, sel ValueSelector) (Entry, bool, []SkipRecord, error) {
	return v.GetContext(context.Background(), k, sel)
}

// GetContext returns the last entry matching k and sel under ctx along with the
// view's include skip records, threading ctx into any regex value selector
// evaluation.
func (v View) GetContext(ctx context.Context, k Key, sel ValueSelector) (Entry, bool, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in View.GetContext is misuse")
	}
	validKey, err := k.Validate()
	if err != nil {
		return Entry{}, false, v.Skips(), err
	}
	if err := sel.Validate(); err != nil {
		return Entry{}, false, v.Skips(), err
	}
	if err := ctx.Err(); err != nil {
		return Entry{}, false, v.Skips(), err
	}
	var last Entry
	found := false
	for _, entry := range v.entries {
		if validKey.Equal(entry.Key) {
			if err := ctx.Err(); err != nil {
				return Entry{}, false, v.Skips(), err
			}
			matched, err := sel.MatchEntry(ctx, entry)
			if err != nil {
				return Entry{}, false, v.Skips(), err
			}
			if err := ctx.Err(); err != nil {
				return Entry{}, false, v.Skips(), err
			}
			if matched {
				last = entry
				found = true
			}
		}
	}
	return last, found, v.Skips(), nil
}

// GetAll returns all entries matching k and sel in scope and source order,
// including duplicates, along with the view's include skip records.
func (v View) GetAll(k Key, sel ValueSelector) ([]Entry, []SkipRecord, error) {
	return v.GetAllContext(context.Background(), k, sel)
}

// GetAllContext returns all entries matching k and sel under ctx in scope and
// source order, including duplicates, along with the view's include skip
// records.
func (v View) GetAllContext(ctx context.Context, k Key, sel ValueSelector) ([]Entry, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in View.GetAllContext is misuse")
	}
	validKey, err := k.Validate()
	if err != nil {
		return nil, v.Skips(), err
	}
	if err := sel.Validate(); err != nil {
		return nil, v.Skips(), err
	}
	if err := ctx.Err(); err != nil {
		return nil, v.Skips(), err
	}
	var out []Entry
	for _, entry := range v.entries {
		if validKey.Equal(entry.Key) {
			if err := ctx.Err(); err != nil {
				return nil, v.Skips(), err
			}
			matched, err := sel.MatchEntry(ctx, entry)
			if err != nil {
				return nil, v.Skips(), err
			}
			if err := ctx.Err(); err != nil {
				return nil, v.Skips(), err
			}
			if matched {
				out = append(out, entry)
			}
		}
	}
	return out, v.Skips(), nil
}

// GetByPattern returns all entries whose canonical key matches keyPattern
// (compiled via compiler) and whose value matches sel in scope and source
// order.
func (v View) GetByPattern(
	ctx context.Context,
	keyPattern string,
	sel ValueSelector,
	compiler regex.Compiler,
) ([]Entry, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in View.GetByPattern is misuse")
	}
	if compiler == nil {
		return nil, v.Skips(), &InvalidPatternError{
			Pattern: keyPattern,
			Err: &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectERE,
				Detail:     "nil regex.Compiler",
			},
		}
	}
	keyMatcher, err := compiler.Compile(ctx, keyPattern, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Locale:  regex.LocaleC,
		Origin:  "config.key_pattern",
	})
	if err != nil {
		if isContextCancelError(ctx, err) {
			if selErr := sel.Validate(); selErr != nil {
				return nil, v.Skips(), selErr
			}
			return nil, v.Skips(), err
		}
		return nil, v.Skips(), &InvalidPatternError{Pattern: keyPattern, Err: err}
	}
	if err := sel.Validate(); err != nil {
		return nil, v.Skips(), err
	}
	if keyMatcher == nil {
		return nil, v.Skips(), &InvalidPatternError{
			Pattern: keyPattern,
			Err: &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectERE,
				Detail:     "compiler returned nil Matcher",
			},
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, v.Skips(), err
	}
	keyMatcher = regex.Serialize(keyMatcher)

	var out []Entry
	for _, entry := range v.entries {
		if err := ctx.Err(); err != nil {
			return nil, v.Skips(), err
		}
		req := regex.NewRequest(entry.Key.String())
		keyRes, err := keyMatcher.Search(ctx, req)
		if err != nil {
			return nil, v.Skips(), err
		}
		if err := ctx.Err(); err != nil {
			return nil, v.Skips(), err
		}
		if err := regex.ValidateMatch(req, keyMatcher.Capabilities(), keyRes); err != nil {
			return nil, v.Skips(), err
		}
		if !keyRes.Matched {
			continue
		}
		valMatched, err := sel.MatchEntry(ctx, entry)
		if err != nil {
			return nil, v.Skips(), err
		}
		if valMatched {
			out = append(out, entry)
		}
	}
	return out, v.Skips(), nil
}

// ProtectedView returns a View containing only entries and skip records from
// protected scopes (system and global), excluding local and worktree scopes as
// well as any entries admitted via repository-conditioned includeIf directives
// or repository-local hasconfig URL lookahead when constructed with
// NewExpandedView.
func (v View) ProtectedView() View {
	if v.hasProtected {
		protEntries := slices.Clone(v.protectedEntries)
		protSkips := slices.Clone(v.protectedSkips)
		return View{
			entries:          protEntries,
			skips:            protSkips,
			protectedEntries: protEntries,
			protectedSkips:   protSkips,
			hasProtected:     true,
		}
	}
	var entries []Entry
	for _, entry := range v.entries {
		if entry.Origin.Scope.IsProtectedScope() {
			entries = append(entries, entry)
		}
	}
	var skips []SkipRecord
	for _, skip := range v.skips {
		if skip.Origin.Scope.IsProtectedScope() {
			skips = append(skips, skip)
		}
	}
	return View{
		entries:          entries,
		skips:            skips,
		protectedEntries: entries,
		protectedSkips:   skips,
		hasProtected:     true,
	}
}

// LookupEffective returns the last matching entry for k and sel in v,
// automatically restricting lookup to protected evaluation (system and global
// scopes without repository-conditioned includes) when [IsProtectedKey](k) is
// true while using the full view for all other keys.
func LookupEffective(v View, k Key, sel ValueSelector) (Entry, bool, []SkipRecord, error) {
	return LookupEffectiveContext(context.Background(), v, k, sel)
}

// LookupEffectiveContext returns the last matching entry for k and sel in v
// under ctx, automatically restricting lookup to protected evaluation (system
// and global scopes without repository-conditioned includes) when
// [IsProtectedKey](k) is true while using the full view for all other keys.
func LookupEffectiveContext(ctx context.Context, v View, k Key, sel ValueSelector) (Entry, bool, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in LookupEffectiveContext is misuse")
	}
	validKey, err := k.Validate()
	if err != nil {
		return Entry{}, false, v.Skips(), err
	}
	if IsProtectedKey(validKey) {
		entry, ok, _, err := v.ProtectedView().GetContext(ctx, validKey, sel)
		return entry, ok, v.Skips(), err
	}
	return v.GetContext(ctx, validKey, sel)
}

// LookupAllEffective returns all matching entries for k and sel in v,
// automatically restricting lookup to protected evaluation (system and global
// scopes without repository-conditioned includes) when [IsProtectedKey](k) is
// true while using the full view for all other keys.
func LookupAllEffective(v View, k Key, sel ValueSelector) ([]Entry, []SkipRecord, error) {
	return LookupAllEffectiveContext(context.Background(), v, k, sel)
}

// LookupAllEffectiveContext returns all matching entries for k and sel in v
// under ctx, automatically restricting lookup to protected evaluation (system
// and global scopes without repository-conditioned includes) when
// [IsProtectedKey](k) is true while using the full view for all other keys.
func LookupAllEffectiveContext(ctx context.Context, v View, k Key, sel ValueSelector) ([]Entry, []SkipRecord, error) {
	if ctx == nil {
		panic("config: nil context.Context in LookupAllEffectiveContext is misuse")
	}
	validKey, err := k.Validate()
	if err != nil {
		return nil, v.Skips(), err
	}
	if IsProtectedKey(validKey) {
		entries, _, err := v.ProtectedView().GetAllContext(ctx, validKey, sel)
		return entries, v.Skips(), err
	}
	return v.GetAllContext(ctx, validKey, sel)
}

func orderSourcesByScope(sources []Source) []Source {
	ordered := slices.Clone(sources)
	slices.SortStableFunc(ordered, func(a, b Source) int {
		sa := scopeRank(a.Origin.Scope)
		sb := scopeRank(b.Origin.Scope)
		if sa < sb {
			return -1
		}
		if sa > sb {
			return 1
		}
		return 0
	})
	return ordered
}

func scopeRank(s Scope) int {
	switch s {
	case ScopeSystem:
		return 1
	case ScopeGlobal:
		return 2
	case ScopeLocal:
		return 3
	case ScopeWorktree:
		return 4
	default:
		return 0
	}
}

func resolveSourceEntries(src Source) ([]Entry, error) {
	origin := src.Origin
	entries := slices.Clone(src.Entries)
	for i := range entries {
		k, err := entries[i].Key.Validate()
		if err != nil {
			return nil, err
		}
		if !entries[i].Valueless && stringsIndexByteZero(entries[i].Value) {
			return nil, &InvalidEditError{Reason: "entry value contains NUL byte"}
		}
		entries[i].Key = k
		if origin.Scope != ScopeUnknown {
			entries[i].Origin.Scope = origin.Scope
		}
		if entries[i].Origin.Kind == OriginKindUnknown {
			entries[i].Origin.Kind = origin.Kind
		}
		if entries[i].Origin.Name == "" {
			entries[i].Origin.Name = origin.Name
		}
	}
	return entries, nil
}
