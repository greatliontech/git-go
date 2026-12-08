package http

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
)

// LockMutationCallback receives each committed lock creation or removal BEFORE
// writing the HTTP response so host results retain committed mutations even if
// response delivery fails.
type LockMutationCallback func(op lfs.LockOperation, repo lfs.RepositoryID, principal lfs.PrincipalID, lk lfs.Lock)

// LockServerOptions configures [NewLockServer] using plain scalar fields paired
// with [DefaultLockServerOptions].
type LockServerOptions struct {
	Repo          lfs.RepositoryID
	Principal     lfs.PrincipalID
	PrincipalName string
	Authenticator RequestAuthenticator
	Locks         lfs.LockStore
	Authorizer    lfs.LockAuthorizer
	Bounds        Bounds
	Clock         object.Clock
	OnMutation    LockMutationCallback
}

// DefaultLockServerOptions returns [LockServerOptions] initialized with
// [DefaultBounds].
func DefaultLockServerOptions() LockServerOptions {
	return LockServerOptions{
		Bounds: DefaultBounds(),
	}
}

// LockServer serves the Git LFS HTTP File Locking API (`POST.../locks`,
// `GET.../locks`, `POST.../locks/verify`, and `POST.../locks/<id>/unlock`) over
// [lfs.LockStore] and [lfs.LockAuthorizer] without requiring an assembled
// `repository.Repository`.
type LockServer struct {
	opts LockServerOptions
}

// NewLockServer validates opts and constructs a [*LockServer].
func NewLockServer(opts LockServerOptions) (*LockServer, error) {
	if opts.Locks == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-lock-server",
			Option: "Locks",
			Reason: "LockStore is required",
		}
	}
	if opts.Repo.IsZero() && opts.Authenticator == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-lock-server",
			Option: "Repo",
			Reason: "either static Repo or RequestAuthenticator is required",
		}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-lock-server",
			Option: "Clock",
			Reason: "nil object.ClockFunc",
		}
	}
	if err := ValidateBounds("lfs-lock-server", opts.Bounds); err != nil {
		return nil, err
	}
	return &LockServer{opts: opts}, nil
}

func (s *LockServer) now() time.Time {
	return clockNow(s.opts.Clock)
}

func (s *LockServer) resolveIdentity(w http.ResponseWriter, r *http.Request) (RequestIdentity, bool) {
	return resolveRequestIdentity(w, r, RequestIdentity{
		Repo:          s.opts.Repo,
		Principal:     s.opts.Principal,
		PrincipalName: s.opts.PrincipalName,
	}, s.opts.Authenticator)
}

// ServeHTTP dispatches `/locks`, `/locks/verify`, and `/locks/<id>/unlock`
// (preserving URL-escaped lock IDs via `r.URL.EscapedPath`).
func (s *LockServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if estimateHeaderBytes(r.Header) > s.opts.Bounds.MaxHeaderBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "Request headers exceed limit")
		return
	}
	id, ok := s.resolveIdentity(w, r)
	if !ok {
		return
	}

	escPath := strings.TrimRight(r.URL.EscapedPath(), "/")
	switch {
	case strings.HasSuffix(escPath, "/locks/verify"):
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for /locks/verify")
			return
		}
		s.serveVerify(w, r, id)
		return

	case strings.HasSuffix(escPath, "/locks"):
		switch r.Method {
		case http.MethodPost:
			s.serveCreate(w, r, id)
		case http.MethodGet:
			s.serveList(w, r, id)
		default:
			writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for /locks")
		}
		return

	case strings.HasSuffix(escPath, "/unlock"):
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusNotImplemented, "Unsupported HTTP method for /unlock")
			return
		}
		lockID, found := extractEscapedUnlockID(escPath)
		if !found {
			writeJSONError(w, http.StatusNotFound, "Lock not found")
			return
		}
		s.serveUnlock(w, r, id, lockID)
		return
	}

	writeJSONError(w, http.StatusNotFound, "Not found")
}

func extractEscapedUnlockID(escPath string) (lfs.LockID, bool) {
	withoutUnlock := strings.TrimSuffix(escPath, "/unlock")
	idx := strings.LastIndex(withoutUnlock, "/locks/")
	if idx < 0 {
		return "", false
	}
	rawEscapedID := withoutUnlock[idx+len("/locks/"):]
	if rawEscapedID == "" || strings.Contains(rawEscapedID, "/") {
		return "", false
	}
	unesc, err := url.PathUnescape(rawEscapedID)
	if err != nil || unesc == "" {
		return "", false
	}
	return lfs.NewLockID(unesc), true
}

func (s *LockServer) serveCreate(w http.ResponseWriter, r *http.Request, id RequestIdentity) {
	ctx := r.Context()
	raw, rErr := readServerJSONBody(ctx, w, r.Body, "serve-lock-create", s.opts.Bounds.MaxJSONBytes, s.opts.Bounds.PayloadBounds.IdleTimeout)
	if rErr != nil {
		if errors.Is(rErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Lock request exceeds MaxJSONBytes")
			return
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "Failed reading lock request")
		return
	}
	path, refName, dErr := DecodeCreateLockRequest(raw)
	if dErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Invalid lock request JSON or path")
		return
	}

	// Host lock authorization BEFORE existence-dependent lookup!
	if aErr := lfs.AuthorizeLockCall(ctx, s.opts.Authorizer, lfs.LockAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.LockOpCreate,
		Path:      path,
		RefName:   refName,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	lk, cErr := s.opts.Locks.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      id.Repo,
		Path:      path,
		RefName:   refName,
		OwnerID:   id.Principal,
		OwnerName: id.PrincipalName,
		LockedAt:  s.now(),
	})
	if cErr != nil {
		var heldErr *lfs.LockHeldError
		if errors.As(cErr, &heldErr) && heldErr.HasExisting {
			body := EncodeSingleLockResponse(heldErr.Existing, "Lock exists")
			w.Header().Set("Content-Type", MediaTypeLFSJSON)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write(body)
			return
		}
		if errors.Is(cErr, lfs.ErrLockHeld) {
			writeJSONError(w, http.StatusConflict, "Lock exists")
			return
		}
		if errors.Is(cErr, lfs.ErrOutsideRoot) || errors.Is(cErr, lfs.ErrInvalidOptions) {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid lock path")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if s.opts.OnMutation != nil {
		s.opts.OnMutation(lfs.LockOpCreate, id.Repo, id.Principal, lk)
	}

	body := EncodeSingleLockResponse(lk, "")
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(body)
}

func (s *LockServer) serveList(w http.ResponseWriter, r *http.Request, id RequestIdentity) {
	ctx := r.Context()
	q := r.URL.Query()
	pathFilter := q.Get("path")
	if pathFilter != "" {
		if err := lfs.ValidateLockPath(pathFilter); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid lock path filter")
			return
		}
	}
	lockID := lfs.NewLockID(q.Get("id"))
	cursor := q.Get("cursor")
	refSpec := q.Get("refspec")
	limit := 0
	if rawLim := q.Get("limit"); rawLim != "" {
		v, lErr := strconv.Atoi(rawLim)
		if lErr != nil || v < 0 {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid limit parameter")
			return
		}
		limit = v
	}

	if aErr := lfs.AuthorizeLockCall(ctx, s.opts.Authorizer, lfs.LockAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.LockOpList,
		Path:      pathFilter,
		LockID:    lockID,
		RefName:   refSpec,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	page, lErr := s.opts.Locks.ListLocks(ctx, lfs.LockListRequest{
		Repo:   id.Repo,
		Path:   pathFilter,
		LockID: lockID,
		Cursor: cursor,
		Limit:  limit,
	})
	if lErr != nil {
		if errors.Is(lErr, lfs.ErrInvalidOptions) {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid pagination cursor")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	body := EncodeListLocksResponse(page.Locks, page.NextCursor)
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *LockServer) serveVerify(w http.ResponseWriter, r *http.Request, id RequestIdentity) {
	ctx := r.Context()
	raw, rErr := readServerJSONBody(ctx, w, r.Body, "serve-lock-verify", s.opts.Bounds.MaxJSONBytes, s.opts.Bounds.PayloadBounds.IdleTimeout)
	if rErr != nil {
		if errors.Is(rErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Verify request exceeds MaxJSONBytes")
			return
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "Failed reading verify request")
		return
	}
	cursor, limit, refName, dErr := DecodeVerifyLocksRequest(raw)
	if dErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Malformed lock verify JSON")
		return
	}

	if aErr := lfs.AuthorizeLockCall(ctx, s.opts.Authorizer, lfs.LockAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lfs.LockOpVerify,
		RefName:   refName,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	page, vErr := s.opts.Locks.VerifyLocks(ctx, lfs.LockVerifyRequest{
		Repo:        id.Repo,
		PrincipalID: id.Principal,
		Cursor:      cursor,
		Limit:       limit,
	})
	if vErr != nil {
		if errors.Is(vErr, lfs.ErrInvalidOptions) {
			writeJSONError(w, http.StatusUnprocessableEntity, "Invalid pagination cursor")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	body := EncodeVerifyLocksResponse(page.Ours, page.Theirs, page.NextCursor)
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *LockServer) serveUnlock(w http.ResponseWriter, r *http.Request, id RequestIdentity, lockID lfs.LockID) {
	ctx := r.Context()
	raw, rErr := readServerJSONBody(ctx, w, r.Body, "serve-lock-unlock", s.opts.Bounds.MaxJSONBytes, s.opts.Bounds.PayloadBounds.IdleTimeout)
	if rErr != nil {
		if errors.Is(rErr, lfs.ErrLimitExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "Unlock request exceeds MaxJSONBytes")
			return
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "Failed reading unlock request")
		return
	}
	force, refName, dErr := DecodeUnlockRequest(raw)
	if dErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "Malformed unlock JSON")
		return
	}

	// `force` requires separate LockOpForceUnlock host permission and never
	// substitutes for host authorization!
	lockOp := lfs.LockOpUnlock
	if force {
		lockOp = lfs.LockOpForceUnlock
	}
	if aErr := lfs.AuthorizeLockCall(ctx, s.opts.Authorizer, lfs.LockAuthRequest{
		Repo:      id.Repo,
		Principal: id.Principal,
		Operation: lockOp,
		LockID:    lockID,
		RefName:   refName,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			writeJSONError(w, http.StatusForbidden, "Access denied")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	removed, uErr := s.opts.Locks.Unlock(ctx, lfs.LockUnlockRequest{
		Repo:        id.Repo,
		LockID:      lockID,
		RefName:     refName,
		PrincipalID: id.Principal,
		Force:       force,
	})
	if uErr != nil {
		if errors.Is(uErr, lfs.ErrLockNotFound) {
			writeJSONError(w, http.StatusNotFound, "Lock not found")
			return
		}
		if errors.Is(uErr, lfs.ErrLockHeld) {
			writeJSONError(w, http.StatusForbidden, "Lock is held by another user")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if s.opts.OnMutation != nil {
		s.opts.OnMutation(lockOp, id.Repo, id.Principal, removed)
	}

	body := EncodeSingleLockResponse(removed, "")
	w.Header().Set("Content-Type", MediaTypeLFSJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
