package config

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lib/opt"
)

// EditKind identifies the kind of single-source configuration edit operation.
type EditKind uint8

const (
	// EditSet sets or replaces the single matching configuration entry.
	EditSet EditKind = iota + 1
	// EditAdd appends a new configuration entry without replacing existing matches.
	EditAdd
	// EditUnset removes the single matching configuration entry.
	EditUnset
	// EditUnsetAll removes all matching configuration entries.
	EditUnsetAll
	// EditReplaceAll replaces all matching configuration entries with a single entry.
	EditReplaceAll
	// EditRenameSection renames all matching configuration sections to NewSection.
	EditRenameSection
	// EditCopySection duplicates all matching configuration sections under NewSection.
	EditCopySection
	// EditRemoveSection removes all matching configuration sections and their entries.
	EditRemoveSection
)

// EditOp describes a configuration edit on a single source, with optional INI
// wire presentation fields (Comment, RawSection, and RawName).
type EditOp struct {
	Kind      EditKind
	Key       Key
	Value     string
	Valueless bool
	Selector  ValueSelector
	Comment   opt.Val[string]

	OldSection SectionKey
	NewSection SectionKey

	// RawSection and RawName optionally preserve caller casing when writing a
	// new section header or variable name. When empty, the canonical
	// Key/SectionKey spelling is used.
	RawSection string
	RawName    string
}

// ValidateEditOp validates op's keys, sections, selector, value, and comment in
// deterministic precedence order before any source is accessed.
func ValidateEditOp(op EditOp) error {
	switch op.Kind {
	case EditSet, EditAdd, EditReplaceAll:
		validKey, err := op.Key.Validate()
		if err != nil {
			return err
		}
		if err := validateOptionalRawNames(validKey, op.RawSection, op.RawName); err != nil {
			return err
		}
		if err := op.Selector.Validate(); err != nil {
			return err
		}
		if !op.Valueless && strings.IndexByte(op.Value, 0) >= 0 {
			return &InvalidEditError{Reason: "edit value contains NUL byte"}
		}
		if comment, ok := op.Comment.Get(); ok {
			if op.Valueless {
				return &InvalidEditError{Reason: "valueless entry cannot have an inline comment"}
			}
			if _, err := PrepareComment(comment); err != nil {
				return err
			}
		}
		return nil

	case EditUnset, EditUnsetAll:
		if _, err := op.Key.Validate(); err != nil {
			return err
		}
		if err := op.Selector.Validate(); err != nil {
			return err
		}
		return nil

	case EditRenameSection, EditCopySection:
		if _, err := op.OldSection.Validate(); err != nil {
			return err
		}
		validNewSec, err := op.NewSection.Validate()
		if err != nil {
			return err
		}
		if op.RawSection != "" {
			if canon, ok := CanonicalizeSectionName(op.RawSection); !ok || canon != validNewSec.Section() {
				return &InvalidKeyError{
					Input:     op.RawSection,
					IsSection: true,
					Reason:    "RawSection does not match NewSection",
				}
			}
		}
		return nil

	case EditRemoveSection:
		if _, err := op.OldSection.Validate(); err != nil {
			return err
		}
		return nil

	default:
		return &InvalidEditError{Reason: "unknown edit operation kind"}
	}
}

func validateOptionalRawNames(k Key, rawSec, rawName string) error {
	if rawSec != "" {
		canon, ok := CanonicalizeSectionName(rawSec)
		if !ok || canon != k.Section() {
			return &InvalidKeyError{
				Input:     rawSec,
				IsSection: true,
				Reason:    "RawSection does not match Key.Section",
			}
		}
	}
	if rawName != "" {
		canon, ok := CanonicalizeVariableName(rawName)
		if !ok || canon != k.Name() {
			return &InvalidKeyError{
				Input:  rawName,
				Reason: "RawName does not match Key.Name",
			}
		}
	}
	return nil
}

func makeSectionMemberKey(sec SectionKey, name string) (Key, error) {
	if sec.HasSubsection() && sec.Subsection() == "" {
		return NewKeyWithEmptySubsection(sec.Section(), name)
	}
	return NewKey(sec.Section(), sec.Subsection(), name)
}

// EditValueSource applies op atomically to a non-file Source, preserving the
// origins of unselected entries and assigning src's line-free origin to changed
// or added entries.
func EditValueSource(src Source, op EditOp) (Source, error) {
	return EditValueSourceContext(context.Background(), src, op)
}

// EditValueSourceContext applies op atomically to a non-file Source under ctx,
// threading ctx into any regex value selector evaluation and preserving the
// origins of unselected entries.
func EditValueSourceContext(ctx context.Context, src Source, op EditOp) (Source, error) {
	if ctx == nil {
		panic("config: nil context.Context in EditValueSourceContext is misuse")
	}
	if err := ValidateEditOp(op); err != nil {
		return Source{}, err
	}
	if src.Origin.Kind == OriginKindBlob {
		return Source{}, &InvalidEditError{Reason: "blob configuration source is read-only"}
	}
	if err := ctx.Err(); err != nil {
		return Source{}, err
	}

	baseOrigin := src.Origin.WithoutLine()
	entries := make([]Entry, len(src.Entries))
	copy(entries, src.Entries)

	switch op.Kind {
	case EditSet, EditAdd, EditUnset, EditUnsetAll, EditReplaceAll:
		targetKey, _ := op.Key.Validate()
		targetSec := targetKey.SectionKey()
		val := op.Value
		if op.Valueless {
			val = ""
		}
		newEntry := Entry{
			Key:       targetKey,
			Value:     val,
			Valueless: op.Valueless,
			Origin:    baseOrigin,
		}

		var matchIndices []int
		lastInSecIdx := -1
		for i, e := range entries {
			if e.Key.SectionKey().Equal(targetSec) {
				lastInSecIdx = i
			}
			if op.Kind != EditAdd && e.Key.Equal(targetKey) {
				if err := ctx.Err(); err != nil {
					return Source{}, err
				}
				matched, err := op.Selector.MatchEntry(ctx, e)
				if err != nil {
					return Source{}, err
				}
				if err := ctx.Err(); err != nil {
					return Source{}, err
				}
				if matched {
					matchIndices = append(matchIndices, i)
				}
			}
		}

		switch op.Kind {
		case EditSet:
			if len(matchIndices) > 1 {
				return Source{}, &ConflictError{
					Origin:  baseOrigin,
					Key:     &targetKey,
					Matches: len(matchIndices),
					Reason:  "key has multiple matching values",
				}
			}
			if len(matchIndices) == 1 {
				entries[matchIndices[0]] = newEntry
				return Source{Origin: baseOrigin, Entries: entries}, nil
			}
		case EditUnset:
			if len(matchIndices) != 1 {
				return Source{}, &ConflictError{
					Origin:  baseOrigin,
					Key:     &targetKey,
					Matches: len(matchIndices),
					Reason:  "unset requires exactly one matching entry",
				}
			}
			idx := matchIndices[0]
			entries = append(entries[:idx], entries[idx+1:]...)
			return Source{Origin: baseOrigin, Entries: entries}, nil
		case EditUnsetAll:
			if len(matchIndices) == 0 {
				return Source{}, &ConflictError{
					Origin:  baseOrigin,
					Key:     &targetKey,
					Matches: 0,
					Reason:  "unset-all matched no entries",
				}
			}
			matchSet := make(map[int]bool, len(matchIndices))
			for _, idx := range matchIndices {
				matchSet[idx] = true
			}
			filtered := make([]Entry, 0, len(entries)-len(matchIndices))
			for i, e := range entries {
				if !matchSet[i] {
					filtered = append(filtered, e)
				}
			}
			return Source{Origin: baseOrigin, Entries: filtered}, nil
		case EditReplaceAll:
			if len(matchIndices) > 0 {
				lastMatch := matchIndices[len(matchIndices)-1]
				matchSet := make(map[int]bool, len(matchIndices))
				for _, idx := range matchIndices {
					matchSet[idx] = true
				}
				replaced := make([]Entry, 0, len(entries)-len(matchIndices)+1)
				for i, e := range entries {
					if i == lastMatch {
						replaced = append(replaced, newEntry)
					} else if !matchSet[i] {
						replaced = append(replaced, e)
					}
				}
				return Source{Origin: baseOrigin, Entries: replaced}, nil
			}
		}

		if lastInSecIdx >= 0 && lastInSecIdx+1 < len(entries) {
			out := make([]Entry, 0, len(entries)+1)
			out = append(out, entries[:lastInSecIdx+1]...)
			out = append(out, newEntry)
			out = append(out, entries[lastInSecIdx+1:]...)
			return Source{Origin: baseOrigin, Entries: out}, nil
		}
		entries = append(entries, newEntry)
		return Source{Origin: baseOrigin, Entries: entries}, nil

	case EditRenameSection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		matched := 0
		for i, e := range entries {
			validKey, err := e.Key.Validate()
			if err != nil {
				return Source{}, err
			}
			if validKey.SectionKey().Equal(oldSec) {
				matched++
				rekeyed, err := makeSectionMemberKey(newSec, validKey.Name())
				if err != nil {
					return Source{}, err
				}
				entries[i].Key = rekeyed
				entries[i].Origin = baseOrigin
			}
		}
		if matched == 0 {
			return Source{}, &ConflictError{
				Origin:  baseOrigin,
				Section: &oldSec,
				Matches: 0,
				Reason:  "no such section",
			}
		}
		return Source{Origin: baseOrigin, Entries: entries}, nil

	case EditCopySection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		var copied []Entry
		lastMatchIdx := -1
		for i, e := range entries {
			validKey, err := e.Key.Validate()
			if err != nil {
				return Source{}, err
			}
			if validKey.SectionKey().Equal(oldSec) {
				lastMatchIdx = i
				rekeyed, err := makeSectionMemberKey(newSec, validKey.Name())
				if err != nil {
					return Source{}, err
				}
				copied = append(copied, Entry{
					Key:       rekeyed,
					Value:     e.Value,
					Valueless: e.Valueless,
					Origin:    baseOrigin,
				})
			}
		}
		if lastMatchIdx < 0 {
			return Source{}, &ConflictError{
				Origin:  baseOrigin,
				Section: &oldSec,
				Matches: 0,
				Reason:  "no such section",
			}
		}
		out := make([]Entry, 0, len(entries)+len(copied))
		out = append(out, entries[:lastMatchIdx+1]...)
		out = append(out, copied...)
		out = append(out, entries[lastMatchIdx+1:]...)
		return Source{Origin: baseOrigin, Entries: out}, nil

	case EditRemoveSection:
		oldSec, _ := op.OldSection.Validate()
		filtered := make([]Entry, 0, len(entries))
		matched := 0
		for _, e := range entries {
			if e.Key.SectionKey().Equal(oldSec) {
				matched++
				continue
			}
			filtered = append(filtered, e)
		}
		if matched == 0 {
			return Source{}, &ConflictError{
				Origin:  baseOrigin,
				Section: &oldSec,
				Matches: 0,
				Reason:  "no such section",
			}
		}
		return Source{Origin: baseOrigin, Entries: filtered}, nil

	default:
		return Source{}, &InvalidEditError{Reason: "unknown edit operation kind"}
	}
}

// SourceLoader loads the direct configuration [Source] for one [Scope] from any
// backing store (files, `filetree.Tree`, SQL, KV, or memory). When the requested
// scope has no configured source, LoadSource returns `found == false` and a nil
// error.
type SourceLoader interface {
	LoadSource(ctx context.Context, scope Scope) (src Source, found bool, err error)
}

// SourceLoaderFunc adapts an ordinary function to [SourceLoader].
type SourceLoaderFunc func(ctx context.Context, scope Scope) (Source, bool, error)

// LoadSource implements [SourceLoader].
func (f SourceLoaderFunc) LoadSource(ctx context.Context, scope Scope) (Source, bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in SourceLoaderFunc.LoadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Source{}, false, err
	}
	if f == nil {
		return Source{Origin: Origin{Scope: scope, Kind: OriginKindValue}}, false, nil
	}
	return f(ctx, scope)
}

// Editor atomically applies one or more [EditOp] mutations to the direct
// configuration source for scope.
type Editor interface {
	Edit(ctx context.Context, scope Scope, ops ...EditOp) (changed bool, err error)
}

// EditorFunc adapts an ordinary function to [Editor].
type EditorFunc func(ctx context.Context, scope Scope, ops ...EditOp) (bool, error)

// Edit implements [Editor].
func (f EditorFunc) Edit(ctx context.Context, scope Scope, ops ...EditOp) (bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in EditorFunc.Edit is misuse")
	}
	for _, op := range ops {
		if err := ValidateEditOp(op); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return false, &InvalidEditError{Reason: "nil config.EditorFunc"}
	}
	return f(ctx, scope, ops...)
}

// MemStore is a concurrency-safe in-memory configuration store implementing
// both [SourceLoader] and [Editor] over per-scope [Source] snapshots.
type MemStore struct {
	mu      sync.RWMutex
	sources map[Scope]Source
	present map[Scope]bool
}

// NewMemStore constructs a [*MemStore] seeded with sources (validating all
// entries and merging multiple sources of the same scope in input order).
func NewMemStore(sources ...Source) (*MemStore, error) {
	st := &MemStore{
		sources: make(map[Scope]Source),
		present: make(map[Scope]bool),
	}
	for _, src := range sources {
		scope := src.Origin.Scope
		if scope == ScopeUnknown {
			scope = ScopeLocal
		}
		validatedEntries, err := resolveSourceEntries(src)
		if err != nil {
			return nil, err
		}
		existing, exists := st.sources[scope]
		if !exists {
			orig := src.Origin
			orig.Scope = scope
			if orig.Kind == OriginKindUnknown {
				orig.Kind = OriginKindValue
			}
			if orig.Name == "" {
				orig.Name = "mem:" + scope.String()
			}
			st.sources[scope] = Source{
				Origin:  orig.WithoutLine(),
				Entries: validatedEntries,
			}
			st.present[scope] = true
			continue
		}
		existing.Entries = append(existing.Entries, validatedEntries...)
		st.sources[scope] = existing
	}
	return st, nil
}

// LoadSource implements [SourceLoader].
func (m *MemStore) LoadSource(ctx context.Context, scope Scope) (Source, bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in MemStore.LoadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Source{}, false, err
	}
	if scope == ScopeUnknown {
		scope = ScopeLocal
	}
	if m == nil {
		return Source{Origin: Origin{Scope: scope, Kind: OriginKindValue, Name: "mem:" + scope.String()}}, false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.present[scope] {
		return Source{Origin: Origin{Scope: scope, Kind: OriginKindValue, Name: "mem:" + scope.String()}}, false, nil
	}
	return m.sources[scope].Clone(), true, nil
}

// Edit implements [Editor], applying ops atomically to scope (leaving the store
// unchanged if any operation fails).
func (m *MemStore) Edit(ctx context.Context, scope Scope, ops ...EditOp) (bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in MemStore.Edit is misuse")
	}
	for _, op := range ops {
		if err := ValidateEditOp(op); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if m == nil {
		return false, &InvalidEditError{Reason: "nil config.MemStore"}
	}
	if scope == ScopeUnknown {
		scope = ScopeLocal
	}
	if len(ops) == 0 {
		return false, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cur, existed := m.sources[scope]
	if !existed {
		cur = Source{
			Origin: Origin{
				Scope: scope,
				Kind:  OriginKindValue,
				Name:  "mem:" + scope.String(),
			},
		}
	}
	updated := cur.Clone()
	for _, op := range ops {
		next, err := EditValueSourceContext(ctx, updated, op)
		if err != nil {
			return false, err
		}
		updated = next
	}
	if existed && slices.Equal(cur.Entries, updated.Entries) {
		return false, nil
	}
	if m.sources == nil {
		m.sources = make(map[Scope]Source)
	}
	if m.present == nil {
		m.present = make(map[Scope]bool)
	}
	m.sources[scope] = updated
	m.present[scope] = true
	return true, nil
}
