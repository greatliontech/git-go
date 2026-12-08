package transport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func buildTestBundleBytes(t *testing.T, objs object.Reader, fmtKind object.Format, prereqs []object.ID, heads []bundle.Head) []byte {
	t.Helper()
	wOpts := bundle.DefaultWriteOptions()
	wOpts.Objects = objs
	var ps []bundle.Prerequisite
	for _, pid := range prereqs {
		ps = append(ps, bundle.Prerequisite{ID: pid})
	}
	wOpts.Header = bundle.Header{
		Version:       bundle.VersionAuto,
		Format:        fmtKind,
		Prerequisites: ps,
		Heads:         heads,
	}
	var buf bytes.Buffer
	if _, err := bundle.WriteBundle(context.Background(), &buf, wOpts); err != nil {
		t.Fatalf("bundle.WriteBundle: %v", err)
	}
	return buf.Bytes()
}

func TestBootstrapBundlesModesCreationTokenRetryPolicyFallbackAndAdvertisedV2(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-bundle-bootstrap",
		"REQ-transport-client-bundle-list",
		"REQ-transport-client-bundle-modes",
		"REQ-transport-client-bundle-token",
		"REQ-transport-client-bundle-policy",
		"REQ-transport-client-bundle-fallback",
		"REQ-transport-client-bundle-advertised",
		"REQ-transport-client-bundle-result",
		"REQ-transport-client-bundle-guarantee",
		"REQ-transport-client-bundle-endings",
		"REQ-carrier-bundle-operations",
	)

	ctx := context.Background()

	// Nil adapter guard.
	var nilOpener transport.BundleURIOpenerFunc
	if _, err := nilOpener.OpenBundleURI(ctx, "https://cdn.example/a.bundle", urlpolicy.Origin{}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("nil BundleURIOpenerFunc = %v, want ErrCarrierFailure", err)
	}

	// Build a 4-commit history: c0 -> c1 -> c2 -> c3!
	srcStore := newServingMemObjectStore(object.SHA1)
	b0 := srcStore.putBlob(ctx, "base 0\n")
	tr0 := srcStore.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b0})
	c0 := srcStore.putCommitFull(ctx, tr0, nil, 1700000010, "c0\n")

	b1 := srcStore.putBlob(ctx, "inc 1\n")
	tr1 := srcStore.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := srcStore.putCommitFull(ctx, tr1, []object.ID{c0}, 1700000020, "c1\n")

	b2 := srcStore.putBlob(ctx, "inc 2\n")
	tr2 := srcStore.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b2})
	c2 := srcStore.putCommitFull(ctx, tr2, []object.ID{c1}, 1700000030, "c2\n")

	b3 := srcStore.putBlob(ctx, "live server tip 3\n")
	tr3 := srcStore.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b3})
	c3 := srcStore.putCommitFull(ctx, tr3, []object.ID{c2}, 1700000040, "c3\n")

	bundle0 := buildTestBundleBytes(t, srcStore, object.SHA1, nil, []bundle.Head{{ID: c0, Name: "refs/heads/main"}})
	bundle1 := buildTestBundleBytes(t, srcStore, object.SHA1, []object.ID{c0}, []bundle.Head{{ID: c1, Name: "refs/heads/main"}})
	bundle2 := buildTestBundleBytes(t, srcStore, object.SHA1, []object.ID{c1}, []bundle.Head{{ID: c2, Name: "refs/heads/main"}})

	// 1. Creation-token descending traversal + older-base fallback + newer-bundle retry!
	tokenListText := `[bundle]
	version = 1
	mode = all
	heuristic = creationToken
[bundle "b0"]
	uri = b0.bundle
	creationToken = 10
[bundle "b1"]
	uri = b1.bundle
	creationToken = 20
[bundle "b2"]
	uri = b2.bundle
	creationToken = 30
`
	uriMap := map[string][]byte{
		"https://cdn.example/bundles/list.cfg":  []byte(tokenListText),
		"https://cdn.example/bundles/b0.bundle": bundle0,
		"https://cdn.example/bundles/b1.bundle": bundle1,
		"https://cdn.example/bundles/b2.bundle": bundle2,
	}
	var openedURIs []string
	opener := transport.BundleURIOpenerFunc(func(_ context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		openedURIs = append(openedURIs, uri)
		raw, ok := uriMap[uri]
		if !ok {
			return nil, errors.New("404 bundle missing")
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})

	dst1 := newServingMemObjectStore(object.SHA1)
	bOpts := transport.DefaultBundleBootstrapOptions()
	bOpts.URI = "https://cdn.example/bundles/list.cfg"
	bOpts.Opener = opener
	bOpts.Format = object.SHA1
	bOpts.Objects = dst1
	bOpts.Persister = dst1
	bOpts.URLPolicy = urlpolicy.AllowAll()

	bootRes, err := transport.BootstrapBundles(ctx, bOpts)
	if err != nil {
		t.Fatalf("BootstrapBundles(creationToken): %v", err)
	}
	if !bootRes.HasProposedCreationToken || bootRes.ProposedCreationToken != 30 {
		t.Fatalf("expected ProposedCreationToken=30, got %+v", bootRes)
	}
	if ok, _ := dst1.Has(ctx, c2); !ok {
		t.Fatalf("missing c2 after creationToken bootstrap")
	}

	// Re-running with SavedCreationToken=30 downloads ONLY list.cfg and 0 bundles!
	openedURIs = nil
	bOpts.SavedCreationToken = opt.Of[uint64](30)
	if _, err := transport.BootstrapBundles(ctx, bOpts); err != nil {
		t.Fatalf("BootstrapBundles(saved=30): %v", err)
	}
	if len(openedURIs) != 1 || openedURIs[0] != "https://cdn.example/bundles/list.cfg" {
		t.Fatalf("expected zero bundle downloads when all tokens <= saved, got %v", openedURIs)
	}

	// 2. URLPolicy denial is TERMINAL (`ErrURLRefused`), NOT a silent fallback notice!
	denyStore := newServingMemObjectStore(object.SHA1)
	denyOpts := transport.DefaultBundleBootstrapOptions()
	denyOpts.URI = "https://cdn.example/bundles/b0.bundle"
	denyOpts.Opener = opener
	denyOpts.Format = object.SHA1
	denyOpts.Objects = denyStore
	denyOpts.Persister = denyStore
	denyOpts.URLPolicy = urlpolicy.DenyAll()
	if _, err := transport.BootstrapBundles(ctx, denyOpts); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected ErrURLRefused on denied bundle URI, got %v", err)
	}

	// 3. `any` mode stops downloading alternatives after first successful download + fallback notices on unavailable URI!
	anyListText := `[bundle]
	version = 1
	mode = any
[bundle "dead-mirror"]
	uri = missing.bundle
[bundle "good-mirror"]
	uri = b0.bundle
[bundle "unused-mirror"]
	uri = b1.bundle
`
	uriMap["https://cdn.example/bundles/any.cfg"] = []byte(anyListText)
	openedURIs = nil
	dstAny := newServingMemObjectStore(object.SHA1)
	anyOpts := transport.DefaultBundleBootstrapOptions()
	anyOpts.URI = "https://cdn.example/bundles/any.cfg"
	anyOpts.Opener = opener
	anyOpts.Format = object.SHA1
	anyOpts.Objects = dstAny
	anyOpts.Persister = dstAny
	anyOpts.URLPolicy = urlpolicy.AllowAll()
	anyRes, err := transport.BootstrapBundles(ctx, anyOpts)
	if err != nil {
		t.Fatalf("BootstrapBundles(any): %v", err)
	}
	if slices.Contains(openedURIs, "https://cdn.example/bundles/b1.bundle") || len(anyRes.Notices) != 1 {
		t.Fatalf("any-mode should stop after good-mirror and record 1 notice: opened=%v notices=%v", openedURIs, anyRes.Notices)
	}

	// 4. Protocol v2 `bundle-uri` advertised by `ServeUploadPack` -> `Fetch` with `EnableBundleURI: true`!
	srvRefs := newServingMemRefStore(object.SHA1)
	srvRefs.putDirect("refs/heads/main", c3)
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srcStore
	upOpts.References = srvRefs
	upOpts.Features.BundleURI = true
	upOpts.Features.BundleHeuristic = "creationToken"
	upOpts.OfferedBundles = []transport.OfferedBundle{
		{ID: "b0", URI: "https://cdn.example/bundles/b0.bundle", CreationToken: opt.Of[uint64](10), Asserted: true},
		{ID: "b1", URI: "https://cdn.example/bundles/b1.bundle", CreationToken: opt.Of[uint64](20), Asserted: true},
		{ID: "b2", URI: "https://cdn.example/bundles/b2.bundle", CreationToken: opt.Of[uint64](30), Asserted: true},
	}

	imOpts := transport.DefaultInMemoryDialerOptions()
	imOpts.Format = object.SHA1
	imOpts.UploadPack = upOpts
	peer, err := transport.InMemoryDialer(ctx, imOpts)
	if err != nil {
		t.Fatalf("InMemoryDialer: %v", err)
	}
	defer peer.Close()

	clientStore := newServingMemObjectStore(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = clientStore
	fOpts.Persister = clientStore
	fOpts.WantIDs = []object.ID{c3}
	fOpts.EnableBundleURI = true
	fOpts.BundleOpener = opener
	fOpts.BundleURLPolicy = urlpolicy.AllowAll()

	fRes, err := peer.Fetch(ctx, fOpts)
	if err != nil {
		t.Fatalf("Peer.Fetch with EnableBundleURI: %v", err)
	}
	if fRes.Bootstrap == nil || fRes.Bootstrap.ProposedCreationToken != 30 {
		t.Fatalf("expected v2 bundle-uri bootstrap token=30, got %+v", fRes.Bootstrap)
	}
	if ok, _ := clientStore.Has(ctx, c3); !ok {
		t.Fatalf("missing live tip c3 after bundle bootstrap + incremental fetch")
	}

	// 5. `OpenBundlePeer`: read-only `ListRefs` & `Fetch`, refusing `Push` with `ErrCarrierFailure`!
	var nilStreamOpener transport.BundleStreamOpenerFunc
	if _, err := nilStreamOpener.OpenBundleStream(ctx); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("nil BundleStreamOpenerFunc = %v, want ErrCarrierFailure", err)
	}

	bpOpts := transport.DefaultBundlePeerOptions()
	bpOpts.URI = "memory://b0.bundle"
	bpOpts.Format = object.SHA1
	bpOpts.Opener = transport.BundleStreamOpenerFunc(func(_ context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bundle0)), nil
	})
	bPeer, err := transport.OpenBundlePeer(ctx, bpOpts)
	if err != nil {
		t.Fatalf("OpenBundlePeer: %v", err)
	}
	defer bPeer.Close()

	lr, err := bPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
	if err != nil || len(lr.Refs) != 1 || lr.Refs[0].ID != c0 {
		t.Fatalf("BundlePeer.ListRefs = %+v, %v", lr, err)
	}

	// UnpromotedDelivery stages into Quarantine without mutating Persister!
	unpromStore := newServingMemObjectStore(object.SHA1)
	unpromFetch := transport.DefaultFetchOptions()
	unpromFetch.Format = object.SHA1
	unpromFetch.Objects = unpromStore
	unpromFetch.Persister = unpromStore
	unpromFetch.WantIDs = []object.ID{c0}
	unpromFetch.UnpromotedDelivery = true
	unpromFetch.EnableObjectCheck = true
	unpromRes, err := bPeer.Fetch(ctx, unpromFetch)
	if err != nil {
		t.Fatalf("BundlePeer.Fetch(UnpromotedDelivery): %v", err)
	}
	if unpromRes.ObjectsPublished || unpromRes.Quarantine == nil {
		t.Fatalf("expected unpromoted Quarantine, got %+v", unpromRes)
	}
	if ok, _ := unpromStore.Has(ctx, c0); ok {
		t.Fatal("UnpromotedDelivery mutated live Persister!")
	}
	_ = unpromRes.Quarantine.Discard()

	// Unsupported bundle fetch features fail with ErrCapabilityMissing!
	for _, mutate := range []func(*transport.FetchOptions){
		func(o *transport.FetchOptions) { o.Unshallow = true },
		func(o *transport.FetchOptions) {
			o.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
		},
		func(o *transport.FetchOptions) { o.FilterSpec = "blob:none" },
		func(o *transport.FetchOptions) { o.ServerOptions = []string{"x=1"} },
	} {
		fo := transport.DefaultFetchOptions()
		fo.Format = object.SHA1
		fo.UnpromotedDelivery = true
		mutate(&fo)
		if _, err := bPeer.Fetch(ctx, fo); !errors.Is(err, transport.ErrCapabilityMissing) {
			t.Fatalf("expected ErrCapabilityMissing on unsupported BundlePeer.Fetch option, got %v", err)
		}
	}

	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = srcStore
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:   reference.MustNewName("refs/heads/main"),
		NewID: c1,
	}}
	if _, err := bPeer.Push(ctx, pushOpts); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("BundlePeer.Push = %v, want ErrCarrierFailure", err)
	}
	_ = bPeer.Close()
	if _, err := bPeer.ListRefs(ctx, transport.DefaultListRefsOptions()); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("closed BundlePeer.ListRefs = %v, want ErrCarrierFailure", err)
	}

	// 6. `creationToken` list with a corrupt newest bundle applies older valid chain WITHOUT advancing ProposedCreationToken!
	uriMap["https://cdn.example/bundles/corrupt30.bundle"] = append([]byte("# v2 git bundle\n"), []byte(c2.String()+" refs/heads/main\n\nPACKcorrupt")...)
	corruptTokList := `
[bundle]
	version = 1
	mode = all
	heuristic = creationToken
[bundle "b0"]
	uri = b0.bundle
	creationToken = 10
[bundle "b1"]
	uri = b1.bundle
	creationToken = 20
[bundle "b2-corrupt"]
	uri = corrupt30.bundle
	creationToken = 30
`
	uriMap["https://cdn.example/bundles/corrupt-tok.cfg"] = []byte(corruptTokList)
	corruptDst := newServingMemObjectStore(object.SHA1)
	corruptOpts := transport.DefaultBundleBootstrapOptions()
	corruptOpts.URI = "https://cdn.example/bundles/corrupt-tok.cfg"
	corruptOpts.Opener = opener
	corruptOpts.Format = object.SHA1
	corruptOpts.Objects = corruptDst
	corruptOpts.Persister = corruptDst
	corruptOpts.URLPolicy = urlpolicy.AllowAll()
	corruptRes, err := transport.BootstrapBundles(ctx, corruptOpts)
	if err != nil {
		t.Fatalf("BootstrapBundles(corrupt newest): %v", err)
	}
	if corruptRes.HasProposedCreationToken || corruptRes.ProposedBundleURI != "" {
		t.Fatalf("corrupt newest bundle must NOT advance ProposedCreationToken: %+v", corruptRes)
	}
	if ok, _ := corruptDst.Has(ctx, c1); !ok {
		t.Fatal("older valid chain b0+b1 should still be applied when newest b2 is corrupt")
	}

	// 7. SCP-style SSH URI and local path scheme policy enforcement (`ErrCarrierFailure`)!
	for _, rawURI := range []string{"git@host.example:repo.bundle", "/tmp/local.bundle"} {
		spOpts := transport.DefaultBundleBootstrapOptions()
		spOpts.URI = rawURI
		spOpts.Opener = opener
		spOpts.Format = object.SHA1
		spOpts.Persister = corruptDst
		spOpts.SchemePolicy = transport.AllowSchemes("https")
		spOpts.URLPolicy = urlpolicy.AllowAll()
		if _, err := transport.BootstrapBundles(ctx, spOpts); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("BootstrapBundles(%q) disabled scheme = %v, want ErrCarrierFailure", rawURI, err)
		}
	}
	_ = fmt.Sprint(lr.Format)
}
