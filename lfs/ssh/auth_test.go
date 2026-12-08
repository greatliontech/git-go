package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func newPipeConversation(r io.Reader, w io.Writer, closer io.Closer) transport.Conversation {
	return &pipeConv{r: r, w: w, closer: closer}
}

type pipeConv struct {
	r      io.Reader
	w      io.Writer
	closer io.Closer
}

func (c *pipeConv) Kind() transport.ConversationKind { return transport.ConversationStream }
func (c *pipeConv) Metadata() transport.CarrierMetadata {
	return transport.CarrierMetadata{Carrier: "ssh", Kind: transport.ConversationStream}
}
func (c *pipeConv) Advertisement() io.Reader { return c.r }
func (c *pipeConv) Reader() io.Reader        { return c.r }
func (c *pipeConv) Writer() io.Writer        { return c.w }
func (c *pipeConv) Round(context.Context, transport.RoundRequest) (io.ReadCloser, error) {
	return nil, errors.New("unsupported")
}
func (c *pipeConv) Close() error {
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}

func TestAuthenticateServerClientRoundTripPolicyExpiryCoalesceAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-ssh-auth",
		"REQ-lfs-transfer-ssh-auth-endpoint",
		"REQ-lfs-transfer-ssh-forms",
		"REQ-lfs-transfer-ssh-auth-expiry",
		"REQ-lfs-transfer-ssh-auth-coalesce",
		"REQ-lfs-transfer-ssh-auth-server",
		"REQ-lfs-transfer-indirect-url",
		"REQ-lfs-transfer-headers",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-gitprotocol-ssh",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. ParseAuthenticateCommand + ServeAuthenticate -> Authenticate round-trip without href uses HTTPS fallback.
	cmdLine, err := transport.FormatSSHCustomCommand("git-lfs-authenticate", "org/my'repo!1", "download")
	if err != nil {
		t.Fatalf("FormatSSHCustomCommand: %v", err)
	}
	repoPath, dir, err := lfsssh.ParseAuthenticateCommand(cmdLine)
	if err != nil || repoPath != "org/my'repo!1" || dir != lfs.TransferDownload {
		t.Fatalf("ParseAuthenticateCommand = (%q, %q, %v)", repoPath, dir, err)
	}

	var serverOut bytes.Buffer
	sOpts := lfsssh.DefaultAuthenticateServerOptions()
	sOpts.Repo = lfs.NewRepositoryID("repo-1")
	sOpts.Principal = lfs.NewPrincipalID("user-1")
	sOpts.Operation = lfs.TransferDownload
	sOpts.Clock = object.FixedClock(now)
	badAuthSrv := sOpts
	badAuthSrv.Clock = object.ClockFunc(nil)
	if err := lfsssh.ServeAuthenticate(ctx, &serverOut, badAuthSrv); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("ServeAuthenticate(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	sOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, req lfs.ServerAuthRequest) (bool, error) {
		return req.Repo == "repo-1" && req.Principal == "user-1" && req.Operation == lfs.TransferDownload, nil
	})
	sOpts.Minter = lfsssh.AuthenticateMinterFunc(func(_ context.Context, _ lfsssh.AuthenticateMintRequest) (lfsssh.AuthenticateReply, error) {
		return lfsssh.AuthenticateReply{
			Header:    map[string]string{"Authorization": "Bearer super-secret-ssh-token"},
			ExpiresIn: opt.Of(int64(60)),
		}, nil
	})
	if err := lfsssh.ServeAuthenticate(ctx, &serverOut, sOpts); err != nil {
		t.Fatalf("ServeAuthenticate: %v", err)
	}

	aOpts := lfsssh.DefaultAuthenticateOptions()
	aOpts.Address = transport.MustParseAddress("ssh://git@git.example.com:2222/org/repo")
	aOpts.Operation = lfs.TransferDownload
	aOpts.SafetyMargin = 10 * time.Second
	aOpts.Now = now
	aOpts.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		return newPipeConversation(bytes.NewReader(serverOut.Bytes()), io.Discard, nil), nil
	})
	tok, err := lfsssh.Authenticate(ctx, aOpts)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if tok.Endpoint() != "https://git.example.com/org/repo.git/info/lfs" {
		t.Fatalf("Endpoint = %q, want https://git.example.com/org/repo.git/info/lfs", tok.Endpoint())
	}
	if !tok.EffectiveExpiresAt().Equal(now.Add(50 * time.Second)) {
		t.Fatalf("EffectiveExpiresAt = %v, want %v", tok.EffectiveExpiresAt(), now.Add(50*time.Second))
	}
	if tok.ExpiredAt(now.Add(49*time.Second)) || !tok.ExpiredAt(now.Add(50*time.Second)) {
		t.Fatalf("expected SafetyMargin-clamped expiry at +50s")
	}

	// Redaction check across %s, %v, %+v, %#v.
	for _, formatted := range []string{
		tok.String(),
		fmt.Sprintf("%v", tok),
		fmt.Sprintf("%+v", tok),
		fmt.Sprintf("%#v", tok),
	} {
		if strings.Contains(formatted, "super-secret-ssh-token") {
			t.Fatalf("secret leaked in formatted token %q", formatted)
		}
	}

	// Destination and operation binding on HeadersFor.
	goodDest, err := credential.NewDestination("https", "git.example.com", "org/repo.git/info/lfs")
	if err != nil {
		t.Fatalf("NewDestination: %v", err)
	}
	hdrs, err := tok.HeadersFor(goodDest, lfs.TransferDownload, false, now)
	if err != nil || hdrs["Authorization"] != "Bearer super-secret-ssh-token" {
		t.Fatalf("HeadersFor(good) = (%v, %v)", hdrs, err)
	}
	otherDest, _ := credential.NewDestination("https", "evil.example.com", "org/repo.git/info/lfs")
	if _, err := tok.HeadersFor(otherDest, lfs.TransferDownload, false, now); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("HeadersFor(cross-origin) = %v, want ErrInvalidCredential", err)
	}
	if _, err := tok.HeadersFor(goodDest, lfs.TransferUpload, false, now); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("HeadersFor(wrong op) = %v, want ErrInvalidOptions", err)
	}

	// 2. Supplied href in reply must pass URLPolicy as OriginHelper even when caller Origin is OriginRemoteConfig!
	denyOpts := aOpts
	denyOpts.Origin = urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: "remote.origin.url"}
	denyOpts.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		if req.Origin.Kind == urlpolicy.OriginRemoteConfig {
			return nil
		}
		return &urlpolicy.URLRefusedError{Target: req.Target, Origin: req.Origin, Reason: "blocked peer-supplied href"}
	})
	denyOpts.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		return newPipeConversation(strings.NewReader(`{"href":"https://cdn.example.net/lfs"}`), io.Discard, nil), nil
	})
	if _, err := lfsssh.Authenticate(ctx, denyOpts); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("Authenticate(denied peer href under OriginRemoteConfig) = %v, want urlpolicy.ErrURLRefused", err)
	}

	// 3. Forbidden Host override or duplicate JSON member fails as ErrEndpointUnavailable.
	badHdrOpts := aOpts
	badHdrOpts.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		return newPipeConversation(strings.NewReader(`{"header":{"Host":"evil.example"}}`), io.Discard, nil), nil
	})
	if _, err := lfsssh.Authenticate(ctx, badHdrOpts); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("Authenticate(Host override) = %v, want ErrEndpointUnavailable", err)
	}

	dupOpts := aOpts
	dupOpts.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		return newPipeConversation(strings.NewReader(`{"href":"https://git.example.com/lfs","href":"https://git.example.com/lfs2"}`), io.Discard, nil), nil
	})
	if _, err := lfsssh.Authenticate(ctx, dupOpts); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("Authenticate(duplicate key) = %v, want ErrEndpointUnavailable", err)
	}

	// 4. TokenProvider coalesces concurrent callers onto a single SSH invocation and refreshes after expiry!
	var sshCalls atomic.Int32
	entered := make(chan struct{})
	gate := make(chan struct{})
	provOpts := lfsssh.DefaultTokenProviderOptions()
	provOpts.Authenticate = aOpts
	badProvOpts := provOpts
	badProvOpts.Clock = object.ClockFunc(nil)
	if _, err := lfsssh.NewTokenProvider(badProvOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewTokenProvider(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	provOpts.Authenticate.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		n := sshCalls.Add(1)
		if n == 1 {
			close(entered)
			<-gate
		}
		body := fmt.Sprintf(`{"header":{"Authorization":"Bearer tok-%d"},"expires_in":60}`, n)
		return newPipeConversation(strings.NewReader(body), io.Discard, nil), nil
	})
	prov, err := lfsssh.NewTokenProvider(provOpts)
	if err != nil {
		t.Fatalf("NewTokenProvider: %v", err)
	}

	const workers = 6
	var wg sync.WaitGroup
	var readyWG sync.WaitGroup
	results := make([]lfs.HybridToken, workers)
	errs := make([]error, workers)
	readyWG.Add(workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			readyWG.Done()
			results[idx], errs[idx] = prov.Acquire(ctx, "", lfs.TransferDownload, now)
		}(i)
	}
	readyWG.Wait()
	<-entered
	close(gate)
	wg.Wait()

	if got := sshCalls.Load(); got != 1 {
		t.Fatalf("concurrent Acquire spawned %d SSH calls, want 1", got)
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d err: %v", i, errs[i])
		}
		h, hErr := results[i].HeadersFor(goodDest, lfs.TransferDownload, false, now)
		if hErr != nil || h["Authorization"] != "Bearer tok-1" {
			t.Fatalf("worker %d headers = (%v, %v)", i, h, hErr)
		}
	}

	// Advance past SafetyMargin-clamped expiry (+51s) -> re-acquires tok-2!
	tok2, err := prov.Acquire(ctx, "", lfs.TransferDownload, now.Add(51*time.Second))
	if err != nil || sshCalls.Load() != 2 {
		t.Fatalf("post-expiry Acquire = (%v, calls=%d), want calls=2", err, sshCalls.Load())
	}
	h2, err := tok2.HeadersFor(goodDest, lfs.TransferDownload, false, now.Add(51*time.Second))
	if err != nil || h2["Authorization"] != "Bearer tok-2" {
		t.Fatalf("post-expiry headers = (%v, %v)", h2, err)
	}

	// 5. Invalidate(resolvedHref, op) evicts cached entries stored under fallback key as well!
	var hrefCalls atomic.Int32
	hrefProvOpts := lfsssh.DefaultTokenProviderOptions()
	hrefProvOpts.Authenticate = aOpts
	hrefProvOpts.Authenticate.URLPolicy = urlpolicy.AllowAll()
	hrefProvOpts.Authenticate.Opener = transport.SSHCommandOpenerFunc(func(_ context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		n := hrefCalls.Add(1)
		body := fmt.Sprintf(`{"href":"https://alt.example.com/lfs","header":{"Authorization":"Bearer alt-%d"},"expires_in":300}`, n)
		return newPipeConversation(strings.NewReader(body), io.Discard, nil), nil
	})
	hrefProv, err := lfsssh.NewTokenProvider(hrefProvOpts)
	if err != nil {
		t.Fatal(err)
	}
	altTok1, err := hrefProv.Acquire(ctx, "https://git.example.com/org/repo.git/info/lfs", lfs.TransferDownload, now)
	if err != nil || altTok1.Endpoint() != "https://alt.example.com/lfs" {
		t.Fatalf("hrefProv.Acquire(1) = (%v, %v)", altTok1, err)
	}
	hrefProv.Invalidate(altTok1.Endpoint(), lfs.TransferDownload)
	altTok2, err := hrefProv.Acquire(ctx, "https://git.example.com/org/repo.git/info/lfs", lfs.TransferDownload, now)
	if err != nil || hrefCalls.Load() != 2 {
		t.Fatalf("expected Invalidate(resolvedEndpoint) to evict fallback cache key and re-auth, calls=%d err=%v", hrefCalls.Load(), err)
	}
	_ = altTok2
	_ = pktline.MaxPacketLength

	// AuthenticateMinter returning lfs.ErrRequestDenied maps cleanly to RequestDeniedError (never 500 ServingFunctionFailedError).
	denyServeOpts := lfsssh.DefaultAuthenticateServerOptions()
	denyServeOpts.Repo = lfs.NewRepositoryID("org/repo")
	denyServeOpts.Principal = lfs.NewPrincipalID("u-1")
	denyServeOpts.Operation = lfs.TransferUpload
	denyServeOpts.Authorizer = lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	denyServeOpts.Minter = lfsssh.AuthenticateMinterFunc(func(context.Context, lfsssh.AuthenticateMintRequest) (lfsssh.AuthenticateReply, error) {
		return lfsssh.AuthenticateReply{}, lfs.ErrRequestDenied
	})
	denyServeErr := lfsssh.ServeAuthenticate(ctx, io.Discard, denyServeOpts)
	if !errors.Is(denyServeErr, transport.ErrRequestDenied) || !errors.Is(denyServeErr, lfs.ErrRequestDenied) {
		t.Fatalf("ServeAuthenticate(lfs.ErrRequestDenied) = %v, want both transport.ErrRequestDenied and lfs.ErrRequestDenied", denyServeErr)
	}
}

func TestRapidDeriveHTTPSFallbackAndActionExpiryProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-ssh-auth-endpoint",
		"REQ-lfs-transfer-action-wire",
		"REQ-lfs-transfer-action-expiry",
	)

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		seg := rapid.StringMatching(`[a-z0-9_-]{1,12}`).Draw(rt, "seg")
		hasDotGit := rapid.Bool().Draw(rt, "hasDotGit")
		hasTrailingSlash := rapid.Bool().Draw(rt, "hasTrailingSlash")
		rawPath := "org/" + seg
		if hasDotGit {
			rawPath += ".git"
		}
		if hasTrailingSlash {
			rawPath += "/"
		}
		addr := transport.MustParseAddress("git@example.org:" + rawPath)
		ep, err := lfsssh.DeriveHTTPSFallbackEndpoint(addr)
		if err != nil {
			rt.Fatalf("DeriveHTTPSFallbackEndpoint(%q): %v", addr.Raw(), err)
		}
		want := "https://example.org/org/" + seg + ".git/info/lfs"
		if ep != want {
			rt.Fatalf("DeriveHTTPSFallbackEndpoint(%q) = %q, want %q", addr.Raw(), ep, want)
		}

		// expires_in takes precedence over expires_at when both are supplied.
		sec := rapid.Int64Range(-3600, 3600).Draw(rt, "sec")
		other := now.Add(99 * time.Hour).Format(time.RFC3339)
		exp, has, eErr := lfs.ResolveActionExpiry("test", ep, now, opt.Of(sec), other)
		if eErr != nil || !has || !exp.Equal(now.Add(time.Duration(sec)*time.Second)) {
			rt.Fatalf("ResolveActionExpiry(%d) = (%v, %v, %v)", sec, exp, has, eErr)
		}
	})
}
