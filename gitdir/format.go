package gitdir

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/repository"
)

// RepositoryFormat records the decoded `[core]` repository format version and
// `[extensions]` declarations from `<commonDir>/config`.
type RepositoryFormat struct {
	Version              int
	HasVersion           bool
	ObjectFormat         object.Format
	CompatObjectFormat   object.Format
	RefBackend           RefBackend
	RefStoragePayload    string
	HasRefStoragePayload bool
	PreciousObjects      bool
	PartialClone         string
	HasPartialClone      bool
	WorktreeConfig       bool
	RelativeWorktrees    bool
	SubmodulePathConfig  bool
}

// DefaultRepositoryFormat returns legacy repository format defaults (`Version: 0`,
// `ObjectFormat: object.SHA1`, `RefBackend: RefBackendFiles`).
func DefaultRepositoryFormat() RepositoryFormat {
	return RepositoryFormat{
		Version:            0,
		ObjectFormat:       object.SHA1,
		CompatObjectFormat: object.FormatUnset,
		RefBackend:         RefBackendFiles,
	}
}

// ParseRefStorageURI parses a `extensions.refStorage` or
// `GIT_REFERENCE_BACKEND` value (`"files"`, `"reftable"`, or
// `"<backend>://<payload>"`) by splitting at the first literal `"://"`,
// matching the preceding backend name case-sensitively, and retaining all
// following payload bytes verbatim without percent-decoding, URL authority
// parsing, or pathname expansion.
func ParseRefStorageURI(raw string) (backend RefBackend, payload string, hasPayload bool, err error) {
	name, rest, foundSep := strings.Cut(raw, "://")
	switch name {
	case "files":
		backend = RefBackendFiles
	case "reftable":
		backend = RefBackendReftable
	default:
		return 0, "", false, &repository.UnsupportedFormatError{
			Declaration: "extensions.refStorage",
			Value:       raw,
			Reason:      fmt.Sprintf("unknown reference storage format %q", name),
		}
	}
	if foundSep {
		return backend, rest, true, nil
	}
	return backend, "", false, nil
}

func formatEntryValueLabel(e config.Entry) string {
	if e.Valueless {
		return "<valueless>"
	}
	return e.Value
}

type worktreeLocationConfig struct {
	hasBare      bool
	bare         bool
	hasWorktree  bool
	worktreePath string
}

// ReadRepositoryFormat reads and validates `[core]` `repositoryformatversion`
// and `[extensions]` from commonConfigPath directly via [config.Parse] without
// configuration includes or higher-scope overrides.
func ReadRepositoryFormat(commonConfigPath string) (RepositoryFormat, error) {
	fmtOut, _, err := readRepositoryFormatAndWorktreeSettings(commonConfigPath)
	return fmtOut, err
}

func readRepositoryFormatAndWorktreeSettings(commonConfigPath string) (RepositoryFormat, worktreeLocationConfig, error) {
	defFmt := DefaultRepositoryFormat()
	if commonConfigPath == "" || strings.IndexByte(commonConfigPath, 0) >= 0 {
		return RepositoryFormat{}, worktreeLocationConfig{}, &StorageFailureError{
			Path:  commonConfigPath,
			Op:    "read",
			Cause: os.ErrInvalid,
		}
	}
	_, raw, err := fsio.ReadNonDir(commonConfigPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return defFmt, worktreeLocationConfig{}, nil
		}
		return RepositoryFormat{}, worktreeLocationConfig{}, &StorageFailureError{
			Path:  commonConfigPath,
			Op:    "read",
			Cause: err,
		}
	}
	return parseRepositoryFormatAndWorktreeSettings(raw, commonConfigPath)
}

func parseRepositoryFormatAndWorktreeSettings(raw []byte, commonConfigPath string) (RepositoryFormat, worktreeLocationConfig, error) {
	defFmt := DefaultRepositoryFormat()
	src, err := config.Parse(raw, config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  commonConfigPath,
	})
	if err != nil {
		return RepositoryFormat{}, worktreeLocationConfig{}, err
	}

	var (
		hasVersion  bool
		version     int
		versionLine int
		versionVal  string
		wtCfg       worktreeLocationConfig
	)

	// 1. Decode core.repositoryformatversion (taking the last declaration) and
	// core.bare / core.worktree entries in common config.
	for _, entry := range src.Entries {
		if entry.Key.Section() != "core" || entry.Key.HasSubsection() {
			continue
		}
		switch entry.Key.Name() {
		case "repositoryformatversion":
			v, sErr := entry.Signed(32)
			if sErr != nil {
				return RepositoryFormat{}, worktreeLocationConfig{}, sErr
			}
			hasVersion = true
			version = int(v)
			versionLine = entry.Origin.Line
			versionVal = entry.Value
		case "bare":
			b, bErr := entry.Bool()
			if bErr != nil {
				return RepositoryFormat{}, worktreeLocationConfig{}, bErr
			}
			wtCfg.hasBare = true
			wtCfg.bare = b
		case "worktree":
			s, sErr := entry.StringValue()
			if sErr != nil {
				return RepositoryFormat{}, worktreeLocationConfig{}, sErr
			}
			wtCfg.hasWorktree = true
			wtCfg.worktreePath = s
		}
	}

	// Absent core.repositoryformatversion leaves legacy defaults sha1 and files
	// with all extension effects unset.
	if !hasVersion {
		return defFmt, wtCfg, nil
	}

	if version != 0 && version != 1 {
		return RepositoryFormat{}, worktreeLocationConfig{}, &repository.UnsupportedFormatError{
			Location:    commonConfigPath,
			Line:        versionLine,
			Declaration: "core.repositoryformatversion",
			Value:       versionVal,
			Version:     version,
			HasVersion:  true,
			Reason:      fmt.Sprintf("expected repositoryformatversion 0 or 1, got %d", version),
		}
	}

	fmtOut := RepositoryFormat{
		Version:            version,
		HasVersion:         true,
		ObjectFormat:       object.SHA1,
		CompatObjectFormat: object.FormatUnset,
		RefBackend:         RefBackendFiles,
	}

	var (
		seenCompat  bool
		compatEntry config.Entry
		unknownExts []string
	)

	unsupportedExt := func(entry config.Entry, decl, reason string) error {
		return &repository.UnsupportedFormatError{
			Location:    commonConfigPath,
			Line:        entry.Origin.Line,
			Declaration: decl,
			Value:       formatEntryValueLabel(entry),
			Version:     version,
			HasVersion:  true,
			Reason:      reason,
		}
	}

	for _, entry := range src.Entries {
		if entry.Key.Section() != "extensions" {
			continue
		}
		ext := entry.Key.Name()
		if entry.Key.HasSubsection() {
			ext = entry.Key.Subsection() + "." + entry.Key.Name()
		}

		// Extensions honoured in both v0 and v1.
		switch ext {
		case "noop":
			continue
		case "preciousobjects":
			b, ok := config.ParseBool(entry.Value, entry.Valueless)
			if !ok {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.preciousObjects", "invalid boolean value for extensions.preciousObjects")
			}
			fmtOut.PreciousObjects = b
			continue
		case "partialclone":
			if entry.Valueless {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.partialClone", "extensions.partialClone requires a value")
			}
			fmtOut.PartialClone = entry.Value
			fmtOut.HasPartialClone = true
			continue
		case "worktreeconfig":
			b, ok := config.ParseBool(entry.Value, entry.Valueless)
			if !ok {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.worktreeConfig", "invalid boolean value for extensions.worktreeConfig")
			}
			fmtOut.WorktreeConfig = b
			continue
		}

		// Known v1-only extensions.
		switch ext {
		case "noop-v1":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.noop-v1", "extensions.noop-v1 requires repositoryformatversion 1")
			}
			continue
		case "objectformat":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.objectFormat", "extensions.objectFormat requires repositoryformatversion 1")
			}
			if entry.Valueless {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.objectFormat", "extensions.objectFormat requires a hash format name")
			}
			f, fErr := object.ParseFormat(entry.Value)
			if fErr != nil || !f.Valid() {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.objectFormat", fmt.Sprintf("unknown object format %q", entry.Value))
			}
			fmtOut.ObjectFormat = f
			continue
		case "compatobjectformat":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.compatObjectFormat", "extensions.compatObjectFormat requires repositoryformatversion 1")
			}
			if entry.Valueless || strings.TrimSpace(entry.Value) == "" {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.compatObjectFormat", "extensions.compatObjectFormat requires a non-empty hash format name")
			}
			if cf, fErr := object.ParseFormat(entry.Value); fErr != nil || !cf.Valid() {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.compatObjectFormat", fmt.Sprintf("unknown compatibility object format %q", entry.Value))
			}
			if seenCompat {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.compatObjectFormat", "extensions.compatObjectFormat already specified")
			}
			seenCompat = true
			compatEntry = entry
			continue
		case "refstorage":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.refStorage", "extensions.refStorage requires repositoryformatversion 1")
			}
			if entry.Valueless {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.refStorage", "extensions.refStorage requires a value")
			}
			rb, payload, hasPayload, pErr := ParseRefStorageURI(entry.Value)
			if pErr != nil {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.refStorage", pErr.Error())
			}
			fmtOut.RefBackend = rb
			fmtOut.RefStoragePayload = payload
			fmtOut.HasRefStoragePayload = hasPayload
			continue
		case "relativeworktrees":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.relativeWorktrees", "extensions.relativeWorktrees requires repositoryformatversion 1")
			}
			b, ok := config.ParseBool(entry.Value, entry.Valueless)
			if !ok {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.relativeWorktrees", "invalid boolean value for extensions.relativeWorktrees")
			}
			fmtOut.RelativeWorktrees = b
			continue
		case "submodulepathconfig":
			if version == 0 {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.submodulePathConfig", "extensions.submodulePathConfig requires repositoryformatversion 1")
			}
			b, ok := config.ParseBool(entry.Value, entry.Valueless)
			if !ok {
				return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(entry, "extensions.submodulePathConfig", "invalid boolean value for extensions.submodulePathConfig")
			}
			fmtOut.SubmodulePathConfig = b
			continue
		}

		// Unknown extensions are ignored in v0 and collected for UnknownExtensionError in v1.
		if version >= 1 && !slices.Contains(unknownExts, ext) {
			unknownExts = append(unknownExts, ext)
		}
	}

	if seenCompat {
		compatFmt, _ := object.ParseFormat(compatEntry.Value)
		if pErr := repository.ValidateObjectFormatPair(fmtOut.ObjectFormat, compatFmt); pErr != nil {
			return RepositoryFormat{}, worktreeLocationConfig{}, unsupportedExt(compatEntry, "extensions.compatObjectFormat", fmt.Sprintf("compatibility object format %q must be distinct from native storage format %q", compatFmt, fmtOut.ObjectFormat))
		}
		fmtOut.CompatObjectFormat = compatFmt
	}

	if version >= 1 && len(unknownExts) > 0 {
		return RepositoryFormat{}, worktreeLocationConfig{}, &UnknownExtensionError{
			Path:       commonConfigPath,
			Version:    version,
			Extensions: unknownExts,
		}
	}

	return fmtOut, wtCfg, nil
}

func overlayWorktreeConfigFile(configWorktreePath string, base worktreeLocationConfig) (worktreeLocationConfig, error) {
	_, raw, err := fsio.ReadNonDir(configWorktreePath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return base, nil
		}
		return worktreeLocationConfig{}, &StorageFailureError{
			Path:  configWorktreePath,
			Op:    "read",
			Cause: err,
		}
	}
	src, err := config.Parse(raw, config.Origin{
		Scope: config.ScopeWorktree,
		Kind:  config.OriginKindFile,
		Name:  configWorktreePath,
	})
	if err != nil {
		return worktreeLocationConfig{}, err
	}
	out := base
	for _, entry := range src.Entries {
		if entry.Key.Section() != "core" || entry.Key.HasSubsection() {
			continue
		}
		switch entry.Key.Name() {
		case "bare":
			b, bErr := entry.Bool()
			if bErr != nil {
				return worktreeLocationConfig{}, bErr
			}
			out.hasBare = true
			out.bare = b
		case "worktree":
			s, sErr := entry.StringValue()
			if sErr != nil {
				return worktreeLocationConfig{}, sErr
			}
			out.hasWorktree = true
			out.worktreePath = s
		}
	}
	return out, nil
}
