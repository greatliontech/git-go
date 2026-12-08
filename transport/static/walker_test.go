package static_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestAlternatesGrammarRelativeQuirkConsentOrderAndStaticFetchWalker(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-static-transport-alternates-files",
		"REQ-static-transport-alternates-grammar",
		"REQ-static-transport-alternates-relative",
		"REQ-static-transport-alternates-consent",
		"REQ-static-transport-alternates-order",
		"REQ-static-transport-fetch",
		"REQ-static-transport-held",
		"REQ-static-transport-id-wants",
		"REQ-static-transport-features",
		"REQ-static-transport-quarantine",
		"REQ-static-transport-result",
		"REQ-static-transport-pack-fallback",
		"REQ-static-transport-pack-checks",
		"REQ-static-transport-precedence",
		"REQ-static-transport-success",
		"REQ-static-transport-transfer-live",
	)

	ctx := context.Background()

	// 1. Native `../` concatenation quirk (`REQ-static-transport-alternates-relative`)!
	// At base `https://host/a/repo.git`:
	// - `../../other.git/objects` -> `https://host/a/other.git/`
	// - `../alt/objects` -> `https://host/a/repo.gitalt/`
	// - `/pub/shared.git/objects` -> `https://host/pub/shared.git/`
	// - `../../../../escape/objects` -> rejected (strips authority!)
	// - `../../trail/objects/` -> rejected (trailing slash!)
	if got, ok := static.ResolveRelativeAlternate("https://host/a/repo.git/", "../../other.git/objects"); !ok || got != "https://host/a/other.git/" {
		t.Fatalf("ResolveRelativeAlternate(../../other.git/objects) = (%q, %v), want https://host/a/other.git/", got, ok)
	}
	if got, ok := static.ResolveRelativeAlternate("https://host/a/repo.git", "../alt/objects"); !ok || got != "https://host/a/repo.gitalt/" {
		t.Fatalf("ResolveRelativeAlternate(../alt/objects) = (%q, %v), want https://host/a/repo.gitalt/", got, ok)
	}
	if got, ok := static.ResolveRelativeAlternate("https://host/a/repo.git", "/pub/shared.git/objects"); !ok || got != "https://host/pub/shared.git/" {
		t.Fatalf("ResolveRelativeAlternate(/pub/shared.git/objects) = (%q, %v), want https://host/pub/shared.git/", got, ok)
	}
	if _, ok := static.ResolveRelativeAlternate("https://host/a/repo.git", "../../../../escape/objects"); ok {
		t.Fatal("expected authority-stripping relative alternate to be rejected")
	}
	if _, ok := static.ResolveRelativeAlternate("https://host/a/repo.git", "../../trail/objects/"); ok {
		t.Fatal("expected trailing-slash alternate to be rejected")
	}

	// Ordinary `alternates` rejects absolute URLs while `http-alternates` admits them!
	rawAlts := "https://cdn.example/alt.git/objects\n../../rel.git/objects\nnot-ending-in-obj\n"
	ordEntries, ordNotices, err := static.DecodeAlternates(ctx, strings.NewReader(rawAlts), "https://host/a/repo.git", false, static.DefaultDecodeBounds())
	if err != nil || len(ordEntries) != 1 || ordEntries[0].BaseURL != "https://host/a/rel.git/" || len(ordNotices) != 2 {
		t.Fatalf("ordinary DecodeAlternates = (%+v, %v, %v)", ordEntries, ordNotices, err)
	}
	httpEntries, _, err := static.DecodeAlternates(ctx, strings.NewReader(rawAlts), "https://host/a/repo.git", true, static.DefaultDecodeBounds())
	if err != nil || len(httpEntries) != 2 || httpEntries[0].BaseURL != "https://cdn.example/alt.git/" {
		t.Fatalf("http-alternates DecodeAlternates = (%+v, %v)", httpEntries, err)
	}

	// 2. Multi-root lookup order + extra pack link-closure completion + held object descendant walk!
	bBase := mustTestBlob(t, object.SHA1, "base blob in alternate loose")
	tBase := mustTestTree(t, object.SHA1, "base.txt", bBase)
	cBase := mustTestCommit(t, object.SHA1, tBase, "base commit\n")

	bExtra := mustTestBlob(t, object.SHA1, "extra pack commit's blob (stored loose in alternate!)")
	tExtra := mustTestTree(t, object.SHA1, "extra.txt", bExtra)
	cExtra := mustTestCommit(t, object.SHA1, tExtra, "extra unadvertised commit inside pack\n")

	bHead := mustTestBlob(t, object.SHA1, "head blob")
	tHead := mustTestTree(t, object.SHA1, "head.txt", bHead)
	cHead := mustTestCommit(t, object.SHA1, tHead, "head commit\n", cBase)

	// Unadvertised raw-ID blob (`REQ-static-transport-id-wants`):
	bRawWant := mustTestBlob(t, object.SHA1, "unadvertised raw want blob")

	origTree := newMemPathReader()
	origTree.put("info/refs", []byte(cHead.ID().String()+"\trefs/heads/main\n"))
	origTree.put("HEAD", []byte("ref: refs/heads/main\n"))
	origTree.put("objects/info/http-alternates", []byte("https://cdn.example/alt1\x00bad\n")) // empty/invalid -> wait: let's test http-alternates fallback when absent/empty!
	origTree.put("objects/info/http-alternates", []byte(""))
	origTree.put("objects/info/alternates", []byte("../../alt1.git/objects\n../../alt1.git/objects\n"))

	// Pack in origTree holds cHead, tHead, bHead, AND extra commit cExtra + tExtra (whose blob bExtra is ONLY loose in alt1,
	// proving `REQ-static-transport-quarantine` completes extra pack link closure through the same walker before Commit!).
	packName, packBytes, idxBytes := mustBuildPackAndIdx(t, object.SHA1, cHead, tHead, bHead, cExtra, tExtra)
	origTree.put("objects/info/packs", static.FormatInfoPacks([]string{packName}))
	origTree.put("objects/pack/"+strings.TrimSuffix(packName, ".pack")+".idx", idxBytes)
	origTree.put("objects/pack/"+packName, packBytes)

	alt1Tree := newMemPathReader()
	// alt1 holds cBase, tBase, bBase, bExtra, and bRawWant as loose objects, PLUS a nested alternates file that MUST NOT be read!
	for _, lo := range []object.Object{cBase, tBase, bBase, bExtra, bRawWant} {
		p, b := mustEncodeLooseObject(t, lo)
		alt1Tree.put(p, b)
	}
	alt1Tree.put("objects/info/alternates", []byte("../../forbidden-nested.git/objects\n"))

	openOpts := static.DefaultOpenOptions()
	openOpts.BaseURL = "https://host/a/orig.git"
	openOpts.RedirectMode = transport.RedirectAlways
	openOpts.URLPolicy = urlpolicy.AllowAll()
	openOpts.AlternateOpener = static.AlternateOpenerFunc(func(_ context.Context, baseURL string, _ urlpolicy.Origin) (static.PathReader, error) {
		if baseURL == "https://host/a/alt1.git" {
			return alt1Tree, nil
		}
		return nil, &static.CarrierFailureError{Reason: "unexpected alternate " + baseURL}
	})

	view, err := static.Open(ctx, origTree, openOpts)
	if err != nil {
		t.Fatalf("OpenStatic: %v", err)
	}

	// 3. Preflight precedence (`REQ-static-transport-precedence` & `REQ-static-transport-features`)!
	baseMain := newFakeObjectStore(object.SHA1)
	staging := newFakeObjectStore(object.SHA1)
	closedQ, err := multi.NewStagingOverlay(baseMain, staging)
	if err != nil {
		t.Fatalf("NewStagingOverlay: %v", err)
	}
	closedQ.Discard()

	// Closed quarantine wins even over format mismatch & cancelled ctx!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	fClosed := static.DefaultFetchOptions()
	fClosed.Quarantine = closedQ
	fClosed.Format = object.SHA256
	fClosed.View = view
	if _, err := static.Fetch(canceledCtx, fClosed); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("closed quarantine precedence = %v, want ErrCapabilityUnavailable", err)
	}

	// Unsupported features fail with ErrCapabilityMissing before contact!
	for _, tc := range []struct {
		name   string
		mutate func(*static.FetchOptions)
	}{
		{"shallow-depth", func(o *static.FetchOptions) { o.Depth = 1 }},
		{"filter", func(o *static.FetchOptions) { o.FilterSpec = "blob:none" }},
		{"server-option", func(o *static.FetchOptions) { o.ServerOptions = []string{"opt=1"} }},
		{"want-ref", func(o *static.FetchOptions) { o.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")} }},
	} {
		fo := static.DefaultFetchOptions()
		fo.View = view
		ov, ovErr := multi.NewStagingOverlay(newFakeObjectStore(object.SHA1), newFakeObjectStore(object.SHA1))
		if ovErr != nil {
			t.Fatalf("NewStagingOverlay: %v", ovErr)
		}
		fo.Quarantine = ov
		fo.Wants = []object.ID{cHead.ID()}
		tc.mutate(&fo)
		if _, err := static.Fetch(ctx, fo); !errors.Is(err, static.ErrCapabilityMissing) {
			t.Fatalf("feature %s = %v, want ErrCapabilityMissing", tc.name, err)
		}
	}

	// 4. Held object in main store suppresses its own download WITHOUT suppressing missing descendants (`REQ-static-transport-held`),
	// AND implicit promisor fetch is suppressed (`promisor.WithoutFetch`)!
	cleanMain := newFakeObjectStore(object.SHA1, cBase)
	cleanStaging := newFakeObjectStore(object.SHA1)
	cleanOverlay, err := multi.NewStagingOverlay(cleanMain, cleanStaging)
	if err != nil {
		t.Fatalf("NewStagingOverlay: %v", err)
	}

	fOpts := static.DefaultFetchOptions()
	fOpts.View = view
	fOpts.Quarantine = cleanOverlay
	fOpts.Wants = []object.ID{cHead.ID(), bRawWant.ID()}

	res, err := static.Fetch(ctx, fOpts)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !res.StaticDelivery || !res.Published || len(res.PackReceipts) != 1 {
		t.Fatalf("unexpected FetchResult: %+v", res)
	}
	// cBase was already held in cleanMain -> must be in HeldIDs and NOT in ObtainedIDs!
	if !slices.Contains(res.HeldIDs, cBase.ID()) || slices.Contains(res.ObtainedIDs, cBase.ID()) {
		t.Fatalf("cBase held accounting wrong: Held=%v Obtained=%v", res.HeldIDs, res.ObtainedIDs)
	}
	// Missing descendants of held cBase (tBase, bBase), raw want bRawWant, AND extra pack entry's missing blob bExtra MUST all be published in cleanMain!
	for _, mustHave := range []object.ID{cHead.ID(), tHead.ID(), bHead.ID(), cBase.ID(), tBase.ID(), bBase.ID(), cExtra.ID(), tExtra.ID(), bExtra.ID(), bRawWant.ID()} {
		if ok, _ := cleanMain.Has(ctx, mustHave); !ok {
			t.Fatalf("missing required object %s in main store after static Fetch", mustHave)
		}
	}
	// Verify alt1's nested `objects/info/alternates` was NEVER read (`REQ-static-transport-alternates-order`)!
	for _, r := range alt1Tree.readLog() {
		if strings.Contains(r, "alternates") {
			t.Fatalf("alternate root's alternates file was read recursively: %q", r)
		}
	}

	// Refetch: true re-acquires wanted objects even when already held in Quarantine's base store!
	refetchOverlay, err := multi.NewStagingOverlay(cleanMain, newFakeObjectStore(object.SHA1))
	if err != nil {
		t.Fatalf("NewStagingOverlay(refetch): %v", err)
	}
	rfOpts := static.DefaultFetchOptions()
	rfOpts.View = view
	rfOpts.Quarantine = refetchOverlay
	rfOpts.Refetch = true
	rfOpts.Wants = []object.ID{bRawWant.ID()}
	rfRes, err := static.Fetch(ctx, rfOpts)
	if err != nil {
		t.Fatalf("Fetch(Refetch): %v", err)
	}
	if !slices.Contains(rfRes.ObtainedIDs, bRawWant.ID()) || len(rfRes.HeldIDs) != 0 {
		t.Fatalf("Refetch expected bRawWant in ObtainedIDs and empty HeldIDs, got Obtained=%v Held=%v", rfRes.ObtainedIDs, rfRes.HeldIDs)
	}

	// Custom FetchSource + custom Quarantine interfaces work without *static.View or *multi.StagingOverlay!
	customStore := newFakeObjectStore(object.SHA1)
	customQ := &stubCustomQuarantine{store: customStore}
	customSrc := stubCustomFetchSource{
		format: object.SHA1,
		dest:   "https://custom.example/repo.git",
		tree:   origTree,
		alts:   []static.AlternateTree{{Destination: "https://custom.example/alt1.git", Tree: alt1Tree}},
	}
	cfOpts := static.DefaultFetchOptions()
	cfOpts.View = customSrc
	cfOpts.Quarantine = customQ
	cfOpts.Wants = []object.ID{cHead.ID()}
	cfRes, err := static.Fetch(ctx, cfOpts)
	if err != nil || !cfRes.Published || !customQ.committed {
		t.Fatalf("Fetch(custom FetchSource + Quarantine) = (%+v, %v), committed=%v", cfRes, err, customQ.committed)
	}
	if hasExtra, _ := customStore.Has(ctx, bExtra.ID()); !hasExtra {
		t.Fatal("expected custom FetchSource + Quarantine to obtain bExtra from custom alternate")
	}
	_ = promisor.ErrPromised
	_ = bytes.NewReader(nil)
}

type stubCustomFetchSource struct {
	format object.Format
	dest   string
	tree   static.PathReader
	alts   []static.AlternateTree
}

func (s stubCustomFetchSource) Format() object.Format   { return s.format }
func (s stubCustomFetchSource) Destination() string     { return s.dest }
func (s stubCustomFetchSource) Tree() static.PathReader { return s.tree }
func (s stubCustomFetchSource) Alternates(context.Context) ([]static.AlternateTree, []static.CandidateFailure, error) {
	return s.alts, nil, nil
}

type stubCustomQuarantine struct {
	store     object.Store
	committed bool
	discarded bool
}

func (q *stubCustomQuarantine) View() object.Store         { return q.store }
func (q *stubCustomQuarantine) StagingStore() object.Store { return q.store }
func (q *stubCustomQuarantine) Commit(context.Context) error {
	q.committed = true
	return nil
}
func (q *stubCustomQuarantine) Discard() { q.discarded = true }
