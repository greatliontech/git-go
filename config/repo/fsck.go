package repo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

// FsckConfigInput supplies the target hash format, path-authorizing
// [config.HostFileReader] for reading `fsck.skipList` files, and optional
// [config.PathContext] for pathname expansion.
type FsckConfigInput struct {
	Format      object.Format
	HostFiles   config.HostFileReader
	PathContext config.PathContext
}

// FsckOptionsOverrides supplies explicit caller overrides for
// [FsckConfig.ApplyWithOverrides] so explicit caller choices take precedence
// over configuration.
type FsckOptionsOverrides struct {
	LargePathnameLimit opt.Val[int64]
	MultiPackIndex     opt.Toggle
	CommitGraph        opt.Toggle
}

// DefaultFsckOptionsOverrides returns baseline zero-value [FsckOptionsOverrides].
func DefaultFsckOptionsOverrides() FsckOptionsOverrides {
	return FsckOptionsOverrides{}
}

// FsckConfig holds the resolved `fsck.*` and accelerator selection
// (`core.multiPackIndex`, `core.commitGraph`) configuration settings translated
// from a [config.View].
type FsckConfig struct {
	Overrides             map[check.ID]check.Severity
	OverrideOrigins       map[check.ID]config.Origin
	LargePathnameLimit    int64
	HasLargePathnameLimit bool
	LargePathnameOrigin   *config.Origin
	SkipIDs               []object.ID
	SkipListOrigins       []config.Origin
	MultiPackIndex        bool
	MultiPackIndexOrigin  *config.Origin
	CommitGraph           bool
	CommitGraphOrigin     *config.Origin
}

// DefaultFsckConfig returns [FsckConfig] initialized with standard defaults
// (`LargePathnameLimit: 4096`, `MultiPackIndex: true`, `CommitGraph: true`).
func DefaultFsckConfig() FsckConfig {
	return FsckConfig{
		LargePathnameLimit: objpolicy.DefaultLargePathnameLimit,
		MultiPackIndex:     true,
		CommitGraph:        true,
	}
}

// ApplyTo returns opts with c's `fsck.*` overrides, `fsck.largePathname` byte
// limit, `fsck.skipList` object IDs, and `core.multiPackIndex` /
// `core.commitGraph` selection gates merged in without mutating c or opts's
// input slices/maps. Explicit non-default `LargePathnameLimit` and `Require*`
// choices on opts take precedence over c.
func (c FsckConfig) ApplyTo(opts fsck.Options) fsck.Options {
	var ov FsckOptionsOverrides
	if opts.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit {
		ov.LargePathnameLimit = opt.Of(opts.LargePathnameLimit)
	}
	if opts.RequireMultiPackIndex {
		ov.MultiPackIndex = opt.ToggleTrue
	}
	if opts.RequireCommitGraph {
		ov.CommitGraph = opt.ToggleTrue
	}
	return c.ApplyWithOverrides(opts, ov)
}

// ApplyWithOverrides merges c into opts while honoring explicit caller
// overrides recorded in ov.
func (c FsckConfig) ApplyWithOverrides(opts fsck.Options, ov FsckOptionsOverrides) fsck.Options {
	cp := opts.Clone()
	if len(c.Overrides) > 0 {
		if cp.Overrides == nil {
			cp.Overrides = make(map[check.ID]check.Severity, len(c.Overrides))
		}
		for id, sev := range c.Overrides {
			if _, callerSet := cp.Overrides[id]; !callerSet {
				cp.Overrides[id] = sev
			}
		}
	}
	if lim, ok := ov.LargePathnameLimit.Get(); ok {
		cp.LargePathnameLimit = lim
	} else if c.HasLargePathnameLimit {
		cp.LargePathnameLimit = c.LargePathnameLimit
	}
	if v, ok := ov.MultiPackIndex.Get(); ok {
		cp.CheckMultiPackIndex = v
	} else if !cp.RequireMultiPackIndex && !c.MultiPackIndex {
		cp.CheckMultiPackIndex = false
	}
	if v, ok := ov.CommitGraph.Get(); ok {
		cp.CheckCommitGraph = v
	} else if !cp.RequireCommitGraph && !c.CommitGraph {
		cp.CheckCommitGraph = false
	}
	if len(c.SkipIDs) > 0 {
		cp.SkipIDs = object.NormalizeIDSet(slices.Concat(cp.SkipIDs, c.SkipIDs))
	}
	return cp
}

// ToObjectPolicyOptions projects c's object-applicable `fsck.*` overrides and
// `LargePathnameLimit` into [objpolicy.Options].
func (c FsckConfig) ToObjectPolicyOptions(strict bool) objpolicy.Options {
	var ov map[check.ID]check.Severity
	for id, sev := range c.Overrides {
		if _, ok := objpolicy.Catalog().DefaultSeverity(id); ok {
			if ov == nil {
				ov = make(map[check.ID]check.Severity)
			}
			ov[id] = sev
		}
	}
	return objpolicy.Options{
		Strict:             strict,
		Overrides:          ov,
		LargePathnameLimit: c.LargePathnameLimit,
	}
}

// Clone returns an independent deep copy of c.
func (c FsckConfig) Clone() FsckConfig {
	cp := c
	cp.Overrides = maps.Clone(c.Overrides)
	cp.OverrideOrigins = maps.Clone(c.OverrideOrigins)
	if c.LargePathnameOrigin != nil {
		orig := *c.LargePathnameOrigin
		cp.LargePathnameOrigin = &orig
	}
	if c.MultiPackIndexOrigin != nil {
		orig := *c.MultiPackIndexOrigin
		cp.MultiPackIndexOrigin = &orig
	}
	if c.CommitGraphOrigin != nil {
		orig := *c.CommitGraphOrigin
		cp.CommitGraphOrigin = &orig
	}
	cp.SkipIDs = slices.Clone(c.SkipIDs)
	cp.SkipListOrigins = slices.Clone(c.SkipListOrigins)
	return cp
}

// TranslateFsckConfig translates `fsck.<msg-id>`, `fsck.largePathname`, and
// `fsck.skipList` from view without inheriting `receive.fsck.*` or
// `fetch.fsck.*`.
func TranslateFsckConfig(ctx context.Context, view *config.View, in FsckConfigInput) (FsckConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateFsckConfig is misuse")
	}
	format := in.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return FsckConfig{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return FsckConfig{}, err
	}

	out := DefaultFsckConfig()
	if view == nil {
		return out, nil
	}

	if midxEntry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("core", "", "multiPackIndex"), config.SelectAllValues()); lErr != nil {
		return FsckConfig{}, lErr
	} else if ok {
		b, bErr := midxEntry.Bool()
		if bErr != nil {
			return FsckConfig{}, bErr
		}
		orig := midxEntry.Origin
		out.MultiPackIndex = b
		out.MultiPackIndexOrigin = &orig
	}

	if cgEntry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("core", "", "commitGraph"), config.SelectAllValues()); lErr != nil {
		return FsckConfig{}, lErr
	} else if ok {
		b, bErr := cgEntry.Bool()
		if bErr != nil {
			return FsckConfig{}, bErr
		}
		orig := cgEntry.Origin
		out.CommitGraph = b
		out.CommitGraphOrigin = &orig
	}

	entries, _ := view.Entries()
	var skipIDs []object.ID

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return FsckConfig{}, err
		}
		// Strictly isolate to the `fsck` section.
		if entry.Key.Section() != "fsck" {
			continue
		}
		if entry.Key.HasSubsection() {
			return FsckConfig{}, &config.ConversionError{
				Key:       entry.Key,
				Type:      "fsck",
				Value:     entry.Value,
				Valueless: entry.Valueless,
				Origin:    entry.Origin,
				Detail:    fmt.Sprintf("unknown fsck message id %q", entry.Key.Subsection()+"."+entry.Key.Name()),
			}
		}

		name := entry.Key.Name()
		if entry.Valueless {
			return FsckConfig{}, &config.ConversionError{
				Key:       entry.Key,
				Type:      "fsck",
				Valueless: true,
				Origin:    entry.Origin,
				Detail:    fmt.Sprintf("missing value for %s", entry.Key.String()),
			}
		}

		if name == "skiplist" {
			parsedIDs, present, sErr := ReadSkipListEntry(ctx, entry, format, in.HostFiles, in.PathContext)
			if sErr != nil {
				return FsckConfig{}, sErr
			}
			if present {
				skipIDs = append(skipIDs, parsedIDs...)
				out.SkipListOrigins = append(out.SkipListOrigins, entry.Origin)
			}
			continue
		}

		canonID, ok := fsck.LookupCheckIDCaseInsensitive(name)
		if !ok {
			return FsckConfig{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "fsck",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("unknown fsck message id %q", name),
			}
		}

		rawSeverity := entry.Value
		if canonID == objpolicy.CheckLargePathname {
			sevPart, sizePart, hasColon := strings.Cut(entry.Value, ":")
			if hasColon {
				rawSeverity = sevPart
				limit, pErr := config.ParseSigned(sizePart, 64)
				if pErr != nil || limit < 0 {
					return FsckConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "fsck.largePathname",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("invalid pathname byte limit %q in fsck.largePathname", sizePart),
						Err:    pErr,
					}
				}
				out.LargePathnameLimit = limit
				out.HasLargePathnameLimit = true
				orig := entry.Origin
				out.LargePathnameOrigin = &orig
			}
		}

		sev, sevOK := ParseFsckSeverity(rawSeverity)
		if !sevOK {
			return FsckConfig{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "fsck.severity",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid fsck severity %q (expected error, warn, or ignore)", rawSeverity),
			}
		}

		if fsck.IsFatalCheck(canonID) {
			if sev != check.SeverityError {
				return FsckConfig{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "fsck.severity",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("cannot demote fatal fsck check %q to %q", canonID, rawSeverity),
				}
			}
			sev = check.SeverityFatal
		}

		if out.Overrides == nil {
			out.Overrides = make(map[check.ID]check.Severity)
			out.OverrideOrigins = make(map[check.ID]config.Origin)
		}
		out.Overrides[canonID] = sev
		out.OverrideOrigins[canonID] = entry.Origin
	}

	if len(skipIDs) > 0 {
		out.SkipIDs = object.NormalizeIDSet(skipIDs)
	}
	return out, nil
}

// ReadSkipListEntry resolves and parses one `*.skipList` configuration entry
// (`fsck.skipList`, `fetch.fsck.skipList`, or `receive.fsck.skipList`) through
// hostFiles.
func ReadSkipListEntry(
	ctx context.Context,
	entry config.Entry,
	format object.Format,
	hostFiles config.HostFileReader,
	pctx config.PathContext,
) ([]object.ID, bool, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ReadSkipListEntry is misuse")
	}
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return nil, false, &object.InvalidIDError{Format: format}
	}
	if fn, ok := hostFiles.(config.HostFileReaderFunc); ok && fn == nil {
		hostFiles = nil
	}
	if hostFiles == nil {
		return nil, false, &object.CapabilityUnavailableError{
			Capability: "config.HostFileReader",
			Subject:    entry.Key.String(),
		}
	}
	if pctx.PathExists == nil {
		pctx.PathExists = func(pCtx context.Context, p string) (bool, error) {
			_, found, err := hostFiles.ReadHostFile(pCtx, p)
			if err != nil {
				return false, err
			}
			return found, nil
		}
	}

	resolvedPath, present, err := entry.Path(ctx, pctx)
	if err != nil {
		if errors.Is(err, filetree.ErrOutsideRoot) {
			return nil, false, &config.ConversionError{
				Key:    entry.Key,
				Type:   entry.Key.String(),
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("%s path %q escapes permitted root", entry.Key.String(), entry.Value),
				Err:    err,
			}
		}
		return nil, false, err
	}
	if !present {
		return nil, false, nil
	}
	if resolvedPath == "" {
		return nil, false, &config.ConversionError{
			Key:    entry.Key,
			Type:   entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("empty %s path", entry.Key.String()),
		}
	}

	data, found, err := hostFiles.ReadHostFile(ctx, resolvedPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		if errors.Is(err, filetree.ErrOutsideRoot) {
			return nil, false, &config.ConversionError{
				Key:    entry.Key,
				Type:   entry.Key.String(),
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("%s path %q escapes permitted root", entry.Key.String(), resolvedPath),
				Err:    err,
			}
		}
		return nil, false, &config.StorageFailureError{
			Path:   resolvedPath,
			Origin: entry.Origin,
			Op:     "open",
			Err:    err,
		}
	}
	if !found {
		return nil, false, &config.StorageFailureError{
			Path:   resolvedPath,
			Origin: entry.Origin,
			Op:     "open",
			Err:    &filetree.NoEntryError{Path: resolvedPath},
		}
	}

	ids, pErr := ParseSkipListBytes(format, data, entry, resolvedPath)
	if pErr != nil {
		return nil, false, pErr
	}
	return ids, true, nil
}

// ParseSkipListBytes parses the newline-delimited `#`-commented object IDs in
// data into a normalized set under format.
func ParseSkipListBytes(
	format object.Format,
	data []byte,
	entry config.Entry,
	resolvedPath string,
) ([]object.ID, error) {
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	keyType := entry.Key.String()
	if keyType == "" {
		keyType = "fsck.skipList"
	}
	hexSize := format.HexSize()
	var ids []object.ID
	lineNo := 0
	text := string(data)
	for len(text) > 0 {
		lineNo++
		var rawLine string
		if nl := strings.IndexByte(text, '\n'); nl >= 0 {
			rawLine = text[:nl]
			text = text[nl+1:]
		} else {
			rawLine = text
			text = ""
		}
		if hashIdx := strings.IndexByte(rawLine, '#'); hashIdx >= 0 {
			rawLine = rawLine[:hashIdx]
		}
		tok := strings.TrimSpace(rawLine)
		if tok == "" {
			continue
		}
		if len(tok) != hexSize {
			return nil, &config.ConversionError{
				Key:    entry.Key,
				Type:   keyType,
				Value:  tok,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("%s:%d: malformed object ID %q (expected %d hex digits for %s)", resolvedPath, lineNo, tok, hexSize, format),
			}
		}
		id, err := object.ParseID(format, strings.ToLower(tok))
		if err != nil {
			return nil, &config.ConversionError{
				Key:    entry.Key,
				Type:   keyType,
				Value:  tok,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("%s:%d: invalid object ID %q in %s", resolvedPath, lineNo, tok, keyType),
				Err:    err,
			}
		}
		ids = append(ids, id)
	}
	return object.NormalizeIDSet(ids), nil
}
