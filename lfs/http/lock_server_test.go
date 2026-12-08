package http_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

type failingLockResponseWriter struct {
	hdr    http.Header
	status int
}

func (w *failingLockResponseWriter) Header() http.Header {
	if w.hdr == nil {
		w.hdr = make(http.Header)
	}
	return w.hdr
}

func (w *failingLockResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *failingLockResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken response stream")
}

func TestLockServerAuthorizationPrincipalIdentityAndResponseLossRetention(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-lock-identity",
		"REQ-lfs-lock-policy",
		"REQ-lfs-transfer-server-inputs",
		"REQ-lfs-transfer-server-no-git-write",
		"REQ-lfs-transfer-server-response-loss",
		"REQ-lfs-transfer-lock-wire-server",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 4, 17, 0, 0, 0, time.UTC)

	// 1. Validation of ServerOptions.
	if _, err := lfshttp.NewLockServer(lfshttp.DefaultLockServerOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewServer(missing Locks) = %v, want ErrInvalidOptions", err)
	}
	badRepoOpts := lfshttp.DefaultLockServerOptions()
	badRepoOpts.Locks = newMemLockStore()
	if _, err := lfshttp.NewLockServer(badRepoOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewServer(missing Repo and Authenticator) = %v, want ErrInvalidOptions", err)
	}

	// 2. Principal identity vs display name (`REQ-lfs-lock-identity`), force-unlock separate permission (`REQ-lfs-transfer-lock-wire-server`),
	// and committed mutation retention on response write loss (`REQ-lfs-transfer-server-response-loss`).
	store := newMemLockStore()
	var mutations []lfs.LockOperation

	opts := lfshttp.DefaultLockServerOptions()
	opts.Locks = store
	opts.Clock = object.FixedClock(now)
	badClockLockOpts := opts
	badClockLockOpts.Repo = lfs.NewRepositoryID("org/repo")
	badClockLockOpts.Clock = object.ClockFunc(nil)
	if _, err := lfshttp.NewLockServer(badClockLockOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewLockServer(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	opts.OnMutation = func(op lfs.LockOperation, _ lfs.RepositoryID, _ lfs.PrincipalID, _ lfs.Lock) {
		mutations = append(mutations, op)
	}
	opts.Authenticator = lfshttp.RequestAuthenticatorFunc(func(r *http.Request) (lfshttp.AuthOutcome, error) {
		user := r.Header.Get("X-Principal")
		if user == "" {
			return lfshttp.AuthOutcome{
				StatusCode: http.StatusUnauthorized,
				Message:    "Authentication required",
				ChallengeHeaders: map[string][]string{
					"LFS-Authenticate": {`Basic realm="lfs"`},
				},
			}, nil
		}
		// Notice BOTH principals share the SAME human display name "Same Display Name"!
		return lfshttp.AuthOutcome{
			Identity: lfshttp.RequestIdentity{
				Repo:          lfs.NewRepositoryID("org/repo"),
				Principal:     lfs.NewPrincipalID(user),
				PrincipalName: "Same Display Name",
			},
			Allowed: true,
		}, nil
	})
	opts.Authorizer = lfs.LockAuthorizerFunc(func(_ context.Context, req lfs.LockAuthRequest) (bool, error) {
		// Allow regular operations for p-1 and p-2, but allow ForceUnlock ONLY for p-admin!
		if req.Operation == lfs.LockOpForceUnlock {
			return req.Principal == lfs.NewPrincipalID("p-admin"), nil
		}
		return req.Principal == lfs.NewPrincipalID("p-1") || req.Principal == lfs.NewPrincipalID("p-2") || req.Principal == lfs.NewPrincipalID("p-admin"), nil
	})

	srv, err := lfshttp.NewLockServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Unauthenticated request gets 401 + challenge header.
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequest(http.MethodGet, "/locks", nil)
	srv.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized || recUnauth.Header().Get("LFS-Authenticate") == "" {
		t.Fatalf("unauthenticated GET /locks = %d, headers=%v", recUnauth.Code, recUnauth.Header())
	}

	// Unauthorized principal gets 403 BEFORE store lookup (`REQ-lfs-lock-policy`).
	recDenied := httptest.NewRecorder()
	reqDenied := httptest.NewRequest(http.MethodPost, "/locks/nonexistent/unlock", bytes.NewReader([]byte(`{"force":false}`)))
	reqDenied.Header.Set("X-Principal", "p-outsider")
	srv.ServeHTTP(recDenied, reqDenied)
	if recDenied.Code != http.StatusForbidden {
		t.Fatalf("outsider unlock = %d, want 403 (not 404 existence leak)", recDenied.Code)
	}

	// Create lock as `p-1` through a failing ResponseWriter: committed mutation MUST still be recorded in store AND OnMutation (`REQ-lfs-transfer-server-response-loss`)!
	createBody, _ := lfshttp.EncodeCreateLockRequest("src/engine.go", "refs/heads/main")
	failW := &failingLockResponseWriter{}
	reqCreate := httptest.NewRequest(http.MethodPost, "/locks", bytes.NewReader(createBody))
	reqCreate.Header.Set("X-Principal", "p-1")
	srv.ServeHTTP(failW, reqCreate)
	if failW.status != http.StatusCreated || len(mutations) != 1 || mutations[0] != lfs.LockOpCreate {
		t.Fatalf("create with broken response writer: status=%d mutations=%v", failW.status, mutations)
	}
	page, err := store.ListLocks(ctx, lfs.LockListRequest{Repo: lfs.NewRepositoryID("org/repo")})
	if err != nil || len(page.Locks) != 1 || page.Locks[0].OwnerName != "Same Display Name" {
		t.Fatalf("store locks after broken response = (%+v, %v), want 1 lock with OwnerName %q", page, err, "Same Display Name")
	}
	lockID := page.Locks[0].ID

	// Verify as `p-2` (who has the IDENTICAL `PrincipalName: "Same Display Name"`!):
	// `p-1`'s lock MUST be classified in `theirs`, NOT `ours` (`REQ-lfs-lock-identity`)!
	recVerify := httptest.NewRecorder()
	reqVerify := httptest.NewRequest(http.MethodPost, "/locks/verify", bytes.NewReader([]byte(`{}`)))
	reqVerify.Header.Set("X-Principal", "p-2")
	srv.ServeHTTP(recVerify, reqVerify)
	if recVerify.Code != http.StatusOK {
		t.Fatalf("verify status = %d, body=%s", recVerify.Code, recVerify.Body.String())
	}
	ours, theirs, _, err := lfshttp.DecodeVerifyLocksResponse(recVerify.Body.Bytes(), "https://example.com")
	if err != nil || len(ours) != 0 || len(theirs) != 1 || theirs[0].ID != lockID || theirs[0].OwnerName != "Same Display Name" {
		t.Fatalf("p-2 verify = (ours=%v, theirs=%v, err=%v), want 0 ours and 1 theirs with OwnerName %q", ours, theirs, err, "Same Display Name")
	}

	// Non-force unlock by `p-2` is rejected with 403 (`ErrLockHeld`).
	recNonOwner := httptest.NewRecorder()
	reqNonOwner := httptest.NewRequest(http.MethodPost, "/locks/"+string(lockID)+"/unlock", bytes.NewReader([]byte(`{"force":false}`)))
	reqNonOwner.Header.Set("X-Principal", "p-2")
	srv.ServeHTTP(recNonOwner, reqNonOwner)
	if recNonOwner.Code != http.StatusForbidden {
		t.Fatalf("non-owner unlock = %d, want 403", recNonOwner.Code)
	}

	// Force unlock by `p-2` (lacking `LockOpForceUnlock`) is rejected with 403 (`REQ-lfs-transfer-lock-wire-server`).
	recForceDenied := httptest.NewRecorder()
	reqForceDenied := httptest.NewRequest(http.MethodPost, "/locks/"+string(lockID)+"/unlock", bytes.NewReader([]byte(`{"force":true}`)))
	reqForceDenied.Header.Set("X-Principal", "p-2")
	srv.ServeHTTP(recForceDenied, reqForceDenied)
	if recForceDenied.Code != http.StatusForbidden {
		t.Fatalf("unauthorized force unlock = %d, want 403", recForceDenied.Code)
	}

	// Force unlock by `p-admin` succeeds with 200 and records `LockOpForceUnlock`.
	recForceOK := httptest.NewRecorder()
	reqForceOK := httptest.NewRequest(http.MethodPost, "/locks/"+string(lockID)+"/unlock", bytes.NewReader([]byte(`{"force":true}`)))
	reqForceOK.Header.Set("X-Principal", "p-admin")
	srv.ServeHTTP(recForceOK, reqForceOK)
	if recForceOK.Code != http.StatusOK || len(mutations) != 2 || mutations[1] != lfs.LockOpForceUnlock {
		t.Fatalf("admin force unlock = %d, mutations=%v, body=%s", recForceOK.Code, mutations, recForceOK.Body.String())
	}

	// 3. Oversized body -> 413, unsupported method -> 501, invalid path -> 422.
	smallOpts := opts
	smallOpts.Bounds = lfshttp.DefaultBounds()
	smallOpts.Bounds.MaxJSONBytes = 8
	smallSrv, err := lfshttp.NewLockServer(smallOpts)
	if err != nil {
		t.Fatalf("NewServer(small): %v", err)
	}
	recTooLarge := httptest.NewRecorder()
	reqTooLarge := httptest.NewRequest(http.MethodPost, "/locks", strings.NewReader(`{"path":"too-long-json-body"}`))
	reqTooLarge.Header.Set("X-Principal", "p-1")
	smallSrv.ServeHTTP(recTooLarge, reqTooLarge)
	if recTooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized create = %d, want 413", recTooLarge.Code)
	}

	// Oversized request headers -> 413!
	hdrOpts := opts
	hdrOpts.Bounds = lfshttp.DefaultBounds()
	hdrOpts.Bounds.MaxHeaderBytes = 32
	hdrSrv, err := lfshttp.NewLockServer(hdrOpts)
	if err != nil {
		t.Fatal(err)
	}
	recHdrTooLarge := httptest.NewRecorder()
	reqHdrTooLarge := httptest.NewRequest(http.MethodGet, "/locks", nil)
	reqHdrTooLarge.Header.Set("X-Oversized", strings.Repeat("h", 64))
	hdrSrv.ServeHTTP(recHdrTooLarge, reqHdrTooLarge)
	if recHdrTooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized headers = %d, want 413", recHdrTooLarge.Code)
	}

	recMethod := httptest.NewRecorder()
	reqMethod := httptest.NewRequest(http.MethodDelete, "/locks", nil)
	reqMethod.Header.Set("X-Principal", "p-1")
	srv.ServeHTTP(recMethod, reqMethod)
	if recMethod.Code != http.StatusNotImplemented {
		t.Fatalf("DELETE /locks = %d, want 501", recMethod.Code)
	}

	// LockAuthorizer returning transport.ErrRequestDenied (even joined after a non-denial transport.ErrorKind)
	// maps to 403 Forbidden rather than 500 Internal Server Error.
	tDenyOpts := opts
	tDenyOpts.Authorizer = lfs.LockAuthorizerFunc(func(context.Context, lfs.LockAuthRequest) (bool, error) {
		return false, errors.Join(transport.ErrProtocol, transport.ErrRequestDenied)
	})
	tDenySrv, err := lfshttp.NewLockServer(tDenyOpts)
	if err != nil {
		t.Fatalf("NewLockServer(transport denial): %v", err)
	}
	recTDeny := httptest.NewRecorder()
	reqTDeny := httptest.NewRequest(http.MethodGet, "/locks", nil)
	reqTDeny.Header.Set("X-Principal", "p-1")
	tDenySrv.ServeHTTP(recTDeny, reqTDeny)
	if recTDeny.Code != http.StatusForbidden {
		t.Fatalf("GET /locks with joined transport.ErrRequestDenied = %d, want 403", recTDeny.Code)
	}
}
