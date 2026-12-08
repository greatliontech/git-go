package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// DiscoveryEnv holds repository discovery, layout override, and reference
// backend environment inputs resolved from an [Environment] snapshot without
// reading ambient OS variables or importing `gitdir`.
type DiscoveryEnv struct {
	GitDir             string
	HasGitDir          bool
	WorktreeDir        string
	HasWorktreeDir     bool
	CommonDir          string
	HasCommonDir       bool
	ObjectsDir         string
	HasObjectsDir      bool
	CeilingDirs        []string
	LiteralCeilingDirs []string
	AcrossFilesystem   bool
	NoImplicitWorktree bool
	RefBackend         string
	HasRefBackend      bool
}

// ParseCeilingDirectories parses a `GIT_CEILING_DIRECTORIES` path-list value
// using `os.PathListSeparator` (`:` on Unix, `;` on Windows), canonicalizing
// absolute entries through e's symlink callbacks before the first empty item
// (`""`) and comparing absolute entries after the first empty item as cleaned
// literal paths without symlink resolution.
//
// Relative, NUL-containing, or unresolvable entries are ignored without error;
// context cancellation propagates immediately.
func ParseCeilingDirectories(ctx context.Context, e Environment, raw string) (canonical []string, literal []string, err error) {
	if ctx == nil {
		panic("host: nil context.Context in ParseCeilingDirectories is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if raw == "" {
		return nil, nil, nil
	}

	sep := string(os.PathListSeparator)
	literalMode := false
	for _, item := range strings.Split(raw, sep) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if item == "" {
			literalMode = true
			continue
		}
		if strings.IndexByte(item, 0) >= 0 || !isPathAbsOrSlashRooted(item) {
			continue
		}
		if literalMode {
			vol := filepath.VolumeName(item)
			minLen := len(vol) + 1
			trimmed := item
			for len(trimmed) > minLen && os.IsPathSeparator(trimmed[len(trimmed)-1]) {
				trimmed = trimmed[:len(trimmed)-1]
			}
			if filepath.Clean(trimmed) != trimmed {
				continue
			}
			literal = append(literal, trimmed)
			continue
		}
		resolved, ok, cErr := canonicalizeExistingCeiling(ctx, e, item)
		if cErr != nil {
			return nil, nil, cErr
		}
		if !ok {
			continue
		}
		canonical = append(canonical, resolved)
	}
	return canonical, literal, nil
}

func canonicalizeExistingCeiling(ctx context.Context, e Environment, item string) (string, bool, error) {
	if e.evalSymlinks != nil {
		real, err := e.evalSymlinks(ctx, item)
		if err != nil {
			if isContextTermination(err) {
				return "", false, err
			}
			return "", false, nil
		}
		if real == "" {
			return "", false, nil
		}
		if abs, ok := cleanAbsSlash(e, real); ok {
			return filepath.FromSlash(abs), true, nil
		}
		return filepath.Clean(real), true, nil
	}
	if e.lstat != nil && e.readlink != nil {
		resolved, ok, err := resolveAncestorSymlinksSlash(ctx, e, item, false)
		if err != nil {
			if isContextTermination(err) {
				return "", false, err
			}
			return "", false, nil
		}
		if !ok || resolved == "" {
			return "", false, nil
		}
		return filepath.FromSlash(resolved), true, nil
	}
	return filepath.Clean(item), true, nil
}

// ResolveDiscoveryEnv extracts `GIT_DIR`, `GIT_WORK_TREE`, `GIT_COMMON_DIR`,
// `GIT_OBJECT_DIRECTORY`, `GIT_CEILING_DIRECTORIES`,
// `GIT_DISCOVERY_ACROSS_FILESYSTEM`, `GIT_IMPLICIT_WORK_TREE`, and
// `GIT_REFERENCE_BACKEND` from e's immutable snapshot.
func ResolveDiscoveryEnv(ctx context.Context, e Environment) (DiscoveryEnv, error) {
	if ctx == nil {
		panic("host: nil context.Context in ResolveDiscoveryEnv is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DiscoveryEnv{}, err
	}

	var out DiscoveryEnv
	if v, ok := e.LookupEnv("GIT_DIR"); ok {
		out.GitDir = v
		out.HasGitDir = true
	}
	if v, ok := e.LookupEnv("GIT_WORK_TREE"); ok {
		out.WorktreeDir = v
		out.HasWorktreeDir = true
	}
	if v, ok := e.LookupEnv("GIT_COMMON_DIR"); ok {
		out.CommonDir = v
		out.HasCommonDir = true
	}
	if v, ok := e.LookupEnv("GIT_OBJECT_DIRECTORY"); ok {
		out.ObjectsDir = v
		out.HasObjectsDir = true
	}
	if v, ok := e.LookupEnv("GIT_REFERENCE_BACKEND"); ok {
		out.RefBackend = v
		out.HasRefBackend = true
	}

	if rawAcross, ok := e.LookupEnv("GIT_DISCOVERY_ACROSS_FILESYSTEM"); ok {
		across, err := parseEnvBool("GIT_DISCOVERY_ACROSS_FILESYSTEM", rawAcross)
		if err != nil {
			return DiscoveryEnv{}, err
		}
		out.AcrossFilesystem = across
	}

	if rawImplicit, ok := e.LookupEnv("GIT_IMPLICIT_WORK_TREE"); ok {
		implicitWT, err := parseEnvBool("GIT_IMPLICIT_WORK_TREE", rawImplicit)
		if err != nil {
			return DiscoveryEnv{}, err
		}
		out.NoImplicitWorktree = !implicitWT
	}

	if rawCeil, ok := e.LookupEnv("GIT_CEILING_DIRECTORIES"); ok && rawCeil != "" {
		canon, lit, err := ParseCeilingDirectories(ctx, e, rawCeil)
		if err != nil {
			return DiscoveryEnv{}, err
		}
		out.CeilingDirs = canon
		out.LiteralCeilingDirs = lit
	}

	return out, nil
}
