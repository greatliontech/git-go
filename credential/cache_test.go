package credential_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTimedMemoryCache(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-cache-source",
		"REQ-credential-cache-store",
		"REQ-credential-cache-erase",
		"REQ-credential-cache-forget",
		"REQ-credential-precedence",
		"REQ-credential-redact",
		"REQ-credential-redirect-path",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := credential.NewCache(credential.CacheOptions{TTL: -time.Second}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected negative TTL to fail with ErrInvalidCredential, got %v", err)
	}

	t0 := time.Unix(1_700_000_000, 0).UTC()
	dest, _ := credential.NewDestination("https", "git.example.com:8443", "org/repo.git")
	redirectDest, _ := credential.NewDestination("https", "git.example.com:8443", "other/repo.git")

	var cache *credential.Cache
	var notices []credential.Notice
	opts := credential.DefaultCacheOptions()
	opts.Notices = credential.NoticeSinkFunc(func(n credential.Notice) {
		// Re-entrantly inspect cache inside NoticeSink to verify lock is NOT held!
		_ = cache.Len(t0)
		notices = append(notices, n)
	})
	var err error
	cache, err = credential.NewCache(opts)
	if err != nil {
		t.Fatal(err)
	}

	// Validation & explicit Now precede context cancellation (`REQ-credential-precedence`, `REQ-host-nothing-ambient`).
	if _, _, err := cache.Get(canceledCtx, credential.Request{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("Cache.Get zero destination = %v, want ErrInvalidCredential", err)
	}
	if _, _, err := cache.Get(canceledCtx, credential.Request{Destination: dest}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("Cache.Get zero Now = %v, want ErrInvalidCredential", err)
	}
	if err := cache.ReportOutcome(canceledCtx, credential.Outcome{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("Cache.ReportOutcome zero Kind = %v, want ErrInvalidCredential", err)
	}
	if err := cache.ReportOutcome(canceledCtx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("Cache.ReportOutcome Approved zero Now = %v, want ErrInvalidCredential", err)
	}

	// Store two entries for different users; second precedes first (`REQ-credential-cache-store`).
	c1, _ := credential.NewBasic(dest, "alice", "pw1-secret", credential.BasicOptions{OAuthRefreshToken: "ref1"})
	c2, _ := credential.NewBasic(dest, "bob", "pw2-secret", credential.BasicOptions{})
	_ = cache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest, Credential: c1, Now: t0})
	_ = cache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest, Credential: c2, Now: t0.Add(10 * time.Second)})

	// Formatting `*Cache` must never reflect into cached secrets (`REQ-credential-redact`).
	if strings.Contains(fmt.Sprintf("%s | %v | %+v | %#v", cache, cache, cache, cache), "pw1-secret") {
		t.Fatalf("Cache formatting leaked secret")
	}

	// Ephemeral or incomplete userless approval must NOT evict existing users' cached entries (`REQ-credential-cache-store`)!
	ephCred, _ := credential.NewAuthorization(dest, "Bearer", "ephemeral-tok", credential.AuthOptions{Ephemeral: true})
	if err := cache.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  ephCred,
		Now:         t0.Add(15 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	incompCred, _ := credential.NewBasic(dest, "", "pw-no-user", credential.BasicOptions{})
	if err := cache.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  incompCred,
		Now:         t0.Add(15 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if cache.Len(t0.Add(15*time.Second)) != 2 || len(notices) != 2 || notices[0].Kind != credential.NoticeCacheSkippedEphemeral || notices[1].Kind != credential.NoticeCacheSkippedIncomplete {
		t.Fatalf("unexpected cache len=%d or notices=%+v after skipped approvals", cache.Len(t0.Add(15*time.Second)), notices)
	}

	// Host-wide cache entry (`UseHTTPPath: false`) returns credential with `Path() == ""` so same-origin path redirects remain covered!
	got, found, err := cache.Get(ctx, credential.Request{Destination: dest, Now: t0.Add(20 * time.Second)})
	if err != nil || !found || got.Username() != "bob" || got.Password() != "pw2-secret" || got.Destination().Path() != "" {
		t.Fatalf("Get without username = (%v, %v, %v), want bob/pw2-secret with empty path", got, found, err)
	}
	if err := got.CheckSendScope(redirectDest, false); err != nil {
		t.Fatalf("host-wide cached credential rejected on same-origin path redirect: %v", err)
	}
	gotAlice, found, err := cache.Get(ctx, credential.Request{Destination: dest, Username: "alice", Now: t0.Add(20 * time.Second)})
	if err != nil || !found || gotAlice.Password() != "pw1-secret" || gotAlice.OAuthRefreshToken() != "ref1" {
		t.Fatalf("Get alice = (%v, %v, %v)", gotAlice, found, err)
	}

	// When an entry was cached with UseHTTPPath=true (`other/repo.git`) and later queried with
	// UseHTTPPath=false (`org/repo.git`), `Select` and `AuthorizationHeader` succeed (`REQ-credential-helper-path`)!
	pathCache, err := credential.NewCache(credential.DefaultCacheOptions())
	if err != nil {
		t.Fatal(err)
	}
	cRedir, _ := credential.NewBasic(redirectDest, "carol", "pw-path", credential.BasicOptions{})
	if err := pathCache.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: redirectDest,
		Credential:  cRedir,
		UseHTTPPath: true,
		Now:         t0,
	}); err != nil {
		t.Fatal(err)
	}
	selAns, selOK, selErr := credential.Select(ctx, credential.Request{
		Destination: dest,
		UseHTTPPath: false,
		Now:         t0,
	}, true, pathCache)
	if selErr != nil || !selOK {
		t.Fatalf("Select(UseHTTPPath=false) against path-cached entry = (%v, %v, %v)", selAns, selOK, selErr)
	}
	if _, hErr := selAns.Credential().AuthorizationHeader(dest, false); hErr != nil {
		t.Fatalf("AuthorizationHeader after UseHTTPPath=false cache match failed: %v", hErr)
	}

	// Zero-TTL cache (`TTL: 0`) does not retain entries at `now == approvalTime`!
	zeroCache, err := credential.NewCache(credential.CacheOptions{TTL: 0})
	if err != nil {
		t.Fatal(err)
	}
	_ = zeroCache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest, Credential: c1, Now: t0})
	if _, zFound, zErr := zeroCache.Get(ctx, credential.Request{Destination: dest, Now: t0}); zErr != nil || zFound {
		t.Fatalf("TTL=0 cache retained entry at approval timestamp: (%v, %v)", zFound, zErr)
	}

	// Rejection with non-matching password leaves entry intact; matching password erases it (`REQ-credential-cache-erase`).
	wrongPw, _ := credential.NewBasic(dest, "bob", "wrong", credential.BasicOptions{})
	_ = cache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeRejected, Destination: dest, Credential: wrongPw, Now: t0.Add(30 * time.Second)})
	if _, found, _ := cache.Get(ctx, credential.Request{Destination: dest, Username: "bob", Now: t0.Add(30 * time.Second)}); !found {
		t.Fatalf("bob entry was erased despite wrong password in rejection")
	}
	_ = cache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeRejected, Destination: dest, Credential: c2, Now: t0.Add(30 * time.Second)})
	if _, found, _ := cache.Get(ctx, credential.Request{Destination: dest, Username: "bob", Now: t0.Add(30 * time.Second)}); found {
		t.Fatalf("bob entry survived matching rejection")
	}

	// TTL expiration (`t0 + 900s`): alice was approved at t0, so at `t0 + 900s` it expires!
	if _, found, _ := cache.Get(ctx, credential.Request{Destination: dest, Username: "alice", Now: t0.Add(credential.DefaultCacheTTL)}); found {
		t.Fatalf("expected alice entry to expire at t0 + 900s")
	}

	// Concurrent goroutine access under -race (`Get`, `ReportOutcome`, `Len`, `Forget`).
	raceCache, err := credential.NewCache(credential.DefaultCacheOptions())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		workerID := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := fmt.Sprintf("user-%d", workerID)
			c, _ := credential.NewBasic(dest, u, "pw", credential.BasicOptions{})
			for step := range 25 {
				ts := t0.Add(time.Duration(step) * time.Second)
				_ = raceCache.ReportOutcome(ctx, credential.Outcome{
					Kind:        credential.OutcomeApproved,
					Destination: dest,
					Credential:  c,
					Now:         ts,
				})
				_, _, _ = raceCache.Get(ctx, credential.Request{
					Destination: dest,
					Username:    u,
					Now:         ts,
				})
				_ = raceCache.Len(ts)
				if step == 20 && workerID == 0 {
					raceCache.Forget()
				}
			}
		}()
	}
	wg.Wait()

	// Hostless `cert://` client-key passphrases (`username == ""`, `password != ""`) cache and look up cleanly (`REQ-credential-tls-passphrase`),
	// while cross-origin Outcome rebinding is rejected (`REQ-credential-origin`)!
	certDest, _ := credential.NewDestination("cert", "", "/etc/ssl/client.pem")
	certCred, _ := credential.NewBasic(certDest, "", "cert-passphrase-secret", credential.BasicOptions{})
	if err := cache.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: certDest,
		Credential:  certCred,
		Now:         t0,
	}); err != nil {
		t.Fatalf("Cache.ReportOutcome(cert): %v", err)
	}
	gotCert, foundCert, err := cache.Get(ctx, credential.Request{Destination: certDest, Now: t0})
	if err != nil || !foundCert || gotCert.Password() != "cert-passphrase-secret" || gotCert.Username() != "" {
		t.Fatalf("Cache.Get(cert) = (%v, %v, %v)", gotCert, foundCert, err)
	}
	otherOrigin, _ := credential.NewDestination("https", "evil.example.com", "org/repo.git")
	if err := cache.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: otherOrigin,
		Credential:  c1,
		Now:         t0,
	}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on cross-origin Cache.ReportOutcome, got %v", err)
	}

	// Forget discards everything regardless of remaining TTL (`REQ-credential-cache-forget`).
	_ = cache.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: dest, Credential: c1, Now: t0})
	cache.Forget()
	if cache.Len(t0) != 0 {
		t.Fatalf("expected empty cache after Forget, got %d", cache.Len(t0))
	}
}
