package submodule

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// UpdateKind classifies a submodule update strategy.
type UpdateKind uint8

const (
	// UpdateCheckout detaches the submodule's HEAD at the recorded commit.
	UpdateCheckout UpdateKind = iota + 1
	// UpdateRebase rebases the submodule's current branch onto the recorded commit.
	UpdateRebase
	// UpdateMerge merges the recorded commit into the submodule's current branch.
	UpdateMerge
	// UpdateNone leaves the submodule's checkout unchanged during update.
	UpdateNone
	// UpdateCommand runs an external shell command ("!command"). It is always
	// unsafe when read from a.gitmodules declaration.
	UpdateCommand
)

// Valid reports whether k is a defined non-zero [UpdateKind].
func (k UpdateKind) Valid() bool {
	return k >= UpdateCheckout && k <= UpdateCommand
}

// String returns the canonical update kind label, or "unset" for zero.
func (k UpdateKind) String() string {
	switch k {
	case 0:
		return "unset"
	case UpdateCheckout:
		return "checkout"
	case UpdateRebase:
		return "rebase"
	case UpdateMerge:
		return "merge"
	case UpdateNone:
		return "none"
	case UpdateCommand:
		return "command"
	default:
		return fmt.Sprintf("update-kind(%d)", uint8(k))
	}
}

// UpdateStrategy holds a parsed submodule update setting and optional custom
// command payload when Kind == [UpdateCommand].
type UpdateStrategy struct {
	Kind    UpdateKind
	Command string
}

// Valid reports whether s has a valid [UpdateKind] and carries no Command text
// unless Kind == [UpdateCommand].
func (s UpdateStrategy) Valid() bool {
	if !s.Kind.Valid() {
		return false
	}
	return s.Kind == UpdateCommand || s.Command == ""
}

// String formats s back to its configuration value representation ("checkout",
// "rebase", "merge", "none", or "!"+Command), or "unset" when unset.
func (s UpdateStrategy) String() string {
	if s.Kind == UpdateCommand {
		return "!" + s.Command
	}
	return s.Kind.String()
}

// ParseUpdateStrategy parses a submodule update setting string ("checkout",
// "rebase", "merge", "none", or "!<command>").
func ParseUpdateStrategy(raw string) (UpdateStrategy, bool) {
	switch raw {
	case "checkout":
		return UpdateStrategy{Kind: UpdateCheckout}, true
	case "rebase":
		return UpdateStrategy{Kind: UpdateRebase}, true
	case "merge":
		return UpdateStrategy{Kind: UpdateMerge}, true
	case "none":
		return UpdateStrategy{Kind: UpdateNone}, true
	default:
		if cmd, ok := strings.CutPrefix(raw, "!"); ok {
			return UpdateStrategy{Kind: UpdateCommand, Command: cmd}, true
		}
		return UpdateStrategy{}, false
	}
}

// IgnoreMode classifies how worktree status and diff suppress submodule
// dirtiness reporting.
type IgnoreMode uint8

const (
	// IgnoreNone reports all commit, tracked, and untracked submodule changes.
	IgnoreNone IgnoreMode = iota + 1
	// IgnoreUntracked suppresses untracked files inside the submodule worktree.
	IgnoreUntracked
	// IgnoreDirty suppresses both tracked modifications and untracked files
	// inside the submodule worktree.
	IgnoreDirty
	// IgnoreAll suppresses all changes for the submodule, including commit
	// differences.
	IgnoreAll
)

// Valid reports whether m is a defined non-zero [IgnoreMode].
func (m IgnoreMode) Valid() bool {
	return m >= IgnoreNone && m <= IgnoreAll
}

// String returns the canonical ignore mode spelling, or "unset" for zero.
func (m IgnoreMode) String() string {
	switch m {
	case 0:
		return "unset"
	case IgnoreNone:
		return "none"
	case IgnoreUntracked:
		return "untracked"
	case IgnoreDirty:
		return "dirty"
	case IgnoreAll:
		return "all"
	default:
		return fmt.Sprintf("ignore-mode(%d)", uint8(m))
	}
}

// ParseIgnoreMode parses a submodule ignore setting ("none", "untracked",
// "dirty", or "all").
func ParseIgnoreMode(raw string) (IgnoreMode, bool) {
	switch raw {
	case "none":
		return IgnoreNone, true
	case "untracked":
		return IgnoreUntracked, true
	case "dirty":
		return IgnoreDirty, true
	case "all":
		return IgnoreAll, true
	default:
		return 0, false
	}
}

// ResolveIgnoreMode resolves the effective submodule ignore mode from explicit
// caller override ahead of per-submodule configuration
// (`submodule.<name>.ignore`), `.gitmodules` declaration `ignore`, global
// `diff.ignoreSubmodules`, then default [IgnoreUntracked].
func ResolveIgnoreMode(explicit, perSubmodule, declared, configured IgnoreMode) IgnoreMode {
	if explicit.Valid() {
		return explicit
	}
	if perSubmodule.Valid() {
		return perSubmodule
	}
	if declared.Valid() {
		return declared
	}
	if configured.Valid() {
		return configured
	}
	return IgnoreUntracked
}

// FetchRecurseMode classifies submodule.<name>.fetchRecurseSubmodules values.
type FetchRecurseMode uint8

const (
	// FetchRecurseOff disables recursive fetch for the submodule.
	FetchRecurseOff FetchRecurseMode = iota + 1
	// FetchRecurseOnDemand fetches the submodule only when the superproject
	// updates its gitlink pointer.
	FetchRecurseOnDemand
	// FetchRecurseOn always fetches the submodule during recursive fetch.
	FetchRecurseOn
)

// Valid reports whether m is a defined non-zero [FetchRecurseMode].
func (m FetchRecurseMode) Valid() bool {
	return m >= FetchRecurseOff && m <= FetchRecurseOn
}

// String returns the canonical fetch-recurse mode label, or "unset" for zero.
func (m FetchRecurseMode) String() string {
	switch m {
	case 0:
		return "unset"
	case FetchRecurseOff:
		return "off"
	case FetchRecurseOnDemand:
		return "on-demand"
	case FetchRecurseOn:
		return "on"
	default:
		return fmt.Sprintf("fetch-recurse-mode(%d)", uint8(m))
	}
}

// ParseFetchRecurseMode parses a fetchRecurseSubmodules configuration setting
// (valueless -> [FetchRecurseOn], "on-demand" -> [FetchRecurseOnDemand], or any
// valid Git boolean literal/integer -> [FetchRecurseOn] / [FetchRecurseOff]).
func ParseFetchRecurseMode(raw string, valueless bool) (FetchRecurseMode, bool) {
	if valueless {
		return FetchRecurseOn, true
	}
	if raw == "on-demand" {
		return FetchRecurseOnDemand, true
	}
	if b, ok := config.ParseBool(raw, false); ok {
		if b {
			return FetchRecurseOn, true
		}
		return FetchRecurseOff, true
	}
	return 0, false
}

// WarningKind classifies non-fatal diagnostics encountered while parsing
// .gitmodules declarations.
type WarningKind uint8

const (
	// WarnDuplicateSetting indicates that a duplicate setting in a blob
	// .gitmodules source was skipped under ParseOptions.FirstWins.
	WarnDuplicateSetting WarningKind = iota + 1
	// WarnInvalidIgnore indicates an unrecognized submodule.<name>.ignore
	// parameter that was ignored without discarding the declaration.
	WarnInvalidIgnore
	// WarnInvalidFetchRecurse indicates an unrecognized
	// submodule.<name>.fetchRecurseSubmodules value in a blob .gitmodules source
	// skipped under ParseOptions.FirstWins without discarding the declaration.
	WarnInvalidFetchRecurse
)

// Valid reports whether k is a defined non-zero [WarningKind].
func (k WarningKind) Valid() bool {
	return k >= WarnDuplicateSetting && k <= WarnInvalidFetchRecurse
}

// String returns the canonical hyphenated warning kind label, or "unset" for zero.
func (k WarningKind) String() string {
	switch k {
	case 0:
		return "unset"
	case WarnDuplicateSetting:
		return "duplicate-setting"
	case WarnInvalidIgnore:
		return "invalid-ignore"
	case WarnInvalidFetchRecurse:
		return "invalid-fetch-recurse"
	default:
		return fmt.Sprintf("warning-kind(%d)", uint8(k))
	}
}

// DeclarationWarning records a non-fatal diagnostic emitted while parsing a
// .gitmodules source.
type DeclarationWarning struct {
	Kind      WarningKind
	Submodule string
	Key       config.Key
	Value     string
	Origin    config.Origin
}

// Declaration represents one [submodule "<name>"] record decoded
// from.gitmodules together with its safety classification.
type Declaration struct {
	Name            string
	Path            string
	HasPath         bool
	URL             string
	HasURL          bool
	Update          UpdateStrategy
	HasUpdate       bool
	RawUpdate       string
	Branch          string
	HasBranch       bool
	Ignore          IgnoreMode
	HasIgnore       bool
	RawIgnore       string
	FetchRecurse    FetchRecurseMode
	HasFetchRecurse bool
	RawFetchRecurse string
	Shallow         bool
	HasShallow      bool
	Origin          config.Origin
	Unsafe          *UnsafeDeclarationError
}

// Safe reports whether d passed all pure declaration safety checks.
func (d Declaration) Safe() bool {
	return d.Unsafe == nil
}

// ParseOptions configures [ParseDeclarations].
type ParseOptions struct {
	Origin    config.Origin
	FirstWins bool
}

// DefaultParseOptions returns the zero-value [ParseOptions] (INI last-wins
// semantics).
func DefaultParseOptions() ParseOptions {
	return ParseOptions{}
}

// DeclarationSet holds the ordered [Declaration] records, name/path indexes,
// and non-fatal warnings parsed from a.gitmodules source.
type DeclarationSet struct {
	decls    []Declaration
	warnings []DeclarationWarning
	byName   map[string]int
	byPath   map[string]int
}

func emptyDeclarationSet() *DeclarationSet {
	return &DeclarationSet{}
}

// Len returns the number of declarations in s.
func (s *DeclarationSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.decls)
}

// Declarations returns a defensive copy of all parsed declarations in section
// discovery order.
func (s *DeclarationSet) Declarations() []Declaration {
	if s == nil || len(s.decls) == 0 {
		return nil
	}
	return slices.Clone(s.decls)
}

// Warnings returns a defensive copy of any non-fatal warnings recorded while
// parsing s.
func (s *DeclarationSet) Warnings() []DeclarationWarning {
	if s == nil || len(s.warnings) == 0 {
		return nil
	}
	return slices.Clone(s.warnings)
}

// ByName looks up a declaration by exact submodule name.
func (s *DeclarationSet) ByName(name string) (Declaration, bool) {
	if s == nil || len(s.byName) == 0 {
		return Declaration{}, false
	}
	idx, ok := s.byName[name]
	if !ok {
		return Declaration{}, false
	}
	return s.decls[idx], true
}

// ByPath looks up a declaration by exact submodule path. When multiple sections
// declare the same path, the later path assignment wins.
func (s *DeclarationSet) ByPath(relPath string) (Declaration, bool) {
	if s == nil || len(s.byPath) == 0 {
		return Declaration{}, false
	}
	idx, ok := s.byPath[relPath]
	if !ok {
		return Declaration{}, false
	}
	return s.decls[idx], true
}

// ParseDeclarations decodes raw.gitmodules INI wire bytes into an indexed
// [*DeclarationSet], capturing even empty [submodule "..."] headers and
// populating Declaration.Unsafe for every unsafe name, path, URL, or command
// update strategy.
func ParseDeclarations(data []byte, opts ParseOptions) (*DeclarationSet, error) {
	events, entries, err := config.ParseEvents(data, opts.Origin)
	if err != nil {
		return nil, err
	}

	var decls []Declaration
	var pathSeqs []int
	var seenFetchRecurse []bool
	var warnings []DeclarationWarning
	byName := make(map[string]int)
	nextSeq := 0

	ensureDecl := func(name string, origin config.Origin) int {
		if idx, exists := byName[name]; exists {
			return idx
		}
		idx := len(decls)
		byName[name] = idx
		var unsafeErr *UnsafeDeclarationError
		if cause, ok := CheckName(name); !ok {
			unsafeErr = &UnsafeDeclarationError{
				Submodule: name,
				Cause:     cause,
				Detail:    unsafeCauseDetail(cause),
			}
		}
		decls = append(decls, Declaration{
			Name:   name,
			Origin: origin,
			Unsafe: unsafeErr,
		})
		pathSeqs = append(pathSeqs, 0)
		seenFetchRecurse = append(seenFetchRecurse, false)
		return idx
	}

	for _, ev := range events {
		switch ev.Kind {
		case config.EventSection:
			if ev.Section.Section() == "submodule" && ev.Section.HasSubsection() {
				line := bytes.Count(data[:ev.Begin], []byte{'\n'}) + 1
				ensureDecl(ev.Section.Subsection(), originAtLine(opts.Origin, line))
			}

		case config.EventEntry:
			if ev.EntryIndex < 0 || ev.EntryIndex >= len(entries) {
				continue
			}
			e := entries[ev.EntryIndex]
			if e.Key.Section() != "submodule" || !e.Key.HasSubsection() {
				continue
			}
			idx := ensureDecl(e.Key.Subsection(), e.Origin)
			d := &decls[idx]

			switch e.Key.Name() {
			case "path":
				val, sErr := e.StringValue()
				if sErr != nil {
					return nil, sErr
				}
				if cause, ok := CheckPath(val); !ok && d.Unsafe == nil {
					d.Unsafe = &UnsafeDeclarationError{
						Submodule: d.Name,
						Path:      val,
						URL:       d.URL,
						Cause:     cause,
						Detail:    unsafeCauseDetail(cause),
					}
				}
				if opts.FirstWins && d.HasPath {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				d.Path = val
				d.HasPath = true
				nextSeq++
				pathSeqs[idx] = nextSeq

			case "url":
				val, sErr := e.StringValue()
				if sErr != nil {
					return nil, sErr
				}
				if cause, ok := CheckURL(val); !ok && d.Unsafe == nil {
					d.Unsafe = &UnsafeDeclarationError{
						Submodule: d.Name,
						Path:      d.Path,
						URL:       val,
						Cause:     cause,
						Detail:    unsafeCauseDetail(cause),
					}
				}
				if opts.FirstWins && d.HasURL {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				d.URL = val
				d.HasURL = true

			case "update":
				val, sErr := e.StringValue()
				if sErr != nil {
					return nil, sErr
				}
				if stratCheck, okCheck := ParseUpdateStrategy(val); okCheck && stratCheck.Kind == UpdateCommand && d.Unsafe == nil {
					d.Unsafe = &UnsafeDeclarationError{
						Submodule: d.Name,
						Path:      d.Path,
						URL:       d.URL,
						Cause:     UnsafeCommandUpdate,
						Detail:    unsafeCauseDetail(UnsafeCommandUpdate),
					}
				}
				if opts.FirstWins && d.HasUpdate {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				strat, ok := ParseUpdateStrategy(val)
				if !ok {
					return nil, &config.ConversionError{
						Key:    e.Key,
						Type:   "submodule-update",
						Value:  val,
						Origin: e.Origin,
						Detail: "invalid submodule update strategy",
					}
				}
				d.Update = strat
				d.HasUpdate = true
				d.RawUpdate = val

			case "branch":
				val, sErr := e.StringValue()
				if sErr != nil {
					return nil, sErr
				}
				if opts.FirstWins && d.HasBranch {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				d.Branch = val
				d.HasBranch = true

			case "ignore":
				val, sErr := e.StringValue()
				if sErr != nil {
					return nil, sErr
				}
				if opts.FirstWins && d.HasIgnore {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				mode, ok := ParseIgnoreMode(val)
				if !ok {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnInvalidIgnore,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     val,
						Origin:    e.Origin,
					})
					continue
				}
				d.Ignore = mode
				d.HasIgnore = true
				d.RawIgnore = val

			case "fetchrecursesubmodules":
				if opts.FirstWins && seenFetchRecurse[idx] {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     e.Value,
						Origin:    e.Origin,
					})
					continue
				}
				seenFetchRecurse[idx] = true
				mode, ok := ParseFetchRecurseMode(e.Value, e.Valueless)
				if !ok {
					if opts.FirstWins {
						d.RawFetchRecurse = e.Value
						warnings = append(warnings, DeclarationWarning{
							Kind:      WarnInvalidFetchRecurse,
							Submodule: d.Name,
							Key:       e.Key,
							Value:     e.Value,
							Origin:    e.Origin,
						})
						continue
					}
					return nil, &config.ConversionError{
						Key:       e.Key,
						Type:      "fetch-recurse-submodules",
						Value:     e.Value,
						Valueless: e.Valueless,
						Origin:    e.Origin,
						Detail:    "invalid fetchRecurseSubmodules value",
					}
				}
				d.FetchRecurse = mode
				d.HasFetchRecurse = true
				d.RawFetchRecurse = e.Value

			case "shallow":
				if opts.FirstWins && d.HasShallow {
					warnings = append(warnings, DeclarationWarning{
						Kind:      WarnDuplicateSetting,
						Submodule: d.Name,
						Key:       e.Key,
						Value:     e.Value,
						Origin:    e.Origin,
					})
					continue
				}
				b, bErr := e.Bool()
				if bErr != nil {
					return nil, bErr
				}
				d.Shallow = b
				d.HasShallow = true
			}
		}
	}

	var byPath map[string]int
	if len(decls) > 0 {
		byPath = make(map[string]int, len(decls))
		bestSeq := make(map[string]int, len(decls))
		for i := range decls {
			if decls[i].Unsafe == nil {
				decls[i].Unsafe = ValidateDeclaration(decls[i])
			} else {
				if decls[i].Unsafe.Path == "" && decls[i].HasPath {
					decls[i].Unsafe.Path = decls[i].Path
				}
				if decls[i].Unsafe.URL == "" && decls[i].HasURL {
					decls[i].Unsafe.URL = decls[i].URL
				}
			}
			if decls[i].HasPath {
				p := decls[i].Path
				if pathSeqs[i] >= bestSeq[p] {
					bestSeq[p] = pathSeqs[i]
					byPath[p] = i
				}
			}
		}
	}

	return &DeclarationSet{
		decls:    decls,
		warnings: warnings,
		byName:   byName,
		byPath:   byPath,
	}, nil
}

// ReadDeclarationsFromTree reads root ".gitmodules" from tree (using objs or
// tree's bound reader when needed) and parses its declarations with FirstWins:
// true.
//
// ReadDeclarationsFromTree panics if ctx is nil.
func ReadDeclarationsFromTree(ctx context.Context, tree object.Tree, objs object.Reader) (*DeclarationSet, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in ReadDeclarationsFromTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tree == nil {
		return emptyDeclarationSet(), nil
	}
	if tree.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       tree.ID(),
			Expected: object.KindTree,
			Actual:   tree.Kind(),
		}
	}

	effObjs := objs
	if effObjs == nil {
		effObjs = object.BoundReader(tree)
	}
	if effObjs != nil {
		if bound := object.BindReader(tree, effObjs); bound != nil {
			if bt, ok := bound.(object.Tree); ok {
				tree = bt
			}
		}
	}

	entry, err := tree.Entry(ctx, ".gitmodules")
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return emptyDeclarationSet(), nil
		}
		return nil, err
	}
	if !isRegularGitmodulesMode(entry.Mode()) {
		return nil, &LifecycleRefusedError{
			Check:  "gitmodules-mode",
			Path:   ".gitmodules",
			Value:  entry.Mode().String(),
			Detail: "non-regular .gitmodules entry",
		}
	}

	blobObj, hasObj := entry.Object()
	if !hasObj || blobObj == nil {
		if effObjs == nil {
			return nil, &object.CapabilityUnavailableError{
				Capability: "object.Reader",
				Subject:    ".gitmodules",
			}
		}
		blobObj, err = effObjs.Object(ctx, entry.TargetID())
		if err != nil {
			return nil, err
		}
	}
	raw, err := readGitmodulesBlobBytes(ctx, blobObj, effObjs)
	if err != nil {
		return nil, err
	}

	return ParseDeclarations(raw, ParseOptions{
		Origin: config.Origin{
			Scope: config.ScopeUnknown,
			Kind:  config.OriginKindBlob,
			Name:  ".gitmodules",
		},
		FirstWins: true,
	})
}

// ReadDeclarationsFromIndex reads stage-0 ".gitmodules" from idx using objs and
// parses its declarations with FirstWins: false, refusing unmerged conflict
// stages or non-regular entry modes with [*LifecycleRefusedError].
//
// ReadDeclarationsFromIndex panics if ctx is nil.
func ReadDeclarationsFromIndex(ctx context.Context, idx index.Reader, objs object.Reader) (*DeclarationSet, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in ReadDeclarationsFromIndex is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if idx == nil {
		return emptyDeclarationSet(), nil
	}

	snap, err := idx.ReadIndex(ctx)
	if err != nil {
		return nil, err
	}
	if !snap.Present || snap.Index == nil {
		return emptyDeclarationSet(), nil
	}

	pathEntries := snap.Index.PathEntries(".gitmodules")
	if len(pathEntries) == 0 {
		return emptyDeclarationSet(), nil
	}
	for _, pe := range pathEntries {
		if pe.Stage.IsConflict() {
			return nil, &LifecycleRefusedError{
				Check:  "gitmodules-unmerged",
				Path:   ".gitmodules",
				Detail: "unmerged .gitmodules in index",
			}
		}
	}

	stageZero, ok := snap.Index.Entry(".gitmodules")
	if !ok {
		return emptyDeclarationSet(), nil
	}
	if !isRegularGitmodulesMode(stageZero.Mode) {
		return nil, &LifecycleRefusedError{
			Check:  "gitmodules-mode",
			Path:   ".gitmodules",
			Value:  stageZero.Mode.String(),
			Detail: "non-regular .gitmodules entry in index",
		}
	}
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    ".gitmodules",
		}
	}
	blobObj, err := objs.Object(ctx, stageZero.ID)
	if err != nil {
		return nil, err
	}
	raw, err := readGitmodulesBlobBytes(ctx, blobObj, objs)
	if err != nil {
		return nil, err
	}

	return ParseDeclarations(raw, ParseOptions{
		Origin: config.Origin{
			Scope: config.ScopeUnknown,
			Kind:  config.OriginKindBlob,
			Name:  ":.gitmodules",
		},
		FirstWins: false,
	})
}

// ReadDeclarationsFromWorkspace reads root ".gitmodules" from ws without
// following a symbolic link, refusing symbolic-link, directory, or special-file
// ".gitmodules" entries with [*LifecycleRefusedError].
//
// ReadDeclarationsFromWorkspace panics if ctx is nil.
func ReadDeclarationsFromWorkspace(ctx context.Context, ws worktree.Workspace) (*DeclarationSet, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in ReadDeclarationsFromWorkspace is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ws == nil {
		return emptyDeclarationSet(), nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		ent, err := ws.Lstat(ctx, ".gitmodules")
		if err != nil {
			if errors.Is(err, worktree.ErrNoEntry) {
				return emptyDeclarationSet(), nil
			}
			return nil, err
		}
		if ent.Kind != worktree.KindRegular {
			return nil, &LifecycleRefusedError{
				Check:  "gitmodules-kind",
				Path:   ".gitmodules",
				Value:  ent.Kind.String(),
				Detail: "non-regular .gitmodules entry in workspace",
			}
		}

		rc, oErr := ws.Open(ctx, ".gitmodules")
		if oErr != nil {
			if errors.Is(oErr, worktree.ErrNoEntry) && attempt == 0 {
				continue
			}
			if errors.Is(oErr, worktree.ErrNoEntry) {
				return emptyDeclarationSet(), nil
			}
			return nil, oErr
		}
		raw, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if rErr != nil {
			return nil, rErr
		}
		if cErr != nil {
			return nil, cErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		return ParseDeclarations(raw, ParseOptions{
			Origin: config.Origin{
				Scope: config.ScopeUnknown,
				Kind:  config.OriginKindFile,
				Name:  ".gitmodules",
			},
			FirstWins: false,
		})
	}
	return emptyDeclarationSet(), nil
}

func isRegularGitmodulesMode(mode object.Mode) bool {
	return mode == object.ModeRegular ||
		mode == object.ModeExecutable ||
		mode == object.ModeDeprecatedGroupWritable
}

func readGitmodulesBlobBytes(ctx context.Context, obj object.Object, objs object.Reader) ([]byte, error) {
	if obj == nil || obj.Kind() != object.KindBlob {
		return nil, &LifecycleRefusedError{
			Check:  "gitmodules-blob",
			Path:   ".gitmodules",
			Detail: "non-blob .gitmodules object",
		}
	}
	if objs != nil {
		obj = object.BindReader(obj, objs)
	}
	blob, ok := obj.(object.Blob)
	if !ok {
		lazyObj, err := object.NewLazyObject(obj.ID(), object.KindBlob, obj, objs)
		if err != nil {
			return nil, err
		}
		blob = lazyObj.(object.Blob)
	}
	return object.ReadAll(ctx, blob)
}

func originAtLine(base config.Origin, line int) config.Origin {
	if base.Kind == config.OriginKindFile || base.Kind == config.OriginKindBlob || base.HasLine() {
		return base.WithLine(line)
	}
	return base.WithoutLine()
}
