package http_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func newPermissiveLockClient(t *testing.T, endpoint string, configure func(*lfshttp.ExchangeOptions)) *lfshttp.LockClient {
	t.Helper()
	opts := lfshttp.DefaultLockClientOptions()
	opts.Exchange.Endpoint = endpoint
	opts.Exchange.URLPolicy = urlpolicy.AllowAll()
	opts.Exchange.AllowCleartext = true
	opts.Exchange.Bounds.MaxRetryDelay = time.Millisecond
	if configure != nil {
		configure(&opts.Exchange)
	}
	cli, err := lfshttp.NewLockClient(opts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return cli
}

func TestLockClientCreateConflictUnlockEscapingPaginationAndOutcomeUnknown(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-lock-create",
		"REQ-lfs-transfer-lock-list",
		"REQ-lfs-transfer-lock-verify",
		"REQ-lfs-transfer-lock-unlock",
		"REQ-lfs-transfer-lock-pagination",
		"REQ-lfs-transfer-retry-safety",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 4, 16, 0, 0, 0, time.UTC)

	// 1. Constructor & engine validation.
	if _, err := lfshttp.NewLockClient(lfshttp.DefaultLockClientOptions()); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewClient(empty endpoint) = %v, want ErrInvalidOptions", err)
	}
	if _, err := lfshttp.NewLockClientWithEngine(nil); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewLockClientWithEngine(nil) = %v, want ErrInvalidOptions", err)
	}

	// 2. End-to-end against Server: Create (201), duplicate Create (409 retaining existing lock),
	// List/ListAll pagination, Verify/VerifyAll pagination, Unlock with slash/space-containing LockID, and 404 LockNotFound.
	store := newMemLockStore()
	store.customID = func(seq int, _ lfs.LockCreateRequest) lfs.LockID {
		if seq == 1 {
			return lfs.NewLockID("dir/id with spaces%25")
		}
		return lfs.NewLockID("lk-other")
	}

	srvOpts := lfshttp.DefaultLockServerOptions()
	srvOpts.Repo = lfs.NewRepositoryID("org/repo")
	srvOpts.Principal = lfs.NewPrincipalID("user-alice")
	srvOpts.PrincipalName = "Alice"
	srvOpts.Locks = store
	srvOpts.Authorizer = lfs.LockAuthorizerFunc(func(context.Context, lfs.LockAuthRequest) (bool, error) {
		return true, nil
	})
	srvOpts.Clock = object.FixedClock(now)
	lockSrv, err := lfshttp.NewLockServer(srvOpts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	httpSrv := httptest.NewServer(lockSrv)
	defer httpSrv.Close()

	cli := newPermissiveLockClient(t, httpSrv.URL+"/org/repo.git/info/lfs", nil)
	sharedCli, err := lfshttp.NewLockClientWithEngine(cli.Engine())
	if err != nil {
		t.Fatalf("NewLockClientWithEngine: %v", err)
	}

	created, err := sharedCli.Create(ctx, "assets/model.bin", "refs/heads/main")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID != lfs.NewLockID("dir/id with spaces%25") || created.Path != "assets/model.bin" {
		t.Fatalf("created lock = %+v", created)
	}

	// Duplicate Create returns *lfs.LockHeldError retaining conflicting lock (`REQ-lfs-transfer-lock-create`).
	_, dupErr := cli.Create(ctx, "assets/model.bin", "refs/heads/main")
	var heldErr *lfs.LockHeldError
	if !errors.As(dupErr, &heldErr) || !heldErr.HasExisting || heldErr.Existing.ID != created.ID {
		t.Fatalf("duplicate Create = %v (%+v), want LockHeldError with Existing=%+v", dupErr, heldErr, created)
	}

	// Seed a lock owned by Bob directly in store to verify multi-page ListAll & VerifyAll.
	_, err = store.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      srvOpts.Repo,
		Path:      "assets/other.bin",
		OwnerID:   lfs.NewPrincipalID("user-bob"),
		OwnerName: "Bob",
		LockedAt:  now,
	})
	if err != nil {
		t.Fatalf("seed Bob lock: %v", err)
	}
	_, err = store.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      srvOpts.Repo,
		Path:      "assets/third.bin",
		OwnerID:   srvOpts.Principal,
		OwnerName: "Alice",
		LockedAt:  now,
	})
	if err != nil {
		t.Fatalf("seed third lock: %v", err)
	}

	allListed, err := cli.ListAll(ctx, lfshttp.LockListFilter{Limit: 1, RefSpec: "refs/heads/main"})
	if err != nil || len(allListed) != 3 {
		t.Fatalf("ListAll(Limit=1) = (%d, %v), want 3 locks", len(allListed), err)
	}

	ours, theirs, err := cli.VerifyAll(ctx, lfshttp.LockVerifyOptions{Limit: 1, RefName: "refs/heads/main"})
	if err != nil || len(ours) != 2 || len(theirs) != 1 {
		t.Fatalf("VerifyAll(Limit=1) = (ours=%d, theirs=%d, err=%v), want (2, 1, nil)", len(ours), len(theirs), err)
	}

	// Unlock with special LockID (`dir/id with spaces%25`) escapes path segment and succeeds (`REQ-lfs-transfer-lock-unlock`).
	removed, err := cli.Unlock(ctx, created.ID, false, "refs/heads/main")
	if err != nil || removed.ID != created.ID {
		t.Fatalf("Unlock(escaped ID) = (%+v, %v)", removed, err)
	}
	// Second Unlock on now-missing lock returns *lfs.LockNotFoundError (404).
	if _, err := cli.Unlock(ctx, created.ID, false, ""); !errors.Is(err, lfs.ErrLockNotFound) {
		t.Fatalf("Unlock(missing) = %v, want ErrLockNotFound", err)
	}

	// 3. Repeated `next_cursor` and `MaxPages` exhaustion (`REQ-lfs-transfer-lock-pagination`).
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", lfshttp.MediaTypeLFSJSON)
		if r.URL.Path == "/locks/verify" {
			_, _ = w.Write(lfshttp.EncodeVerifyLocksResponse([]lfs.Lock{created}, nil, "same-cursor"))
			return
		}
		_, _ = w.Write(lfshttp.EncodeListLocksResponse([]lfs.Lock{created}, "same-cursor"))
	}))
	defer loopSrv.Close()

	loopCli := newPermissiveLockClient(t, loopSrv.URL, nil)
	if _, err := loopCli.ListAll(ctx, lfshttp.DefaultLockListFilter()); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("ListAll(repeated cursor) = %v, want ErrEndpointUnavailable", err)
	}
	gotOurs, gotTheirs, vLoopErr := loopCli.VerifyAll(ctx, lfshttp.DefaultLockVerifyOptions())
	if !errors.Is(vLoopErr, lfs.ErrEndpointUnavailable) || gotOurs != nil || gotTheirs != nil {
		t.Fatalf("VerifyAll(repeated cursor) = (%v, %v, %v), want nil slices + ErrEndpointUnavailable", gotOurs, gotTheirs, vLoopErr)
	}

	boundedCli := newPermissiveLockClient(t, httpSrv.URL+"/org/repo.git/info/lfs", func(eo *lfshttp.ExchangeOptions) {
		eo.Bounds.MaxPages = 1
	})
	if _, err := boundedCli.ListAll(ctx, lfshttp.LockListFilter{Limit: 1}); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("ListAll(MaxPages=1) = %v, want ErrLimitExceeded", err)
	}
	if _, _, err := boundedCli.VerifyAll(ctx, lfshttp.LockVerifyOptions{Limit: 1}); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("VerifyAll(MaxPages=1) = %v, want ErrLimitExceeded", err)
	}

	// 4. Mutation requests (`Create` and `Unlock`) NEVER blindly replay on dropped response and surface `*lfs.OutcomeUnknownError` (`REQ-lfs-transfer-retry-safety`)!
	var createHits, unlockHits atomic.Int32
	dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/locks" {
			createHits.Add(1)
		} else {
			unlockHits.Add(1)
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("ResponseWriter does not support Hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer dropSrv.Close()

	dropCli := newPermissiveLockClient(t, dropSrv.URL, func(eo *lfshttp.ExchangeOptions) {
		eo.Bounds.MaxRetries = 4
	})
	if _, err := dropCli.Create(ctx, "a/b.bin", ""); !errors.Is(err, lfs.ErrOutcomeUnknown) {
		t.Fatalf("Create(dropped conn) = %v, want ErrOutcomeUnknown", err)
	}
	if got := createHits.Load(); got != 1 {
		t.Fatalf("Create replayed non-idempotent mutation %d times, want 1", got)
	}
	if _, err := dropCli.Unlock(ctx, lfs.NewLockID("id-1"), false, ""); !errors.Is(err, lfs.ErrOutcomeUnknown) {
		t.Fatalf("Unlock(dropped conn) = %v, want ErrOutcomeUnknown", err)
	}
	if got := unlockHits.Load(); got != 1 {
		t.Fatalf("Unlock replayed non-idempotent mutation %d times, want 1", got)
	}

	// 5. Context cancellation/timeout AFTER transmitting mutation POST body surfaces OutcomeUnknownError without data races!
	bodyReceived := make(chan struct{})
	releaseHang := make(chan struct{})
	var closeReleaseOnce sync.Once
	closeRelease := func() { closeReleaseOnce.Do(func() { close(releaseHang) }) }
	hangSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var one [1]byte
		_, _ = r.Body.Read(one[:])
		select {
		case <-bodyReceived:
		default:
			close(bodyReceived)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-releaseHang
	}))
	defer hangSrv.Close()
	defer closeRelease()

	hangCli := newPermissiveLockClient(t, hangSrv.URL, nil)
	mutCtx, cancelMut := context.WithCancel(ctx)
	var cancelWG sync.WaitGroup
	cancelWG.Add(1)
	go func() {
		defer cancelWG.Done()
		<-bodyReceived
		cancelMut()
	}()
	_, cancelCreateErr := hangCli.Create(mutCtx, strings.Repeat("a/", 512)+"hang.bin", "")
	cancelWG.Wait()
	closeRelease()
	if !errors.Is(cancelCreateErr, lfs.ErrOutcomeUnknown) {
		t.Fatalf("Create(post-send cancel) = %v, want ErrOutcomeUnknown", cancelCreateErr)
	}
}
