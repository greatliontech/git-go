package lfs

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ValidateLockPath validates path as an admitted non-empty root-relative
// slash-separated tree path without normalizing aliases or interpreting host
// separators, failing with [ErrOutsideRoot] on invalid paths.
func ValidateLockPath(path string) error {
	if path == "" {
		return &OutsideRootError{Op: "lock-path", Path: path, Reason: "empty lock path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &OutsideRootError{Op: "lock-path", Path: path, Reason: "lock path contains NUL byte"}
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return &OutsideRootError{Op: "lock-path", Path: path, Reason: "lock path must not start or end with '/'"}
	}
	for rest := path; ; {
		var seg string
		slash := strings.IndexByte(rest, '/')
		if slash == 0 {
			return &OutsideRootError{Op: "lock-path", Path: path, Reason: "lock path contains empty component"}
		}
		if slash > 0 {
			seg, rest = rest[:slash], rest[slash+1:]
		} else {
			seg = rest
		}
		if seg == "." || seg == ".." {
			return &OutsideRootError{Op: "lock-path", Path: path, Reason: "lock path contains dot component"}
		}
		if slash < 0 {
			break
		}
	}
	return nil
}

// LockOperation classifies a lock API operation for [LockAuthorizer].
type LockOperation uint8

const (
	// LockOpCreate authorizes creating a new file lock.
	LockOpCreate LockOperation = 1
	// LockOpList authorizes listing file locks.
	LockOpList LockOperation = 2
	// LockOpVerify authorizes verifying ours/theirs lock ownership.
	LockOpVerify LockOperation = 3
	// LockOpUnlock authorizes unlocking a caller-owned file lock.
	LockOpUnlock LockOperation = 4
	// LockOpForceUnlock authorizes force-unlocking another owner's file lock.
	LockOpForceUnlock LockOperation = 5
)

// Valid reports whether op is a defined [LockOperation].
func (op LockOperation) Valid() bool {
	return op >= LockOpCreate && op <= LockOpForceUnlock
}

// String returns the canonical name of op.
func (op LockOperation) String() string {
	switch op {
	case LockOpCreate:
		return "create"
	case LockOpList:
		return "list"
	case LockOpVerify:
		return "verify"
	case LockOpUnlock:
		return "unlock"
	case LockOpForceUnlock:
		return "force-unlock"
	default:
		return fmt.Sprintf("LockOperation(%d)", op)
	}
}

// LockAuthRequest carries the repository, principal, operation, and target
// parameters passed to [LockAuthorizer] before existence-dependent lock
// lookups.
type LockAuthRequest struct {
	Repo      RepositoryID
	Principal PrincipalID
	Operation LockOperation
	Path      string
	LockID    LockID
	RefName   string
}

// LockAuthorizer decides whether Principal may perform Operation in Repo
// independently of human display names.
type LockAuthorizer interface {
	AuthorizeLock(ctx context.Context, req LockAuthRequest) (bool, error)
}

// LockAuthorizerFunc adapts a function to [LockAuthorizer]. A nil function
// denies all lock operations (`false, ctx.Err()`).
type LockAuthorizerFunc func(ctx context.Context, req LockAuthRequest) (bool, error)

// AuthorizeLock invokes f(ctx, req), returning `(false, ctx.Err())` when f is nil.
func (f LockAuthorizerFunc) AuthorizeLock(ctx context.Context, req LockAuthRequest) (bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in LockAuthorizerFunc.AuthorizeLock is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, req)
}

// AuthorizeLockCall runs auth ahead of existence-dependent lock operations,
// translating `(false, nil)` to [*RequestDeniedError] and callback errors to
// [*ServingFunctionFailedError].
func AuthorizeLockCall(ctx context.Context, auth LockAuthorizer, req LockAuthRequest) error {
	if ctx == nil {
		panic("lfs: nil context.Context in AuthorizeLockCall is misuse")
	}
	if req.Repo.IsZero() {
		return &InvalidOptionsError{Op: "lock-auth", Option: "Repo", Reason: "repository identity is required"}
	}
	if !req.Operation.Valid() {
		return &InvalidOptionsError{Op: "lock-auth", Option: "Operation", Reason: "invalid LockOperation"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if auth == nil {
		return &RequestDeniedError{
			Path:   req.Path,
			Reason: "lock operation denied: no LockAuthorizer configured",
		}
	}
	allowed, err := auth.AuthorizeLock(ctx, req)
	if err != nil {
		return WrapServerCallbackError(err, "lock-auth", "LockAuthorizer", req.Path)
	}
	if !allowed {
		return &RequestDeniedError{
			Path:   req.Path,
			Reason: "lock operation denied by host policy",
		}
	}
	return nil
}

// Lock represents an exclusive edit reservation for one root-relative tree path
// in one repository identity.
type Lock struct {
	ID        LockID
	Repo      RepositoryID
	Path      string
	LockedAt  time.Time
	OwnerID   PrincipalID
	OwnerName string
}

// LockCreateRequest configures [LockStore.CreateLock].
type LockCreateRequest struct {
	Repo      RepositoryID
	Path      string
	RefName   string
	OwnerID   PrincipalID
	OwnerName string
	LockedAt  time.Time
}

// LockUnlockRequest configures [LockStore.Unlock].
type LockUnlockRequest struct {
	Repo        RepositoryID
	LockID      LockID
	RefName     string
	PrincipalID PrincipalID
	Force       bool
}

// LockListRequest configures [LockStore.ListLocks].
type LockListRequest struct {
	Repo   RepositoryID
	Path   string
	LockID LockID
	Cursor string
	Limit  int
}

// LockVerifyRequest configures [LockStore.VerifyLocks].
type LockVerifyRequest struct {
	Repo        RepositoryID
	PrincipalID PrincipalID
	Cursor      string
	Limit       int
}

// LockListPage holds one paginated slice of locks from an immutable snapshot.
type LockListPage struct {
	Locks      []Lock
	NextCursor string
	SnapshotID string
}

// LockVerifyPage holds one paginated `ours`/`theirs` partition of locks from an
// immutable snapshot.
type LockVerifyPage struct {
	Ours       []Lock
	Theirs     []Lock
	NextCursor string
	SnapshotID string
}

// LockSnapshot is an immutable point-in-time view of all locks in one
// repository identity.
type LockSnapshot struct {
	ID    string
	Repo  RepositoryID
	Locks []Lock
}

// LockAt returns the lock for path in s, if present.
func (s LockSnapshot) LockAt(path string) (Lock, bool) {
	for _, lk := range s.Locks {
		if lk.Path == path {
			return lk, true
		}
	}
	return Lock{}, false
}

// LockGuardReleaseFunc releases an active snapshot mutation guard returned by
// [LockStore.SnapshotLocksGuarded]. A nil function is a safe no-op.
type LockGuardReleaseFunc func() error

// Release invokes f(), returning nil when f is nil.
func (f LockGuardReleaseFunc) Release() error {
	if f == nil {
		return nil
	}
	return f()
}

// LockStore provides atomic repository-scoped lock creation, unlock, immutable
// snapshots, and cursor-bound paginated listing and verification.
type LockStore interface {
	CreateLock(ctx context.Context, req LockCreateRequest) (Lock, error)
	Unlock(ctx context.Context, req LockUnlockRequest) (Lock, error)
	ListLocks(ctx context.Context, req LockListRequest) (LockListPage, error)
	VerifyLocks(ctx context.Context, req LockVerifyRequest) (LockVerifyPage, error)
	SnapshotLocks(ctx context.Context, repo RepositoryID) (LockSnapshot, error)
	SnapshotLocksGuarded(ctx context.Context, repo RepositoryID) (LockSnapshot, LockGuardReleaseFunc, error)
}

// LockStoreUnwrapper is implemented by lock-store decorators to preserve
// optional capabilities via [UnwrapLockAs].
type LockStoreUnwrapper interface {
	UnwrapLockStore() any
}

// UnwrapLockAs traverses [LockStoreUnwrapper] chains up to a bounded depth and
// returns the first layer implementing T.
func UnwrapLockAs[T any](s any) (T, bool) {
	var zero T
	cur := s
	for depth := 0; cur != nil && depth <= maxCapabilityUnwrapDepth; depth++ {
		if matched, ok := cur.(T); ok {
			return matched, true
		}
		u, ok := cur.(LockStoreUnwrapper)
		if !ok {
			return zero, false
		}
		cur = u.UnwrapLockStore()
	}
	return zero, false
}

// EncodeLockCursor encodes an opaque pagination cursor bound to `(repo, path,
// lockID, snapshotID, offset)`.
func EncodeLockCursor(repo RepositoryID, path string, lockID LockID, snapshotID string, offset int) string {
	raw := strings.Join([]string{
		base64.RawURLEncoding.EncodeToString([]byte(repo)),
		base64.RawURLEncoding.EncodeToString([]byte(path)),
		base64.RawURLEncoding.EncodeToString([]byte(lockID)),
		base64.RawURLEncoding.EncodeToString([]byte(snapshotID)),
		strconv.Itoa(offset),
	}, ".")
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeLockCursor decodes and verifies a pagination cursor against `(repo,
// path, lockID)`, returning `(snapshotID, offset, nil)` or
// [*InvalidOptionsError] on tamper/mismatch.
func DecodeLockCursor(cursor string, repo RepositoryID, path string, lockID LockID) (snapshotID string, offset int, err error) {
	outer, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, &InvalidOptionsError{Op: "lock-cursor", Option: "Cursor", Reason: "malformed pagination cursor", Cause: err}
	}
	parts := strings.Split(string(outer), ".")
	if len(parts) != 5 {
		return "", 0, &InvalidOptionsError{Op: "lock-cursor", Option: "Cursor", Reason: "invalid pagination cursor structure"}
	}
	decPart := func(s string) (string, error) {
		b, dErr := base64.RawURLEncoding.DecodeString(s)
		if dErr != nil {
			return "", dErr
		}
		return string(b), nil
	}
	gotRepo, err1 := decPart(parts[0])
	gotPath, err2 := decPart(parts[1])
	gotID, err3 := decPart(parts[2])
	gotSnap, err4 := decPart(parts[3])
	off, err5 := strconv.Atoi(parts[4])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || off < 0 || gotSnap == "" {
		return "", 0, &InvalidOptionsError{Op: "lock-cursor", Option: "Cursor", Reason: "corrupt pagination cursor fields"}
	}
	if RepositoryID(gotRepo) != repo || gotPath != path || LockID(gotID) != lockID {
		return "", 0, &InvalidOptionsError{
			Op:     "lock-cursor",
			Option: "Cursor",
			Repo:   repo,
			Reason: "pagination cursor does not match repository or filter parameters",
		}
	}
	return gotSnap, off, nil
}

// PaginateLocks filters and paginates an immutable snapshot slice using
// cursor-bound pagination.
func PaginateLocks(repo RepositoryID, pathFilter string, idFilter LockID, cursor string, limit int, snapID string, all []Lock) (page []Lock, nextCursor string, err error) {
	if limit < 0 {
		return nil, "", &InvalidOptionsError{Op: "lock-list", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	if pathFilter != "" {
		if err := ValidateLockPath(pathFilter); err != nil {
			return nil, "", err
		}
	}
	offset := 0
	if cursor != "" {
		gotSnap, off, cErr := DecodeLockCursor(cursor, repo, pathFilter, idFilter)
		if cErr != nil {
			return nil, "", cErr
		}
		if gotSnap != snapID {
			return nil, "", &InvalidOptionsError{Op: "lock-list", Option: "Cursor", Repo: repo, Reason: "cursor snapshot mismatch"}
		}
		offset = off
	}

	var matched []Lock
	for _, lk := range all {
		if pathFilter != "" && lk.Path != pathFilter {
			continue
		}
		if !idFilter.IsZero() && lk.ID != idFilter {
			continue
		}
		matched = append(matched, lk)
	}

	if offset >= len(matched) {
		return []Lock{}, "", nil
	}
	rem := matched[offset:]
	if limit > 0 && len(rem) > limit {
		page = slices.Clone(rem[:limit])
		nextCursor = EncodeLockCursor(repo, pathFilter, idFilter, snapID, offset+limit)
		return page, nextCursor, nil
	}
	return slices.Clone(rem), "", nil
}

// LockableAttributeLookup reports whether the `lockable` Git attribute is
// explicitly set (`true`, not unset/unspecified/string-valued) for path.
type LockableAttributeLookup interface {
	IsLockableSet(ctx context.Context, path string) (bool, error)
}

// LockableAttributeLookupFunc adapts a function to [LockableAttributeLookup].
type LockableAttributeLookupFunc func(ctx context.Context, path string) (bool, error)

// IsLockableSet invokes f(ctx, path), returning `(false, ctx.Err())` when f is nil.
func (f LockableAttributeLookupFunc) IsLockableSet(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in LockableAttributeLookupFunc.IsLockableSet is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, path)
}

// NewLockableReadOnlyRule constructs a pure read-only predicate (adaptable to a
// checkout read-only rule at the caller site) that marks path read-only iff
// `attrs.IsLockableSet(ctx, path)` is true and `snap` holds no lock at path
// owned by `caller`.
func NewLockableReadOnlyRule(caller PrincipalID, snap LockSnapshot, attrs LockableAttributeLookup) func(ctx context.Context, path string) (bool, error) {
	ownedPaths := make(map[string]struct{})
	if !caller.IsZero() {
		for _, lk := range snap.Locks {
			if lk.OwnerID == caller {
				ownedPaths[lk.Path] = struct{}{}
			}
		}
	}
	return func(ctx context.Context, path string) (bool, error) {
		if ctx == nil {
			panic("lfs: nil context.Context in NewLockableReadOnlyRule is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if attrs == nil {
			return false, nil
		}
		lockable, err := attrs.IsLockableSet(ctx, path)
		if err != nil || !lockable {
			return false, err
		}
		_, ownedByCaller := ownedPaths[path]
		return !ownedByCaller, nil
	}
}
