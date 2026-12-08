package gitdir

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/repository"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
	wtfs "github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
)

// AddOptions configures [Registry.Add] for creating a linked worktree in
// `<CommonDir>/worktrees/<id>/`.
//
// Exactly one of Branch (symbolic HEAD) or Commit (detached HEAD) must be set.
// Zero-value scalar fields carry literal false/zero semantics;
// [DefaultAddOptions] supplies standard lock wait bounds (`time.Second`).
type AddOptions struct {
	Path            string
	ID              string
	Branch          reference.Name
	Commit          object.ID
	AllowCheckedOut bool
	RelativePaths   bool
	Lock            bool
	LockReason      string
	WorktreeConfig  []config.Entry
	WaitBound       time.Duration
}

// DefaultAddOptions returns standard [AddOptions] (`WaitBound: time.Second`).
func DefaultAddOptions() AddOptions {
	return AddOptions{
		WaitBound: time.Second,
	}
}

// LockOptions configures [Registry.Lock] and [Registry.Unlock].
type LockOptions struct {
	WaitBound time.Duration
}

// DefaultLockOptions returns standard [LockOptions] (`WaitBound: time.Second`).
func DefaultLockOptions() LockOptions {
	return LockOptions{
		WaitBound: time.Second,
	}
}

// MoveOptions configures [Registry.Move].
type MoveOptions struct {
	RelativePaths bool
	WaitBound     time.Duration
}

// DefaultMoveOptions returns standard [MoveOptions] (`WaitBound: time.Second`).
func DefaultMoveOptions() MoveOptions {
	return MoveOptions{
		WaitBound: time.Second,
	}
}

// RemoveOptions configures [Registry.Remove].
type RemoveOptions struct {
	Force     bool
	WaitBound time.Duration
}

// DefaultRemoveOptions returns standard [RemoveOptions] (`Force: false`,
// `WaitBound: time.Second`).
func DefaultRemoveOptions() RemoveOptions {
	return RemoveOptions{
		WaitBound: time.Second,
	}
}

// PruneOptions configures [Registry.Prune].
type PruneOptions struct {
	WaitBound time.Duration
}

// DefaultPruneOptions returns standard [PruneOptions] (`WaitBound: time.Second`).
func DefaultPruneOptions() PruneOptions {
	return PruneOptions{
		WaitBound: time.Second,
	}
}

// PrunedRegistration describes a linked registration withdrawn by
// [Registry.Prune].
type PrunedRegistration struct {
	ID           string
	RegDir       string
	WorktreePath string
	RemovedPaths []string
}

// PruneReport reports the phased outcomes of [Registry.Prune].
type PruneReport struct {
	Withdrawn      []PrunedRegistration
	Retained       []RetainedWorktree
	Failed         []string
	Unattempted    []string
	RemovedResidue []string
}

// RepairOptions configures [Registry.Repair].
type RepairOptions struct {
	RelativePaths bool
	WaitBound     time.Duration
}

// DefaultRepairOptions returns standard [RepairOptions] (`WaitBound: time.Second`).
func DefaultRepairOptions() RepairOptions {
	return RepairOptions{
		WaitBound: time.Second,
	}
}

// ConfigWriteOptions configures atomic lockfile editing of repository format
// and per-worktree configuration or sparse-checkout files.
type ConfigWriteOptions struct {
	WaitBound    time.Duration
	Perm         fsio.SharedPerm
	CompanionPID int
	syncDir      func(string) error
}

// DefaultConfigWriteOptions returns standard [ConfigWriteOptions]
// (`WaitBound: time.Second`).
func DefaultConfigWriteOptions() ConfigWriteOptions {
	return ConfigWriteOptions{
		WaitBound: time.Second,
	}
}

type addHooks struct {
	afterMarker       func(regDir string) error
	crashAfterStorage func(regDir, worktreePath string) error
	beforeMarkerCheck func(regDir, worktreePath string)
	afterDotGitRename func(regDir, worktreePath string)
	syncDir           func(string) error
	cleanupFailPath   string
}

type moveHooks struct {
	afterStorageRename func(oldPath, newPath string) error
	afterDotGitPublish func(oldPath, newPath string) error
	syncDir            func(string) error
}

type removeHooks struct {
	afterMarker     func(regDir string) error
	onUnlinkStorage func(path string) error
	syncDir         func(string) error
}

type pruneHooks struct {
	afterStep func(id string)
	onUnlink  func(path string) error
	syncDir   func(string) error
}

type repairHooks struct {
	afterDotGitPublish func(dotGitPath, gitdirFile string) error
	syncDir            func(string) error
}

func (r *Registry) sharedPerm() fsio.SharedPerm {
	if r == nil {
		return fsio.SharedPerm{}
	}
	return r.opts.Index.File.Perm
}

func (r *Registry) companionPID() int {
	if r == nil {
		return 0
	}
	if r.opts.Index.File.CompanionPID > 0 {
		return r.opts.Index.File.CompanionPID
	}
	if r.peerRefStore != nil {
		snap := r.peerRefStore.openConfigSnapshot()
		if r.peerRefStore.Backend() == RefBackendReftable {
			if snap.opts.Reftable.CompanionPID > 0 {
				return snap.opts.Reftable.CompanionPID
			}
			if snap.opts.Files.CompanionPID > 0 {
				return snap.opts.Files.CompanionPID
			}
		} else {
			if snap.opts.Files.CompanionPID > 0 {
				return snap.opts.Files.CompanionPID
			}
			if snap.opts.Reftable.CompanionPID > 0 {
				return snap.opts.Reftable.CompanionPID
			}
		}
	}
	return 0
}

func (r *Registry) evictWorktreeCaches(id, worktreePath, regDir string) {
	r.evictWorktreeCachesImpl(
		id,
		worktreePath,
		worktreePath != "",
		fsio.FileIdentity{},
		regDir,
		id != "" || regDir != "",
		fsio.FileIdentity{},
		false,
	)
}

func (r *Registry) evictWorktreeCachesAcrossCoord(id, worktreePath, regDir, wtRefDir string) {
	r.evictWorktreeCaches(id, worktreePath, regDir)
	coord := getCommonDirCoord(r.layout.CommonDir)
	for _, liveReg := range coord.liveRegistries() {
		if liveReg == nil || liveReg == r {
			continue
		}
		liveReg.evictWorktreeCaches(id, worktreePath, regDir)
	}
	canonReg := ""
	if regDir != "" {
		canonReg = fsio.CanonicalizeBestEffort(filepath.Clean(regDir))
	}
	canonWTRef := ""
	if wtRefDir != "" {
		canonWTRef = fsio.CanonicalizeBestEffort(filepath.Clean(wtRefDir))
	}
	for _, c := range coord.liveCores() {
		if c == nil || c.isClosed() {
			continue
		}
		cCfg := c.openConfigSnapshot()
		if cCfg.opts.WorktreeDir == "" {
			continue
		}
		canonCoreWT := fsio.CanonicalizeBestEffort(filepath.Clean(cCfg.opts.WorktreeDir))
		if (canonReg != "" && canonCoreWT == canonReg) ||
			(canonWTRef != "" && canonCoreWT == canonWTRef) ||
			(id != "" && cCfg.opts.WorktreeID == id) {
			c.evictPrivateReftableCache()
		}
	}
}

func (r *Registry) evictWorktreeCachesFenced(
	id, worktreePath string,
	evictWS bool,
	wsIdent fsio.FileIdentity,
	regDir string,
	evictReg bool,
	regIdent fsio.FileIdentity,
) {
	r.evictWorktreeCachesImpl(id, worktreePath, evictWS, wsIdent, regDir, evictReg, regIdent, true)
}

func (r *Registry) evictWorktreeCachesImpl(
	id, worktreePath string,
	evictWS bool,
	wsIdent fsio.FileIdentity,
	regDir string,
	evictReg bool,
	regIdent fsio.FileIdentity,
	fenced bool,
) {
	var ws *wtfs.Workspace
	var idx *IndexStore
	var wtRS *ReferenceStore
	r.mu.Lock()
	if evictWS && worktreePath != "" {
		if cw, ok := r.workspaces[worktreePath]; ok && (!fenced || cw.ident.SameAs(wsIdent)) {
			ws = cw.ws
			delete(r.workspaces, worktreePath)
		}
	}
	if evictReg && (id != "" || regDir != "") {
		key := id + "\x00" + regDir
		if ci, ok := r.indexes[key]; ok && (!fenced || ci.ident.SameAs(regIdent)) {
			idx = ci.idx
			delete(r.indexes, key)
		}
		if cr, ok := r.wtRefs[key]; ok && (!fenced || cr.ident.SameAs(regIdent)) {
			wtRS = cr.rs
			delete(r.wtRefs, key)
		}
		coordKey := id + "\x00" + filepath.Clean(regDir)
		if cc, ok := r.coords[coordKey]; ok && (!fenced || cc.ident.SameAs(regIdent)) {
			delete(r.coords, coordKey)
		}
	}
	r.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
	if idx != nil {
		idx.releaseEvicted()
	}
	if wtRS != nil {
		_ = wtRS.Close()
	}
}

func pathsOverlap(a, b string) bool {
	return a != "" && b != "" && (fsio.IsPathWithinRoot(a, b) || fsio.IsPathWithinRoot(b, a))
}

func (r *Registry) rejectCommonDirOverlap(id, candidatePath, fieldName string) error {
	canonCand := canonicalizeParentKeepLeaf(candidatePath)
	canonCommon := fsio.CanonicalizeBestEffort(r.layout.CommonDir)
	if pathsOverlap(canonCand, canonCommon) {
		return &InvalidWorktreeInputError{
			ID:     id,
			Path:   candidatePath,
			Field:  fieldName,
			Value:  candidatePath,
			Reason: "worktree path overlaps repository common directory",
		}
	}
	layoutSnap := r.Layout()
	if layoutSnap.Format.HasRefStoragePayload {
		canonRefRoot := fsio.CanonicalizeBestEffort(layoutSnap.ReferenceStorageRoot())
		if pathsOverlap(canonCand, canonRefRoot) {
			return &InvalidWorktreeInputError{
				ID:     id,
				Path:   candidatePath,
				Field:  fieldName,
				Value:  candidatePath,
				Reason: "worktree path overlaps repository reference storage root",
			}
		}
	}
	return nil
}

func validateLinkPathInput(rawPath, fieldName, repoPath string) error {
	if rawPath == "" {
		return &InvalidWorktreeInputError{
			Path:   repoPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "path must not be empty",
		}
	}
	if strings.IndexAny(rawPath, "\x00\r\n") >= 0 {
		return &InvalidWorktreeInputError{
			Path:   rawPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "path contains NUL, CR, or LF",
		}
	}
	trimmedSep := strings.TrimRight(rawPath, `/\`)
	clean := filepath.Clean(rawPath)
	if trimmedSep == "" || clean == "." || clean == filepath.Dir(clean) ||
		(len(trimmedSep) == 2 && isASCIIDriveLetter(trimmedSep[0]) && trimmedSep[1] == ':' && len(rawPath) > 2) {
		return &InvalidWorktreeInputError{
			Path:   rawPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "root directory cannot be a linked worktree location",
		}
	}
	last := trimmedSep[len(trimmedSep)-1]
	if last == ' ' || last == '\t' {
		return &InvalidWorktreeInputError{
			Path:   rawPath,
			Field:  fieldName,
			Value:  rawPath,
			Reason: "path ends with whitespace that backlink readers strip",
		}
	}
	return nil
}

func formatWorktreeLinks(regDir, worktreePath string, relative bool) (gitdirBytes, dotgitBytes []byte, dotgitPath string, err error) {
	cleanReg := filepath.Clean(regDir)
	cleanWT := filepath.Clean(worktreePath)
	dotgitPath = filepath.Join(cleanWT, ".git")

	var gitdirTarget, dotgitTarget string
	if relative {
		relToDotGit, rErr := filepath.Rel(cleanReg, dotgitPath)
		if rErr != nil {
			return nil, nil, "", &InvalidWorktreeInputError{
				Path:   cleanWT,
				Field:  "RelativePaths",
				Reason: fmt.Sprintf("cannot compute relative gitdir link from %q to %q: %v", cleanReg, dotgitPath, rErr),
			}
		}
		relToReg, rErr2 := filepath.Rel(cleanWT, cleanReg)
		if rErr2 != nil {
			return nil, nil, "", &InvalidWorktreeInputError{
				Path:   cleanWT,
				Field:  "RelativePaths",
				Reason: fmt.Sprintf("cannot compute relative .git link from %q to %q: %v", cleanWT, cleanReg, rErr2),
			}
		}
		gitdirTarget = filepath.ToSlash(relToDotGit)
		dotgitTarget = filepath.ToSlash(relToReg)
	} else {
		gitdirTarget = dotgitPath
		dotgitTarget = cleanReg
	}

	for _, pair := range []struct {
		field string
		val   string
	}{
		{"gitdir", gitdirTarget},
		{".git", dotgitTarget},
	} {
		if pair.val == "" || strings.IndexAny(pair.val, "\x00\r\n") >= 0 {
			return nil, nil, "", &InvalidWorktreeInputError{
				Path:   cleanWT,
				Field:  pair.field,
				Value:  pair.val,
				Reason: "encoded link target is empty or contains NUL/CR/LF",
			}
		}
		last := pair.val[len(pair.val)-1]
		if last == ' ' || last == '\t' {
			return nil, nil, "", &InvalidWorktreeInputError{
				Path:   cleanWT,
				Field:  pair.field,
				Value:  pair.val,
				Reason: "encoded link target ends with whitespace",
			}
		}
	}

	return []byte(gitdirTarget + "\n"), []byte("gitdir: " + dotgitTarget + "\n"), dotgitPath, nil
}

func mapPublishTempOp(op string) string {
	switch op {
	case "chmod-temp":
		return "chmod"
	case "sync-temp":
		return "fsync"
	case "close-temp":
		return "close"
	case "rename-temp":
		return "rename"
	default:
		return cmp.Or(op, "publish")
	}
}

// publishAtomicFile writes data to a synced dot-prefixed sibling temporary file,
// renames it over targetPath, and syncs targetPath's parent directory.
func publishAtomicFile(
	targetPath string,
	data []byte,
	perm fsio.SharedPerm,
	syncDirFn func(string) error,
) (renamed bool, err error) {
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	dir := filepath.Dir(targetPath)
	cleanBase := strings.TrimLeft(filepath.Base(targetPath), ".")
	if cleanBase == "" {
		cleanBase = "gitdir"
	}
	var tmp *lockfile.TempFile
	for range 64 {
		var rnd [8]byte
		if _, rErr := rand.Read(rnd[:]); rErr != nil {
			return false, &StorageFailureError{Path: targetPath, Op: "createtemp", Cause: rErr}
		}
		tmpPath := filepath.Join(dir, "."+cleanBase+".tmp-"+hex.EncodeToString(rnd[:]))
		cand, cErr := lockfile.CreateTempPath(context.Background(), tmpPath, lockfile.TempOptions{
			Perm:      perm,
			BaseMode:  0o644,
			NoSyncDir: true,
		})
		if cErr != nil {
			c := lockfile.Classify(cErr)
			if errors.Is(c.Cause, os.ErrExist) {
				continue
			}
			return false, &StorageFailureError{Path: targetPath, Op: "createtemp", Cause: cmp.Or(c.CombinedCause(), os.ErrInvalid)}
		}
		tmp = cand
		break
	}
	if tmp == nil {
		return false, &StorageFailureError{Path: targetPath, Op: "createtemp", Cause: errors.New("exhausted temporary filename attempts")}
	}
	if len(data) > 0 {
		if _, wErr := tmp.Write(data); wErr != nil {
			clErr := tmp.Cleanup()
			cw := lockfile.Classify(wErr)
			cc := lockfile.Classify(clErr)
			cause := errors.Join(cw.CombinedCause(), cc.CombinedCause())
			return false, &StorageFailureError{Path: targetPath, Op: "write", Cause: cmp.Or(cause, os.ErrInvalid)}
		}
	}
	if pErr := tmp.Publish(context.Background(), targetPath); pErr != nil {
		c := lockfile.Classify(pErr)
		cause := cmp.Or(c.CombinedCause(), os.ErrInvalid)
		if c.RenameCompleted {
			return true, &OutcomeUnknownError{
				Path:      targetPath,
				Op:        mapPublishTempOp(c.Op),
				Completed: []string{"rename"},
				Uncertain: []string{"publish"},
				Cause:     cause,
			}
		}
		return false, &StorageFailureError{Path: targetPath, Op: mapPublishTempOp(c.Op), Cause: cause}
	}
	if dErr := syncDirFn(dir); dErr != nil {
		return true, &OutcomeUnknownError{
			Path:      targetPath,
			Op:        "sync-dir",
			Completed: []string{"rename"},
			Uncertain: []string{"sync-dir"},
			Cause:     dErr,
		}
	}
	return true, nil
}

func editConfigFilePlanWithLock(
	ctx context.Context,
	targetPath string,
	scope config.Scope,
	waitBound time.Duration,
	perm fsio.SharedPerm,
	companionPID int,
	syncDirFn func(string) error,
	plan func(current []byte, existed bool, origin config.Origin) ([]byte, error),
) (retErr error) {
	lock, err := lockfile.Acquire(ctx, targetPath, lockfile.AcquireOptions{
		WaitBound:     waitBound,
		Perm:          perm,
		BaseMode:      0o666,
		CreateParents: true,
		CompanionPID:  companionPID,
		NoSyncDir:     true,
	})
	if err != nil {
		return mapLockError("config", targetPath, err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := lock.Rollback(); rbErr != nil {
			mapped := mapLockError("config", targetPath, rbErr)
			if retErr != nil {
				retErr = errors.Join(retErr, mapped)
			} else {
				retErr = mapped
			}
		}
	}()

	var (
		current []byte
		existed bool
	)
	if _, raw, rErr := fsio.ReadNonDir(targetPath); rErr != nil {
		if !errors.Is(rErr, os.ErrNotExist) {
			return &StorageFailureError{Path: targetPath, Op: "read", Cause: rErr}
		}
	} else {
		current = raw
		existed = true
	}

	origin := config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  targetPath,
	}
	updated, pErr := plan(current, existed, origin)
	if pErr != nil {
		return pErr
	}
	// Elide no-op writes.
	if (!existed && len(updated) == 0) || (existed && bytes.Equal(updated, current)) {
		return nil
	}

	if _, wErr := lock.Write(updated); wErr != nil {
		return mapLockError("config", targetPath, wErr)
	}
	committed = true
	if cErr := lock.Commit(ctx); cErr != nil {
		return mapLockError("config", targetPath, cErr)
	}
	dirSync := syncDirFn
	if dirSync == nil {
		dirSync = fsio.SyncDir
	}
	if sErr := dirSync(filepath.Dir(targetPath)); sErr != nil {
		return &OutcomeUnknownError{
			Path:      targetPath,
			Op:        "sync-dir",
			Completed: []string{"commit"},
			Uncertain: []string{"sync-dir"},
			Cause:     sErr,
		}
	}
	return nil
}

func editConfigFileWithLock(
	ctx context.Context,
	targetPath string,
	scope config.Scope,
	waitBound time.Duration,
	perm fsio.SharedPerm,
	companionPID int,
	syncDirFn func(string) error,
	validate func(updated []byte) error,
	ops ...config.EditOp,
) error {
	for _, op := range ops {
		if err := config.ValidateEditOp(op); err != nil {
			return err
		}
	}
	if len(ops) == 0 {
		return nil
	}
	return editConfigFilePlanWithLock(
		ctx,
		targetPath,
		scope,
		waitBound,
		perm,
		companionPID,
		syncDirFn,
		func(current []byte, _ bool, origin config.Origin) ([]byte, error) {
			updated := current
			for _, op := range ops {
				next, eErr := config.EditBytesContext(ctx, updated, origin, op)
				if eErr != nil {
					return nil, eErr
				}
				updated = next
			}
			if validate != nil {
				if vErr := validate(updated); vErr != nil {
					return nil, vErr
				}
			}
			return updated, nil
		},
	)
}

type metadataLockErrSpec struct {
	targetPath string
	op         string
	id         string
	completed  []string
	uncertain  []string
	onLockHeld func(lockPath string, sanitizedCause, rawErr error) error
}

func mapGitdirMetadataLockErr(spec metadataLockErrSpec, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.CombinedCause()
	case lockfile.KindLockHeld:
		lp := cmp.Or(c.Path, lockfile.LockPath(spec.targetPath))
		rawCause := err
		if c.CleanupErr != nil {
			rawCause = errors.Join(err, c.CleanupErr)
		}
		if spec.onLockHeld != nil {
			return spec.onLockHeld(lp, c.CombinedCause(), rawCause)
		}
		return &StorageFailureError{
			Path:  spec.targetPath,
			Op:    cmp.Or(spec.op, "lock"),
			ID:    spec.id,
			Cause: rawCause,
		}
	case lockfile.KindOutcomeUnknown:
		completed := slices.Clone(spec.completed)
		if len(completed) == 0 {
			completed = []string{"rename"}
		}
		uncertain := slices.Clone(spec.uncertain)
		if len(uncertain) == 0 {
			uncertain = []string{"sync-dir"}
		}
		return &OutcomeUnknownError{
			Path:      cmp.Or(spec.targetPath, c.Path),
			Op:        cmp.Or(spec.op, "commit"),
			ID:        spec.id,
			Completed: completed,
			Uncertain: uncertain,
			Cause:     c.CombinedCause(),
		}
	default:
		return &StorageFailureError{
			Path:  spec.targetPath,
			Op:    cmp.Or(spec.op, c.Op, "lockfile"),
			ID:    spec.id,
			Cause: c.CombinedCause(),
		}
	}
}

func mapLockError(resource, targetPath string, err error) error {
	return mapGitdirMetadataLockErr(metadataLockErrSpec{
		targetPath: targetPath,
		onLockHeld: func(lockPath string, sanitizedCause, _ error) error {
			return &reference.LockHeldError{
				Resource: resource,
				Path:     lockPath,
				Cause:    sanitizedCause,
			}
		},
	}, err)
}

func (r *Registry) ensureRelativeWorktreesEnabled(
	ctx context.Context,
	waitBound time.Duration,
	syncDirFn func(string) error,
) (RepositoryFormat, error) {
	commonConfig := filepath.Join(r.layout.CommonDir, "config")
	var validatedFmt RepositoryFormat
	var changed bool
	if err := editConfigFilePlanWithLock(
		ctx,
		commonConfig,
		config.ScopeLocal,
		waitBound,
		r.sharedPerm(),
		r.companionPID(),
		syncDirFn,
		func(current []byte, existed bool, origin config.Origin) ([]byte, error) {
			if !existed {
				return nil, &StorageFailureError{Path: commonConfig, Op: "read", Cause: os.ErrNotExist}
			}
			updated, f, didChange, uErr := upgradeFormatWithExtension(
				ctx,
				current,
				origin,
				commonConfig,
				"relativeWorktrees",
				func(rf RepositoryFormat) bool { return rf.RelativeWorktrees },
			)
			if uErr != nil {
				return nil, uErr
			}
			validatedFmt = f
			changed = didChange
			return updated, nil
		},
	); err != nil {
		return RepositoryFormat{}, err
	}

	if changed {
		coord := getCommonDirCoord(r.layout.CommonDir)
		for _, liveReg := range coord.liveRegistries() {
			liveReg.setMigratedFormat(validatedFmt)
		}
		r.setMigratedFormat(validatedFmt)
	}
	return validatedFmt, nil
}

// EnableWorktreeConfig enables `extensions.worktreeConfig=true` in
// `<commonDir>/config`, relocating any `core.bare=true` or `core.worktree`
// setting from `<commonDir>/config` to `<commonDir>/config.worktree` under
// atomic lockfiles.
func EnableWorktreeConfig(ctx context.Context, commonDir string, opts ConfigWriteOptions) (retErr error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in EnableWorktreeConfig is misuse")
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   commonDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if commonDir == "" || strings.IndexByte(commonDir, 0) >= 0 {
		return &InvalidWorktreeInputError{
			Path:   commonDir,
			Field:  "commonDir",
			Value:  commonDir,
			Reason: "commonDir must be non-empty without NUL bytes",
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	cleanCommon := filepath.Clean(commonDir)
	commonConfig := filepath.Join(cleanCommon, "config")
	mainWTConfig := filepath.Join(cleanCommon, "config.worktree")

	cfgLock, err := lockfile.Acquire(ctx, commonConfig, lockfile.AcquireOptions{
		WaitBound:     opts.WaitBound,
		Perm:          opts.Perm,
		BaseMode:      0o666,
		CreateParents: true,
		CompanionPID:  opts.CompanionPID,
		NoSyncDir:     true,
	})
	if err != nil {
		return mapLockError("config", commonConfig, err)
	}
	cfgCommitted := false
	defer func() {
		if cfgCommitted {
			return
		}
		if rbErr := cfgLock.Rollback(); rbErr != nil {
			mapped := mapLockError("config", commonConfig, rbErr)
			if retErr != nil {
				retErr = errors.Join(retErr, mapped)
			} else {
				retErr = mapped
			}
		}
	}()

	_, currentCommon, rErr := fsio.ReadNonDir(commonConfig)
	if rErr != nil {
		return &StorageFailureError{Path: commonConfig, Op: "read", Cause: rErr}
	}
	curFmt, wtCfg, pErr := parseRepositoryFormatAndWorktreeSettings(currentCommon, commonConfig)
	if pErr != nil {
		return pErr
	}
	if curFmt.WorktreeConfig {
		return nil
	}

	var moveToWT []config.EditOp
	var updateCommon []config.EditOp
	if wtCfg.hasBare && wtCfg.bare {
		moveToWT = append(moveToWT, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "bare"),
			Value: "true",
		})
		updateCommon = append(updateCommon, config.EditOp{
			Kind: config.EditUnsetAll,
			Key:  config.MustNewKey("core", "", "bare"),
		})
	}
	if wtCfg.hasWorktree {
		moveToWT = append(moveToWT, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "worktree"),
			Value: wtCfg.worktreePath,
		})
		updateCommon = append(updateCommon, config.EditOp{
			Kind: config.EditUnsetAll,
			Key:  config.MustNewKey("core", "", "worktree"),
		})
	}
	if !curFmt.HasVersion {
		updateCommon = append(updateCommon, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "repositoryformatversion"),
			Value: "0",
		})
	}
	updateCommon = append(updateCommon, config.EditOp{
		Kind:  config.EditReplaceAll,
		Key:   config.MustNewKey("extensions", "", "worktreeConfig"),
		Value: "true",
	})

	commonOrigin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  commonConfig,
	}
	updatedCommon := currentCommon
	for _, op := range updateCommon {
		next, eErr := config.EditBytesContext(ctx, updatedCommon, commonOrigin, op)
		if eErr != nil {
			return eErr
		}
		updatedCommon = next
	}
	newFmt, _, pErr2 := parseRepositoryFormatAndWorktreeSettings(updatedCommon, commonConfig)
	if pErr2 != nil {
		return pErr2
	}

	var (
		wtLock      *lockfile.FileLock
		wtCommitted bool
		wtExisted   bool
		wtCurrent   []byte
	)
	if len(moveToWT) > 0 {
		acqWT, wtAcqErr := lockfile.Acquire(ctx, mainWTConfig, lockfile.AcquireOptions{
			WaitBound:     opts.WaitBound,
			Perm:          opts.Perm,
			BaseMode:      0o666,
			CreateParents: true,
			CompanionPID:  opts.CompanionPID,
			NoSyncDir:     true,
		})
		if wtAcqErr != nil {
			return mapLockError("config", mainWTConfig, wtAcqErr)
		}
		wtLock = acqWT
		defer func() {
			if wtLock == nil || wtCommitted {
				return
			}
			if rbErr := wtLock.Rollback(); rbErr != nil {
				mapped := mapLockError("config", mainWTConfig, rbErr)
				if retErr != nil {
					retErr = errors.Join(retErr, mapped)
				} else {
					retErr = mapped
				}
			}
		}()

		if _, rawWT, wtReadErr := fsio.ReadNonDir(mainWTConfig); wtReadErr != nil {
			if !errors.Is(wtReadErr, os.ErrNotExist) {
				return &StorageFailureError{Path: mainWTConfig, Op: "read", Cause: wtReadErr}
			}
		} else {
			wtCurrent = rawWT
			wtExisted = true
		}

		wtOrigin := config.Origin{
			Scope: config.ScopeWorktree,
			Kind:  config.OriginKindFile,
			Name:  mainWTConfig,
		}
		updatedWT := wtCurrent
		for _, op := range moveToWT {
			next, eErr := config.EditBytesContext(ctx, updatedWT, wtOrigin, op)
			if eErr != nil {
				return eErr
			}
			updatedWT = next
		}
		if (!wtExisted && len(updatedWT) == 0) || (wtExisted && bytes.Equal(updatedWT, wtCurrent)) {
			_ = wtLock.Rollback()
			wtLock = nil
		} else {
			if _, wErr := wtLock.Write(updatedWT); wErr != nil {
				return mapLockError("config", mainWTConfig, wErr)
			}
			if sErr := wtLock.Sync(); sErr != nil {
				return mapLockError("config", mainWTConfig, sErr)
			}
		}
	}

	if _, wErr := cfgLock.Write(updatedCommon); wErr != nil {
		return mapLockError("config", commonConfig, wErr)
	}
	if sErr := cfgLock.Sync(); sErr != nil {
		return mapLockError("config", commonConfig, sErr)
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	commitCtx := context.WithoutCancel(ctx)
	if wtLock != nil {
		wtCommitted = true
		if wtCommitErr := wtLock.Commit(commitCtx); wtCommitErr != nil {
			return mapLockError("config", mainWTConfig, wtCommitErr)
		}
	}
	cfgCommitted = true
	if cfgCommitErr := cfgLock.Commit(commitCtx); cfgCommitErr != nil {
		if wtCommitted && !errors.Is(cfgCommitErr, lockfile.ErrOutcomeUnknown) {
			var rbErr error
			if !wtExisted {
				_, wtID, lErr := fsio.LstatWithIdentity(mainWTConfig)
				if lErr != nil && !errors.Is(lErr, os.ErrNotExist) {
					rbErr = lErr
				} else if lErr == nil {
					rbErr = fsio.UnlinkOwnedOpenFile(mainWTConfig, nil, wtID)
				}
			} else {
				rbErr = lockfile.WriteAtomic(commitCtx, mainWTConfig, wtCurrent, lockfile.TempOptions{
					Perm:     opts.Perm,
					BaseMode: 0o666,
				})
			}
			if rbErr != nil {
				return &OutcomeUnknownError{
					Path:      commonConfig,
					Op:        "enable worktree config",
					Uncertain: []string{commonConfig, mainWTConfig},
					Cause:     errors.Join(cfgCommitErr, rbErr),
				}
			}
		}
		return mapLockError("config", commonConfig, cfgCommitErr)
	}

	dirSync := opts.syncDir
	if dirSync == nil {
		dirSync = fsio.SyncDir
	}
	if sErr := dirSync(cleanCommon); sErr != nil {
		return &OutcomeUnknownError{
			Path:      commonConfig,
			Op:        "sync-dir",
			Completed: []string{"commit"},
			Uncertain: []string{"sync-dir"},
			Cause:     sErr,
		}
	}

	coord := getCommonDirCoord(cleanCommon)
	for _, liveReg := range coord.liveRegistries() {
		liveReg.setMigratedFormat(newFmt)
	}
	return nil
}

// PublishWorktreeConfig publishes entries to `<worktreeGitDir>/config.worktree`
// under `config.worktree.lock` only when `extensions.worktreeConfig` is enabled
// in `<commonDir>/config`.
func PublishWorktreeConfig(
	ctx context.Context,
	commonDir string,
	worktreeGitDir string,
	entries []config.Entry,
	opts ConfigWriteOptions,
) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in PublishWorktreeConfig is misuse")
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   worktreeGitDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if commonDir == "" || worktreeGitDir == "" || strings.IndexByte(commonDir, 0) >= 0 || strings.IndexByte(worktreeGitDir, 0) >= 0 {
		return &InvalidWorktreeInputError{
			Path:   worktreeGitDir,
			Field:  "worktreeGitDir",
			Reason: "commonDir and worktreeGitDir must be non-empty without NUL bytes",
		}
	}
	editOps := make([]config.EditOp, len(entries))
	for i, e := range entries {
		op := config.EditOp{
			Kind:      config.EditAdd,
			Key:       e.Key,
			Value:     e.Value,
			Valueless: e.Valueless,
		}
		if err := config.ValidateEditOp(op); err != nil {
			return err
		}
		editOps[i] = op
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	curFmt, err := ReadRepositoryFormat(filepath.Join(commonDir, "config"))
	if err != nil {
		return err
	}
	if !curFmt.WorktreeConfig {
		return &InvalidWorktreeInputError{
			Path:   filepath.Join(worktreeGitDir, "config.worktree"),
			Field:  "WorktreeConfig",
			Reason: "per-worktree configuration requires extensions.worktreeConfig=true",
		}
	}
	if len(editOps) == 0 {
		return nil
	}
	return editConfigFileWithLock(
		ctx,
		filepath.Join(worktreeGitDir, "config.worktree"),
		config.ScopeWorktree,
		opts.WaitBound,
		opts.Perm,
		opts.CompanionPID,
		opts.syncDir,
		nil,
		editOps...,
	)
}

// PublishSparseCheckoutPatterns atomically publishes patterns to
// `<worktreeGitDir>/info/sparse-checkout` via `lockfile`.
func PublishSparseCheckoutPatterns(
	ctx context.Context,
	worktreeGitDir string,
	patterns []byte,
	opts ConfigWriteOptions,
) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in PublishSparseCheckoutPatterns is misuse")
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   worktreeGitDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if worktreeGitDir == "" || strings.IndexByte(worktreeGitDir, 0) >= 0 {
		return &InvalidWorktreeInputError{
			Path:   worktreeGitDir,
			Field:  "worktreeGitDir",
			Reason: "worktreeGitDir must be non-empty without NUL bytes",
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	syncDirFn := opts.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	cleanGitDir := filepath.Clean(worktreeGitDir)
	infoDir := filepath.Join(cleanGitDir, "info")
	createdInfo := false
	if infoFI, existedErr := os.Lstat(infoDir); existedErr == nil {
		if infoFI.Mode()&os.ModeSymlink != 0 || !infoFI.IsDir() {
			return &StorageFailureError{
				Path:  infoDir,
				Op:    "lstat",
				Cause: errors.New("info entry is a symlink or non-directory"),
			}
		}
	} else if errors.Is(existedErr, os.ErrNotExist) {
		if mkErr := os.Mkdir(infoDir, 0o777); mkErr != nil {
			if !errors.Is(mkErr, os.ErrExist) {
				return &StorageFailureError{Path: infoDir, Op: "mkdir", Cause: mkErr}
			}
			reFI, reErr := os.Lstat(infoDir)
			if reErr != nil || reFI.Mode()&os.ModeSymlink != 0 || !reFI.IsDir() {
				return &StorageFailureError{
					Path:  infoDir,
					Op:    "lstat",
					Cause: cmp.Or(reErr, errors.New("info entry is a symlink or non-directory")),
				}
			}
		} else {
			createdInfo = true
			if !opts.Perm.IsUmask() {
				_ = fsio.ChmodCreatedDir(infoDir, opts.Perm)
			}
		}
	} else {
		return &StorageFailureError{Path: infoDir, Op: "lstat", Cause: existedErr}
	}
	if createdInfo {
		if sErr := syncDirFn(cleanGitDir); sErr != nil {
			return &StorageFailureError{Path: cleanGitDir, Op: "sync-dir", Cause: sErr}
		}
	}

	targetPath := filepath.Join(infoDir, "sparse-checkout")
	lock, err := lockfile.Acquire(ctx, targetPath, lockfile.AcquireOptions{
		WaitBound:    opts.WaitBound,
		Perm:         opts.Perm,
		BaseMode:     0o666,
		CompanionPID: opts.CompanionPID,
		NoSyncDir:    true,
	})
	if err != nil {
		return mapLockError("sparse-checkout", targetPath, err)
	}
	committed := false
	var retErr error
	defer func() {
		if committed {
			return
		}
		if rbErr := lock.Rollback(); rbErr != nil {
			mapped := mapLockError("sparse-checkout", targetPath, rbErr)
			if retErr != nil {
				retErr = errors.Join(retErr, mapped)
			} else {
				retErr = mapped
			}
		}
	}()
	if _, wErr := lock.Write(patterns); wErr != nil {
		retErr = mapLockError("sparse-checkout", targetPath, wErr)
		return retErr
	}
	committed = true
	if cErr := lock.Commit(ctx); cErr != nil {
		return mapLockError("sparse-checkout", targetPath, cErr)
	}
	if sErr := syncDirFn(infoDir); sErr != nil {
		return &OutcomeUnknownError{
			Path:      targetPath,
			Op:        "sync-dir",
			Completed: []string{"commit"},
			Uncertain: []string{"sync-dir"},
			Cause:     sErr,
		}
	}
	return retErr
}

type resolvedTargetEntry struct {
	isMain       bool
	id           string
	regDir       string
	gitDirLink   string
	worktreePath string
	backlinkErr  error
}

// resolveExistingTarget resolves target against r's on-disk registrations
// BEFORE cancellation checks so unregistered targets are reported first even
// when ctx is already cancelled.
func (r *Registry) resolveExistingTarget(target worktree.Target) (resolvedTargetEntry, error) {
	if err := r.checkClosed("resolve-target"); err != nil {
		return resolvedTargetEntry{}, err
	}
	if target.IsZero() {
		return resolvedTargetEntry{}, &InvalidWorktreeInputError{
			Path:   r.layout.CommonDir,
			Field:  "Target",
			Reason: "empty worktree Target",
		}
	}

	mainPath, hasMain, err := r.resolveMainWorktreePath()
	if err != nil {
		return resolvedTargetEntry{}, err
	}
	entries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return resolvedTargetEntry{}, err
	}

	linkedByID := make(map[string]resolvedTargetEntry, len(entries))
	for _, ent := range entries {
		id := ent.Name()
		if id == "" || strings.HasPrefix(id, ".") {
			continue
		}
		regDir := filepath.Join(r.layout.CommonDir, "worktrees", id)
		fi, stErr := os.Stat(regDir)
		if stErr != nil || !fi.IsDir() {
			continue
		}
		gdLink, wtPath, bErr := readBacklinkGitDir(regDir)
		linkedByID[id] = resolvedTargetEntry{
			id:           id,
			regDir:       regDir,
			gitDirLink:   gdLink,
			worktreePath: wtPath,
			backlinkErr:  bErr,
		}
	}

	matchPath := func(raw string) (resolvedTargetEntry, bool) {
		if raw == "" || strings.IndexByte(raw, 0) >= 0 {
			return resolvedTargetEntry{}, false
		}
		abs, aErr := filepath.Abs(raw)
		if aErr != nil {
			abs = filepath.Clean(raw)
		}
		canonLeaf := canonicalizeParentKeepLeaf(abs)
		canonFull := fsio.CanonicalizeBestEffort(abs)
		if hasMain && (mainPath == canonLeaf || mainPath == canonFull) {
			return resolvedTargetEntry{
				isMain:       true,
				regDir:       r.layout.CommonDir,
				worktreePath: mainPath,
			}, true
		}
		for _, le := range linkedByID {
			if le.worktreePath != "" && (le.worktreePath == canonLeaf || le.worktreePath == canonFull) {
				return le, true
			}
		}
		return resolvedTargetEntry{}, false
	}

	if target.HasContradiction() {
		if target.ID != "" {
			if _, ok := linkedByID[target.ID]; !ok {
				return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: target.ID}
			}
		}
		if target.Path != "" {
			if _, ok := matchPath(target.Path); !ok {
				return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: target.Path}
			}
		}
		if target.Main && !hasMain {
			return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: "main"}
		}
		return resolvedTargetEntry{}, &InvalidWorktreeInputError{
			Path:   r.layout.CommonDir,
			Field:  "Target",
			Value:  target.Label(),
			Reason: "contradictory main/ID/Path selectors",
		}
	}

	if target.Main {
		if !hasMain {
			return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: "main"}
		}
		return resolvedTargetEntry{
			isMain:       true,
			regDir:       r.layout.CommonDir,
			worktreePath: mainPath,
		}, nil
	}
	if target.ID != "" {
		le, ok := linkedByID[target.ID]
		if !ok {
			return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: target.ID}
		}
		return le, nil
	}
	if matched, ok := matchPath(target.Path); ok {
		return matched, nil
	}
	return resolvedTargetEntry{}, &worktree.NotRegisteredError{Name: target.Path}
}

func (r *Registry) pathAlreadyListed(canonCandidate, excludeID string) (bool, error) {
	canonTarget := fsio.CanonicalizeBestEffort(canonCandidate)
	mainPath, hasMain, err := r.resolveMainWorktreePath()
	if err != nil {
		return false, err
	}
	if hasMain && mainPath != "" {
		canonMain := fsio.CanonicalizeBestEffort(mainPath)
		if mainPath == canonCandidate || canonMain == canonTarget || fsio.IsPathWithinRoot(canonMain, canonTarget) {
			return true, nil
		}
	}
	entries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return false, err
	}
	for _, ent := range entries {
		id := ent.Name()
		if id == "" || strings.HasPrefix(id, ".") || id == excludeID {
			continue
		}
		regDir := filepath.Join(r.layout.CommonDir, "worktrees", id)
		fi, stErr := os.Stat(regDir)
		if stErr != nil || !fi.IsDir() {
			continue
		}
		_, wtPath, bErr := readBacklinkGitDir(regDir)
		if bErr == nil && wtPath != "" {
			canonOther := fsio.CanonicalizeBestEffort(wtPath)
			if wtPath == canonCandidate || canonOther == canonTarget || fsio.IsPathWithinRoot(canonOther, canonTarget) {
				return true, nil
			}
		}
	}
	return false, nil
}

// removeWorktreeTreeNoFollow removes all entries beneath root without following
// symlinks, optionally skipping top-level skipTopName, then removes root itself
// when removeRoot is true.
func removeWorktreeTreeNoFollow(
	root string,
	skipTopName string,
	removeRoot bool,
	onUnlink func(path string) error,
	removed *[]string,
) error {
	var walk func(dir string, isTop bool) error
	walk = func(dir string, isTop bool) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if fsio.IsMissingOrNotDir(err) {
				return nil
			}
			return &StorageFailureError{Path: dir, Op: "readdir", Cause: err}
		}
		for _, ent := range entries {
			if isTop && skipTopName != "" && ent.Name() == skipTopName {
				continue
			}
			child := filepath.Join(dir, ent.Name())
			fi, childID, lErr := fsio.LstatWithIdentity(child)
			if lErr != nil {
				if fsio.IsMissingOrNotDir(lErr) {
					continue
				}
				return &StorageFailureError{Path: child, Op: "lstat", Cause: lErr}
			}
			if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
				if fi.Mode()&0o200 == 0 || fi.Mode()&0o700 != 0o700 {
					_ = fsio.ChmodDir(child, 0o700)
				}
				if wErr := walk(child, false); wErr != nil {
					return wErr
				}
				if onUnlink != nil {
					if hErr := onUnlink(child); hErr != nil {
						return &StorageFailureError{Path: child, Op: "rmdir", Cause: hErr}
					}
				}
				if rmErr := fsio.RemoveEmptyDir(child); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return &StorageFailureError{Path: child, Op: "rmdir", Cause: rmErr}
				}
				if removed != nil {
					*removed = append(*removed, child)
				}
				continue
			}
			if onUnlink != nil {
				if hErr := onUnlink(child); hErr != nil {
					return &StorageFailureError{Path: child, Op: "unlink", Cause: hErr}
				}
			}
			if rmErr := fsio.UnlinkOwnedOpenFile(child, nil, childID); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return &StorageFailureError{Path: child, Op: "unlink", Cause: rmErr}
			}
			if removed != nil {
				*removed = append(*removed, child)
			}
		}
		return nil
	}
	if err := walk(root, true); err != nil {
		return err
	}
	if removeRoot {
		if onUnlink != nil {
			if hErr := onUnlink(root); hErr != nil {
				return &StorageFailureError{Path: root, Op: "rmdir", Cause: hErr}
			}
		}
		if rmErr := fsio.RemoveEmptyDir(root); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &StorageFailureError{Path: root, Op: "rmdir", Cause: rmErr}
		}
		if removed != nil {
			*removed = append(*removed, root)
		}
	}
	return nil
}

// cleanUnregisteredRoutedRefResidue removes `<refRoot>/worktrees/<id>` when no
// `<CommonDir>/worktrees/<id>` registration exists.
func (r *Registry) cleanUnregisteredRoutedRefResidue(
	id string,
	refRoot string,
	syncDirFn func(string) error,
	removed *[]string,
) error {
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	cleanCommon := filepath.Clean(r.layout.CommonDir)
	cleanRefRoot := filepath.Clean(refRoot)
	if cleanRefRoot == "" || cleanRefRoot == cleanCommon {
		return nil
	}
	regDir := filepath.Join(cleanCommon, "worktrees", id)
	if _, err := os.Lstat(regDir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return &StorageFailureError{Path: regDir, Op: "lstat", Cause: err}
	}

	routedDir := filepath.Join(cleanRefRoot, "worktrees", id)
	fi, lErr := os.Lstat(routedDir)
	if lErr != nil {
		if fsio.IsMissingOrNotDir(lErr) {
			return nil
		}
		return &StorageFailureError{Path: routedDir, Op: "lstat", ID: id, RetainedPaths: []string{routedDir}, Cause: lErr}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		if rmErr := os.Remove(routedDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &StorageFailureError{Path: routedDir, Op: "unlink", ID: id, RetainedPaths: []string{routedDir}, Cause: rmErr}
		}
		if removed != nil {
			*removed = append(*removed, routedDir)
		}
	} else {
		if err := removeWorktreeTreeNoFollow(routedDir, "", true, nil, removed); err != nil {
			var sf *StorageFailureError
			if errors.As(err, &sf) {
				sf.ID = id
				sf.RetainedPaths = []string{routedDir}
			}
			return err
		}
	}
	parentWorktrees := filepath.Join(cleanRefRoot, "worktrees")
	if sErr := syncDirFn(parentWorktrees); sErr != nil {
		return &OutcomeUnknownError{
			Path:      routedDir,
			Op:        "sync-dir",
			ID:        id,
			Completed: []string{"remove-routed-residue"},
			Uncertain: []string{"sync-dir"},
			Cause:     sErr,
		}
	}
	if ents, dErr := os.ReadDir(parentWorktrees); dErr == nil && len(ents) == 0 {
		_ = fsio.RemoveEmptyDir(parentWorktrees)
		_ = syncDirFn(cleanRefRoot)
	}
	return nil
}

// Add registers a new linked worktree in `<CommonDir>/worktrees/<id>/` and
// creates its empty storage root and `.git` file without performing checkout.
func (r *Registry) Add(ctx context.Context, opts AddOptions) (*worktree.Worktree, Registration, error) {
	return r.addWithHooks(ctx, opts, addHooks{})
}

func (r *Registry) addWithHooks(ctx context.Context, opts AddOptions, hooks addHooks) (*worktree.Worktree, Registration, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Add is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, Registration{}, err
	}
	if err := r.checkClosed("add"); err != nil {
		return nil, Registration{}, err
	}
	if opts.WaitBound < 0 {
		return nil, Registration{}, &InvalidWorktreeInputError{
			Path:   r.layout.CommonDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if err := validateLinkPathInput(opts.Path, "Path", r.layout.CommonDir); err != nil {
		return nil, Registration{}, err
	}
	if opts.ID != "" && !worktree.ValidateRegistrationID(opts.ID) {
		return nil, Registration{}, &InvalidWorktreeInputError{
			ID:     opts.ID,
			Path:   opts.Path,
			Field:  "ID",
			Value:  opts.ID,
			Reason: "registration ID must be a single safe non-dot path component",
		}
	}
	if !opts.Lock && opts.LockReason != "" {
		return nil, Registration{}, &InvalidWorktreeInputError{
			Path:   opts.Path,
			Field:  "LockReason",
			Value:  opts.LockReason,
			Reason: "LockReason requires Lock to be true",
		}
	}

	hasBranch := !opts.Branch.IsZero()
	hasCommit := opts.Commit.IsSet()
	if hasBranch == hasCommit {
		return nil, Registration{}, &InvalidWorktreeInputError{
			Path:   opts.Path,
			Field:  "Branch/Commit",
			Reason: "exactly one of Branch (symbolic HEAD) or Commit (detached HEAD) must be supplied",
		}
	}

	effObjs := r.effectiveObjects()
	format := effObjs.Format()
	if hasBranch {
		rawBr := opts.Branch.String()
		if _, nErr := reference.NewName(rawBr); nErr != nil {
			return nil, Registration{}, nErr
		}
		if !strings.HasPrefix(rawBr, "refs/heads/") || len(rawBr) == len("refs/heads/") {
			return nil, Registration{}, &InvalidWorktreeInputError{
				Path:   opts.Path,
				Field:  "Branch",
				Value:  rawBr,
				Reason: `worktree branch must begin with "refs/heads/"`,
			}
		}
		if IsMetadataPath(rawBr) || !files.IsSafeRelativeRefPath(rawBr) {
			return nil, Registration{}, &reference.InvalidNameError{
				Name:   rawBr,
				Reason: "branch name violates physical .git layout safety",
			}
		}
	} else if opts.Commit.Format() != format {
		return nil, Registration{}, &object.FormatMismatchError{
			Expected: format,
			Actual:   opts.Commit.Format(),
			ID:       opts.Commit,
		}
	}

	for _, entry := range opts.WorktreeConfig {
		if err := config.ValidateEditOp(config.EditOp{
			Kind:      config.EditAdd,
			Key:       entry.Key,
			Value:     entry.Value,
			Valueless: entry.Valueless,
		}); err != nil {
			return nil, Registration{}, err
		}
	}

	absPath, aErr := resolveInputAgainstBase(opts.Path, "")
	if aErr != nil {
		return nil, Registration{}, aErr
	}
	worktreePath := canonicalizeParentKeepLeaf(absPath)
	if isRootOrDotPath(worktreePath) {
		return nil, Registration{}, &InvalidWorktreeInputError{
			Path:   opts.Path,
			Field:  "Path",
			Value:  opts.Path,
			Reason: "root directory cannot be a linked worktree",
		}
	}

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := r.sharedPerm()
	coord := getCommonDirCoord(r.layout.CommonDir)

	worktreesRoot := filepath.Join(r.layout.CommonDir, "worktrees")
	opCtx, releaseWTCoord, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, worktreesRoot)
	if cErr != nil {
		return nil, Registration{}, cErr
	}
	defer releaseWTCoord()

	curFmt, err := ReadRepositoryFormat(filepath.Join(r.layout.CommonDir, "config"))
	if err != nil {
		return nil, Registration{}, err
	}
	r.setMigratedFormat(curFmt)
	if len(opts.WorktreeConfig) > 0 && !curFmt.WorktreeConfig {
		return nil, Registration{}, &InvalidWorktreeInputError{
			Path:   opts.Path,
			Field:  "WorktreeConfig",
			Reason: "WorktreeConfig requires extensions.worktreeConfig=true",
		}
	}

	// Destination and supplied-ID occupancy check under registry coordination.
	if listed, lErr := r.pathAlreadyListed(worktreePath, ""); lErr != nil {
		return nil, Registration{}, lErr
	} else if listed {
		return nil, Registration{}, &worktree.ExistsError{
			Path:   worktreePath,
			Reason: "destination path is already registered",
		}
	}
	if err := r.rejectCommonDirOverlap("", worktreePath, "Path"); err != nil {
		return nil, Registration{}, err
	}

	var destExistedEmpty bool
	if fi, stErr := os.Lstat(worktreePath); stErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, Registration{}, &worktree.ExistsError{
				Path:   worktreePath,
				Reason: "destination path already holds a non-directory entry",
			}
		}
		ents, dErr := os.ReadDir(worktreePath)
		if dErr != nil {
			return nil, Registration{}, &StorageFailureError{Path: worktreePath, Op: "readdir", Cause: dErr}
		}
		if len(ents) > 0 {
			return nil, Registration{}, &worktree.ExistsError{
				Path:   worktreePath,
				Reason: "destination directory is not empty",
			}
		}
		destExistedEmpty = true
	} else if !errors.Is(stErr, os.ErrNotExist) {
		if fsio.IsNotDir(stErr) {
			return nil, Registration{}, &worktree.ExistsError{
				Path:   worktreePath,
				Reason: "ancestor of destination path is not a directory",
			}
		}
		return nil, Registration{}, &StorageFailureError{Path: worktreePath, Op: "lstat", Cause: stErr}
	}

	if opts.ID != "" {
		suppliedRegDir := filepath.Join(worktreesRoot, opts.ID)
		if _, stErr := os.Lstat(suppliedRegDir); stErr == nil {
			return nil, Registration{}, &worktree.ExistsError{
				Name:   opts.ID,
				Path:   worktreePath,
				Reason: "registration ID is already occupied",
			}
		} else if !errors.Is(stErr, os.ErrNotExist) {
			return nil, Registration{}, &StorageFailureError{Path: suppliedRegDir, Op: "lstat", Cause: stErr}
		}
		if _, _, _, lErr := formatWorktreeLinks(suppliedRegDir, worktreePath, opts.RelativePaths); lErr != nil {
			return nil, Registration{}, lErr
		}
	} else {
		probeID := worktree.SanitizeWorktreeID(filepath.Base(worktreePath))
		if _, _, _, lErr := formatWorktreeLinks(filepath.Join(worktreesRoot, probeID), worktreePath, opts.RelativePaths); lErr != nil {
			return nil, Registration{}, lErr
		}
	}

	// Validate detached target commit or symbolic branch & checked-out-branch rule
	// BEFORE claiming the registration directory.
	if hasCommit {
		if vErr := validateRegistryAddHeadRef(opCtx, r.effectiveRefValidator(), reference.Name{}, opts.Commit, false); vErr != nil {
			return nil, Registration{}, vErr
		}
		obj, oErr := effObjs.Object(opCtx, opts.Commit)
		if oErr != nil {
			return nil, Registration{}, oErr
		}
		if obj.Kind() != object.KindCommit {
			return nil, Registration{}, &object.UnexpectedObjectTypeError{
				ID:       opts.Commit,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
	} else {
		if vErr := validateRegistryAddHeadRef(opCtx, r.effectiveRefValidator(), opts.Branch, object.ID{}, true); vErr != nil {
			return nil, Registration{}, vErr
		}
		if repo := r.boundRepository(); repo != nil {
			if bErr := repo.CheckBranchNotCheckedOut(opCtx, opts.Branch, opts.AllowCheckedOut); bErr != nil {
				return nil, Registration{}, bErr
			}
		} else if !opts.AllowCheckedOut && !reference.AllowCheckedOut(opCtx) && !reference.AllowCheckedOutRef(opCtx, opts.Branch) {
			if cErr := r.checkBranchNotCheckedOutStandalone(opCtx, opts.Branch); cErr != nil {
				return nil, Registration{}, cErr
			}
		}
	}

	if err := checkContext(opCtx); err != nil {
		return nil, Registration{}, err
	}

	layoutSnap := r.Layout()
	refRoot := layoutSnap.ReferenceStorageRoot()
	distinctRefRoot := curFmt.HasRefStoragePayload && filepath.Clean(refRoot) != filepath.Clean(r.layout.CommonDir)

	var (
		createdStorageDirs []string
		claimedID          string
		regDir             string
		wtRefDir           string
		claimedReg         bool
		claimedRefDir      bool
	)

	// rollbackBeforeDotGit cleans up prepared registration/storage state on
	// definite failure before `.git` publication.
	rollbackBeforeDotGit := func(origErr error) (*worktree.Worktree, Registration, error) {
		var retained []string
		cleanCtx := context.WithoutCancel(opCtx)
		_ = cleanCtx

		dotgitCandidate := filepath.Join(worktreePath, ".git")
		if hooks.cleanupFailPath != "" && hooks.cleanupFailPath == dotgitCandidate {
			retained = append(retained, dotgitCandidate)
		} else if _, lErr := os.Lstat(dotgitCandidate); lErr == nil {
			if rmErr := os.Remove(dotgitCandidate); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retained = append(retained, dotgitCandidate)
			}
		}

		for i := len(createdStorageDirs) - 1; i >= 0; i-- {
			d := createdStorageDirs[i]
			if hooks.cleanupFailPath != "" && hooks.cleanupFailPath == d {
				retained = append(retained, d)
				continue
			}
			if rmErr := fsio.RemoveEmptyDir(d); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retained = append(retained, d)
			} else {
				_ = syncDirFn(filepath.Dir(d))
			}
		}

		if claimedRefDir && wtRefDir != "" && wtRefDir != regDir {
			if hooks.cleanupFailPath != "" && hooks.cleanupFailPath == wtRefDir {
				retained = append(retained, wtRefDir)
			} else if rmErr := removeWorktreeTreeNoFollow(wtRefDir, "", true, nil, nil); rmErr != nil {
				retained = append(retained, wtRefDir)
			} else {
				_ = syncDirFn(filepath.Dir(wtRefDir))
			}
		}

		if claimedReg && regDir != "" {
			if hooks.cleanupFailPath != "" && hooks.cleanupFailPath == regDir {
				retained = append(retained, regDir)
			} else {
				lockedNow, _, lErr := readLockFileState(regDir)
				if lErr != nil || !lockedNow {
					// Ownership marker vanished concurrently; do not clobber foreign state.
					retained = append(retained, regDir)
				} else if rmErr := removeWorktreeTreeNoFollow(regDir, "", true, nil, nil); rmErr != nil {
					retained = append(retained, regDir)
				} else {
					_ = syncDirFn(worktreesRoot)
					if ents, dErr := os.ReadDir(worktreesRoot); dErr == nil && len(ents) == 0 {
						_ = fsio.RemoveEmptyDir(worktreesRoot)
						_ = syncDirFn(r.layout.CommonDir)
					}
				}
			}
		}

		if len(retained) > 0 {
			return nil, Registration{}, &StorageFailureError{
				Path:          cmp.Or(regDir, worktreePath),
				Op:            "cleanup-add",
				ID:            claimedID,
				RetainedPaths: retained,
				Cause:         origErr,
			}
		}
		return nil, Registration{}, origErr
	}

	if err := fsio.EnsureDir(worktreesRoot, perm); err != nil {
		return nil, Registration{}, &StorageFailureError{Path: worktreesRoot, Op: "mkdir", Cause: err}
	}

	// Claim `<CommonDir>/worktrees/<id>/` create-only, cleaning unregistered routed
	// residue first when using a distinct reference storage root.
	if opts.ID != "" {
		if distinctRefRoot {
			if rErr := r.cleanUnregisteredRoutedRefResidue(opts.ID, refRoot, syncDirFn, nil); rErr != nil {
				return nil, Registration{}, rErr
			}
		}
		candDir := filepath.Join(worktreesRoot, opts.ID)
		if mkErr := os.Mkdir(candDir, 0o777); mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				return nil, Registration{}, &worktree.ExistsError{
					Name:   opts.ID,
					Path:   worktreePath,
					Reason: "registration ID is already occupied",
				}
			}
			return nil, Registration{}, &StorageFailureError{Path: candDir, Op: "mkdir", Cause: mkErr}
		}
		if !perm.IsUmask() {
			_ = fsio.ChmodCreatedDir(candDir, perm)
		}
		claimedID = opts.ID
		regDir = candDir
		claimedReg = true
	} else {
		baseID := worktree.SanitizeWorktreeID(filepath.Base(worktreePath))
		cand := baseID
		for suffix := 1; ; suffix++ {
			if _, stErr := os.Lstat(filepath.Join(worktreesRoot, cand)); stErr == nil {
				cand = baseID + strconv.Itoa(suffix)
				continue
			}
			if distinctRefRoot {
				if rErr := r.cleanUnregisteredRoutedRefResidue(cand, refRoot, syncDirFn, nil); rErr != nil {
					return nil, Registration{}, rErr
				}
			}
			candDir := filepath.Join(worktreesRoot, cand)
			mkErr := os.Mkdir(candDir, 0o777)
			if mkErr == nil {
				if !perm.IsUmask() {
					_ = fsio.ChmodCreatedDir(candDir, perm)
				}
				claimedID = cand
				regDir = candDir
				claimedReg = true
				break
			}
			if !errors.Is(mkErr, os.ErrExist) {
				return nil, Registration{}, &StorageFailureError{Path: candDir, Op: "mkdir", Cause: mkErr}
			}
			cand = baseID + strconv.Itoa(suffix)
		}
	}
	coord.wtCoord.setPath(regDir)

	// Immediately create `locked` create-only containing `initializing\n` without
	// rename BEFORE populating any other registration file.
	lockedPath := filepath.Join(regDir, "locked")
	if wErr := writeNewStagedFileDurable(lockedPath, []byte("initializing\n"), 0o644, perm, false); wErr != nil {
		var sf *StorageFailureError
		if errors.As(wErr, &sf) && sf != nil {
			sf.ID = claimedID
		}
		return rollbackBeforeDotGit(wErr)
	}
	if sErr := syncDirFn(regDir); sErr != nil {
		return rollbackBeforeDotGit(&StorageFailureError{Path: regDir, Op: "sync-dir", ID: claimedID, Cause: sErr})
	}
	if sErr := syncDirFn(worktreesRoot); sErr != nil {
		return rollbackBeforeDotGit(&StorageFailureError{Path: worktreesRoot, Op: "sync-dir", ID: claimedID, Cause: sErr})
	}
	if hooks.afterMarker != nil {
		if hErr := hooks.afterMarker(regDir); hErr != nil {
			return rollbackBeforeDotGit(hErr)
		}
	}

	// Claim routed `<reference-root>/worktrees/<id>` create-only when distinct.
	if distinctRefRoot {
		routedParent := filepath.Join(refRoot, "worktrees")
		if err := fsio.EnsureDir(routedParent, perm); err != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: routedParent, Op: "mkdir", ID: claimedID, Cause: err})
		}
		wtRefDir = filepath.Join(routedParent, claimedID)
		if mkErr := os.Mkdir(wtRefDir, 0o777); mkErr != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: wtRefDir, Op: "mkdir", ID: claimedID, Cause: mkErr})
		}
		if !perm.IsUmask() {
			_ = fsio.ChmodCreatedDir(wtRefDir, perm)
		}
		claimedRefDir = true
	} else {
		wtRefDir = regDir
	}

	// Publish `<regDir>/gitdir` BEFORE creating `worktreePath`, `HEAD`, or `index`
	// so any interrupted `Add` claim records `worktreePath` for `Unlock` +
	// `Remove`. When `opts.RelativePaths` is requested on a repository that has not
	// yet enabled `extensions.relativeWorktrees`, write an absolute backlink
	// initially so `<CommonDir>/config` stays untouched until pre-publication
	// `checkContext` succeeds.
	canonRegDir := fsio.CanonicalizeBestEffort(regDir)
	useRelInitial := opts.RelativePaths && curFmt.RelativeWorktrees && curFmt.Version >= 1
	initialGitdirBytes, _, _, initLinkErr := formatWorktreeLinks(canonRegDir, worktreePath, useRelInitial)
	if initLinkErr != nil {
		return rollbackBeforeDotGit(initLinkErr)
	}
	if _, pErr := publishAtomicFile(filepath.Join(regDir, "gitdir"), initialGitdirBytes, perm, syncDirFn); pErr != nil {
		return rollbackBeforeDotGit(pErr)
	}

	// Create empty worktree storage root (and missing ancestors) without checkout.
	if !destExistedEmpty {
		dirsToMake, dErr := collectMissingDirs(worktreePath)
		if dErr != nil {
			return rollbackBeforeDotGit(dErr)
		}
		for _, d := range dirsToMake {
			if mkErr := os.Mkdir(d, 0o777); mkErr != nil {
				if errors.Is(mkErr, os.ErrExist) {
					return rollbackBeforeDotGit(&worktree.ExistsError{Path: worktreePath, Reason: "destination path became occupied"})
				}
				return rollbackBeforeDotGit(&StorageFailureError{Path: d, Op: "mkdir", ID: claimedID, Cause: mkErr})
			}
			if !perm.IsUmask() {
				_ = fsio.ChmodCreatedDir(d, perm)
			}
			createdStorageDirs = append(createdStorageDirs, d)
			if sErr := syncDirFn(filepath.Dir(d)); sErr != nil {
				return rollbackBeforeDotGit(&StorageFailureError{Path: filepath.Dir(d), Op: "sync-dir", ID: claimedID, Cause: sErr})
			}
		}
	}
	if hooks.crashAfterStorage != nil {
		if cErr := hooks.crashAfterStorage(regDir, worktreePath); cErr != nil {
			// Simulate ungraceful process termination before rollback runs.
			return nil, Registration{}, cErr
		}
	}

	// Canonicalize worktreePath now that its directory exists so relative/absolute
	// links match native realpath resolution.
	canonWTPath := fsio.CanonicalizeBestEffort(worktreePath)
	gitdirBytes, dotgitBytes, expectedDotGitPath, linkErr := formatWorktreeLinks(canonRegDir, canonWTPath, opts.RelativePaths)
	if linkErr != nil {
		return rollbackBeforeDotGit(linkErr)
	}

	// Populate `commondir`.
	if _, pErr := publishAtomicFile(filepath.Join(regDir, "commondir"), []byte("../..\n"), perm, syncDirFn); pErr != nil {
		return rollbackBeforeDotGit(pErr)
	}

	// Populate private reference store and recognition stubs.
	if curFmt.HasRefStoragePayload {
		if err := fsio.EnsureDir(filepath.Join(regDir, "refs"), perm); err != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: filepath.Join(regDir, "refs"), Op: "mkdir", ID: claimedID, Cause: err})
		}
		stubHeads := "this worktree stores references in " + curFmt.RefStoragePayload + "/worktrees/" + claimedID + "\n"
		if _, pErr := publishAtomicFile(filepath.Join(regDir, "HEAD"), []byte(DummyRecognitionHead), perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
		if _, pErr := publishAtomicFile(filepath.Join(regDir, "refs", "heads"), []byte(stubHeads), perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
	}

	switch curFmt.RefBackend {
	case RefBackendFiles:
		var headBytes []byte
		if hasBranch {
			headBytes = []byte("ref: " + opts.Branch.String() + "\n")
		} else {
			headBytes = []byte(opts.Commit.String() + "\n")
		}
		if _, pErr := publishAtomicFile(filepath.Join(wtRefDir, "HEAD"), headBytes, perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
	case RefBackendReftable:
		rtDir := filepath.Join(wtRefDir, "reftable")
		if err := fsio.EnsureDir(rtDir, perm); err != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: rtDir, Op: "mkdir", ID: claimedID, Cause: err})
		}
		var rtOpts refreftable.Options
		if r.peerRefStore != nil {
			rtOpts = r.peerRefStore.openConfigSnapshot().opts.Reftable
		} else {
			rtOpts = refreftable.DefaultOptions()
		}
		rtOpts.Validator = nil
		rtOpts.ExcludeNames = nil
		if pid := r.companionPID(); pid > 0 {
			rtOpts.CompanionPID = pid
		}
		rtStore, rErr := refreftable.Open(opCtx, rtDir, format, rtOpts)
		if rErr != nil {
			return rollbackBeforeDotGit(rErr)
		}
		var headTarget reference.NewState
		if hasBranch {
			headTarget = reference.SetSymbolic(opts.Branch)
		} else {
			headTarget = reference.SetDirect(opts.Commit)
		}
		_, uErr := rtStore.Update(opCtx, reference.Batch{
			Updates: []reference.Update{
				{
					Name:    reference.MustNewName("HEAD"),
					Old:     reference.ExpectAny(),
					New:     headTarget,
					NoDeref: true,
				},
			},
		})
		_ = rtStore.Close()
		if uErr != nil {
			return rollbackBeforeDotGit(uErr)
		}
		if err := fsio.EnsureDir(filepath.Join(wtRefDir, "refs"), perm); err != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: filepath.Join(wtRefDir, "refs"), Op: "mkdir", ID: claimedID, Cause: err})
		}
		if _, pErr := publishAtomicFile(filepath.Join(wtRefDir, "HEAD"), []byte(DummyRecognitionHead), perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
		if _, pErr := publishAtomicFile(filepath.Join(wtRefDir, "refs", "heads"), []byte(reftableStubRefsHeads), perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
	}

	// Write explicit empty index.
	idxOpts := r.opts.Index
	idxOpts.IndexDir = ""
	idxOpts.IndexTree = nil
	idxOpts.File.FileName = ""
	idxOpts.WorktreeID = ""
	idxOpts.RegistrationCheck = nil
	if idxOpts.ObjectReader == nil {
		idxOpts.ObjectReader = effObjs
	}
	initIdxStore, idxErr := OpenIndex(opCtx, regDir, format, idxOpts)
	if idxErr != nil {
		return rollbackBeforeDotGit(idxErr)
	}
	idxLease, wIdxErr := initIdxStore.LockIndex(opCtx, opts.WaitBound)
	if wIdxErr == nil {
		if _, wIdxErr = idxLease.Commit(opCtx, index.New(format)); wIdxErr != nil {
			_ = idxLease.Rollback()
		}
	}
	_ = initIdxStore.Close()
	if wIdxErr != nil {
		return rollbackBeforeDotGit(wIdxErr)
	}

	// Publish optional per-worktree config.
	if len(opts.WorktreeConfig) > 0 {
		if cfgErr := PublishWorktreeConfig(opCtx, r.layout.CommonDir, regDir, opts.WorktreeConfig, ConfigWriteOptions{
			WaitBound:    opts.WaitBound,
			Perm:         perm,
			CompanionPID: r.companionPID(),
			syncDir:      syncDirFn,
		}); cfgErr != nil {
			return rollbackBeforeDotGit(cfgErr)
		}
	}

	// Check cancellation before enabling relativeWorktrees or publishing links.
	if err := checkContext(opCtx); err != nil {
		return rollbackBeforeDotGit(err)
	}

	// Ensure relativeWorktrees format extension is durable in common config BEFORE
	// publishing relative `gitdir` and `.git` links.
	if opts.RelativePaths && (!curFmt.RelativeWorktrees || curFmt.Version < 1) {
		updatedFmt, fErr := r.ensureRelativeWorktreesEnabled(opCtx, opts.WaitBound, syncDirFn)
		if fErr != nil {
			return rollbackBeforeDotGit(fErr)
		}
		curFmt = updatedFmt
	}

	// Publish final `gitdir` when relative format or canonicalization changed it,
	// and make registration durable before `.git` publication.
	if !bytes.Equal(gitdirBytes, initialGitdirBytes) {
		if _, pErr := publishAtomicFile(filepath.Join(regDir, "gitdir"), gitdirBytes, perm, syncDirFn); pErr != nil {
			return rollbackBeforeDotGit(pErr)
		}
	}
	if distinctRefRoot {
		if sErr := syncTreeDurable(wtRefDir, syncDirFn); sErr != nil {
			return rollbackBeforeDotGit(sErr)
		}
		if sErr := syncDirFn(filepath.Dir(wtRefDir)); sErr != nil {
			return rollbackBeforeDotGit(&StorageFailureError{Path: filepath.Dir(wtRefDir), Op: "sync-dir", ID: claimedID, Cause: sErr})
		}
	}
	if sErr := syncTreeDurable(regDir, syncDirFn); sErr != nil {
		return rollbackBeforeDotGit(sErr)
	}
	if sErr := syncDirFn(worktreesRoot); sErr != nil {
		return rollbackBeforeDotGit(&StorageFailureError{Path: worktreesRoot, Op: "sync-dir", ID: claimedID, Cause: sErr})
	}

	if hooks.beforeMarkerCheck != nil {
		hooks.beforeMarkerCheck(regDir, canonWTPath)
	}

	// Verify `locked` marker and `gitdir` backlink before publishing `.git`.
	markerLocked, markerReason, mErr := readLockFileState(regDir)
	markerState := "absent"
	if mErr != nil {
		markerState = "unknown"
	} else if markerLocked {
		if isInitializingReason(markerReason) {
			markerState = "initializing"
		} else {
			markerState = "replaced"
		}
	}
	obsGitDirLink, _, bErr := readBacklinkGitDir(regDir)
	backlinkState := obsGitDirLink
	if bErr != nil {
		backlinkState = "unreadable:" + bErr.Error()
	}
	if mErr != nil || !markerLocked || bErr != nil || fsio.CanonicalizeBestEffort(obsGitDirLink) != fsio.CanonicalizeBestEffort(expectedDotGitPath) {
		return nil, Registration{}, &OutcomeUnknownError{
			Path:          regDir,
			SecondaryPath: canonWTPath,
			Op:            "add-marker-check",
			ID:            claimedID,
			MarkerState:   markerState,
			BacklinkState: backlinkState,
			Completed:     []string{"claim-registration", "populate-admin"},
			Uncertain:     []string{"publish-dotgit"},
			Cause:         cmp.Or(mErr, bErr, errors.New("registration marker or gitdir backlink changed before .git publication")),
		}
	}

	// Publish `<worktree>/.git` last.
	dotgitRenamed, pubErr := publishAtomicFile(expectedDotGitPath, dotgitBytes, perm, syncDirFn)
	if pubErr != nil {
		if !dotgitRenamed {
			return rollbackBeforeDotGit(pubErr)
		}
		return nil, Registration{}, &OutcomeUnknownError{
			Path:          regDir,
			SecondaryPath: canonWTPath,
			Op:            "publish-dotgit",
			ID:            claimedID,
			MarkerState:   "initializing",
			BacklinkState: expectedDotGitPath,
			Completed:     []string{"claim-registration", "populate-admin", "rename-dotgit"},
			Uncertain:     []string{"sync-worktree-dir", "finish-marker"},
			Cause:         pubErr,
		}
	}

	if hooks.afterDotGitRename != nil {
		hooks.afterDotGitRename(regDir, canonWTPath)
	}

	// `.git` is published: complete marker replacement/removal and durability even
	// if ctx was cancelled afterward.
	if opts.Lock {
		renamedLock, fErr := publishAtomicFile(lockedPath, []byte(opts.LockReason), perm, syncDirFn)
		if fErr != nil {
			ms := "initializing"
			if renamedLock {
				ms = "unknown"
			}
			return nil, Registration{}, &OutcomeUnknownError{
				Path:          regDir,
				SecondaryPath: canonWTPath,
				Op:            "replace-lock-marker",
				ID:            claimedID,
				MarkerState:   ms,
				BacklinkState: expectedDotGitPath,
				Completed:     []string{"claim-registration", "populate-admin", "publish-dotgit"},
				Uncertain:     []string{"replace-lock-marker"},
				Cause:         fErr,
			}
		}
	} else {
		if rmErr := os.Remove(lockedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, Registration{}, &OutcomeUnknownError{
				Path:          regDir,
				SecondaryPath: canonWTPath,
				Op:            "remove-initializing-marker",
				ID:            claimedID,
				MarkerState:   "initializing",
				BacklinkState: expectedDotGitPath,
				Completed:     []string{"claim-registration", "populate-admin", "publish-dotgit"},
				Uncertain:     []string{"remove-initializing-marker"},
				Cause:         rmErr,
			}
		}
		if sErr := syncDirFn(regDir); sErr != nil {
			return nil, Registration{}, &OutcomeUnknownError{
				Path:          regDir,
				SecondaryPath: canonWTPath,
				Op:            "sync-registration-dir",
				ID:            claimedID,
				MarkerState:   "unknown",
				BacklinkState: expectedDotGitPath,
				Completed:     []string{"claim-registration", "populate-admin", "publish-dotgit", "unlink-initializing-marker"},
				Uncertain:     []string{"sync-registration-dir"},
				Cause:         sErr,
			}
		}
	}

	finishCtx := context.WithoutCancel(opCtx)
	wtRefs, hasPrivRefs, _, refErr := r.openOrReuseLinkedReferenceView(finishCtx, claimedID, regDir)
	if refErr != nil {
		return nil, Registration{}, refErr
	}
	headVal, hasHead, headBroken, hErr := inspectHeadValue(finishCtx, wtRefs)
	if hErr != nil {
		r.evictWorktreeCaches(claimedID, canonWTPath, regDir)
		return nil, Registration{}, hErr
	}
	wt, wErr := r.buildWorktreeSession(
		finishCtx,
		claimedID,
		canonWTPath,
		regDir,
		wtRefs,
		hasPrivRefs,
		opts.Lock,
		opts.LockReason,
		false,
	)
	if wErr != nil {
		r.evictWorktreeCaches(claimedID, canonWTPath, regDir)
		return nil, Registration{}, wErr
	}
	reg := Registration{
		ID:           claimedID,
		IsMain:       false,
		GitDir:       regDir,
		WorktreePath: canonWTPath,
		GitDirLink:   expectedDotGitPath,
		Head:         headVal,
		HasHead:      hasHead,
		HeadBroken:   headBroken,
		Locked:       opts.Lock,
		LockReason:   opts.LockReason,
		Initializing: opts.Lock && isInitializingReason(opts.LockReason),
	}
	return wt, reg, nil
}

func validateRegistryAddHeadRef(
	ctx context.Context,
	v reference.Validator,
	branch reference.Name,
	commit object.ID,
	symbolic bool,
) error {
	v = reference.NormalizeValidator(v)
	if v == nil {
		return nil
	}
	headName := reference.MustNewName("HEAD")
	var newState reference.NewState
	targetName := headName
	if symbolic {
		if err := v.Validate(ctx, reference.ValidationRequest{
			Op:              reference.ValidateOpUpdateOperand,
			OriginalName:    branch,
			New:             reference.Unchanged(),
			SkipObjectCheck: true,
		}); err != nil {
			return err
		}
		newState = reference.SetSymbolic(branch)
		targetName = branch
	} else {
		newState = reference.SetDirect(commit)
	}
	if err := v.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateOperand,
		OriginalName: headName,
		Old:          reference.ExpectNoRef(),
		New:          newState,
		NoDeref:      true,
	}); err != nil {
		return err
	}
	return v.Validate(ctx, reference.ValidationRequest{
		Op:           reference.ValidateOpUpdateTarget,
		OriginalName: headName,
		TargetName:   targetName,
		Old:          reference.ExpectNoRef(),
		New:          newState,
		NoDeref:      true,
	})
}

func (r *Registry) effectiveRefValidator() reference.Validator {
	if repo := r.boundRepository(); repo != nil {
		if vr, ok := reference.UnwrapAs[reference.ValidatorReporter](repo.References()); ok && vr != nil {
			if v := reference.NormalizeValidator(vr.Validator()); v != nil {
				return v
			}
		}
	}
	if vr, ok := reference.UnwrapAs[reference.ValidatorReporter](r.refs); ok && vr != nil {
		return reference.NormalizeValidator(vr.Validator())
	}
	return nil
}

func resolveSymrefLeafStandalone(ctx context.Context, view reference.Reader, start reference.Name) (reference.Name, bool, error) {
	if view == nil || start.IsZero() {
		return reference.Name{}, false, nil
	}
	visited := make(map[string]struct{}, 4)
	cur := start
	for hops := 0; ; hops++ {
		rawCur := cur.String()
		if _, seen := visited[rawCur]; seen || hops >= 64 {
			return cur, true, nil
		}
		visited[rawCur] = struct{}{}
		val, err := view.Lookup(ctx, cur)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrCorrupt) {
				return cur, true, nil
			}
			return reference.Name{}, false, err
		}
		if val.IsDirect() {
			return cur, true, nil
		}
		cur = val.Target()
	}
}

func (r *Registry) checkBranchNotCheckedOutStandalone(ctx context.Context, branch reference.Name) error {
	mainView := reference.RawView(r.mainReferenceView())
	if mainView == nil {
		mainView = r.mainReferenceView()
	}
	targetLeaf, ok, lErr := resolveSymrefLeafStandalone(ctx, mainView, branch)
	if lErr != nil || !ok {
		return lErr
	}
	if reference.AllowCheckedOutRef(ctx, targetLeaf) {
		return nil
	}

	regs, err := r.ListRegistrations(ctx)
	if err != nil {
		return err
	}
	headUpdate := reference.Update{
		Name: reference.MustNewName("HEAD"),
		New:  reference.SetSymbolic(branch),
	}
	for _, reg := range regs {
		if err := func() error {
			var view reference.Store
			if reg.IsMain {
				view = r.mainReferenceView()
			} else {
				wtView, _, closeView, vErr := r.openLinkedReferenceViewEphemeral(ctx, reg.ID)
				if vErr != nil {
					return vErr
				}
				defer closeView()
				view = wtView
			}
			rawView := reference.RawView(view)
			if rawView == nil {
				rawView = view
			}
			if reg.HasHead && reg.Head.IsSymbolic() {
				leaf, hasLeaf, sErr := resolveSymrefLeafStandalone(ctx, rawView, reg.Head.Target())
				if sErr != nil {
					return sErr
				}
				if hasLeaf && leaf == targetLeaf {
					return &repository.CheckedOutBranchError{
						Update:       headUpdate,
						WorktreeID:   reg.ID,
						WorktreePath: reg.WorktreePath,
						Reason:       fmt.Sprintf("branch %q is already checked out in worktree", targetLeaf),
					}
				}
			}
			opSum, opErr := r.stateSourceFor(reg.GitDir, rawView).ReadState(ctx)
			if opErr != nil {
				return opErr
			}
			for _, pr := range opSum.ProtectedRefs {
				if pr == targetLeaf {
					return &repository.CheckedOutBranchError{
						Update:       headUpdate,
						WorktreeID:   reg.ID,
						WorktreePath: reg.WorktreePath,
						Reason:       fmt.Sprintf("branch %q is protected by an active worktree operation", targetLeaf),
					}
				}
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
}

func collectMissingDirs(targetDir string) ([]string, error) {
	clean := filepath.Clean(targetDir)
	var missing []string
	cur := clean
	for {
		if cur == "" || cur == "." || filepath.Dir(cur) == cur {
			break
		}
		fi, err := os.Lstat(cur)
		if err == nil {
			if !fi.IsDir() {
				return nil, &worktree.ExistsError{
					Path:   targetDir,
					Reason: fmt.Sprintf("ancestor %q is not a directory", cur),
				}
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			if fsio.IsNotDir(err) {
				return nil, &worktree.ExistsError{
					Path:   targetDir,
					Reason: fmt.Sprintf("ancestor %q is not a directory", cur),
				}
			}
			return nil, &StorageFailureError{Path: cur, Op: "lstat", Cause: err}
		}
		missing = append(missing, cur)
		cur = filepath.Dir(cur)
	}
	slices.Reverse(missing)
	return missing, nil
}

// Lock publishes reason verbatim as `<worktreeGitDir>/locked` (including on the
// main worktree), replacing any existing lock reason while preserving operation
// state and auxiliary files.
func (r *Registry) Lock(ctx context.Context, target worktree.Target, reason string, opts LockOptions) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Lock is misuse")
	}
	resolved, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   resolved.regDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	coord := getCommonDirCoord(r.layout.CommonDir)
	_, release, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, resolved.regDir)
	if cErr != nil {
		return cErr
	}
	defer release()

	recheck, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	_, pubErr := publishAtomicFile(filepath.Join(recheck.regDir, "locked"), []byte(reason), r.sharedPerm(), fsio.SyncDir)
	return pubErr
}

// Unlock removes `<worktreeGitDir>/locked` and syncs its containing directory,
// succeeding unchanged when `locked` is already absent.
func (r *Registry) Unlock(ctx context.Context, target worktree.Target, opts LockOptions) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Unlock is misuse")
	}
	resolved, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   resolved.regDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	coord := getCommonDirCoord(r.layout.CommonDir)
	_, release, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, resolved.regDir)
	if cErr != nil {
		return cErr
	}
	defer release()

	recheck, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	lockedPath := filepath.Join(recheck.regDir, "locked")
	_, lockedID, lErr := fsio.LstatWithIdentity(lockedPath)
	if lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			return nil
		}
		return &StorageFailureError{Path: lockedPath, Op: "unlink", ID: recheck.id, Cause: lErr}
	}
	if rmErr := fsio.UnlinkOwnedOpenFile(lockedPath, nil, lockedID); rmErr != nil {
		return &StorageFailureError{Path: lockedPath, Op: "unlink", ID: recheck.id, Cause: rmErr}
	}
	if sErr := fsio.SyncDir(recheck.regDir); sErr != nil {
		return &OutcomeUnknownError{
			Path:      lockedPath,
			Op:        "sync-dir",
			ID:        recheck.id,
			Completed: []string{"unlink-locked"},
			Uncertain: []string{"sync-dir"},
			Cause:     sErr,
		}
	}
	return nil
}

func (r *Registry) checkWorktreeNoSubmodules(ctx context.Context, id, regDir, worktreePath string, idx *index.Index) error {
	var subPaths []string
	modulesDir := filepath.Join(regDir, "modules")
	if fi, err := os.Lstat(modulesDir); err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
		var scanModules func(dir string) error
		scanModules = func(dir string) error {
			if ok, hErr := CheckHeadSignature(filepath.Join(dir, "HEAD")); hErr == nil && ok {
				subPaths = append(subPaths, dir)
				return nil
			}
			ents, rErr := os.ReadDir(dir)
			if rErr != nil {
				return &StorageFailureError{Path: dir, Op: "readdir", ID: id, Cause: rErr}
			}
			for _, ent := range ents {
				child := filepath.Join(dir, ent.Name())
				cFI, cErr := os.Lstat(child)
				if cErr != nil {
					continue
				}
				if cFI.Mode()&os.ModeSymlink == 0 && cFI.IsDir() {
					before := len(subPaths)
					if sErr := scanModules(child); sErr != nil {
						return sErr
					}
					if len(subPaths) == before && dir == modulesDir {
						subPaths = append(subPaths, child)
					}
				}
			}
			return nil
		}
		if err := scanModules(modulesDir); err != nil {
			return err
		}
	}

	if idx == nil {
		openedIdx, idxErr := r.readWorktreeIndexForCheck(ctx, regDir, id)
		if idxErr != nil {
			return idxErr
		}
		idx = openedIdx
	}
	if idx != nil && worktreePath != "" {
		for _, entry := range idx.Entries() {
			if entry.Mode != object.ModeGitlink {
				continue
			}
			subWT := filepath.Join(worktreePath, filepath.FromSlash(entry.Path))
			dotGit := filepath.Join(subWT, ".git")
			if _, stErr := os.Lstat(dotGit); stErr == nil {
				if !slices.Contains(subPaths, subWT) {
					subPaths = append(subPaths, subWT)
				}
			}
		}
	}

	if len(subPaths) > 0 {
		slices.Sort(subPaths)
		return &WorktreeHasSubmodulesError{
			ID:             id,
			RegDir:         regDir,
			SubmodulePaths: subPaths,
		}
	}
	return nil
}

func (r *Registry) readWorktreeIndexForCheck(ctx context.Context, regDir, id string) (*index.Index, error) {
	indexPath := filepath.Join(regDir, "index")
	if _, err := os.Lstat(indexPath); err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return index.New(r.effectiveObjects().Format()), nil
		}
		return nil, &StorageFailureError{Path: indexPath, Op: "lstat", ID: id, Cause: err}
	}
	idxOpts := r.opts.Index
	idxOpts.IndexDir = ""
	idxOpts.IndexTree = nil
	idxOpts.File.FileName = ""
	idxOpts.WorktreeID = ""
	idxOpts.RegistrationCheck = nil
	if idxOpts.ObjectReader == nil {
		idxOpts.ObjectReader = r.effectiveObjects()
	}
	idxStore, err := OpenIndex(ctx, regDir, r.effectiveObjects().Format(), idxOpts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = idxStore.Close() }()
	snap, rErr := idxStore.ReadIndex(ctx)
	if rErr != nil {
		return nil, rErr
	}
	if snap.Index == nil {
		return index.New(r.effectiveObjects().Format()), nil
	}
	return snap.Index, nil
}

func verifyOwnedWorktreeDotGit(id, regDir, gitDirLink, worktreePath string, allowMissingUnderMarker bool) error {
	fi, stErr := os.Lstat(worktreePath)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return &WorktreeLocationMismatchError{
				StoragePath:    worktreePath,
				ExpectedRegDir: regDir,
				ExpectedID:     id,
				ObservedDotGit: "storage-missing",
				Reason:         "worktree storage directory does not exist",
			}
		}
		return &StorageFailureError{Path: worktreePath, Op: "lstat", ID: id, Cause: stErr}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return &WorktreeLocationMismatchError{
			StoragePath:    worktreePath,
			ExpectedRegDir: regDir,
			ExpectedID:     id,
			ObservedDotGit: "not-a-directory",
			Reason:         "worktree storage path is not a directory",
		}
	}

	dotGit := cmp.Or(gitDirLink, filepath.Join(worktreePath, ".git"))
	backTarget, isDir, gfErr := ReadGitFile(dotGit)
	if gfErr != nil {
		if errors.Is(gfErr, os.ErrNotExist) {
			if allowMissingUnderMarker {
				return nil
			}
			if ents, dErr := os.ReadDir(worktreePath); dErr == nil && len(ents) == 0 {
				// Empty storage root left by an interrupted add.
				return nil
			}
			return &WorktreeLocationMismatchError{
				StoragePath:    worktreePath,
				ExpectedRegDir: regDir,
				ExpectedID:     id,
				ObservedDotGit: "missing",
				Reason:         "worktree .git location file is missing",
			}
		}
		return &WorktreeLocationMismatchError{
			StoragePath:    worktreePath,
			ExpectedRegDir: regDir,
			ExpectedID:     id,
			ObservedDotGit: "invalid:" + gfErr.Error(),
			Reason:         "worktree .git location file is malformed or unreadable",
		}
	}
	if isDir {
		return &WorktreeLocationMismatchError{
			StoragePath:    worktreePath,
			ExpectedRegDir: regDir,
			ExpectedID:     id,
			ObservedDotGit: "directory",
			Reason:         "worktree .git is a directory rather than a location file",
		}
	}
	if fsio.CanonicalizeBestEffort(backTarget) != fsio.CanonicalizeBestEffort(regDir) {
		return &WorktreeLocationMismatchError{
			StoragePath:    worktreePath,
			ExpectedRegDir: regDir,
			ExpectedID:     id,
			ObservedDotGit: backTarget,
			Reason:         "worktree .git identifies a different registration or repository",
		}
	}
	return nil
}

// Move relocates a linked worktree's storage directory in three ordered atomic
// steps (storage rename -> destination `.git` -> registration `gitdir`) while
// preserving registration ID, index, HEAD, and operation state.
func (r *Registry) Move(ctx context.Context, target worktree.Target, newPath string, opts MoveOptions) (Registration, error) {
	return r.moveWithHooks(ctx, target, newPath, opts, moveHooks{})
}

func (r *Registry) moveWithHooks(ctx context.Context, target worktree.Target, newPath string, opts MoveOptions, hooks moveHooks) (Registration, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Move is misuse")
	}
	// 1. Not-registered check FIRST.
	resolved, err := r.resolveExistingTarget(target)
	if err != nil {
		return Registration{}, err
	}
	if opts.WaitBound < 0 {
		return Registration{}, &InvalidWorktreeInputError{
			Path:   resolved.regDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	// 2. Cancellation check.
	if err := checkContext(ctx); err != nil {
		return Registration{}, err
	}

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := r.sharedPerm()
	coord := getCommonDirCoord(r.layout.CommonDir)
	opCtx, releaseWTCoord, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, resolved.regDir)
	if cErr != nil {
		return Registration{}, cErr
	}
	defer releaseWTCoord()

	cur, err := r.resolveExistingTarget(target)
	if err != nil {
		return Registration{}, err
	}
	// 3. Refusal ordering: main -> locked -> worktree exists.
	if cur.isMain {
		return Registration{}, &worktree.MainWorktreeRefusedError{
			Operation: "move",
			Path:      cur.worktreePath,
		}
	}
	locked, lockReason, lErr := readLockFileState(cur.regDir)
	if lErr != nil {
		return Registration{}, lErr
	}
	if locked {
		return Registration{}, &worktree.LockedError{
			ID:     cur.id,
			Path:   cur.worktreePath,
			Reason: lockReason,
		}
	}

	// Check destination occupancy before submodule/ownership/input failures when
	// newPath is non-empty without NUL.
	var destPath string
	if newPath != "" && strings.IndexByte(newPath, 0) < 0 {
		if absDst, aErr := resolveInputAgainstBase(newPath, ""); aErr == nil {
			destPath = canonicalizeParentKeepLeaf(absDst)
			if listed, pErr := r.pathAlreadyListed(destPath, cur.id); pErr != nil {
				return Registration{}, pErr
			} else if listed {
				return Registration{}, &worktree.ExistsError{
					Path:   destPath,
					Reason: "destination path is already registered",
				}
			}
			if _, stErr := os.Lstat(destPath); stErr == nil {
				return Registration{}, &worktree.ExistsError{
					Path:   destPath,
					Reason: "destination path already holds an entry",
				}
			} else if !errors.Is(stErr, os.ErrNotExist) {
				if fsio.IsNotDir(stErr) {
					return Registration{}, &worktree.ExistsError{
						Path:   destPath,
						Reason: "ancestor of destination path is not a directory",
					}
				}
				return Registration{}, &StorageFailureError{Path: destPath, Op: "lstat", ID: cur.id, Cause: stErr}
			}
		}
	}

	// 4. Submodules check.
	if subErr := r.checkWorktreeNoSubmodules(opCtx, cur.id, cur.regDir, cur.worktreePath, nil); subErr != nil {
		return Registration{}, subErr
	}

	// 5. Location ownership check.
	if cur.backlinkErr != nil {
		return Registration{}, &WorktreeLocationMismatchError{
			StoragePath:    cur.worktreePath,
			ExpectedRegDir: cur.regDir,
			ExpectedID:     cur.id,
			ObservedDotGit: "invalid-backlink",
			Reason:         cur.backlinkErr.Error(),
		}
	}
	if ownErr := verifyOwnedWorktreeDotGit(cur.id, cur.regDir, cur.gitDirLink, cur.worktreePath, false); ownErr != nil {
		return Registration{}, ownErr
	}

	// 6. Validate newPath link encoding.
	if err := validateLinkPathInput(newPath, "NewPath", cur.regDir); err != nil {
		return Registration{}, err
	}
	if destPath == "" || isRootOrDotPath(destPath) {
		return Registration{}, &InvalidWorktreeInputError{
			ID:     cur.id,
			Path:   newPath,
			Field:  "NewPath",
			Value:  newPath,
			Reason: "invalid destination worktree path",
		}
	}
	if fsio.IsPathWithinRoot(destPath, cur.worktreePath) {
		return Registration{}, &InvalidWorktreeInputError{
			ID:     cur.id,
			Path:   destPath,
			Field:  "NewPath",
			Value:  newPath,
			Reason: "cannot move worktree into itself",
		}
	}
	if err := r.rejectCommonDirOverlap(cur.id, destPath, "NewPath"); err != nil {
		return Registration{}, err
	}
	canonRegDir := fsio.CanonicalizeBestEffort(cur.regDir)
	gitdirBytes, dotgitBytes, newDotGitPath, linkErr := formatWorktreeLinks(canonRegDir, destPath, opts.RelativePaths)
	if linkErr != nil {
		return Registration{}, linkErr
	}

	// Create missing destination parent directories (tracking for rollback before rename).
	destParent := filepath.Dir(destPath)
	var createdParents []string
	if missingParents, mErr := collectMissingDirs(destParent); mErr != nil {
		return Registration{}, mErr
	} else {
		for _, pDir := range missingParents {
			if mkErr := os.Mkdir(pDir, 0o777); mkErr != nil {
				for j := len(createdParents) - 1; j >= 0; j-- {
					_ = fsio.RemoveEmptyDir(createdParents[j])
				}
				return Registration{}, &StorageFailureError{Path: pDir, Op: "mkdir", ID: cur.id, Cause: mkErr}
			}
			if !perm.IsUmask() {
				_ = fsio.ChmodCreatedDir(pDir, perm)
			}
			createdParents = append(createdParents, pDir)
		}
	}
	cleanupCreatedParents := func() {
		for j := len(createdParents) - 1; j >= 0; j-- {
			_ = fsio.RemoveEmptyDir(createdParents[j])
		}
	}

	// Verify atomic same-device directory rename capability BEFORE mutating config
	// or renaming.
	oldParent := filepath.Dir(cur.worktreePath)
	srcDev, hasSrcDev, sDevErr := fsio.PathDeviceID(oldParent)
	if sDevErr != nil {
		cleanupCreatedParents()
		return Registration{}, &StorageFailureError{Path: oldParent, Op: "stat", ID: cur.id, Cause: sDevErr}
	}
	dstDev, hasDstDev, dDevErr := fsio.PathDeviceID(destParent)
	if dDevErr != nil {
		cleanupCreatedParents()
		return Registration{}, &StorageFailureError{Path: destParent, Op: "stat", ID: cur.id, Cause: dDevErr}
	}
	if hasSrcDev && hasDstDev && srcDev != dstDev {
		cleanupCreatedParents()
		return Registration{}, &StorageFailureError{
			Path:  destPath,
			Op:    "rename",
			ID:    cur.id,
			Cause: fmt.Errorf("cross-device worktree move from %q to %q is unsupported", cur.worktreePath, destPath),
		}
	}

	if opts.RelativePaths {
		if _, fErr := r.ensureRelativeWorktreesEnabled(opCtx, opts.WaitBound, syncDirFn); fErr != nil {
			cleanupCreatedParents()
			return Registration{}, fErr
		}
	}

	if err := checkContext(opCtx); err != nil {
		cleanupCreatedParents()
		return Registration{}, err
	}

	// Recompute canonical destination leaf after parent creation.
	destPath = canonicalizeParentKeepLeaf(destPath)
	gitdirBytes, dotgitBytes, newDotGitPath, linkErr = formatWorktreeLinks(canonRegDir, destPath, opts.RelativePaths)
	if linkErr != nil {
		cleanupCreatedParents()
		return Registration{}, linkErr
	}

	// Step 1: Release any cached workspace handle on the old location and
	// atomically rename storage to the absent destination.
	r.evictWorktreeCaches("", cur.worktreePath, "")
	if rErr := fsio.RenameExclusive(cur.worktreePath, destPath); rErr != nil {
		cleanupCreatedParents()
		if errors.Is(rErr, os.ErrExist) || fsio.IsDirNotEmpty(rErr) {
			return Registration{}, &worktree.ExistsError{Path: destPath, Reason: "destination path already holds an entry"}
		}
		return Registration{}, &StorageFailureError{Path: destPath, Op: "rename", ID: cur.id, Cause: rErr}
	}
	defer r.evictWorktreeCaches("", cur.worktreePath, "")

	// Past Step 1: complete Steps 2 & 3 and parent/dir syncs even if ctx is
	// cancelled afterward, reporting OutcomeUnknownError on any failure.
	completed := []string{"rename-storage"}
	if hooks.afterStorageRename != nil {
		if hErr := hooks.afterStorageRename(cur.worktreePath, destPath); hErr != nil {
			return Registration{}, &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: destPath,
				Op:            "move",
				ID:            cur.id,
				Completed:     completed,
				Uncertain:     []string{".git", "gitdir"},
				Cause:         hErr,
			}
		}
	}

	// Step 2: Publish destination `.git` link.
	if _, pErr := publishAtomicFile(newDotGitPath, dotgitBytes, perm, syncDirFn); pErr != nil {
		return Registration{}, &OutcomeUnknownError{
			Path:          cur.worktreePath,
			SecondaryPath: destPath,
			Op:            "move",
			ID:            cur.id,
			Completed:     completed,
			Uncertain:     []string{".git", "gitdir"},
			Cause:         pErr,
		}
	}
	completed = append(completed, ".git")

	if hooks.afterDotGitPublish != nil {
		if hErr := hooks.afterDotGitPublish(cur.worktreePath, destPath); hErr != nil {
			return Registration{}, &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: destPath,
				Op:            "move",
				ID:            cur.id,
				Completed:     completed,
				Uncertain:     []string{"gitdir"},
				Cause:         hErr,
			}
		}
	}

	// Step 3: Publish registration `gitdir` backlink.
	if _, pErr := publishAtomicFile(filepath.Join(cur.regDir, "gitdir"), gitdirBytes, perm, syncDirFn); pErr != nil {
		return Registration{}, &OutcomeUnknownError{
			Path:          cur.worktreePath,
			SecondaryPath: destPath,
			Op:            "move",
			ID:            cur.id,
			Completed:     completed,
			Uncertain:     []string{"gitdir"},
			Cause:         pErr,
		}
	}
	completed = append(completed, "gitdir")

	// Sync storage parents and created ancestors.
	for _, pDir := range createdParents {
		if sErr := syncDirFn(filepath.Dir(pDir)); sErr != nil {
			return Registration{}, &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: destPath,
				Op:            "move",
				ID:            cur.id,
				Completed:     completed,
				Uncertain:     []string{"sync-created-ancestors"},
				Cause:         sErr,
			}
		}
	}
	if sErr := syncDirFn(oldParent); sErr != nil {
		return Registration{}, &OutcomeUnknownError{
			Path:          cur.worktreePath,
			SecondaryPath: destPath,
			Op:            "move",
			ID:            cur.id,
			Completed:     completed,
			Uncertain:     []string{"sync-old-parent"},
			Cause:         sErr,
		}
	}
	if destParent != oldParent {
		if sErr := syncDirFn(destParent); sErr != nil {
			return Registration{}, &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: destPath,
				Op:            "move",
				ID:            cur.id,
				Completed:     completed,
				Uncertain:     []string{"sync-new-parent"},
				Cause:         sErr,
			}
		}
	}

	finishCtx := context.WithoutCancel(opCtx)
	wtRefs, hasPriv, closeWTRefs, refErr := r.openLinkedReferenceViewEphemeral(finishCtx, cur.id)
	if refErr != nil {
		return Registration{}, refErr
	}
	defer closeWTRefs()
	var headVal reference.Value
	var hasHead, headBroken bool
	if hasPriv {
		var hErr error
		headVal, hasHead, headBroken, hErr = inspectHeadValue(finishCtx, wtRefs)
		if hErr != nil {
			return Registration{}, hErr
		}
	}
	removing, _ := hasMarkerFile(cur.regDir, "removing")
	return Registration{
		ID:           cur.id,
		IsMain:       false,
		GitDir:       cur.regDir,
		WorktreePath: fsio.CanonicalizeBestEffort(destPath),
		GitDirLink:   fsio.CanonicalizeBestEffort(newDotGitPath),
		Head:         headVal,
		HasHead:      hasHead,
		HeadBroken:   headBroken,
		Removing:     removing,
	}, nil
}

func (r *Registry) acquireHeadExclusion(
	ctx context.Context,
	id string,
	wtRefDir string,
	backend RefBackend,
	waitBound time.Duration,
	perm fsio.SharedPerm,
	companionPID int,
) (*lockfile.FileLock, error) {
	var target, parentDir string
	if backend == RefBackendReftable {
		parentDir = filepath.Join(wtRefDir, "reftable")
		target = filepath.Join(parentDir, "tables.list")
	} else {
		parentDir = wtRefDir
		target = filepath.Join(wtRefDir, "HEAD")
	}
	if pFI, stErr := os.Stat(parentDir); stErr != nil {
		if fsio.IsMissingOrNotDir(stErr) {
			return nil, nil
		}
		return nil, &StorageFailureError{Path: parentDir, Op: "stat", ID: id, Cause: stErr}
	} else if !pFI.IsDir() {
		return nil, nil
	}
	lk, err := lockfile.Acquire(ctx, target, lockfile.AcquireOptions{
		WaitBound:     waitBound,
		Perm:          perm,
		BaseMode:      0o666,
		CreateParents: false,
		CompanionPID:  companionPID,
	})
	if err != nil {
		return nil, mapGitdirMetadataLockErr(metadataLockErrSpec{
			targetPath: target,
			op:         "lock-head",
			id:         id,
			onLockHeld: func(lockPath string, sanitizedCause, _ error) error {
				return &reference.LockHeldError{
					Resource: "HEAD",
					Path:     lockPath,
					Cause:    sanitizedCause,
				}
			},
		}, err)
	}
	return lk, nil
}

// Remove unregisters a linked worktree and removes its storage (`.git` last),
// routed private reference storage, index, operation state, and registration
// directory after enforcing refusal order and recording the `removing` marker.
func (r *Registry) Remove(ctx context.Context, target worktree.Target, opts RemoveOptions) error {
	return r.removeWithHooks(ctx, target, opts, removeHooks{})
}

func (r *Registry) removeWithHooks(ctx context.Context, target worktree.Target, opts RemoveOptions, hooks removeHooks) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Remove is misuse")
	}
	// 1. Not-registered check FIRST.
	resolved, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	if opts.WaitBound < 0 {
		return &InvalidWorktreeInputError{
			Path:   resolved.regDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	// 2. Cancellation check.
	if err := checkContext(ctx); err != nil {
		return err
	}

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := r.sharedPerm()
	pid := r.companionPID()
	coord := getCommonDirCoord(r.layout.CommonDir)

	// Hold order: 1. In-process registry coordination
	opCtx, releaseWTCoord, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, resolved.regDir)
	if cErr != nil {
		return cErr
	}
	defer releaseWTCoord()

	cur, err := r.resolveExistingTarget(target)
	if err != nil {
		return err
	}
	// Refusal order: main -> locked -> would lose work.
	if cur.isMain {
		return &worktree.MainWorktreeRefusedError{
			Operation: "remove",
			Path:      cur.worktreePath,
		}
	}
	locked, lockReason, lErr := readLockFileState(cur.regDir)
	if lErr != nil {
		return lErr
	}
	if locked {
		return &worktree.LockedError{
			ID:     cur.id,
			Path:   cur.worktreePath,
			Reason: lockReason,
		}
	}

	curFmt, fErr := ReadRepositoryFormat(filepath.Join(r.layout.CommonDir, "config"))
	if fErr != nil {
		return fErr
	}
	r.setMigratedFormat(curFmt)
	layoutSnap := r.Layout()
	refRoot := layoutSnap.ReferenceStorageRoot()
	distinctRefRoot := curFmt.HasRefStoragePayload && filepath.Clean(refRoot) != filepath.Clean(r.layout.CommonDir)
	wtRefDir := r.linkedPrivateRefDir(cur.id)

	// 2. Acquire `<regDir>/index.lock`.
	indexLockTarget := filepath.Join(cur.regDir, "index")
	idxLock, idxLockErr := lockfile.Acquire(opCtx, indexLockTarget, lockfile.AcquireOptions{
		WaitBound:     opts.WaitBound,
		Perm:          perm,
		BaseMode:      0o666,
		CreateParents: false,
		CompanionPID:  pid,
	})
	if idxLockErr != nil {
		return mapGitdirMetadataLockErr(metadataLockErrSpec{
			targetPath: indexLockTarget,
			op:         "lock-index",
			id:         cur.id,
			onLockHeld: func(lockPath string, sanitizedCause, _ error) error {
				return &index.LockHeldError{Path: lockPath, Err: sanitizedCause}
			},
		}, idxLockErr)
	}
	idxLockReleased := false
	releaseIdxLock := func() {
		if !idxLockReleased {
			idxLockReleased = true
			_ = idxLock.Rollback()
		}
	}
	defer releaseIdxLock()

	// 3. Acquire exclusive reference coordination.
	releaseRefCoord, rCoordErr := coord.acquireExclusive(opCtx, opts.WaitBound, "worktree-remove", wtRefDir)
	if rCoordErr != nil {
		return rCoordErr
	}
	defer releaseRefCoord()

	// 4. Acquire view's `HEAD` exclusion (`HEAD.lock` or `tables.list.lock`).
	headLock, hLockErr := r.acquireHeadExclusion(opCtx, cur.id, wtRefDir, curFmt.RefBackend, opts.WaitBound, perm, pid)
	if hLockErr != nil {
		return hLockErr
	}
	headLockReleased := false
	releaseHeadLock := func() {
		if !headLockReleased {
			headLockReleased = true
			if headLock != nil {
				_ = headLock.Rollback()
			}
		}
	}
	defer releaseHeadLock()

	alreadyRemoving, rmCheckErr := hasMarkerFile(cur.regDir, "removing")
	if rmCheckErr != nil {
		return rmCheckErr
	}

	// Check whether storage exists.
	var storageExists, storageIsDir bool
	if cur.worktreePath != "" {
		if stFI, stErr := os.Lstat(cur.worktreePath); stErr == nil {
			storageExists = true
			storageIsDir = stFI.Mode()&os.ModeSymlink == 0 && stFI.IsDir()
		} else if !errors.Is(stErr, os.ErrNotExist) {
			return &StorageFailureError{Path: cur.worktreePath, Op: "lstat", ID: cur.id, Cause: stErr}
		}
	}

	// Verify HEAD, index, and operation-state readability BEFORE any deletion.
	wtRefs, hasPrivRefs, closeWTRefs, refErr := r.openLinkedReferenceViewEphemeral(opCtx, cur.id)
	if refErr != nil {
		return refErr
	}
	defer closeWTRefs()
	_, hasHead, headBroken, hErr := inspectHeadValue(opCtx, wtRefs)
	if hErr != nil {
		return hErr
	}
	if headBroken {
		return &reference.CorruptError{
			Location: filepath.Join(wtRefDir, "HEAD"),
			Detail:   "corrupt linked worktree HEAD",
		}
	}
	_, idxStatErr := os.Lstat(indexLockTarget)
	hasIndexFile := idxStatErr == nil
	idxSnap, idxReadErr := r.readWorktreeIndexForCheck(opCtx, cur.regDir, cur.id)
	if idxReadErr != nil {
		return idxReadErr
	}
	wtSession, wErr := r.buildWorktreeSession(
		opCtx,
		cur.id,
		cur.worktreePath,
		cur.regDir,
		wtRefs,
		hasPrivRefs,
		false,
		"",
		!(storageExists && storageIsDir),
	)
	if wErr != nil {
		return wErr
	}
	opSum, opErr := wtSession.OperationState(opCtx)
	if opErr != nil {
		return opErr
	}

	// Distinguish an abandoned `Add` skeleton (`HEAD`, `index`, operation state,
	// and `.git` location file all absent, with storage absent or empty and
	// `gitdir` either absent or valid) from an initialized registration whose
	// private `HEAD` or `gitdir` was lost/corrupted.
	isEmptyOrAbsentStorage := !storageExists
	if storageExists && storageIsDir {
		if ents, dErr := os.ReadDir(cur.worktreePath); dErr == nil && len(ents) == 0 {
			isEmptyOrAbsentStorage = true
		}
	}
	var hasDotGitEntry bool
	if cur.worktreePath != "" || cur.gitDirLink != "" {
		dotGitCand := cmp.Or(cur.gitDirLink, filepath.Join(cur.worktreePath, ".git"))
		if _, dgErr := os.Lstat(dotGitCand); dgErr == nil {
			hasDotGitEntry = true
		}
	}
	abandonedAddSkeleton := (!hasPrivRefs || !hasHead) &&
		!hasIndexFile &&
		len(opSum.Kinds) == 0 &&
		!hasDotGitEntry &&
		isEmptyOrAbsentStorage &&
		(cur.backlinkErr == nil || errors.Is(cur.backlinkErr, os.ErrNotExist))

	if !abandonedAddSkeleton && !alreadyRemoving && (!hasPrivRefs || !hasHead) {
		return &reference.CorruptError{
			Location: filepath.Join(wtRefDir, "HEAD"),
			Detail:   "missing linked worktree HEAD or private reference store",
		}
	}

	// Would-lose-work check when unforced.
	if !opts.Force && !abandonedAddSkeleton {
		if loseErr := worktree.CheckWouldLoseWork(opCtx, wtSession); loseErr != nil {
			return loseErr
		}
	}

	// Submodules check — ALWAYS enforced even when opts.Force is true.
	if subErr := r.checkWorktreeNoSubmodules(opCtx, cur.id, cur.regDir, cur.worktreePath, idxSnap); subErr != nil {
		return subErr
	}

	// Non-skeleton backlink failure (`ErrCorrupt` or `ErrStorageFailure`) runs
	// AFTER would-lose-work and submodule refusals.
	if cur.backlinkErr != nil && !abandonedAddSkeleton && !alreadyRemoving {
		return cur.backlinkErr
	}

	// Location ownership check.
	if storageExists {
		if ownErr := verifyOwnedWorktreeDotGit(cur.id, cur.regDir, cur.gitDirLink, cur.worktreePath, alreadyRemoving); ownErr != nil {
			return ownErr
		}
	}

	if err := checkContext(opCtx); err != nil {
		return err
	}

	// Create `removing` marker and make it durable BEFORE the first deletion.
	removingPath := filepath.Join(cur.regDir, "removing")
	if !alreadyRemoving {
		if _, pErr := publishAtomicFile(removingPath, nil, perm, syncDirFn); pErr != nil {
			return pErr
		}
	}
	if hooks.afterMarker != nil {
		if hErr := hooks.afterMarker(cur.regDir); hErr != nil {
			return &StorageFailureError{
				Path:          cur.regDir,
				Op:            "after-marker",
				ID:            cur.id,
				RetainedPaths: []string{cur.regDir},
				Cause:         hErr,
			}
		}
	}

	var removedPaths []string
	partialFailure := func(err error, uncertainStep string) error {
		var ou *OutcomeUnknownError
		if errors.As(err, &ou) {
			return &OutcomeUnknownError{
				Path:          cur.regDir,
				SecondaryPath: cur.worktreePath,
				Op:            "remove",
				ID:            cur.id,
				Completed:     slices.Clone(removedPaths),
				Uncertain:     []string{uncertainStep},
				Cause:         err,
			}
		}
		return &StorageFailureError{
			Path:          cur.worktreePath,
			Op:            "remove",
			ID:            cur.id,
			RemovedPaths:  slices.Clone(removedPaths),
			RetainedPaths: []string{cur.regDir},
			Cause:         err,
		}
	}

	// Release ephemeral and cached handles for this worktree before and after unlinking files.
	closeWTRefs()
	r.evictWorktreeCachesAcrossCoord(cur.id, cur.worktreePath, cur.regDir, wtRefDir)
	defer r.evictWorktreeCachesAcrossCoord(cur.id, cur.worktreePath, cur.regDir, wtRefDir)

	// Delete worktree storage with `.git` LAST, making storage removal durable
	// before deleting registration.
	if storageExists {
		if err := removeWorktreeTreeNoFollow(cur.worktreePath, ".git", false, hooks.onUnlinkStorage, &removedPaths); err != nil {
			return partialFailure(err, "remove-storage-entries")
		}
		if sErr := syncDirFn(cur.worktreePath); sErr != nil {
			return &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: cur.regDir,
				Op:            "sync-worktree-dir",
				ID:            cur.id,
				Completed:     slices.Clone(removedPaths),
				Uncertain:     []string{"sync-worktree-dir"},
				Cause:         sErr,
			}
		}
		dotGitPath := cmp.Or(cur.gitDirLink, filepath.Join(cur.worktreePath, ".git"))
		_, dotGitID, dotGitLstatErr := fsio.LstatWithIdentity(dotGitPath)
		if dotGitLstatErr == nil && hooks.onUnlinkStorage != nil {
			if hErr := hooks.onUnlinkStorage(dotGitPath); hErr != nil {
				return partialFailure(hErr, "unlink-dotgit")
			}
		}
		if dotGitLstatErr != nil && !errors.Is(dotGitLstatErr, os.ErrNotExist) {
			return partialFailure(&StorageFailureError{Path: dotGitPath, Op: "unlink", ID: cur.id, Cause: dotGitLstatErr}, "unlink-dotgit")
		}
		if dotGitLstatErr == nil {
			if rmErr := fsio.UnlinkOwnedOpenFile(dotGitPath, nil, dotGitID); rmErr != nil {
				return partialFailure(&StorageFailureError{Path: dotGitPath, Op: "unlink", ID: cur.id, Cause: rmErr}, "unlink-dotgit")
			}
		}
		removedPaths = append(removedPaths, dotGitPath)

		if hooks.onUnlinkStorage != nil {
			if hErr := hooks.onUnlinkStorage(cur.worktreePath); hErr != nil {
				return partialFailure(hErr, "rmdir-worktree")
			}
		}
		if rmErr := fsio.RemoveEmptyDir(cur.worktreePath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return partialFailure(&StorageFailureError{Path: cur.worktreePath, Op: "rmdir", ID: cur.id, Cause: rmErr}, "rmdir-worktree")
		}
		removedPaths = append(removedPaths, cur.worktreePath)
		if sErr := syncDirFn(filepath.Dir(cur.worktreePath)); sErr != nil {
			return &OutcomeUnknownError{
				Path:          cur.worktreePath,
				SecondaryPath: cur.regDir,
				Op:            "sync-worktree-parent",
				ID:            cur.id,
				Completed:     slices.Clone(removedPaths),
				Uncertain:     []string{"sync-worktree-parent"},
				Cause:         sErr,
			}
		}
	}

	// Delete routed private reference storage BEFORE registration when distinct.
	if distinctRefRoot && wtRefDir != "" && wtRefDir != cur.regDir {
		releaseHeadLock()
		if _, stErr := os.Lstat(wtRefDir); stErr == nil {
			if err := removeWorktreeTreeNoFollow(wtRefDir, "", true, hooks.onUnlinkStorage, &removedPaths); err != nil {
				return partialFailure(err, "remove-routed-refs")
			}
			routedParent := filepath.Join(refRoot, "worktrees")
			if sErr := syncDirFn(routedParent); sErr != nil {
				return &OutcomeUnknownError{
					Path:          wtRefDir,
					SecondaryPath: cur.regDir,
					Op:            "sync-routed-worktrees",
					ID:            cur.id,
					Completed:     slices.Clone(removedPaths),
					Uncertain:     []string{"sync-routed-worktrees"},
					Cause:         sErr,
				}
			}
			if ents, dErr := os.ReadDir(routedParent); dErr == nil && len(ents) == 0 {
				_ = fsio.RemoveEmptyDir(routedParent)
				_ = syncDirFn(refRoot)
			}
		}
	}

	// Delete `<regDir>/index` and `<regDir>` while releasing lockfiles under
	// exclusive `wtCoord`.
	releaseHeadLock()
	releaseIdxLock()

	if err := removeWorktreeTreeNoFollow(cur.regDir, "", true, hooks.onUnlinkStorage, &removedPaths); err != nil {
		return partialFailure(err, "remove-registration")
	}
	worktreesRoot := filepath.Join(r.layout.CommonDir, "worktrees")
	if sErr := syncDirFn(worktreesRoot); sErr != nil {
		return &OutcomeUnknownError{
			Path:      cur.regDir,
			Op:        "sync-worktrees-dir",
			ID:        cur.id,
			Completed: slices.Clone(removedPaths),
			Uncertain: []string{"sync-worktrees-dir"},
			Cause:     sErr,
		}
	}
	if ents, dErr := os.ReadDir(worktreesRoot); dErr == nil && len(ents) == 0 {
		_ = fsio.RemoveEmptyDir(worktreesRoot)
		_ = syncDirFn(r.layout.CommonDir)
	}
	return nil
}

// Prune unregisters unlocked linked registrations with definitely missing
// storage and `gitdir` target whose index is absent or dated no later than
// cutoff, marking each `removing` durably before entry-by-entry removal and
// cleaning routed private reference storage afterward.
func (r *Registry) Prune(ctx context.Context, cutoff time.Time, opts PruneOptions) (PruneReport, error) {
	return r.pruneWithHooks(ctx, cutoff, opts, pruneHooks{})
}

func (r *Registry) pruneWithHooks(ctx context.Context, cutoff time.Time, opts PruneOptions, hooks pruneHooks) (PruneReport, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Prune is misuse")
	}
	if opts.WaitBound < 0 {
		return PruneReport{}, &InvalidWorktreeInputError{
			Path:   r.layout.CommonDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if err := checkContext(ctx); err != nil {
		return PruneReport{}, err
	}
	if err := r.checkClosed("prune"); err != nil {
		return PruneReport{}, err
	}
	cutoff = worktree.NormalizePruneCutoff(cutoff)

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := r.sharedPerm()
	pid := r.companionPID()
	worktreesRoot := filepath.Join(r.layout.CommonDir, "worktrees")
	coord := getCommonDirCoord(r.layout.CommonDir)

	opCtx, releaseWTCoord, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, worktreesRoot)
	if cErr != nil {
		return PruneReport{}, cErr
	}
	defer releaseWTCoord()

	curFmt, fErr := ReadRepositoryFormat(filepath.Join(r.layout.CommonDir, "config"))
	if fErr != nil {
		return PruneReport{}, fErr
	}
	r.setMigratedFormat(curFmt)
	layoutSnap := r.Layout()
	refRoot := layoutSnap.ReferenceStorageRoot()
	distinctRefRoot := curFmt.HasRefStoragePayload && filepath.Clean(refRoot) != filepath.Clean(r.layout.CommonDir)

	var report PruneReport

	// Clean any unowned routed `<reference-root>/worktrees/<id>/` residue lacking
	// `<CommonDir>/worktrees/<id>/`.
	if distinctRefRoot {
		routedWorktrees := filepath.Join(refRoot, "worktrees")
		if rEnts, rErr := os.ReadDir(routedWorktrees); rErr == nil {
			for _, rEnt := range rEnts {
				id := rEnt.Name()
				if id == "" || id == "." || id == ".." {
					continue
				}
				if cErr := r.cleanUnregisteredRoutedRefResidue(id, refRoot, syncDirFn, &report.RemovedResidue); cErr != nil {
					return report, cErr
				}
			}
		} else if !fsio.IsMissingOrNotDir(rErr) {
			return report, &StorageFailureError{Path: routedWorktrees, Op: "readdir", Cause: rErr}
		}
	}

	entries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return report, err
	}

	var (
		selected     []EligibleWorktree
		firstReadErr error
	)
	recordUnreadable := func(rw RetainedWorktree) {
		report.Retained = append(report.Retained, rw)
		if firstReadErr == nil && rw.Err != nil {
			firstReadErr = rw.Err
		}
	}

	for _, entry := range entries {
		if err := checkContext(opCtx); err != nil {
			return report, err
		}
		id := entry.Name()
		if id == "" || id == "." || id == ".." {
			continue
		}
		regDir := filepath.Join(worktreesRoot, id)
		regInfo, stErr := os.Lstat(regDir)
		if stErr != nil {
			recordUnreadable(RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    &StorageFailureError{Path: regDir, Op: "lstat", ID: id, Cause: stErr},
			})
			continue
		}
		if regInfo.Mode()&os.ModeSymlink != 0 || !regInfo.IsDir() {
			recordUnreadable(RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err: &CorruptError{
					Path:   regDir,
					Field:  "worktree",
					Reason: "registration entry is not a directory",
				},
			})
			continue
		}

		locked, lockReason, lErr := readLockFileState(regDir)
		if lErr != nil {
			recordUnreadable(RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    lErr,
			})
			continue
		}
		if locked {
			gdLink, wtPath, _ := readBacklinkGitDir(regDir)
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainLocked,
				LockReason:   lockReason,
			})
			continue
		}

		gdLink, wtPath, bErr := readBacklinkGitDir(regDir)
		if bErr != nil {
			recordUnreadable(RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    bErr,
			})
			continue
		}

		_, linkErr := os.Lstat(gdLink)
		if linkErr == nil {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainReachable,
			})
			continue
		}
		if !fsio.IsMissingOrNotDir(linkErr) {
			recordUnreadable(RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainUnreadable,
				Err:          &StorageFailureError{Path: gdLink, Op: "lstat", ID: id, Cause: linkErr},
			})
			continue
		}

		_, wtErr := os.Lstat(wtPath)
		if wtErr == nil {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainReachable,
			})
			continue
		}
		if !fsio.IsMissingOrNotDir(wtErr) {
			recordUnreadable(RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainUnreadable,
				Err:          &StorageFailureError{Path: wtPath, Op: "lstat", ID: id, Cause: wtErr},
			})
			continue
		}

		indexPath := filepath.Join(regDir, "index")
		var hasIndex bool
		var idxModTime time.Time
		if idxInfo, idxStatErr := os.Lstat(indexPath); idxStatErr != nil {
			if !fsio.IsMissingOrNotDir(idxStatErr) {
				recordUnreadable(RetainedWorktree{
					ID:           id,
					RegDir:       regDir,
					GitDirLink:   gdLink,
					WorktreePath: wtPath,
					Reason:       PruneRetainUnreadable,
					Err:          &StorageFailureError{Path: indexPath, Op: "lstat", ID: id, Cause: idxStatErr},
				})
				continue
			}
		} else {
			if !idxInfo.Mode().IsRegular() {
				recordUnreadable(RetainedWorktree{
					ID:           id,
					RegDir:       regDir,
					GitDirLink:   gdLink,
					WorktreePath: wtPath,
					Reason:       PruneRetainUnreadable,
					Err: &CorruptError{
						Path:   indexPath,
						Field:  "index",
						Reason: "worktree index is not a regular file",
					},
				})
				continue
			}
			hasIndex = true
			idxModTime = idxInfo.ModTime()
			if idxModTime.After(cutoff) {
				report.Retained = append(report.Retained, RetainedWorktree{
					ID:           id,
					RegDir:       regDir,
					GitDirLink:   gdLink,
					WorktreePath: wtPath,
					Reason:       PruneRetainNewerThanCutoff,
					HasIndex:     true,
					IndexModTime: idxModTime,
				})
				continue
			}
		}

		// Verify root/state records are readable before deleting any record unless
		// already marked `removing` by an interrupted prior prune/remove.
		alreadyRemoving, rmErr := hasMarkerFile(regDir, "removing")
		if rmErr != nil {
			recordUnreadable(RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gdLink,
				WorktreePath: wtPath,
				Reason:       PruneRetainUnreadable,
				HasIndex:     hasIndex,
				IndexModTime: idxModTime,
				Err:          rmErr,
			})
			continue
		}
		if !alreadyRemoving {
			readable := func() bool {
				wtRefs, hasPrivRefs, closeWTRefs, refErr := r.openLinkedReferenceViewEphemeral(opCtx, id)
				if refErr != nil {
					recordUnreadable(RetainedWorktree{
						ID:           id,
						RegDir:       regDir,
						GitDirLink:   gdLink,
						WorktreePath: wtPath,
						Reason:       PruneRetainUnreadable,
						HasIndex:     hasIndex,
						IndexModTime: idxModTime,
						Err:          refErr,
					})
					return false
				}
				defer closeWTRefs()
				if hasPrivRefs {
					_, _, hBroken, hErr := inspectHeadValue(opCtx, wtRefs)
					if hErr != nil || hBroken {
						if hErr == nil {
							hErr = &reference.CorruptError{
								Location: filepath.Join(r.linkedPrivateRefDir(id), "HEAD"),
								Detail:   "corrupt linked worktree HEAD",
							}
						}
						recordUnreadable(RetainedWorktree{
							ID:           id,
							RegDir:       regDir,
							GitDirLink:   gdLink,
							WorktreePath: wtPath,
							Reason:       PruneRetainUnreadable,
							HasIndex:     hasIndex,
							IndexModTime: idxModTime,
							Err:          hErr,
						})
						return false
					}
				} else {
					recordUnreadable(RetainedWorktree{
						ID:           id,
						RegDir:       regDir,
						GitDirLink:   gdLink,
						WorktreePath: wtPath,
						Reason:       PruneRetainUnreadable,
						HasIndex:     hasIndex,
						IndexModTime: idxModTime,
						Err: &CorruptError{
							Path:   regDir,
							Field:  "HEAD",
							Reason: "missing private reference store for linked registration",
						},
					})
					return false
				}
				if hasIndex {
					if _, idxReadErr := r.readWorktreeIndexForCheck(opCtx, regDir, id); idxReadErr != nil {
						recordUnreadable(RetainedWorktree{
							ID:           id,
							RegDir:       regDir,
							GitDirLink:   gdLink,
							WorktreePath: wtPath,
							Reason:       PruneRetainUnreadable,
							HasIndex:     true,
							IndexModTime: idxModTime,
							Err:          idxReadErr,
						})
						return false
					}
				}
				stSrc := r.stateSourceFor(regDir, wtRefs)
				if _, opErr := stSrc.ReadState(opCtx); opErr != nil {
					recordUnreadable(RetainedWorktree{
						ID:           id,
						RegDir:       regDir,
						GitDirLink:   gdLink,
						WorktreePath: wtPath,
						Reason:       PruneRetainUnreadable,
						HasIndex:     hasIndex,
						IndexModTime: idxModTime,
						Err:          opErr,
					})
					return false
				}
				return true
			}()
			if !readable {
				continue
			}
		}

		selected = append(selected, EligibleWorktree{
			ID:           id,
			RegDir:       regDir,
			GitDirLink:   gdLink,
			WorktreePath: wtPath,
			HasIndex:     hasIndex,
			IndexModTime: idxModTime,
		})
	}

	// Execute ordered phases across selected registrations.
	for i, cand := range selected {
		if err := checkContext(opCtx); err != nil {
			for _, rem := range selected[i:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			return report, err
		}

		// Re-check eligibility immediately before withdrawal under coordination.
		reLocked, reReason, rlErr := readLockFileState(cand.RegDir)
		if rlErr != nil {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:     cand.ID,
				RegDir: cand.RegDir,
				Reason: PruneRetainUnreadable,
				Err:    rlErr,
			})
			if firstReadErr == nil {
				firstReadErr = rlErr
			}
			continue
		}
		if reLocked {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           cand.ID,
				RegDir:       cand.RegDir,
				GitDirLink:   cand.GitDirLink,
				WorktreePath: cand.WorktreePath,
				Reason:       PruneRetainLocked,
				LockReason:   reReason,
			})
			continue
		}
		_, linkNowErr := os.Lstat(cand.GitDirLink)
		_, wtNowErr := os.Lstat(cand.WorktreePath)
		if linkNowErr == nil || wtNowErr == nil {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           cand.ID,
				RegDir:       cand.RegDir,
				GitDirLink:   cand.GitDirLink,
				WorktreePath: cand.WorktreePath,
				Reason:       PruneRetainReachable,
			})
			continue
		}
		if idxNow, idxNowErr := os.Lstat(filepath.Join(cand.RegDir, "index")); idxNowErr == nil && idxNow.ModTime().After(cutoff) {
			report.Retained = append(report.Retained, RetainedWorktree{
				ID:           cand.ID,
				RegDir:       cand.RegDir,
				GitDirLink:   cand.GitDirLink,
				WorktreePath: cand.WorktreePath,
				Reason:       PruneRetainNewerThanCutoff,
				HasIndex:     true,
				IndexModTime: idxNow.ModTime(),
			})
			continue
		}

		coord.wtCoord.setPath(cand.RegDir)

		// Acquire part exclusions (`index.lock`, exclusive reference coordination, and
		// `HEAD` exclusion) in strict worktree directory lock order before unlinking
		// files so live index/reference handles cannot race with withdrawal.
		candIdxTarget := filepath.Join(cand.RegDir, "index")
		candIdxLock, candIdxLockErr := lockfile.Acquire(opCtx, candIdxTarget, lockfile.AcquireOptions{
			WaitBound:     opts.WaitBound,
			Perm:          perm,
			BaseMode:      0o666,
			CreateParents: false,
			CompanionPID:  pid,
		})
		if candIdxLockErr != nil {
			retErr := mapGitdirMetadataLockErr(metadataLockErrSpec{
				targetPath: candIdxTarget,
				op:         "lock-index",
				id:         cand.ID,
				onLockHeld: func(lockPath string, sanitizedCause, _ error) error {
					return &index.LockHeldError{Path: lockPath, Err: sanitizedCause}
				},
			}, candIdxLockErr)
			if isContextErr(retErr) {
				for _, rem := range selected[i:] {
					report.Unattempted = append(report.Unattempted, rem.ID)
				}
				return report, retErr
			}
			report.Failed = append(report.Failed, cand.ID)
			for _, rem := range selected[i+1:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			return report, retErr
		}
		candIdxReleased := false
		releaseCandIdx := func() {
			if !candIdxReleased {
				candIdxReleased = true
				_ = candIdxLock.Rollback()
			}
		}

		candWTRefDir := r.linkedPrivateRefDir(cand.ID)
		releaseCandRefCoord, candCoordErr := coord.acquireExclusive(opCtx, opts.WaitBound, "worktree-prune", candWTRefDir)
		if candCoordErr != nil {
			releaseCandIdx()
			if errors.Is(candCoordErr, context.Canceled) || errors.Is(candCoordErr, context.DeadlineExceeded) {
				for _, rem := range selected[i:] {
					report.Unattempted = append(report.Unattempted, rem.ID)
				}
				return report, candCoordErr
			}
			report.Failed = append(report.Failed, cand.ID)
			for _, rem := range selected[i+1:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			return report, candCoordErr
		}

		candHeadLock, candHeadErr := r.acquireHeadExclusion(opCtx, cand.ID, candWTRefDir, curFmt.RefBackend, opts.WaitBound, perm, pid)
		if candHeadErr != nil {
			releaseCandRefCoord()
			releaseCandIdx()
			if errors.Is(candHeadErr, context.Canceled) || errors.Is(candHeadErr, context.DeadlineExceeded) {
				for _, rem := range selected[i:] {
					report.Unattempted = append(report.Unattempted, rem.ID)
				}
				return report, candHeadErr
			}
			report.Failed = append(report.Failed, cand.ID)
			for _, rem := range selected[i+1:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			return report, candHeadErr
		}
		candHeadReleased := false
		releaseCandHead := func() {
			if !candHeadReleased {
				candHeadReleased = true
				if candHeadLock != nil {
					_ = candHeadLock.Rollback()
				}
			}
		}

		r.evictWorktreeCachesAcrossCoord(cand.ID, cand.WorktreePath, cand.RegDir, candWTRefDir)

		alreadyRemoving, _ := hasMarkerFile(cand.RegDir, "removing")
		if !alreadyRemoving {
			if _, pErr := publishAtomicFile(filepath.Join(cand.RegDir, "removing"), nil, perm, syncDirFn); pErr != nil {
				releaseCandHead()
				releaseCandRefCoord()
				releaseCandIdx()
				report.Failed = append(report.Failed, cand.ID)
				for _, rem := range selected[i+1:] {
					report.Unattempted = append(report.Unattempted, rem.ID)
				}
				return report, pErr
			}
		}

		releaseCandHead()
		releaseCandIdx()

		var stepRemoved []string
		if rmErr := removeWorktreeTreeNoFollow(cand.RegDir, "", true, hooks.onUnlink, &stepRemoved); rmErr != nil {
			r.evictWorktreeCachesAcrossCoord(cand.ID, cand.WorktreePath, cand.RegDir, candWTRefDir)
			releaseCandRefCoord()
			report.Failed = append(report.Failed, cand.ID)
			for _, rem := range selected[i+1:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			var sf *StorageFailureError
			if errors.As(rmErr, &sf) {
				sf.ID = cand.ID
				sf.RemovedPaths = slices.Clone(stepRemoved)
				sf.RetainedPaths = []string{cand.RegDir}
			}
			return report, rmErr
		}
		r.evictWorktreeCachesAcrossCoord(cand.ID, cand.WorktreePath, cand.RegDir, candWTRefDir)
		if sErr := syncDirFn(worktreesRoot); sErr != nil {
			releaseCandRefCoord()
			report.Failed = append(report.Failed, cand.ID)
			for _, rem := range selected[i+1:] {
				report.Unattempted = append(report.Unattempted, rem.ID)
			}
			return report, &OutcomeUnknownError{
				Path:      cand.RegDir,
				Op:        "prune-sync-worktrees",
				ID:        cand.ID,
				Completed: slices.Clone(stepRemoved),
				Uncertain: []string{"sync-worktrees"},
				Cause:     sErr,
			}
		}

		// Delete routed private reference storage ONLY AFTER durable registration
		// withdrawal.
		if distinctRefRoot {
			if rErr := r.cleanUnregisteredRoutedRefResidue(cand.ID, refRoot, syncDirFn, &stepRemoved); rErr != nil {
				releaseCandRefCoord()
				report.Failed = append(report.Failed, cand.ID)
				for _, rem := range selected[i+1:] {
					report.Unattempted = append(report.Unattempted, rem.ID)
				}
				return report, rErr
			}
		}
		releaseCandRefCoord()

		report.Withdrawn = append(report.Withdrawn, PrunedRegistration{
			ID:           cand.ID,
			RegDir:       cand.RegDir,
			WorktreePath: cand.WorktreePath,
			RemovedPaths: stepRemoved,
		})
		if hooks.afterStep != nil {
			hooks.afterStep(cand.ID)
		}
	}

	if ents, dErr := os.ReadDir(worktreesRoot); dErr == nil && len(ents) == 0 {
		_ = fsio.RemoveEmptyDir(worktreesRoot)
		_ = syncDirFn(r.layout.CommonDir)
	}
	return report, firstReadErr
}

// Repair explicitly repairs `<storagePath>/.git` and
// `<CommonDir>/worktrees/<id>/gitdir` for a registered linked worktree at
// caller-confirmed storagePath without modifying index, HEAD, lock reason, or
// operation state.
func (r *Registry) Repair(ctx context.Context, target worktree.Target, storagePath string, opts RepairOptions) (Registration, error) {
	return r.repairWithHooks(ctx, target, storagePath, opts, repairHooks{})
}

func (r *Registry) repairWithHooks(ctx context.Context, target worktree.Target, storagePath string, opts RepairOptions, hooks repairHooks) (Registration, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.Repair is misuse")
	}
	// 1. Not-registered check FIRST.
	resolved, err := r.resolveExistingTarget(target)
	if err != nil {
		return Registration{}, err
	}
	if opts.WaitBound < 0 {
		return Registration{}, &InvalidWorktreeInputError{
			Path:   resolved.regDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	// 2. Cancellation check.
	if err := checkContext(ctx); err != nil {
		return Registration{}, err
	}
	// 3. Main worktree refused as invalid worktree input.
	if resolved.isMain {
		return Registration{}, &InvalidWorktreeInputError{
			Path:   resolved.worktreePath,
			Field:  "Target",
			Value:  "main",
			Reason: "repair acts on linked registrations, not the main worktree",
		}
	}
	if err := validateLinkPathInput(storagePath, "StoragePath", resolved.regDir); err != nil {
		return Registration{}, err
	}

	syncDirFn := hooks.syncDir
	if syncDirFn == nil {
		syncDirFn = fsio.SyncDir
	}
	perm := r.sharedPerm()
	coord := getCommonDirCoord(r.layout.CommonDir)
	opCtx, releaseWTCoord, cErr := coord.wtCoord.acquireExclusive(ctx, opts.WaitBound, resolved.regDir)
	if cErr != nil {
		return Registration{}, cErr
	}
	defer releaseWTCoord()

	cur, err := r.resolveExistingTarget(target)
	if err != nil {
		return Registration{}, err
	}
	if cur.isMain {
		return Registration{}, &InvalidWorktreeInputError{
			Path:   cur.worktreePath,
			Field:  "Target",
			Value:  "main",
			Reason: "repair acts on linked registrations, not the main worktree",
		}
	}

	absStorage, aErr := resolveInputAgainstBase(storagePath, "")
	if aErr != nil {
		return Registration{}, aErr
	}
	stFI, stErr := os.Lstat(absStorage)
	if stErr != nil {
		return Registration{}, &StorageFailureError{Path: absStorage, Op: "lstat", ID: cur.id, Cause: stErr}
	}
	if stFI.Mode()&os.ModeSymlink != 0 || !stFI.IsDir() {
		return Registration{}, &WorktreeLocationMismatchError{
			StoragePath:    absStorage,
			ExpectedRegDir: cur.regDir,
			ExpectedID:     cur.id,
			ObservedDotGit: "not-a-directory",
			Reason:         "confirmed storage location is not a directory",
		}
	}
	canonStorage := fsio.CanonicalizeBestEffort(absStorage)
	canonRegDir := fsio.CanonicalizeBestEffort(cur.regDir)

	canonCommon := fsio.CanonicalizeBestEffort(r.layout.CommonDir)
	if fsio.IsPathWithinRoot(canonStorage, canonCommon) {
		return Registration{}, &InvalidWorktreeInputError{
			ID:     cur.id,
			Path:   canonStorage,
			Field:  "StoragePath",
			Value:  storagePath,
			Reason: "worktree path overlaps repository common directory",
		}
	}
	layoutSnap := r.Layout()
	if layoutSnap.Format.HasRefStoragePayload {
		canonRefRoot := fsio.CanonicalizeBestEffort(layoutSnap.ReferenceStorageRoot())
		if fsio.IsPathWithinRoot(canonStorage, canonRefRoot) {
			return Registration{}, &InvalidWorktreeInputError{
				ID:     cur.id,
				Path:   canonStorage,
				Field:  "StoragePath",
				Value:  storagePath,
				Reason: "worktree path overlaps repository reference storage root",
			}
		}
	}
	if mainPath, hasMain, mErr := r.resolveMainWorktreePath(); mErr != nil {
		return Registration{}, mErr
	} else if hasMain && mainPath != "" {
		canonMain := fsio.CanonicalizeBestEffort(mainPath)
		if canonMain == canonStorage || fsio.IsPathWithinRoot(canonMain, canonStorage) {
			return Registration{}, &WorktreeLocationMismatchError{
				StoragePath:    canonStorage,
				ExpectedRegDir: canonRegDir,
				ExpectedID:     cur.id,
				ObservedDotGit: "main-worktree",
				Reason:         "confirmed storage location overlaps the main worktree",
			}
		}
	}
	if otherEntries, oErr := listWorktreeEntryNames(r.layout.CommonDir); oErr != nil {
		return Registration{}, oErr
	} else {
		for _, ent := range otherEntries {
			otherID := ent.Name()
			if otherID == "" || strings.HasPrefix(otherID, ".") || otherID == cur.id {
				continue
			}
			otherRegDir := filepath.Join(r.layout.CommonDir, "worktrees", otherID)
			if fi, stErr := os.Stat(otherRegDir); stErr != nil || !fi.IsDir() {
				continue
			}
			_, otherWTPath, bErr := readBacklinkGitDir(otherRegDir)
			if bErr == nil && otherWTPath != "" {
				canonOther := fsio.CanonicalizeBestEffort(otherWTPath)
				if canonOther == canonStorage || fsio.IsPathWithinRoot(canonOther, canonStorage) {
					return Registration{}, &WorktreeLocationMismatchError{
						StoragePath:    canonStorage,
						ExpectedRegDir: canonRegDir,
						ExpectedID:     cur.id,
						ObservedDotGit: otherRegDir,
						Reason:         fmt.Sprintf("confirmed storage location overlaps worktree %q", otherID),
					}
				}
			}
		}
	}

	// Inspect existing `.git` entry.
	dotGitPath := filepath.Join(canonStorage, ".git")
	if dgFI, dgErr := os.Lstat(dotGitPath); dgErr == nil {
		if dgFI.Mode()&os.ModeSymlink != 0 || dgFI.IsDir() || !dgFI.Mode().IsRegular() {
			return Registration{}, &WorktreeLocationMismatchError{
				StoragePath:    canonStorage,
				ExpectedRegDir: canonRegDir,
				ExpectedID:     cur.id,
				ObservedDotGit: "non-regular-entry",
				Reason:         "existing .git entry is not a regular location file",
			}
		}
		backTarget, isDir, gfErr := ReadGitFile(dotGitPath)
		if gfErr != nil {
			if errors.Is(gfErr, ErrCorrupt) {
				return Registration{}, &WorktreeLocationMismatchError{
					StoragePath:    canonStorage,
					ExpectedRegDir: canonRegDir,
					ExpectedID:     cur.id,
					ObservedDotGit: "corrupt-gitfile",
					Reason:         gfErr.Error(),
				}
			}
			return Registration{}, &StorageFailureError{Path: dotGitPath, Op: "read-gitfile", ID: cur.id, Cause: gfErr}
		}
		if isDir {
			return Registration{}, &WorktreeLocationMismatchError{
				StoragePath:    canonStorage,
				ExpectedRegDir: canonRegDir,
				ExpectedID:     cur.id,
				ObservedDotGit: "directory",
				Reason:         "existing .git entry is a directory",
			}
		}
		canonBack := fsio.CanonicalizeBestEffort(backTarget)
		if canonBack != canonRegDir {
			// Refuse if backTarget identifies another existing repository/registration
			// or names a different `/worktrees/<other-id>` registration.
			backParent := filepath.Base(filepath.Dir(canonBack))
			backLeaf := filepath.Base(canonBack)
			if backParent == "worktrees" && backLeaf != cur.id {
				return Registration{}, &WorktreeLocationMismatchError{
					StoragePath:    canonStorage,
					ExpectedRegDir: canonRegDir,
					ExpectedID:     cur.id,
					ObservedDotGit: backTarget,
					Reason:         fmt.Sprintf("existing .git identifies registration %q rather than %q", backLeaf, cur.id),
				}
			}
			if _, bStatErr := os.Stat(canonBack); bStatErr == nil {
				return Registration{}, &WorktreeLocationMismatchError{
					StoragePath:    canonStorage,
					ExpectedRegDir: canonRegDir,
					ExpectedID:     cur.id,
					ObservedDotGit: backTarget,
					Reason:         "existing .git entry identifies another repository or registration",
				}
			}
		}
	} else if !errors.Is(dgErr, os.ErrNotExist) {
		return Registration{}, &StorageFailureError{Path: dotGitPath, Op: "lstat", ID: cur.id, Cause: dgErr}
	}

	if err := r.rejectCommonDirOverlap(cur.id, canonStorage, "StoragePath"); err != nil {
		return Registration{}, err
	}

	gitdirBytes, dotgitBytes, _, linkErr := formatWorktreeLinks(canonRegDir, canonStorage, opts.RelativePaths)
	if linkErr != nil {
		return Registration{}, linkErr
	}

	if opts.RelativePaths {
		if _, fErr := r.ensureRelativeWorktreesEnabled(opCtx, opts.WaitBound, syncDirFn); fErr != nil {
			return Registration{}, fErr
		}
	}

	if err := checkContext(opCtx); err != nil {
		return Registration{}, err
	}

	// Step 1: Publish `.git` at confirmed storage.
	dotGitRenamed, pErr1 := publishAtomicFile(dotGitPath, dotgitBytes, perm, syncDirFn)
	if pErr1 != nil {
		if !dotGitRenamed {
			return Registration{}, pErr1
		}
		return Registration{}, &OutcomeUnknownError{
			Path:          dotGitPath,
			SecondaryPath: filepath.Join(cur.regDir, "gitdir"),
			Op:            "repair",
			ID:            cur.id,
			Completed:     []string{"rename-dotgit"},
			Uncertain:     []string{"sync-storage", "gitdir"},
			Cause:         pErr1,
		}
	}

	gitdirFile := filepath.Join(cur.regDir, "gitdir")
	if hooks.afterDotGitPublish != nil {
		if hErr := hooks.afterDotGitPublish(dotGitPath, gitdirFile); hErr != nil {
			return Registration{}, &OutcomeUnknownError{
				Path:          dotGitPath,
				SecondaryPath: gitdirFile,
				Op:            "repair",
				ID:            cur.id,
				Completed:     []string{".git"},
				Uncertain:     []string{"gitdir"},
				Cause:         hErr,
			}
		}
	}

	// Step 2: Publish `gitdir` in registration under uncanceled durability.
	renamed2, pErr2 := publishAtomicFile(gitdirFile, gitdirBytes, perm, syncDirFn)
	if renamed2 && cur.worktreePath != "" && cur.worktreePath != canonStorage {
		r.evictWorktreeCaches("", cur.worktreePath, "")
	}
	if pErr2 != nil {
		return Registration{}, &OutcomeUnknownError{
			Path:          dotGitPath,
			SecondaryPath: gitdirFile,
			Op:            "repair",
			ID:            cur.id,
			Completed:     []string{".git"},
			Uncertain:     []string{"gitdir"},
			Cause:         pErr2,
		}
	}

	finishCtx := context.WithoutCancel(opCtx)
	locked, lockReason, lErr := readLockFileState(cur.regDir)
	if lErr != nil {
		return Registration{}, lErr
	}
	removing, rmErr := hasMarkerFile(cur.regDir, "removing")
	if rmErr != nil {
		return Registration{}, rmErr
	}
	wtRefs, hasPriv, closeWTRefs, refErr := r.openLinkedReferenceViewEphemeral(finishCtx, cur.id)
	if refErr != nil {
		return Registration{}, refErr
	}
	defer closeWTRefs()
	var headVal reference.Value
	var hasHead, headBroken bool
	if hasPriv {
		var hErr error
		headVal, hasHead, headBroken, hErr = inspectHeadValue(finishCtx, wtRefs)
		if hErr != nil {
			return Registration{}, hErr
		}
	}
	return Registration{
		ID:           cur.id,
		IsMain:       false,
		GitDir:       cur.regDir,
		WorktreePath: canonStorage,
		GitDirLink:   dotGitPath,
		Head:         headVal,
		HasHead:      hasHead,
		HeadBroken:   headBroken,
		Locked:       locked,
		LockReason:   lockReason,
		Initializing: locked && isInitializingReason(lockReason),
		Removing:     removing,
	}, nil
}

// --- repository.WorktreeManager implementation on *Registry ---

func (r Registration) toWorktreeRegistrationInfo() worktree.RegistrationInfo {
	return worktree.RegistrationInfo{
		ID:           r.ID,
		IsMain:       r.IsMain,
		Path:         r.WorktreePath,
		Head:         r.Head,
		HasHead:      r.HasHead,
		HeadBroken:   r.HeadBroken,
		Locked:       r.Locked,
		LockReason:   r.LockReason,
		Initializing: r.Initializing,
		Removing:     r.Removing,
		Reachable:    !r.Unreachable,
	}
}

// ListWorktreeRegistrations adapts [Registry.ListRegistrations] to
// [repository.WorktreeManager].
func (r *Registry) ListWorktreeRegistrations(ctx context.Context) ([]worktree.RegistrationInfo, error) {
	regs, err := r.ListRegistrations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]worktree.RegistrationInfo, len(regs))
	for i, reg := range regs {
		out[i] = reg.toWorktreeRegistrationInfo()
	}
	return out, nil
}

// AddWorktree adapts [Registry.Add] to [repository.WorktreeManager].
func (r *Registry) AddWorktree(ctx context.Context, opts worktree.AddWorktreeOptions) (*worktree.Worktree, worktree.RegistrationInfo, error) {
	wt, reg, err := r.Add(ctx, AddOptions{
		Path:            opts.Path,
		ID:              opts.ID,
		Branch:          opts.Branch,
		Commit:          opts.Commit,
		AllowCheckedOut: opts.AllowCheckedOut,
		Lock:            opts.Lock,
		LockReason:      opts.LockReason,
		WaitBound:       r.defaultWaitBound(),
	})
	if err != nil {
		return nil, worktree.RegistrationInfo{}, err
	}
	return wt, reg.toWorktreeRegistrationInfo(), nil
}

// LockWorktree adapts [Registry.Lock] to [repository.WorktreeManager].
func (r *Registry) LockWorktree(ctx context.Context, target worktree.Target, reason string) error {
	return r.Lock(ctx, target, reason, LockOptions{WaitBound: r.defaultWaitBound()})
}

// UnlockWorktree adapts [Registry.Unlock] to [repository.WorktreeManager].
func (r *Registry) UnlockWorktree(ctx context.Context, target worktree.Target) error {
	return r.Unlock(ctx, target, LockOptions{WaitBound: r.defaultWaitBound()})
}

// MoveWorktree adapts [Registry.Move] to [repository.WorktreeManager].
func (r *Registry) MoveWorktree(ctx context.Context, target worktree.Target, newPath string) (worktree.RegistrationInfo, error) {
	reg, err := r.Move(ctx, target, newPath, MoveOptions{WaitBound: r.defaultWaitBound()})
	if err != nil {
		return worktree.RegistrationInfo{}, err
	}
	return reg.toWorktreeRegistrationInfo(), nil
}

// RemoveWorktree adapts [Registry.Remove] to [repository.WorktreeManager].
func (r *Registry) RemoveWorktree(ctx context.Context, target worktree.Target, opts worktree.RemoveWorktreeOptions) error {
	return r.Remove(ctx, target, RemoveOptions{
		Force:     opts.Force,
		WaitBound: r.defaultWaitBound(),
	})
}

// PruneWorktrees adapts [Registry.Prune] to [repository.WorktreeManager].
func (r *Registry) PruneWorktrees(ctx context.Context, cutoff time.Time) (worktree.PruneResult, error) {
	rep, err := r.Prune(ctx, cutoff, PruneOptions{WaitBound: r.defaultWaitBound()})
	var out worktree.PruneResult
	for _, w := range rep.Withdrawn {
		out.Withdrawn = append(out.Withdrawn, worktree.PrunedWorktree{
			ID:   w.ID,
			Path: w.WorktreePath,
		})
	}
	for _, ret := range rep.Retained {
		out.Retained = append(out.Retained, worktree.RetainedWorktreeInfo{
			ID:         ret.ID,
			Path:       ret.WorktreePath,
			Reason:     ret.Reason,
			LockReason: ret.LockReason,
			Err:        ret.Err,
		})
	}
	out.Failed = slices.Clone(rep.Failed)
	out.Unattempted = slices.Clone(rep.Unattempted)
	return out, err
}
