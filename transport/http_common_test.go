package transport_test

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/transport"
	"pgregory.net/rapid"
)

func TestHTTPCommonPrimitives(t *testing.T) {
	// 1. Isolated transport & single-hop client ignore ambient proxy environment variables.
	var proxyHit atomic.Int32
	poisonProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHit.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer poisonProxy.Close()

	var redirectFollowed atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/dest", http.StatusFound)
			return
		}
		redirectFollowed.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	t.Setenv("HTTP_PROXY", poisonProxy.URL)
	t.Setenv("HTTPS_PROXY", poisonProxy.URL)
	t.Setenv("ALL_PROXY", poisonProxy.URL)

	tr := transport.NewIsolatedHTTPTransport()
	if tr.Proxy != nil {
		t.Fatal("NewIsolatedHTTPTransport left non-nil Proxy hook")
	}

	cl, owned := transport.CloneSingleHopHTTPClient(nil, 2*time.Second)
	if cl == nil || owned == nil {
		t.Fatalf("CloneSingleHopHTTPClient(nil) = (%v, %v), want non-nil client and ownedTransport", cl, owned)
	}
	defer owned.CloseIdleConnections()
	if owned.TLSHandshakeTimeout != 2*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 2s", owned.TLSHandshakeTimeout)
	}

	resp, err := cl.Get(origin.URL + "/start")
	if err != nil {
		t.Fatalf("single-hop Get: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || redirectFollowed.Load() {
		t.Fatalf("single-hop client followed redirect: status=%d followed=%v", resp.StatusCode, redirectFollowed.Load())
	}
	if proxyHit.Load() != 0 {
		t.Fatalf("isolated HTTP client contacted HTTP_PROXY %d times", proxyHit.Load())
	}

	// 2. Redirect status classification, header byte estimation, and URL helpers.
	for _, code := range []int{301, 302, 303, 307, 308} {
		if !transport.IsHTTPRedirectStatus(code) {
			t.Fatalf("IsHTTPRedirectStatus(%d) = false, want true", code)
		}
	}
	for _, code := range []int{200, 300, 304, 305, 401, 500} {
		if transport.IsHTTPRedirectStatus(code) {
			t.Fatalf("IsHTTPRedirectStatus(%d) = true, want false", code)
		}
	}

	hdr := http.Header{"X-Key": []string{"val1", "val2"}}
	if got, want := transport.EstimateHTTPHeaderBytes(hdr), (len("X-Key")+len("val1")+4)+(len("X-Key")+len("val2")+4); got != want {
		t.Fatalf("EstimateHTTPHeaderBytes = %d, want %d", got, want)
	}

	addr := transport.MustParseAddress("https://alice:secret@example.com:8443/org/repo.git///?tok=1")
	if got := transport.FormatHTTPInternalBaseURL(addr); got != "https://alice:secret@example.com:8443/org/repo.git?tok=1" {
		t.Fatalf("FormatHTTPInternalBaseURL = %q", got)
	}
	if got := transport.AttachUserinfoToWireURL("https://example.com/repo.git", "bob", "pw", true); got != "https://bob:pw@example.com/repo.git" {
		t.Fatalf("AttachUserinfoToWireURL(with pass) = %q", got)
	}
	if got := transport.AttachUserinfoToWireURL("https://example.com/repo.git", "bob", "", false); got != "https://bob@example.com/repo.git" {
		t.Fatalf("AttachUserinfoToWireURL(user only) = %q", got)
	}
	if got := transport.AttachUserinfoToWireURL("https://example.com/repo.git", "", "", false); got != "https://example.com/repo.git" {
		t.Fatalf("AttachUserinfoToWireURL(empty) = %q", got)
	}

	// 3. ParseHTTPRetryAfter delta-seconds, overflow, negative, and HTTP-date cases.
	refNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if d, ok, isDate := transport.ParseHTTPRetryAfter(" 42 ", refNow); !ok || isDate || d != 42*time.Second {
		t.Fatalf("ParseHTTPRetryAfter(42) = (%v, %v, %v)", d, ok, isDate)
	}
	if _, ok, _ := transport.ParseHTTPRetryAfter("-5", refNow); ok {
		t.Fatal("ParseHTTPRetryAfter(-5) must return ok=false")
	}
	if d, ok, isDate := transport.ParseHTTPRetryAfter("9223372036854775807", refNow); !ok || isDate || d != time.Duration(math.MaxInt64) {
		t.Fatalf("ParseHTTPRetryAfter(MaxInt64) = (%v, %v, %v)", d, ok, isDate)
	}
	futureHdr := refNow.Add(90 * time.Second).Format(http.TimeFormat)
	if d, ok, isDate := transport.ParseHTTPRetryAfter(futureHdr, refNow); !ok || !isDate || d != 90*time.Second {
		t.Fatalf("ParseHTTPRetryAfter(future date) = (%v, %v, %v)", d, ok, isDate)
	}
	pastHdr := refNow.Add(-10 * time.Second).Format(http.TimeFormat)
	if d, ok, isDate := transport.ParseHTTPRetryAfter(pastHdr, refNow); !ok || !isDate || d != 0 {
		t.Fatalf("ParseHTTPRetryAfter(past date) = (%v, %v, %v)", d, ok, isDate)
	}
}

type staticIndexedCredSource struct {
	name     string
	cred     credential.Credential
	approved int
	rejected int
}

func (s *staticIndexedCredSource) Name() string { return s.name }

func (s *staticIndexedCredSource) Get(_ context.Context, _ credential.Request) (credential.Credential, bool, error) {
	return s.cred, true, nil
}

func (s *staticIndexedCredSource) ReportOutcome(_ context.Context, out credential.Outcome) error {
	switch out.Kind {
	case credential.OutcomeApproved:
		s.approved++
	case credential.OutcomeRejected:
		s.rejected++
	}
	return nil
}

func TestWrapCredentialRetrySourcesProperty(t *testing.T) {
	ctx := context.Background()
	dest, err := credential.NewDestination("https", "forge.example.com", "/org/repo.git")
	if err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 6).Draw(rt, "numSources")
		acceptIdx := rapid.IntRange(0, n).Draw(rt, "acceptIdx") // n means reject all

		rawSources := make([]*staticIndexedCredSource, n)
		sliceSources := make([]credential.Source, n)
		for i := range n {
			// Deliberately allow duplicate secret material across distinct source indices to prove per-index tracking.
			pass := rapid.SampledFrom([]string{"pw-a", "pw-b"}).Draw(rt, "password")
			cred, cErr := credential.NewBasic(dest.WithoutHTTPPath(false), "alice", pass, credential.BasicOptions{})
			if cErr != nil {
				rt.Fatal(cErr)
			}
			src := &staticIndexedCredSource{
				name: "src",
				cred: cred,
			}
			rawSources[i] = src
			sliceSources[i] = src
		}

		wrapped := transport.WrapCredentialRetrySources(sliceSources)
		req := credential.Request{
			Destination: dest.WithoutHTTPPath(false),
			Username:    "alice",
			Now:         time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		}

		for step := range n {
			ans, found, selErr := credential.Select(ctx, req, false, wrapped...)
			if selErr != nil || !found {
				rt.Fatalf("step %d: Select = (found=%v, err=%v), want found=true", step, found, selErr)
			}
			if step == acceptIdx {
				if err := ans.ApproveOnce(ctx, false, req.Now); err != nil {
					rt.Fatal(err)
				}
				break
			}
			if err := ans.Reject(ctx, false, req.Now); err != nil {
				rt.Fatal(err)
			}
		}

		if acceptIdx == n {
			_, found, selErr := credential.Select(ctx, req, false, wrapped...)
			if selErr != nil || found {
				rt.Fatalf("after rejecting all %d sources: Select = (found=%v, err=%v), want found=false", n, found, selErr)
			}
		}

		for i, src := range rawSources {
			switch {
			case i < acceptIdx:
				if src.rejected != 1 || src.approved != 0 {
					rt.Fatalf("source %d: got rejected=%d approved=%d, want 1 and 0", i, src.rejected, src.approved)
				}
			case i == acceptIdx:
				if src.approved != 1 || src.rejected != 0 {
					rt.Fatalf("source %d: got approved=%d rejected=%d, want 1 and 0", i, src.approved, src.rejected)
				}
			default:
				if src.approved != 0 || src.rejected != 0 {
					rt.Fatalf("unreached source %d received outcomes: approved=%d rejected=%d", i, src.approved, src.rejected)
				}
			}
		}
	})
}
