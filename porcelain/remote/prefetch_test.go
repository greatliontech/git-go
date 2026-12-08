package remote_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRewritePrefetchSpecsPrefetchAndPromisorFetcher(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-prefetch",
		"REQ-transport-client-prefetch-mapping",
		"REQ-transport-client-prefetch-effects",
		"REQ-transport-client-prefetch-endings",
		"REQ-remote-promised-fetch",
		"REQ-remote-promisor-settings",
	)

	ctx := context.Background()

	// 1. `RewritePrefetchSpecs`: preserves negative specs, drops destination-less & `refs/tags/` specs,
	// strips ONLY leading `refs/` without shorthand qualification (`custom/foo` -> `refs/prefetch/custom/foo`), and forces!
	inSpecs := []refspec.Spec{
		mustParseSpec(t, "^refs/heads/secret/*", refspec.ModeFetch, object.SHA1),
		mustParseSpec(t, "refs/heads/only-fh", refspec.ModeFetch, object.SHA1),
		mustParseSpec(t, "refs/tags/*:refs/tags/*", refspec.ModeFetch, object.SHA1),
		mustParseSpec(t, "refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
		mustParseSpec(t, "refs/heads/main:custom/foo", refspec.ModeFetch, object.SHA1),
	}
	rewritten, err := remote.RewritePrefetchSpecs(inSpecs, object.SHA1)
	if err != nil {
		t.Fatalf("RewritePrefetchSpecs: %v", err)
	}
	var gotStrs []string
	for _, s := range rewritten {
		gotStrs = append(gotStrs, s.CanonicalString())
	}
	wantStrs := []string{
		"^refs/heads/secret/*",
		"+refs/heads/*:refs/prefetch/remotes/origin/*",
		"+refs/heads/main:refs/prefetch/custom/foo",
	}
	if !slices.Equal(gotStrs, wantStrs) {
		t.Fatalf("RewritePrefetchSpecs = %v, want %v", gotStrs, wantStrs)
	}

	// 2. `Prefetch`: skips `SkipFetchAll`, skips contacting remote when ONLY negative specs remain,
	// and fetches active remotes into `refs/prefetch/...` without touching ordinary tracking refs!
	srv := newTestRepo(object.SHA1)
	b1 := srv.objs.putBlob(ctx, "prefetch-blob\n")
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "p.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700020000, "p1\n")
	srv.refs.putDirect("refs/heads/main", c1)
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	loc := newTestRepo(object.SHA1)
	pfOpts := remote.DefaultPrefetchOptions()
	pfOpts.Format = object.SHA1
	pfOpts.Dial = dialOpts
	pfOpts.Objects = loc.objs
	pfOpts.Persister = loc.objs
	pfOpts.LocalReferences = loc.refs
	pfOpts.Updater = loc.refs
	pfOpts.Remotes = []remote.Remote{
		{
			Name:         "skipped-rem",
			SkipFetchAll: true,
			FetchURLs:    []string{"https://invalid.example/unreachable.git"},
		},
		{
			Name:      "neg-only-rem",
			FetchURLs: []string{"https://invalid.example/should-not-contact.git"},
			FetchSpecs: []refspec.Spec{
				mustParseSpec(t, "^refs/heads/ignore", refspec.ModeFetch, object.SHA1),
				mustParseSpec(t, "refs/tags/*:refs/tags/*", refspec.ModeFetch, object.SHA1),
			},
		},
		{
			Name:      "origin",
			FetchURLs: []string{rawURL},
			FetchSpecs: []refspec.Spec{
				mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
			},
		},
	}

	pfRes, err := remote.Prefetch(ctx, pfOpts)
	if err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if !slices.Equal(pfRes.SkippedRemotes, []string{"skipped-rem"}) {
		t.Fatalf("SkippedRemotes = %v", pfRes.SkippedRemotes)
	}
	if !slices.Equal(pfRes.CompletedRemotes, []string{"neg-only-rem", "origin"}) {
		t.Fatalf("CompletedRemotes = %v", pfRes.CompletedRemotes)
	}
	if v, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/prefetch/remotes/origin/main")); err != nil || v.TargetID() != c1 {
		t.Fatalf("refs/prefetch/remotes/origin/main = (%v, %v), want %s", v, err, c1)
	}
	if _, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Prefetch must not touch refs/remotes/origin/main, got %v", err)
	}

	// 3. `NewPromisorFetcher` tries accepted remotes first in order (even when `"conf"`
	// precedes `"acc"` in `ConfiguredRemotes`!), then falls back to configured remotes!
	srvAccepted := newTestRepo(object.SHA1)
	bAcc := srvAccepted.objs.putBlob(ctx, "from-accepted\n")
	srvConf := newTestRepo(object.SHA1)
	_ = srvConf.objs.putBlob(ctx, "from-accepted\n")
	bConf := srvConf.objs.putBlob(ctx, "from-configured\n")

	urlAcc, dialAcc := newInMemUploadAndReceivePeer(t, srvAccepted, transport.ProtocolV2)
	urlConf, dialConf := newInMemUploadAndReceivePeer(t, srvConf, transport.ProtocolV2)
	peerAcc, err := transport.Dial(ctx, urlAcc, dialAcc)
	if err != nil {
		t.Fatalf("Dial(accepted): %v", err)
	}
	defer func() { _ = peerAcc.Close() }()
	peerConf, err := transport.Dial(ctx, urlConf, dialConf)
	if err != nil {
		t.Fatalf("Dial(configured): %v", err)
	}
	defer func() { _ = peerConf.Close() }()

	promBack := newTestMemObjectStore(object.SHA1)
	promWrap := promisor.WrapStore(promBack)
	fetcherOpts := remote.DefaultPromisorFetcherOptions()
	fetcherOpts.Format = object.SHA1
	fetcherOpts.Objects = promWrap
	fetcherOpts.Persister = promWrap
	fetcherOpts.Promisor = promWrap
	fetcherOpts.AcceptedRemotes = []remote.Remote{{Name: "acc"}}
	fetcherOpts.ConfiguredRemotes = []remote.Remote{{Name: "conf"}, {Name: "acc"}}
	fetcherOpts.Peers = map[string]transport.Peer{
		"acc":  peerAcc,
		"conf": peerConf,
	}

	pf := remote.NewPromisorFetcher(fetcherOpts)
	// First verify `bAcc` succeeds when `"conf"` is unconfigured/broken if `"acc"` is tried first!
	accOnlyOpts := fetcherOpts
	accOnlyOpts.Peers = map[string]transport.Peer{"acc": peerAcc}
	if err := remote.NewPromisorFetcher(accOnlyOpts).Fetch(ctx, bAcc); err != nil {
		t.Fatalf("PromisorFetcher should try accepted remote 'acc' before 'conf', got %v", err)
	}
	// Now fetch `[bAcc, bConf]` (where `bAcc` is already local or fetched, and `bConf` requires fallback from `acc` -> `conf`)!
	promBack2 := newTestMemObjectStore(object.SHA1)
	promWrap2 := promisor.WrapStore(promBack2)
	fetcherOpts.Objects = promWrap2
	fetcherOpts.Persister = promWrap2
	fetcherOpts.Promisor = promWrap2
	pf = remote.NewPromisorFetcher(fetcherOpts)
	if err := pf.Fetch(ctx, bAcc, bConf); err != nil {
		t.Fatalf("PromisorFetcher.Fetch(bAcc, bConf): %v", err)
	}
	for _, id := range []object.ID{bAcc, bConf} {
		if ok, _ := promWrap2.Has(ctx, id); !ok {
			t.Fatalf("expected PromisorFetcher to hydrate %s", id)
		}
	}

	// 4. Property test: `RewritePrefetchSpecs` retains every negative spec verbatim,
	// drops all `refs/tags/` and destination-less positive specs, forces every
	// remaining positive spec, and maps destinations under `refs/prefetch/`.
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 6).Draw(rt, "n")
		var specs []refspec.Spec
		wantNeg := 0
		wantPos := 0
		for range n {
			kind := rapid.IntRange(0, 4).Draw(rt, "kind")
			comp := rapid.StringMatching(`[a-z][a-z0-9_-]{0,8}`).Draw(rt, "comp")
			var raw string
			switch kind {
			case 0:
				raw = "^refs/heads/" + comp
				wantNeg++
			case 1:
				raw = "refs/heads/" + comp // omitted destination -> dropped
			case 2:
				raw = "refs/tags/" + comp + ":refs/tags/" + comp // tag source -> dropped
			case 3:
				raw = "refs/heads/" + comp + ":refs/remotes/origin/" + comp
				wantPos++
			case 4:
				raw = "refs/heads/" + comp + ":custom/" + comp
				wantPos++
			}
			sp, pErr := refspec.Parse(raw, refspec.ModeFetch, object.SHA1)
			if pErr != nil {
				rt.Fatalf("Parse(%q): %v", raw, pErr)
			}
			specs = append(specs, sp)
		}
		out, rErr := remote.RewritePrefetchSpecs(specs, object.SHA1)
		if rErr != nil {
			rt.Fatalf("RewritePrefetchSpecs: %v", rErr)
		}
		gotNeg, gotPos := 0, 0
		for _, s := range out {
			if s.Negative() {
				gotNeg++
				continue
			}
			gotPos++
			if !s.Force() {
				rt.Fatalf("expected rewritten positive spec %q to be forced", s.CanonicalString())
			}
			if !strings.HasPrefix(s.Destination(), "refs/prefetch/") || strings.HasPrefix(s.Destination(), "refs/prefetch/refs/") {
				rt.Fatalf("unexpected rewritten destination %q", s.Destination())
			}
		}
		if gotNeg != wantNeg || gotPos != wantPos {
			rt.Fatalf("counts = (neg=%d, pos=%d), want (neg=%d, pos=%d)", gotNeg, gotPos, wantNeg, wantPos)
		}
	})
}
